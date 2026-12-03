package orchestrator

import (
	"strings"
	"testing"
)

// TestParseOpenCode_TextEvent — top-level type is the part type itself, NOT
// nested under message.part.updated. This is the key invariant that the
// pre-rewrite parser got wrong.
func TestParseOpenCode_TextEvent(t *testing.T) {
	line := []byte(`{"type":"text","sessionID":"ses-1","part":{"id":"p1","text":"hello"}}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	if len(got) != 1 || got[0].Type != "text" || got[0].Content != "hello" {
		t.Fatalf("text event wrong: %+v (parser may still be looking for message.part.updated envelope)", got)
	}
}

// TestParseOpenCode_TextEvent_MissedByOldEnvelopeAssumption regression-pins
// that we don't accept the pre-rewrite envelope shape — that shape never
// existed in real opencode output, and accepting it would mask a future
// schema regression where someone genuinely changes the discriminator.
func TestParseOpenCode_TextEvent_RejectsOldEnvelope(t *testing.T) {
	// The OLD wrong shape: type=message.part.updated, nested part with type=text.
	// Should fall through to the system event branch (forward-compat) since
	// real opencode never emits this discriminator.
	line := []byte(`{"type":"message.part.updated","part":{"type":"text","text":"hello"}}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	// Old-shape goes to default branch — system event with subtype.
	if len(got) != 1 || got[0].Type != "system" {
		t.Fatalf("old envelope must NOT be accepted as text event: %+v", got)
	}
	meta := got[0].Metadata.(map[string]interface{})
	if meta["subtype"] != "message.part.updated" {
		t.Errorf("forward-compat preservation lost: %v", meta["subtype"])
	}
}

// TestParseOpenCode_Reasoning — chain-of-thought routes to "thinking".
func TestParseOpenCode_Reasoning(t *testing.T) {
	line := []byte(`{"type":"reasoning","sessionID":"ses-1","part":{"id":"p1","text":"weighing options..."}}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	if len(got) != 1 || got[0].Type != "thinking" || got[0].Content != "weighing options..." {
		t.Errorf("reasoning event wrong: %+v", got)
	}
}

// TestParseOpenCode_ToolUseLifecycle — tool_use type (NOT "tool"); state.status
// drives running → tool_call vs completed → tool_result; part.id (NOT envelope
// partID) is the correlation key.
func TestParseOpenCode_ToolUseLifecycle(t *testing.T) {
	running := []byte(`{"type":"tool_use","sessionID":"s","part":{"id":"tu-1","tool":"bash","state":{"status":"running","input":{"cmd":"ls"}}}}`)
	completed := []byte(`{"type":"tool_use","sessionID":"s","part":{"id":"tu-1","tool":"bash","state":{"status":"completed","output":"file.txt"}}}`)

	var got []AgentEvent
	p := newOpenCodeStreamParser()
	p.parseLine(running, func(e AgentEvent) { got = append(got, e) })
	p.parseLine(completed, func(e AgentEvent) { got = append(got, e) })

	if len(got) != 2 {
		t.Fatalf("want 2 events, got %d: %+v", len(got), got)
	}
	if got[0].Type != "tool_call" || got[0].Content != "bash" {
		t.Errorf("running event wrong: %+v", got[0])
	}
	startedMeta := got[0].Metadata.(map[string]interface{})
	if startedMeta["tool_id"] != "tu-1" {
		t.Errorf("part.id → tool_id mapping lost: %v", startedMeta["tool_id"])
	}
	if got[1].Type != "tool_result" || got[1].Content != "file.txt" {
		t.Errorf("completed event wrong: %+v", got[1])
	}
}

// TestParseOpenCode_StepFinish — usage + cost. snake_case "step_finish" (NOT
// hyphenated "step-finish" the pre-rewrite parser assumed). Since #943 the
// envelope fans out to a system bootstrap event (model for Crow's Nest)
// followed by a result event whose keys match ParseResultUsage
// (total_cost_usd + usage.*).
func TestParseOpenCode_StepFinish(t *testing.T) {
	line := []byte(`{"type":"step_finish","sessionID":"s","part":{"tokens":{"input":80,"output":20},"cost":0.0042,"providerID":"anthropic","modelID":"claude-sonnet-4-6"}}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	// system bootstrap, the context meter's usage event, then the result.
	if len(got) != 3 || got[0].Type != "system" || got[1].Type != ContextUsageEventType || got[2].Type != "result" {
		t.Fatalf("step_finish must emit system bootstrap + context_usage + result: %+v", got)
	}
	sysMeta := got[0].Metadata.(map[string]interface{})
	if sysMeta["model"] != "anthropic/claude-sonnet-4-6" {
		t.Errorf("bootstrap model wrong: %v", sysMeta["model"])
	}
	meta, ok := got[2].Metadata.(map[string]interface{})
	if !ok {
		t.Fatalf("Metadata is not map[string]interface{}: %#v", got[2].Metadata)
	}
	cost, ok := meta["total_cost_usd"].(float64)
	if !ok {
		t.Fatalf("total_cost_usd missing or wrong type: %#v", meta["total_cost_usd"])
	}
	if cost != 0.0042 {
		t.Errorf("cost lost: %v", cost)
	}
	if meta["provider"] != "anthropic" {
		t.Errorf("providerID → provider mapping lost: %v", meta["provider"])
	}
}

// TestParseOpenCode_StepStartSilent — boundary marker, must not flood journal.
func TestParseOpenCode_StepStartSilent(t *testing.T) {
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine([]byte(`{"type":"step_start","part":{}}`), func(e AgentEvent) { got = append(got, e) })
	if len(got) != 0 {
		t.Errorf("step_start must be silent, got %+v", got)
	}
}

// TestParseOpenCode_Error — fatal error has `error` string at envelope level
// (NOT inside part).
func TestParseOpenCode_Error(t *testing.T) {
	line := []byte(`{"type":"error","sessionID":"s","error":"missing API key"}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	if len(got) != 1 || got[0].Type != "error" || got[0].Content != "missing API key" {
		t.Errorf("error event wrong: %+v", got)
	}
}

// TestParseOpenCode_NotJSON falls through to text.
func TestParseOpenCode_NotJSON(t *testing.T) {
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine([]byte("not json"), func(e AgentEvent) { got = append(got, e) })

	if len(got) != 1 || got[0].Type != "text" {
		t.Errorf("want text fallback, got %+v", got)
	}
}

// TestParseOpenCode_NilHandler must not panic.
func TestParseOpenCode_NilHandler(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil handler panicked: %v", r)
		}
	}()
	newOpenCodeStreamParser().parseLine([]byte(`{"type":"text","part":{"text":"x"}}`), nil)
}

// TestParseOpenCode_UnknownType — forward-compat: unknown top-level type
// surfaces as system event so future opencode releases don't silently drop.
func TestParseOpenCode_UnknownType(t *testing.T) {
	line := []byte(`{"type":"future_event_kind","sessionID":"s"}`)
	var got []AgentEvent
	newOpenCodeStreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })

	if len(got) != 1 || got[0].Type != "system" {
		t.Errorf("unknown type should surface as system event: %+v", got)
	}
}

// OpenCode 2.3.0 `run --format json` prints one tool_use per tool, only once
// it finished (captured from the real CLI). Without the call the chat showed a
// nameless "Finished a step" row and no card could read the tool's input.
func TestParseOpenCode_V2FinishedToolEmitsItsCall(t *testing.T) {
	line := []byte(`{"type":"tool_use","timestamp":1796327286416,"sessionID":"ses_1","part":{"partID":"prt_1","sessionID":"ses_1","messageID":"msg_1","type":"tool","id":"toolu_1","tool":"shell","state":{"status":"completed","input":{"command":"echo hi","description":"say hi"},"output":"hi\n","title":"shell","metadata":{"metadata":{"status":"completed","truncated":false,"exit":0}},"time":{"start":1,"end":2}}}}`)
	var got []AgentEvent
	newOpenCodeV2StreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })
	if len(got) != 2 || got[0].Type != "tool_call" || got[1].Type != "tool_result" {
		t.Fatalf("want tool_call then tool_result, got %+v", got)
	}
	call := got[0].Metadata.(map[string]interface{})
	if got[0].Content != "shell" || call["tool_name"] != "shell" || call["tool_id"] != "toolu_1" {
		t.Errorf("call wrong: %+v", got[0])
	}
	if input, _ := call["input"].(map[string]interface{}); input["command"] != "echo hi" {
		t.Errorf("call input lost: %v", call["input"])
	}
	result := got[1].Metadata.(map[string]interface{})
	if got[1].Content != "hi\n" || result["tool_use_id"] != "toolu_1" || result["is_error"] != false {
		t.Errorf("result wrong: %+v", got[1])
	}
}

// A failed OpenCode 2 tool carries its reason in state.error and no output.
func TestParseOpenCode_V2FailedToolReportsTheError(t *testing.T) {
	line := []byte(`{"type":"tool_use","sessionID":"ses_1","part":{"partID":"prt_2","type":"tool","id":"toolu_2","tool":"question","state":{"status":"error","input":{"questions":[{"question":"Pick one"}]},"error":"This non-interactive run cannot ask the user questions, so the question was cancelled."}}}`)
	var got []AgentEvent
	newOpenCodeV2StreamParser().parseLine(line, func(e AgentEvent) { got = append(got, e) })
	if len(got) != 2 || got[0].Type != "tool_call" || got[1].Type != "tool_result" {
		t.Fatalf("want tool_call then tool_result, got %+v", got)
	}
	result := got[1].Metadata.(map[string]interface{})
	if result["is_error"] != true || !strings.Contains(got[1].Content, "cannot ask the user") {
		t.Errorf("failed result wrong: %+v", got[1])
	}
}

// A part that reported running first (OpenCode 1.x) keeps one call.
func TestParseOpenCode_RunningThenCompletedKeepsOneCall(t *testing.T) {
	p := newOpenCodeStreamParser()
	var calls int
	for _, line := range []string{
		`{"type":"tool_use","sessionID":"s","part":{"id":"tu-1","tool":"bash","state":{"status":"running","input":{"cmd":"ls"}}}}`,
		`{"type":"tool_use","sessionID":"s","part":{"id":"tu-1","tool":"bash","state":{"status":"completed","input":{"cmd":"ls"},"output":"file.txt"}}}`,
	} {
		p.parseLine([]byte(line), func(e AgentEvent) {
			if e.Type == "tool_call" {
				calls++
			}
		})
	}
	if calls != 1 {
		t.Fatalf("%d tool_call events, want 1", calls)
	}
}
