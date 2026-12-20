package orchestrator

import (
	"errors"
	"strings"
	"testing"
)

// Exercise each wire format through the same parser factory and span pairing
// as live output. The answer deliberately disagrees with the tool evidence.
func TestCLIToolOutcomes(t *testing.T) {
	for _, tc := range []struct{ adapter, call, failure, success, terminal, fatal string }{
		{"CLAUDE_CODE",
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"Bash","input":{}}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"done"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","content":"failed"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"result":"done"}`,
			`{"type":"result","subtype":"success","is_error":true,"result":"denied"}`},
		{"CODEX_CLI",
			`{"type":"item.started","item":{"type":"command_execution","id":"a","command":"echo hi"}}`,
			`{"type":"item.completed","item":{"type":"command_execution","id":"a","exit_code":1,"status":"failed"}}`,
			`{"type":"item.completed","item":{"type":"command_execution","id":"a","exit_code":0,"status":"completed"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":10}}`,
			`{"type":"turn.failed","error":{"message":"denied"}}`},
		{"GEMINI_CLI",
			`{"type":"tool_use","tool_name":"run_shell_command","tool_id":"a","parameters":{}}`,
			`{"type":"tool_result","tool_id":"a","status":"error","error":{"type":"execution","message":"denied"}}`,
			`{"type":"tool_result","tool_id":"a","status":"success","output":"failed"}`,
			`{"type":"result","status":"success","stats":{}}`,
			`{"type":"result","status":"error","error":{"type":"quota","message":"denied"},"response":"done"}`},
		{"OPENCODE", "",
			`{"type":"tool_use","sessionID":"s","part":{"id":"a","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":1}}}}}`,
			`{"type":"tool_use","sessionID":"s","part":{"id":"a","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":0}}}}}`,
			`{"type":"step_finish","sessionID":"s","part":{"reason":"stop","tokens":{}}}`,
			`{"type":"error","error":{"name":"APIError","data":{"message":"denied"}}}`},
		{"CURSOR_CLI",
			`{"type":"tool_call","subtype":"started","call_id":"a","tool_call":{"shellToolCall":{"args":{"command":"echo hi"}}}}`,
			`{"type":"tool_call","subtype":"completed","call_id":"a","tool_call":{"shellToolCall":{"result":{"failure":{"exitCode":1}}}}}`,
			`{"type":"tool_call","subtype":"completed","call_id":"a","tool_call":{"shellToolCall":{"result":{"success":{"exitCode":0}}}}}`,
			`{"type":"result","subtype":"success","result":"done"}`,
			`{"type":"result","subtype":"error","result":"denied"}`},
		{"FACTORY_DROID",
			`{"type":"tool_call","toolId":"a","toolName":"Execute","parameters":{}}`,
			`{"type":"tool_result","toolId":"a","isError":true,"value":"done"}`,
			`{"type":"tool_result","toolId":"a","isError":false,"value":"failed"}`,
			`{"type":"completion","finalText":"done","numTurns":2}`,
			`{"type":"result","is_error":true,"result":"denied"}`},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			pair := func(result, id string) string {
				return strings.ReplaceAll(strings.TrimSpace(tc.call+"\n"+result), `"a"`, id) + "\n"
			}
			recovered := pair(tc.failure, `"a"`) + pair(tc.success, `"b"`) + tc.terminal + "\n"
			t.Run("spans", func(t *testing.T) {
				adapter := getAdapter(tc.adapter)
				parse := adapter.ParseStreamLine
				if f, ok := adapter.(streamLineParserFactory); ok {
					parse = f.NewStreamLineParser()
				}
				var spans []RunAgentSpan
				r := NewAgentSpanRecorder("run", "", func(s RunAgentSpan) { spans = append(spans, s) })
				r.metadataOnly = true
				for line := range strings.SplitSeq(strings.TrimSpace(recovered), "\n") {
					parse([]byte(line), r.Observe)
				}
				r.Finish()
				if len(spans) != 2 || spans[0].Status != "error" || spans[1].Status != "ok" {
					t.Fatalf("tool evidence: %+v", spans)
				}
			})
			t.Run("exitZero", func(t *testing.T) {
				if status, err := runInBandCase(t, tc.adapter, tc.fatal+"\n"); status != "error" || !errors.Is(err, ErrAgentInBandFailure) {
					t.Fatalf("fatal: %s %v", status, err)
				}
			})
			for name, stream := range map[string]string{"chat": tc.terminal + "\n", "recovered": recovered} {
				t.Run(name, func(t *testing.T) {
					if status, err := runInBandCase(t, tc.adapter, stream); status != "completed" || err != nil {
						t.Fatalf("%s %v", status, err)
					}
				})
			}
			t.Run("retained", func(t *testing.T) {
				for _, c := range []struct {
					stream          string
					failed, unknown bool
				}{{tc.fatal, true, false}, {recovered, false, false}, {pair(tc.success, `"a"`), false, true}} {
					o, run := retainedAnalysisFixture(t, tc.adapter, c.stream, "", 0)
					a, err := o.AnalyzeRetainedRun(t.Context(), run)
					if err != nil || a.Failed != c.failed || a.Unknown != c.unknown {
						t.Fatalf("stream %s: %+v %v", c.stream, a, err)
					}
				}
			})
		})
	}
}

