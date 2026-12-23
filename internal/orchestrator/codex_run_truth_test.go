package orchestrator

import (
	"context"
	"strings"
	"testing"
)

const codexTurnDone = `{"type":"turn.completed","usage":{"input_tokens":10}}`

// replayCodex drives one stream through the parser the way a chat run does:
// the recorder that feeds `crewship inspect` and the run-level failure check
// observe the same events the chat stores.
func replayCodex(t *testing.T, lines ...string) ([]AgentEvent, []RunAgentSpan, *inBandFailure) {
	t.Helper()
	var events []AgentEvent
	var spans []RunAgentSpan
	rec := NewAgentSpanRecorder("run", "", func(s RunAgentSpan) { spans = append(spans, s) })
	rec.metadataOnly = true
	f := &inBandFailure{}
	for _, line := range lines {
		parseCodexStreamJSON([]byte(line), func(e AgentEvent) {
			events = append(events, e)
			rec.Observe(e)
			f.observe(e)
		})
	}
	rec.Finish()
	return events, spans, f
}

func onlyToolResult(t *testing.T, events []AgentEvent) AgentEvent {
	t.Helper()
	var found []AgentEvent
	for _, e := range events {
		if e.Type == "tool_result" {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one tool result, got %+v", events)
	}
	return found[0]
}

func TestCodexFileChangeAndWebSearchComplete(t *testing.T) {
	for _, tc := range []struct {
		name, input, body string
		lines             []string
	}{
		{"file change", "docs/a.md", "update docs/a.md\nadd docs/b.md", []string{
			`{"type":"item.started","item":{"id":"item_1","type":"file_change","changes":[{"path":"docs/a.md","kind":"update"},{"path":"docs/b.md","kind":"add"}],"status":"in_progress"}}`,
			`{"type":"item.completed","item":{"id":"item_1","type":"file_change","changes":[{"path":"docs/a.md","kind":"update"},{"path":"docs/b.md","kind":"add"}],"status":"completed"}}`,
		}},
		{"web search", "", "Searched: release notes", []string{
			`{"type":"item.started","item":{"id":"item_1","type":"web_search","query":""}}`,
			`{"type":"item.completed","item":{"id":"item_1","type":"web_search","query":"release notes"}}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, spans, f := replayCodex(t, append(tc.lines, codexTurnDone)...)
			if len(spans) != 1 || spans[0].Status != "ok" || spans[0].Attributes["outcome"] != "completed" {
				t.Fatalf("spans: %+v", spans)
			}
			if f.failed() {
				t.Fatalf("run failed: %v", f.Err())
			}
			if got := onlyToolResult(t, events); got.Content != tc.body {
				t.Errorf("result %q, want %q", got.Content, tc.body)
			}
			if tc.input != "" && metaMap(events[0])["input"].(map[string]any)["path"] != tc.input {
				t.Errorf("call input: %+v", events[0])
			}
		})
	}
}

// A search Codex never finishes is an incomplete call, not a failed run.
func TestCodexWebSearchWithoutResultKeepsRun(t *testing.T) {
	_, spans, f := replayCodex(t, `{"type":"item.started","item":{"id":"w","type":"web_search","query":"x"}}`, codexTurnDone)
	if f.failed() || len(spans) != 1 || spans[0].Attributes["outcome"] != "incomplete" {
		t.Fatalf("spans %+v err %v", spans, f.Err())
	}
}

func TestCodexRefusedFileChange(t *testing.T) {
	const (
		declined = `{"type":"item.completed","item":{"id":"p","type":"file_change","changes":[{"path":"a.md","kind":"update"}],"status":"declined"}}`
		applied  = `{"type":"item.completed","item":{"id":"q","type":"file_change","changes":[{"path":"a.md","kind":"update"}],"status":"completed"}}`
		other    = `{"type":"item.completed","item":{"id":"q","type":"file_change","changes":[{"path":"b.md","kind":"update"}],"status":"completed"}}`
		log      = `2026-12-01T10:00:00.000000Z ERROR codex_core::tools::router: error=patch rejected: `
	)
	for _, tc := range []struct{ name, line, cause string }{
		{"declined item", declined, codexPatchDenied},
		{"read-only sandbox", log + "writing is blocked by read-only sandbox; rejected by user approval settings", codexPatchReadOnly},
		{"outside the project", log + "writing outside of the project; rejected by user approval settings", codexPatchOutside},
		{"unlisted reason", log + "private detail", codexPatchDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, spans, f := replayCodex(t, tc.line, codexTurnDone)
			if !f.failed() || f.Err().Error() != tc.cause {
				t.Errorf("run cause: %v", f.Err())
			}
			if len(spans) != 1 || spans[0].Status != "error" || spans[0].Attributes["outcome"] != "denied" || spans[0].Attributes["cause"] != tc.cause {
				t.Errorf("spans: %+v", spans)
			}
			got := onlyToolResult(t, events)
			if got.Content != tc.cause || metaMap(got)["denied"] != true {
				t.Errorf("chat result: %+v", got)
			}
		})
	}
	if _, _, f := replayCodex(t, declined, applied, codexTurnDone); f.failed() {
		t.Errorf("the same change applied on retry must recover: %v", f.Err())
	}
	if _, _, f := replayCodex(t, declined, other, codexTurnDone); !f.failed() {
		t.Error("a different change cleared the refusal")
	}
	// The protected capture passes stderr only as a constant marker.
	for reason, cause := range map[string]string{
		"writing is blocked by read-only sandbox; rejected by user approval settings": codexPatchReadOnly,
		"writing outside of the project; rejected by user approval settings":          codexPatchOutside,
		"private detail": codexPatchDenied,
	} {
		marker := codexStderrMarker("CODEX_CLI", []byte(log+reason))
		if strings.Contains(string(marker), "private") {
			t.Fatalf("marker leaked: %s", marker)
		}
		if _, _, f := replayCodex(t, string(marker), codexTurnDone); f.Err() == nil || f.Err().Error() != cause {
			t.Errorf("%s: %v", reason, f.Err())
		}
	}
}

// A patch that does not apply is an ordinary tool failure the agent retries.
func TestCodexFailedFileChangeKeepsRun(t *testing.T) {
	_, spans, f := replayCodex(t, `{"type":"item.completed","item":{"id":"p","type":"file_change","changes":[{"path":"a.md","kind":"update"}],"status":"failed"}}`, codexTurnDone)
	if f.failed() || len(spans) != 1 || spans[0].Attributes["outcome"] != "failed" || spans[0].Attributes["cause"] != codexPatchFailed {
		t.Fatalf("spans %+v err %v", spans, f.Err())
	}
}

func TestCodexMCPErrorCause(t *testing.T) {
	const start = `{"type":"item.started","item":{"id":"m","type":"mcp_tool_call","server":"crewship-routines","tool":"artifact_create","arguments":{}}}`
	item := func(rest string) string {
		return `{"type":"item.completed","item":{"id":"m","type":"mcp_tool_call","server":"crewship-routines","tool":"artifact_create",` + rest + `}}`
	}
	for _, tc := range []struct {
		name, line, content, outcome, cause string
		blocked                             bool
	}{
		{"unknown text", item(`"result":null,"error":{"message":"quota for widgets reached"},"status":"failed"`),
			"quota for widgets reached", "failed", codexMCPCallFailed, false},
		{"multi-line", item(`"result":null,"error":{"message":"tool call error: tool call failed for ` + "`crewship-routines/artifact_create`" + `\n\nCaused by:\n    Mcp error: -32602: title is required"},"status":"failed"`),
			"Mcp error: -32602: title is required", "failed", codexMCPCallFailed, false},
		{"another tool's patch wording", item(`"result":null,"error":{"message":"patch rejected: merge conflict"},"status":"failed"`),
			"patch rejected: merge conflict", "failed", codexMCPCallFailed, false},
		{"tool reported", item(`"result":{"content":[{"type":"text","text":"title is required"}],"structured_content":null,"isError":true},"error":null,"status":"completed"`),
			"title is required", "failed", codexMCPToolError, false},
		{"nested refusal text belongs to the server", item(`"result":null,"error":{"message":"tool call error\n\nCaused by:\n    approval denied"},"status":"failed"`),
			"approval denied", "failed", codexMCPCallFailed, false},
		{"multi-line refusal", item(`"result":null,"error":{"message":"MCP tool call requires approval, but approval policy is never\n\ncrewship-routines/artifact_create"},"status":"failed"`),
			codexApproval, "denied", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, spans, f := replayCodex(t, start, tc.line, codexTurnDone)
			if f.failed() != tc.blocked {
				t.Errorf("run failure = %v", f.Err())
			}
			if got := onlyToolResult(t, events); !strings.Contains(got.Content, tc.content) || metaMap(got)["is_error"] != true {
				t.Errorf("chat result: %+v", got)
			}
			if len(spans) != 1 || spans[0].Status != "error" || spans[0].Attributes["outcome"] != tc.outcome || spans[0].Attributes["cause"] != tc.cause {
				t.Errorf("spans: %+v", spans)
			}
		})
	}
}

func TestCodexMCPErrorIsBounded(t *testing.T) {
	events, _, _ := replayCodex(t, `{"type":"item.completed","item":{"id":"m","type":"mcp_tool_call","server":"s","tool":"t","error":{"message":"`+strings.Repeat("é", codexToolErrorMax)+`"},"status":"failed"}}`)
	if got := onlyToolResult(t, events).Content; len(got) > codexToolErrorMax+32 || !strings.HasSuffix(got, "é...(truncated)") {
		t.Fatalf("unbounded or split error: %d bytes", len(got))
	}
}

// Assignments and scheduled runs must journal their tool calls as a chat run
// does; otherwise inspect reports zero calls for a run that made some.
func TestUnattendedRunsJournalToolCalls(t *testing.T) {
	stream := `{"type":"item.started","item":{"type":"command_execution","id":"a","command":"private"}}` + "\n" +
		`{"type":"item.completed","item":{"type":"command_execution","id":"a","exit_code":2,"status":"failed"}}` + "\n" + codexTurnDone + "\n"
	for name, run := range map[string]func(*Orchestrator, AgentRunRequest) error{
		"assignment": func(o *Orchestrator, req AgentRunRequest) error {
			return o.RunAgentForAssignment(context.Background(), req, nil)
		},
		"requested": func(o *Orchestrator, req AgentRunRequest) error {
			req.RecordToolSpans = true
			return o.RunAgent(context.Background(), req, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := New(covNewRunContainer(covRunOpts{stream: stream}), newMemState(), covQuietLogger())
			rec := &chunkRecorder{}
			o.SetJournal(rec)
			req := covRunReq()
			req.CLIAdapter = "CODEX_CLI"
			if err := run(o, req); err != nil {
				t.Fatal(err)
			}
			span := rec.findFirst("run.agent_span")
			if span == nil {
				t.Fatal("no tool call was journaled")
			}
			if span.Severity != "warn" || span.Payload["status"] != "error" || span.Payload["run_id"] != req.RunID || span.Payload["input"] != nil {
				t.Fatalf("span: %+v", span)
			}
		})
	}
}
