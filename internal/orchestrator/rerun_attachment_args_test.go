package orchestrator

import (
	"strings"
	"testing"
)

// A rerun hands the adapter the same request a first send does: the turn's
// files as RunAttachments with absolute paths, and a turn text that names
// them absolutely (chatbridge.agentTurnContent). Codex passes the image with
// --image, OpenCode with --file; both get the turn naming the absolute path.
func TestRerunTurnFilesReachCodexAndOpenCode(t *testing.T) {
	const abs = "/output/valid-slug/attachments/chat-attach/att-1/blue-square.png"
	turn := "and now?\n\nI've attached a file to this message. Its full path:\n\n- " + abs
	for _, c := range []struct{ adapter, flag string }{{"CODEX_CLI", "--image"}, {"OPENCODE", "--file"}} {
		req := AgentRunRequest{
			CLIAdapter:  c.adapter,
			AgentSlug:   "valid-slug",
			RunID:       "msg_1",
			UserMessage: turn,
			LLMModel:    "m",
			Attachments: []RunAttachment{{AgentPath: abs, ContentType: "image/png", Size: 9}},
		}
		cmd := strings.Join(getAdapter(c.adapter).BuildCommand(req), "\x00")
		if !strings.Contains(cmd, c.flag+"\x00"+abs) {
			t.Errorf("%s: no %s %s in %q", c.adapter, c.flag, abs, strings.ReplaceAll(cmd, "\x00", " "))
		}
		if !strings.Contains(cmd, "- "+abs) {
			t.Errorf("%s: the turn does not name the absolute path", c.adapter)
		}
	}
}
