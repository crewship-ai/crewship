package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// attachmentFileContainer answers the attachment read with the base64 of a
// file it holds, and with nothing for any other path (the script's non-zero
// exit prints nothing).
type attachmentFileContainer struct {
	provider.ContainerProvider
	files map[string][]byte
	reads []string
	// noStreamJSON makes the CLI probe answer like a claude without --input-format.
	noStreamJSON bool
	probes       int
}

func (c *attachmentFileContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if cfg.Cmd[3] == "probe_input_format" {
		c.probes++
		out := "stream-json\n"
		if c.noStreamJSON {
			out = ""
		}
		return &provider.ExecResult{Reader: io.NopCloser(strings.NewReader(out))}, nil
	}
	path := cfg.Cmd[4]
	c.reads = append(c.reads, path)
	out := ""
	if b, ok := c.files[path]; ok {
		enc := base64.StdEncoding.EncodeToString(b)
		for len(enc) > 76 { // coreutils wraps at 76 columns
			out += enc[:76] + "\n"
			enc = enc[76:]
		}
		out += enc + "\n"
	}
	return &provider.ExecResult{Reader: io.NopCloser(strings.NewReader(out))}, nil
}

func TestB8_Claude_NativeCandidates(t *testing.T) {
	got := claudeNativeCandidates(b8Attachments)
	var paths []string
	for _, a := range got {
		paths = append(paths, a.AgentPath)
	}
	want := []string{
		"/output/scout/attachments/c1/a1/screen.png",
		"/output/scout/attachments/c1/a2/report.pdf",
		"/output/scout/attachments/c1/a3/photo.JPG",
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("candidates %v, want %v (video, relative and traversal paths stay on Read)", paths, want)
	}
	big := []RunAttachment{{AgentPath: "/output/a/attachments/c/x/big.png", ContentType: "image/png", Size: claudeMaxBlockBytes + 1}}
	if len(claudeNativeCandidates(big)) != 0 {
		t.Fatal("an image over the block limit was sent natively")
	}
}

