package orchestrator

import (
	"slices"
	"testing"
)

var b8Attachments = []RunAttachment{
	{AgentPath: "/output/scout/attachments/c1/a1/screen.png", ContentType: "image/png", Size: 120_000},
	{AgentPath: "/output/scout/attachments/c1/a2/report.pdf", ContentType: "application/pdf", Size: 2 << 20},
	{AgentPath: "/output/scout/attachments/c1/a3/photo.JPG", ContentType: "application/octet-stream", Size: 300_000},
	{AgentPath: "/output/scout/attachments/c1/a4/huge.mov", ContentType: "video/quicktime", Size: 11 << 20},
	{AgentPath: "relative/not-allowed.png", ContentType: "image/png"},
	{AgentPath: "/output/scout/../etc/passwd.png", ContentType: "image/png"},
}

// flagValues returns every value that follows flag before the `--` separator.
func flagValues(t *testing.T, cmd []string, flag string) []string {
	t.Helper()
	end := slices.Index(cmd, "--")
	if end < 0 {
		t.Fatalf("argv has no -- separator: %v", cmd)
	}
	var out []string
	for i := 0; i < end; i++ {
		if cmd[i] == flag && i+1 < end {
			out = append(out, cmd[i+1])
		}
	}
	return out
}

// Codex gets only the images, as --image, before the separator.
func TestB8_Codex_ImagesAsImageFlag(t *testing.T) {
	cmd := codexAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "CODEX_CLI", UserMessage: "look", Attachments: b8Attachments})
	got := flagValues(t, cmd, "--image")
	want := []string{"/output/scout/attachments/c1/a1/screen.png", "/output/scout/attachments/c1/a3/photo.JPG"}
	if !slices.Equal(got, want) {
		t.Fatalf("--image = %v, want %v (argv %v)", got, want, cmd)
	}
	if cmd[len(cmd)-2] != "--" {
		t.Fatalf("prompt must stay after the separator: %v", cmd)
	}
}

func TestB8_Codex_NoAttachmentsNoFlag(t *testing.T) {
	cmd := codexAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "CODEX_CLI", UserMessage: "hi"})
	if slices.Contains(cmd, "--image") {
		t.Fatalf("no attachment, yet --image: %v", cmd)
	}
}

// OpenCode gets every type within its 10 MiB limit, as --file, plus
// --thinking (when the client opted into reasoning) so reasoning reaches the
// stream.
func TestB8_OpenCode_FilesWithinLimit(t *testing.T) {
	cmd := opencodeAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "OPENCODE", UserMessage: "look", Attachments: b8Attachments, StreamReasoning: true})
	got := flagValues(t, cmd, "--file")
	want := []string{
		"/output/scout/attachments/c1/a1/screen.png",
		"/output/scout/attachments/c1/a2/report.pdf",
		"/output/scout/attachments/c1/a3/photo.JPG",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("--file = %v, want %v (argv %v)", got, want, cmd)
	}
	if end := slices.Index(cmd, "--"); !slices.Contains(cmd[:end], "--thinking") {
		t.Fatalf("--thinking missing before the separator: %v", cmd)
	}
}

func TestB8_OpenCode_FileCountCapped(t *testing.T) {
	var many []RunAttachment
	for i := 0; i < opencodeMaxFiles+5; i++ {
		many = append(many, RunAttachment{AgentPath: "/output/a/attachments/c/x/f.txt", ContentType: "text/plain", Size: 10})
	}
	cmd := opencodeAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "OPENCODE", UserMessage: "x", Attachments: many})
	if n := len(flagValues(t, cmd, "--file")); n != opencodeMaxFiles {
		t.Fatalf("--file count = %d, want %d", n, opencodeMaxFiles)
	}
}

// Claude Code takes no attachment flag: native files travel as stdin content
// blocks (claude_attachments_test.go), never on the command line.
func TestB8_Claude_KeepsReadToolPath(t *testing.T) {
	cmd := claudeCodeAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "CLAUDE_CODE", UserMessage: "look", Attachments: b8Attachments})
	for _, a := range b8Attachments {
		if slices.Contains(cmd, a.AgentPath) {
			t.Fatalf("claude argv must not carry attachment %q: %v", a.AgentPath, cmd)
		}
	}
	for _, flag := range []string{"--image", "--file", "-i", "-f"} {
		if slices.Contains(cmd, flag) {
			t.Fatalf("claude argv gained %s: %v", flag, cmd)
		}
	}
}

// Without the client opt-in the OpenCode command line is the pre-v5 one.
func TestB8_OpenCode_NoThinkingWithoutOptIn(t *testing.T) {
	cmd := opencodeAdapter{}.BuildCommand(AgentRunRequest{CLIAdapter: "OPENCODE", UserMessage: "look"})
	if slices.Contains(cmd, "--thinking") || slices.Contains(cmd, "--file") {
		t.Fatalf("flag-off argv changed: %v", cmd)
	}
}
