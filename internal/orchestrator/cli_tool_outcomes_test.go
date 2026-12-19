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
