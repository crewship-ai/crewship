package orchestrator

import "testing"

func contextUsages(t *testing.T, adapter string, lines ...string) (out [][2]any, types []string) {
	t.Helper()
	a := getAdapter(adapter)
	if a.Name() != adapter {
		t.Fatalf("no adapter %q", adapter)
	}
	parse := a.ParseStreamLine
	if f, ok := a.(streamLineParserFactory); ok {
		parse = f.NewStreamLineParser()
	}
	for _, line := range lines {
		parse([]byte(line), func(e AgentEvent) {
			types = append(types, e.Type)
			if tokens, scope, ok := ContextUsageFromEvent(e); ok {
				out = append(out, [2]any{tokens, scope})
			}
		})
	}
	return out, types
}

// B5/V14: Claude Code reports each API call's context; subagent calls and
// lines without usage report nothing.
func TestContextUsage_Claude(t *testing.T) {
	got, _ := contextUsages(t, "CLAUDE_CODE",
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":12,"cache_creation_input_tokens":300,"cache_read_input_tokens":9000,"output_tokens":5}}}`,
		`{"type":"assistant","parent_tool_use_id":"tu_1","message":{"content":[{"type":"text","text":"sub"}],"usage":{"input_tokens":50000}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"no usage"}]}}`,
	)
	if len(got) != 1 || got[0][0] != 9312 || got[0][1] != ContextUsageScopeCall {
		t.Fatalf("claude usage %v", got)
	}
}

// dev3: an early main-agent line whose usage carries only a small
// input_tokens (no cached prompt counted) is not the context; it reports
// nothing, so the chat keeps its estimate until the full call arrives.
func TestContextUsage_ClaudeIgnoresUsageWithoutCache(t *testing.T) {
	got, _ := contextUsages(t, "CLAUDE_CODE",
		`{"type":"assistant","message":{"content":[{"type":"text","text":"a"}],"usage":{"input_tokens":4100,"output_tokens":1}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"b"}],"usage":{"input_tokens":4100,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"c"}],"usage":{"input_tokens":20,"cache_creation_input_tokens":1500,"cache_read_input_tokens":33000}}}`,
	)
	if len(got) != 1 || got[0][0] != 34520 {
		t.Fatalf("claude usage %v, want only the call that read the cached prompt", got)
	}
}

// Codex reports the turn's summed input before its terminal result, which
// stays the last event.
func TestContextUsage_Codex(t *testing.T) {
	got, types := contextUsages(t, "CODEX_CLI",
		`{"type":"turn.completed","usage":{"input_tokens":24763,"cached_input_tokens":24448,"output_tokens":122}}`,
	)
	if len(got) != 1 || got[0][0] != 24763 || got[0][1] != ContextUsageScopeTurn {
		t.Fatalf("codex usage %v", got)
	}
	if types[len(types)-1] != "result" {
		t.Fatalf("result must stay last: %v", types)
	}
	if got, _ := contextUsages(t, "CODEX_CLI", `{"type":"turn.completed"}`); len(got) != 0 {
		t.Fatalf("no usage reported %v", got)
	}
}

// OpenCode reports each step: input plus cache reads and writes.
func TestContextUsage_OpenCode(t *testing.T) {
	got, types := contextUsages(t, "OPENCODE",
		`{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0.01,"tokens":{"input":200,"output":40,"reasoning":0,"cache":{"read":15000,"write":800}}}}`,
	)
	if len(got) != 1 || got[0][0] != 16000 || got[0][1] != ContextUsageScopeCall {
		t.Fatalf("opencode usage %v (events %v)", got, types)
	}
	if types[len(types)-1] != "result" {
		t.Fatalf("result must stay last: %v", types)
	}
}

// Claude Code's compact_boundary system line marks a compaction of the main
// conversation; a subagent's or any other system line does not.
func TestIsContextCompactionEvent_Claude(t *testing.T) {
	var events []AgentEvent
	parse := getAdapter("CLAUDE_CODE").ParseStreamLine
	if f, ok := getAdapter("CLAUDE_CODE").(streamLineParserFactory); ok {
		parse = f.NewStreamLineParser()
	}
	for _, line := range []string{
		`{"type":"system","subtype":"compact_boundary","session_id":"s","compact_metadata":{"trigger":"auto","pre_tokens":150000}}`,
		`{"type":"system","subtype":"init","session_id":"s","model":"claude-opus-5"}`,
	} {
		parse([]byte(line), func(e AgentEvent) { events = append(events, e) })
	}
	var compactions int
	for _, e := range events {
		if IsContextCompactionEvent(e) {
			compactions++
		}
	}
	if compactions != 1 {
		t.Fatalf("compactions = %d, want 1 (events %+v)", compactions, events)
	}
	sub := AgentEvent{Type: "system", Metadata: map[string]any{"subtype": "compact_boundary", "parent_tool_use_id": "tu_1"}}
	if IsContextCompactionEvent(sub) {
		t.Fatal("a subagent's compaction reset the main context")
	}
	if IsContextCompactionEvent(AgentEvent{Type: "text", Metadata: map[string]any{"subtype": "compact_boundary"}}) {
		t.Fatal("a non-system event counted as compaction")
	}
}
