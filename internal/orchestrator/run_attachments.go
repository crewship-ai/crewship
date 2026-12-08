package orchestrator

import (
	"path"
	"strings"
)

// RunAttachment is one file the person attached to the current turn (B8).
//
// An attachment stored in the agent's output tree has an AgentPath, the
// absolute path inside the agent's container
// (/output/<slug>/attachments/<chat>/<id>/<file>): the run's working directory
// is a per-run subdirectory, so a relative path would not resolve for a CLI
// argument.
//
// An attachment stored in the blob store has no AgentPath: its bytes are
// outside every container mount, and the agent reads it by ID through
// `crewship agent attachment read`. Data then carries the bytes the host read
// for a native block (Claude Code images and PDFs), when the caller loaded
// them; it is never written into the container. Codex `--image` and OpenCode
// `--file` take only container paths, so a blob attachment is not passed to
// them natively — writing a working copy into the shared container is what
// the blob store exists to avoid — and stays on the CLI tool path.
//
// ContentType and Size come from the stored attachment row; Size 0 means
// unknown.
type RunAttachment struct {
	AgentPath   string
	ID          string
	Filename    string
	ContentType string
	Size        int64
	Data        []byte `json:"-"`
}

// name is what the attachment's type is guessed from when the stored type is
// generic: the container path, or the filename of a blob attachment.
func (a RunAttachment) name() string {
	if a.AgentPath != "" {
		return a.AgentPath
	}
	return a.Filename
}

// opencodeMaxFileBytes and opencodeMaxFiles mirror `opencode run -f`'s own
// limits (packages/cli/src/run/run.ts): at most 100 files of 10 MiB each. A
// file over the limit is left out of the argv rather than failing the whole
// run; its path is still named in the message.
const (
	opencodeMaxFileBytes = 10 << 20
	opencodeMaxFiles     = 100
	// codexMaxImages keeps the argv bounded; the composer never sends more.
	codexMaxImages = 20
)

// codexImageTypes are the image types Codex `exec --image` accepts.
var codexImageTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

var imageExtensions = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// attachmentImageType returns the image media type of an attachment, from the
// stored content type or, when that is generic, from the file extension.
func attachmentImageType(a RunAttachment) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(a.ContentType, ";", 2)[0]))
	if codexImageTypes[ct] {
		return ct
	}
	if ct == "" || ct == "application/octet-stream" {
		return imageExtensions[strings.ToLower(path.Ext(a.name()))]
	}
	return ""
}

// validAttachmentPath accepts only absolute, clean paths under /output/ that
// cannot be read as a flag.
func validAttachmentPath(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/output/") || strings.ContainsAny(p, "\x00\n\r") {
		return false
	}
	return path.Clean(p) == p && !strings.Contains(p, "/../")
}

// codexImageArgs returns the image attachment paths Codex receives as
// `--image <path>`.
func codexImageArgs(attachments []RunAttachment) []string {
	var out []string
	for _, a := range attachments {
		if len(out) >= codexMaxImages {
			break
		}
		if validAttachmentPath(a.AgentPath) && attachmentImageType(a) != "" {
			out = append(out, a.AgentPath)
		}
	}
	return out
}

// opencodeFileArgs returns the attachment paths OpenCode receives as
// `--file <path>`: every type, within its per-file size limit and file count.
func opencodeFileArgs(attachments []RunAttachment) []string {
	var out []string
	for _, a := range attachments {
		if len(out) >= opencodeMaxFiles {
			break
		}
		if !validAttachmentPath(a.AgentPath) || a.Size > opencodeMaxFileBytes {
			continue
		}
		out = append(out, a.AgentPath)
	}
	return out
}