// Claude Code with native blocks reads one stream-json user message from
// stdin: the prompt text first, then an image and a document block.
func TestB8_Claude_NativeBlocksOverStdin(t *testing.T) {
	png := []byte("\x89PNG fake image bytes")
	pdf := []byte("%PDF-1.7 fake")
	ctr := &attachmentFileContainer{files: map[string][]byte{
		"/output/scout/attachments/c1/a1/screen.png": png,
		"/output/scout/attachments/c1/a2/report.pdf": pdf,
	}}
	o := New(ctr, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout", ContainerID: "c", UserMessage: "look at these", Attachments: b8Attachments}
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if len(req.claudeBlocks) != 2 {
		t.Fatalf("blocks %d, want 2 (photo.JPG is not in the container, so it stays on Read): %v", len(req.claudeBlocks), ctr.reads)
	}

	cmd := claudeCodeAdapter{}.BuildCommand(req)
	if i := slices.Index(cmd, "--input-format"); i < 0 || cmd[i+1] != "stream-json" {
		t.Fatalf("--input-format stream-json missing: %v", cmd)
	}
	if slices.Contains(cmd, "look at these") || !(claudeCodeAdapter{}).PromptViaStdin(req) {
		t.Fatalf("prompt must travel on stdin, not argv: %v", cmd)
	}

	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	raw := promptStdin(req)
	if !strings.HasSuffix(string(raw), "}\n") || strings.Count(string(raw), "\n") != 1 {
		t.Fatalf("stdin must be one JSON line: %q", raw)
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	c := msg.Message.Content
	if msg.Type != "user" || msg.Message.Role != "user" || len(c) != 3 || c[0].Type != "text" || c[0].Text != "look at these" {
		t.Fatalf("message %+v", msg)
	}
	if c[1].Type != "image" || c[1].Source.MediaType != "image/png" || c[1].Source.Data != base64.StdEncoding.EncodeToString(png) {
		t.Fatalf("image block %+v", c[1])
	}
	if c[2].Type != "document" || c[2].Source.MediaType != "application/pdf" || c[2].Source.Data != base64.StdEncoding.EncodeToString(pdf) {
		t.Fatalf("document block %+v", c[2])
	}
}

// When nothing can be read, Claude Code falls back to the Read-tool path:
// the pre-B8 command line and the plain prompt.
func TestB8_Claude_ReadFailureFallsBack(t *testing.T) {
	o := New(&attachmentFileContainer{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout", ContainerID: "c", UserMessage: "look", Attachments: b8Attachments}
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if len(req.claudeBlocks) != 0 {
		t.Fatalf("blocks from unreadable files: %d", len(req.claudeBlocks))
	}
	cmd := claudeCodeAdapter{}.BuildCommand(req)
	if slices.Contains(cmd, "--input-format") || cmd[len(cmd)-1] != "look" || string(promptStdin(req)) != "look" {
		t.Fatalf("fallback changed the command or prompt: %v", cmd)
	}
}

// Other adapters never read attachments for Claude blocks.
func TestB8_Claude_OtherAdaptersNoRead(t *testing.T) {
	for _, adapter := range []string{"CODEX_CLI", "OPENCODE"} {
		ctr := &attachmentFileContainer{files: map[string][]byte{"/output/scout/attachments/c1/a1/screen.png": []byte("x")}}
		o := New(ctr, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		req := AgentRunRequest{CLIAdapter: adapter, AgentSlug: "scout", ContainerID: "c", UserMessage: "look", Attachments: b8Attachments}
		o.loadClaudeAttachmentBlocks(context.Background(), &req)
		if len(ctr.reads) != 0 || len(req.claudeBlocks) != 0 || string(promptStdin(req)) != "look" {
			t.Fatalf("%s read attachments for Claude blocks: %v", adapter, ctr.reads)
		}
	}
}

// B8 guard: a claude CLI that does not take --input-format stream-json gets
// its attachments on the Read-tool path, and the run keeps its plain prompt.
func TestB8_Claude_GuardWithoutStreamJSONInput(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n-pixels")
	ctr := &attachmentFileContainer{noStreamJSON: true, files: map[string][]byte{"/output/scout/attachments/c1/a1/screen.png": png}}
	o := New(ctr, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout", ContainerID: "guard-old-cli", UserMessage: "look", Attachments: b8Attachments}
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if len(req.claudeBlocks) != 0 {
		t.Fatalf("blocks kept for a CLI without stream-json input: %d", len(req.claudeBlocks))
	}
	if cmd := strings.Join(BuildCLICommand(req), " "); strings.Contains(cmd, "--input-format") {
		t.Fatalf("command still asks for stream-json input: %s", cmd)
	}
	// Cached per container: the next turn does not probe again.
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if ctr.probes != 1 {
		t.Fatalf("probes %d, want 1", ctr.probes)
	}

	ok := &attachmentFileContainer{files: map[string][]byte{"/output/scout/attachments/c1/a1/screen.png": png}}
	o = New(ok, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req = AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout", ContainerID: "guard-new-cli", UserMessage: "look", Attachments: b8Attachments}
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if len(req.claudeBlocks) != 1 || !strings.Contains(strings.Join(BuildCLICommand(req), " "), "--input-format stream-json") {
		t.Fatalf("supported CLI lost its blocks: %d", len(req.claudeBlocks))
	}
}

// A blob-stored attachment arrives with its bytes already read on the host.
// Claude Code sends them as a block without touching the container; Codex and
// OpenCode get no argument for it (it has no container path) — the agent
// reads it with `crewship agent attachment read`.
func TestBlobAttachment_ClaudeUsesBytesOthersSkip(t *testing.T) {
	png := []byte("\x89PNG blob bytes")
	blob := []RunAttachment{
		{ID: "att-img", Filename: "screen.png", ContentType: "image/png", Size: int64(len(png)), Data: png},
		{ID: "att-pdf", Filename: "doc.pdf", Size: 4, Data: []byte("%PDF")},
		{ID: "att-txt", Filename: "notes.txt", ContentType: "text/plain", Size: 3},
	}
	ctr := &attachmentFileContainer{files: map[string][]byte{}}
	o := New(ctr, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout", ContainerID: "c-blob", UserMessage: "look", Attachments: blob}
	o.loadClaudeAttachmentBlocks(context.Background(), &req)
	if len(ctr.reads) != 0 {
		t.Fatalf("blob attachments were read from the container: %v", ctr.reads)
	}
	if len(req.claudeBlocks) != 2 || req.claudeBlocks[0].Kind != "image" || req.claudeBlocks[0].MediaType != "image/png" ||
		req.claudeBlocks[0].Data != base64.StdEncoding.EncodeToString(png) || req.claudeBlocks[1].Kind != "document" {
		t.Fatalf("blocks = %+v", req.claudeBlocks)
	}

	if got := codexImageArgs(blob); len(got) != 0 {
		t.Errorf("codex got blob arguments %v", got)
	}
	if got := opencodeFileArgs(blob); len(got) != 0 {
		t.Errorf("opencode got blob arguments %v", got)
	}
	// A blob attachment larger than one block stays on the tool path.
	big := []RunAttachment{{ID: "att-big", Filename: "big.png", ContentType: "image/png", Data: make([]byte, claudeMaxBlockBytes+1)}}
	if len(claudeNativeCandidates(big)) != 0 {
		t.Errorf("an oversized blob was sent natively")
	}
}
