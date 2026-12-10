package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Claude Code native attachments (B8). `claude --print` takes no file flag;
// what it takes natively is a user message of content blocks over stdin with
// `--input-format stream-json`. Images go as image blocks and PDFs as
// document blocks, base64-encoded. Everything else, and anything over the
// limits below, stays on the Read-tool path: its path is still named in the
// message text, which travels as the first block unchanged.
const (
	// claudeMaxBlockBytes keeps one encoded block under the API's 5 MB
	// per-image ceiling.
	claudeMaxBlockBytes = 3_700_000
	// claudeMaxNativeBytes bounds the whole stdin message so it fits the
	// durable launch envelope (8 MB) with the prompt beside it.
	claudeMaxNativeBytes = 4 << 20
	claudeMaxBlocks      = 20
)

// claudeContentBlock is one native attachment, ready for the stdin message.
type claudeContentBlock struct {
	Kind      string // "image" or "document"
	MediaType string
	Data      string // base64
}

// claudeNativeKind says how Claude Code takes an attachment natively, or ""
// when it does not (it then reads the file with its Read tool).
func claudeNativeKind(a RunAttachment) (kind, mediaType string) {
	if a.Data == nil && !validAttachmentPath(a.AgentPath) {
		return "", ""
	}
	if a.Data != nil && len(a.Data) > claudeMaxBlockBytes {
		return "", ""
	}
	if a.Size > claudeMaxBlockBytes {
		return "", ""
	}
	if t := attachmentImageType(a); t != "" {
		return "image", t
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(a.ContentType, ";", 2)[0]))
	if ct == "application/pdf" || ((ct == "" || ct == "application/octet-stream") && strings.HasSuffix(strings.ToLower(a.name()), ".pdf")) {
		return "document", "application/pdf"
	}
	return "", ""
}

// claudeNativeCandidates returns the attachments to send as blocks, in order,
// within the count and total-size limits. Size 0 (unknown) is allowed here;
// the read enforces the real size.
func claudeNativeCandidates(attachments []RunAttachment) []RunAttachment {
	var out []RunAttachment
	var total int64
	for _, a := range attachments {
		if len(out) >= claudeMaxBlocks {
			break
		}
		if kind, _ := claudeNativeKind(a); kind == "" || total+a.Size > claudeMaxNativeBytes {
			continue
		}
		total += a.Size
		out = append(out, a)
	}
	return out
}

// claudeReadAttachmentScript prints the file base64-encoded only when it is a
// regular file (not a link) no larger than $2 bytes; anything else exits
// non-zero. Values are positional arguments, never interpolated.
const claudeReadAttachmentScript = `[ -f "$1" ] && [ ! -L "$1" ] && n=$(wc -c < "$1") && [ "$n" -le "$2" ] && base64 < "$1"`

// loadClaudeAttachmentBlocks reads the turn's image and PDF attachments into
// req.claudeBlocks: a blob-stored attachment from the bytes the host already
// read (RunAttachment.Data), anything else from the agent's container, as the
// agent's own user. Any failure leaves that file on its fallback path (the
// Read tool, or `crewship agent attachment read` for a blob attachment); the
// run never fails because an attachment could not be sent natively.
func (o *Orchestrator) loadClaudeAttachmentBlocks(ctx context.Context, req *AgentRunRequest) {
	req.claudeBlocks = nil
	if req.CLIAdapter != "CLAUDE_CODE" || len(req.Attachments) == 0 || o.container == nil || req.ContainerID == "" {
		return
	}
	remaining := claudeMaxNativeBytes
	for _, a := range claudeNativeCandidates(req.Attachments) {
		kind, mediaType := claudeNativeKind(a)
		limit := min(claudeMaxBlockBytes, remaining)
		if a.Data != nil {
			if len(a.Data) == 0 || len(a.Data) > limit {
				o.loggerForRun(*req).Info("attachment stays on the attachment tool path", "attachment_id", a.ID, "reason", "size")
				continue
			}
			remaining -= len(a.Data)
			req.claudeBlocks = append(req.claudeBlocks, claudeContentBlock{Kind: kind, MediaType: mediaType, Data: base64.StdEncoding.EncodeToString(a.Data)})
			continue
		}
		data, err := o.readContainerFileBase64(ctx, req.ContainerID, a.AgentPath, limit)
		if err != nil {
			o.loggerForRun(*req).Info("attachment stays on the Read-tool path", "path", a.AgentPath, "reason", err.Error())
			continue
		}
		remaining -= base64.StdEncoding.DecodedLen(len(data))
		req.claudeBlocks = append(req.claudeBlocks, claudeContentBlock{Kind: kind, MediaType: mediaType, Data: data})
	}
	if len(req.claudeBlocks) > 0 && !o.claudeAcceptsStreamJSONInput(ctx, req.ContainerID) {
		o.loggerForRun(*req).Warn("claude CLI in this container does not take stream-json input; attachments stay on the Read-tool path",
			"agent_id", req.AgentID, "blocks", len(req.claudeBlocks))
		req.claudeBlocks = nil
	}
}

