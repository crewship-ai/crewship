//go:build unix

package orchestrator

import (
	"strings"
	"testing"
)

func TestCLIToolRetainedOutcomes(t *testing.T) {
	for _, tc := range cliToolCases() {
		t.Run(tc.adapter, func(t *testing.T) {
			for _, c := range []struct {
				stream          string
				failed, unknown bool
			}{{tc.fatal, true, false}, {tc.recovered(), false, false}, {tc.pair(tc.success, `"a"`), false, true}} {
				o, run := retainedAnalysisFixture(t, tc.adapter, c.stream, "", 0)
				a, err := o.AnalyzeRetainedRun(t.Context(), run)
				if err != nil || a.Failed != c.failed || a.Unknown != c.unknown {
					t.Fatalf("stream %s: %+v %v", c.stream, a, err)
				}
			}
		})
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
