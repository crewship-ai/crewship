package orchestrator

import (
	"encoding/base64"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// B6: questions with options are a Crewship tool (ask_person) served by the
// sidecar on the crewship-notify MCP server, so they reach a runtime exactly
// when that server is in its MCP config with the agent token. These pin that
// for the three runtimes the chat supports — Claude Code, Codex and OpenCode —
// so an adapter that stops injecting crewship-notify fails here instead of
// silently losing the question cards.
func TestAskPersonReachesClaudeCodexAndOpenCode(t *testing.T) {
	want := []string{NotifyMCPServerName, "/mcp/notify", "CREWSHIP_AGENT_TOKEN"}
	assertConfig := func(t *testing.T, runtime, combined string) {
		t.Helper()
		for _, part := range want {
			if !strings.Contains(combined, part) {
				t.Fatalf("%s MCP config lacks %q, so ask_person is unreachable: %s", runtime, part, combined)
			}
		}
	}
	request := AgentRunRequest{AgentSlug: "scout", RunID: "ask-run"}

	t.Run("codex", func(t *testing.T) {
		capture := &captureContainer{}
		if err := (codexAdapter{}).WriteMCPConfig(t.Context(), capture, "synthetic-container", request, "/output/scout", slog.Default()); err != nil {
			t.Fatal(err)
		}
		combined := ""
		for _, call := range capture.calls {
			combined += call.body
		}
		assertConfig(t, "codex", combined)
	})
	t.Run("opencode", func(t *testing.T) {
		request := request
		request.CLIAdapter = "OPENCODE"
		_, files := prepareOpenCodeMCP(t, request)
		combined := ""
		for _, body := range files {
			combined += body + "\n"
		}
		// The configuration names files; the token is in one of them.
		combined = strings.ReplaceAll(combined, "agent-run-token", "CREWSHIP_AGENT_TOKEN")
		assertConfig(t, "opencode", combined)
	})
	t.Run("claude", func(t *testing.T) {
		capture := &covContainer{route: covHealthySidecar}
		if err := writeMCPClaude(t.Context(), capture, "synthetic-container", request, "", covQuietLogger()); err != nil {
			t.Fatal(err)
		}
		combined := ""
		for _, call := range capture.snapshotCalls() {
			if match := covMCPWriteRE.FindStringSubmatch(covScript(call)); len(match) == 3 {
				decoded, err := base64.StdEncoding.DecodeString(match[1])
				if err != nil {
					t.Fatal(err)
				}
				combined += string(decoded)
			}
		}
		assertConfig(t, "claude", combined)
		// --print loads only what --mcp-config names, and --tools curates the
		// built-in catalogue only, so the MCP tool survives both flags.
		argv := claudeCodeAdapter{}.BuildCommand(request)
		if !slices.Contains(argv, "--mcp-config") || !strings.HasSuffix(argAfter(argv, "--mcp-config"), "/.mcp.json") {
			t.Fatalf("claude argv does not load the written MCP config: %q", argv)
		}
	})
}