// Missing evidence and explicit failure share the non-ok span status but
// remain distinguishable. Neither is a terminal error for the parent run.
func TestCLIToolEvidence(t *testing.T) {
	for _, tc := range []struct {
		adapter, line string
		unknown       bool
	}{
		{"GEMINI_CLI", `{"type":"tool_result","tool_id":"t","output":"success"}`, true},
		{"GEMINI_CLI", `{"type":"tool_result","tool_id":"t","status":"error","output":"success"}`, false},
		{"FACTORY_DROID", `{"type":"tool_result","toolId":"t","value":"success"}`, true},
		{"OPENCODE", `{"type":"tool_use","part":{"id":"t","tool":"shell","state":{"status":"completed","output":"exit 0"}}}`, true},
		{"OPENCODE", `{"type":"tool_use","part":{"id":"t","tool":"shell","state":{"status":"completed","metadata":{"metadata":{"exit":"0"}}}}}`, true},
		{"CURSOR_CLI", `{"type":"tool_call","subtype":"completed","call_id":"t","tool_call":{"shellToolCall":{"result":{"success":{"stdout":"exit 0"}}}}}`, true},
		{"CURSOR_CLI", `{"type":"tool_call","subtype":"completed","call_id":"t","tool_call":{"shellToolCall":{"result":{"success":{"exitCode":2}}}}}`, false},
		{"CURSOR_CLI", `{"type":"tool_call","subtype":"failed","call_id":"t","tool_call":{"readToolCall":{}}}`, false},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			var got []AgentEvent
			getAdapter(tc.adapter).ParseStreamLine([]byte(tc.line), func(e AgentEvent) { got = append(got, e) })
			event := singleToolResult(t, got)
			m := metaMap(event)
			if m["is_error"] != true || (m["outcome"] == "unknown") != tc.unknown || m["tool_use_id"] != "t" {
				t.Fatalf("unexpected evidence %+v", m)
			}
		})
	}
}

