package orchestrator

import (
	"log/slog"
	"strings"
	"testing"
)

// Codex offers only a search for MCP tools, so its prompt names them.
func TestOnlyCodexIsToldToSearchForItsTools(t *testing.T) {
	for _, tc := range []struct {
		adapter       string
		sidecar, skip bool
		memory, told  bool
	}{
		{"CODEX_CLI", true, false, true, true},
		{"CODEX_CLI", true, false, false, true},
		{"CODEX_CLI", true, true, true, false},
		{"CODEX_CLI", false, false, true, false},
		{"CLAUDE_CODE", true, false, true, false},
		{"OPENCODE", true, false, true, false},
	} {
		o := New(mockContainerForMemory(map[string]string{}), newMemState(), slog.New(slog.DiscardHandler))
		o.sidecarEnabled = tc.sidecar
		req := AgentRunRequest{AgentSlug: "lena", AgentID: "a1", ContainerID: "c", CLIAdapter: tc.adapter, SkipSidecar: tc.skip, MemoryEnabled: tc.memory, UserMessage: "hi"}
		if err := o.assembleSystemPrompt(t.Context(), &req); err != nil {
			t.Fatal(err)
		}
		_, note, told := strings.Cut(req.SystemPrompt, "[TOOLS ON DEMAND]")
		if told != tc.told {
			t.Errorf("%+v: told %v", tc, told)
			continue
		}
		if !told {
			continue
		}
		note, _, _ = strings.Cut(note, "[END TOOLS ON DEMAND]")
		for _, name := range []string{"tool_search", "save_routine_draft", "ask_person", "propose_memory", "crewship-issues"} {
			if !strings.Contains(note, name) {
				t.Errorf("%+v: the note does not name %s", tc, name)
			}
		}
		if strings.Contains(note, "memory.search") != tc.memory {
			t.Errorf("%+v: memory tools in %q", tc, note)
		}
	}
}
