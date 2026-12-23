package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A chat that worked with artifacts, or one nobody can tell about, is told to
// save only what a person asks for. Every other chat keeps today's text.
func TestAChatWithArtifactsSavesMemoryOnlyOnRequest(t *testing.T) {
	for _, adapter := range []string{"CLAUDE_CODE", "CURSOR_CLI"} {
		for name, tc := range map[string]struct {
			check  func(context.Context, string) (bool, error)
			strict bool
		}{
			"with an artifact": {func(context.Context, string) (bool, error) { return true, nil }, true},
			"lookup fails":     {func(context.Context, string) (bool, error) { return false, errors.New("busy") }, true},
			"without one":      {func(context.Context, string) (bool, error) { return false, nil }, false},
		} {
			t.Run(adapter+"/"+name, func(t *testing.T) {
				o := New(mockContainerForMemory(nil), newMemState(), covQuietLogger())
				o.SetMemoryMetrics(highMetrics{})
				asked := ""
				o.SetChatWithArtifacts(func(ctx context.Context, runID string) (bool, error) { asked = runID; return tc.check(ctx, runID) })
				req := covRunReq()
				req.RunID, req.MemoryEnabled, req.CLIAdapter = "run-on-request", true, adapter
				if err := o.assembleSystemPrompt(t.Context(), &req); err != nil {
					t.Fatal(err)
				}
				if asked != "run-on-request" {
					t.Fatalf("asked about %q", asked)
				}
				for text, want := range map[string]bool{
					"Write early and often":                             !tc.strict,
					"explicitly\n  asks you, in this chat, to remember": tc.strict,
					"tell the person exactly what you saved":            tc.strict,
				} {
					if strings.Contains(req.SystemPrompt, text) != want {
						t.Fatalf("%q present is not %v in\n%s", text, want, req.SystemPrompt)
					}
				}
				if strings.Contains(req.UserMessage, "[MEMORY NUDGE]") == tc.strict {
					t.Fatalf("nudge does not match: %s", req.UserMessage)
				}
			})
		}
	}
}