func TestCLIToolInterrupted(t *testing.T) {
	var got []RunAgentSpan
	r := NewAgentSpanRecorder("run", "", func(s RunAgentSpan) { got = append(got, s) })
	parseCursorStreamJSON([]byte(`{"type":"tool_call","subtype":"started","call_id":"c","tool_call":{"shellToolCall":{"args":{"command":"PRIVATE"}}}}`), r.Observe)
	parseCursorStreamJSON([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"exit 0"}]}}`), r.Observe)
	r.Finish()
	r.Finish()
	if len(got) != 1 || got[0].Status != "error" || got[0].Attributes["outcome"] != "incomplete" || got[0].Input != "" || got[0].Output != "" {
		t.Fatalf("interrupted: %+v", got)
	}
}

func TestParseGeminiStructuredEvents(t *testing.T) {
	var events []AgentEvent
	for _, line := range []string{
		`{"type":"message","role":"user","content":"private","delta":false}`,
		`{"type":"message","role":"assistant","content":"hello","delta":true}`,
		`{"type":"error","severity":"warning","message":"retry"}`,
		`{"type":"result","status":"error","error":{"type":"quota","message":"denied"},"response":"done"}`,
	} {
		parseGeminiStreamJSON([]byte(line), func(e AgentEvent) { events = append(events, e) })
	}
	if len(events) != 3 || events[0].Type != "text" || events[0].Content != "hello" || events[1].Type != "system" || events[1].Content != "retry" || metaMap(events[2])["error"] != "denied" {
		t.Fatalf("events %+v", events)
	}
}

func TestCLIToolOpenCodeProcess(t *testing.T) {
	for _, tc := range []struct{ body, status, outcome string }{
		{`{"status":"running","shellID":"bg"}`, "running", "running"},
		{`{"status":"completed","timeout":true,"exit":0}`, "error", ""},
		{`{"status":"completed","signal":"SIGTERM"}`, "error", ""},
		{`{"status":"completed","killed":true}`, "error", ""},
		{`{"status":"completed"}`, "error", "unknown"},
		{`{"status":"completed","exit":0}`, "ok", ""},
	} {
		for _, chat := range []bool{false, true} {
			var spans []RunAgentSpan
			r := NewAgentSpanRecorder("run", "step", func(s RunAgentSpan) { spans = append(spans, s) })
			r.metadataOnly = chat
			line := `{"type":"tool_use","part":{"id":"a","tool":"shell","state":{"status":"completed","metadata":{"metadata":` + tc.body + `}}}}`
			getAdapter("OPENCODE").ParseStreamLine([]byte(line), r.Observe)
			r.Finish()
			if len(spans) != 1 || spans[0].Status != tc.status || spans[0].Attributes["outcome"] != tc.outcome {
				t.Fatalf("metadataOnly=%v %s: %+v", chat, line, spans)
			}
		}
	}
}

func TestCLIToolGeminiRetainedAnswer(t *testing.T) {
	const stream = `{"type":"message","role":"user","content":"private prompt"}
{"type":"message","role":"assistant","delta":true,"content":"answer fragment"}
`
	for _, tc := range []struct {
		name, terminal string
		code           int
		want           string
	}{
		{"success", `{"type":"result","status":"success"}`, 0, "answer fragment"},
		{"structured failure", `{"type":"result","status":"error","error":{"type":"quota","message":"quota exceeded"},"response":"partial answer"}`, 0, ""},
		{"no detail", `{"type":"result","status":"error","response":"partial answer"}`, 0, ""},
		{"process failure", `{"type":"result","status":"success"}`, 1, ""},
		{"unconfirmed", "", 0, ""},
		{"cancelled", `{"type":"result","status":"success"}`, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := "exited"
			if tc.name == "cancelled" {
				reason = "execution_cancelled"
			}
			o, run := retainedAnalysisFixture(t, "GEMINI_CLI", stream+tc.terminal, "", tc.code, reason)
			a, err := o.AnalyzeRetainedRun(t.Context(), run)
			if err != nil {
				t.Fatal(err)
			}
			if a.Metadata["assignment_result"] != tc.want {
				t.Error("unexpected retained assignment answer")
			}
			if strings.Contains(a.ErrorMessage, "answer") || strings.Contains(a.ErrorMessage, "prompt") {
				t.Error("conversation content was used as the error")
			}
			if tc.name == "structured failure" && !strings.Contains(a.ErrorMessage, "quota exceeded") {
				t.Error("missing CLI error detail")
			}
		})
	}
}