// claudeInputFormatProbe prints "stream-json" only when the installed CLI
// lists --input-format in its help. Offline and free: no model call.
const claudeInputFormatProbe = `claude --help 2>/dev/null | grep -q -- '--input-format' && echo stream-json`

const claudeInputFormatProbeTimeout = 10 * time.Second

// claudeStreamJSONInput caches the probe per container. A CLI upgrade comes
// with a rebuilt container, so a new ID; exec failures are not cached.
var claudeStreamJSONInput sync.Map // containerID -> bool

// claudeAcceptsStreamJSONInput is the B8 guard: a CLI that would reject
// --input-format stream-json (an older build, a stripped image) would fail the
// whole turn, so such a run sends its attachments on the Read-tool path
// instead. Anything other than a clear yes counts as no.
func (o *Orchestrator) claudeAcceptsStreamJSONInput(ctx context.Context, containerID string) bool {
	if v, ok := claudeStreamJSONInput.Load(containerID); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(ctx, claudeInputFormatProbeTimeout)
	defer cancel()
	res, err := o.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", claudeInputFormatProbe, "probe_input_format"},
		User:        "1001:1001",
	})
	if err != nil {
		return false
	}
	out, readErr := io.ReadAll(io.LimitReader(res.Reader, 64))
	res.Reader.Close()
	if readErr != nil || ctx.Err() != nil {
		return false
	}
	ok := strings.TrimSpace(string(out)) == "stream-json"
	claudeStreamJSONInput.Store(containerID, ok)
	return ok
}

func (o *Orchestrator) readContainerFileBase64(ctx context.Context, containerID, path string, limit int) (string, error) {
	res, err := o.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", claudeReadAttachmentScript + " 2>/dev/null", "read_attachment", path, strconv.Itoa(limit)},
		User:        "1001:1001",
	})
	if err != nil {
		return "", fmt.Errorf("exec: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Reader, int64(base64.StdEncoding.EncodedLen(limit))+int64(limit/57)+16))
	_ = res.Reader.Close()
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	if res.ExecID != "" {
		if err := o.execExitStatus(ctx, res.ExecID, "read attachment"); err != nil {
			return "", err
		}
	}
	data := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' {
			return -1
		}
		return r
	}, string(raw))
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(decoded) == 0 {
		return "", fmt.Errorf("not a readable file within %d bytes", limit)
	}
	if len(decoded) > limit {
		return "", fmt.Errorf("larger than %d bytes", limit)
	}
	return data, nil
}

// claudeStdinMessage is the single stream-json user message: the prompt text
// first, then the native blocks.
func claudeStdinMessage(text string, blocks []claudeContentBlock) []byte {
	content := []map[string]any{{"type": "text", "text": text}}
	for _, b := range blocks {
		content = append(content, map[string]any{
			"type":   b.Kind,
			"source": map[string]any{"type": "base64", "media_type": b.MediaType, "data": b.Data},
		})
	}
	line, _ := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": content},
	})
	return append(line, '\n')
}

// promptStdin is what a run whose adapter takes its prompt over stdin
// writes there: the stream-json message when Claude Code carries native
// attachments, the plain prompt otherwise.
func promptStdin(req AgentRunRequest) []byte {
	if req.CLIAdapter == "CLAUDE_CODE" && len(req.claudeBlocks) > 0 {
		return claudeStdinMessage(req.UserMessage, req.claudeBlocks)
	}
	return []byte(req.UserMessage)
}
