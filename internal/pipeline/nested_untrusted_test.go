package pipeline

import (
	"context"
	"strings"
	"testing"
)

// A called routine marks both what the webhook's sender wrote and what its own
// script printed, step by step and in parallel, in a loop's body too. Started
// by a person, only the script's output is marked.
func TestCalledRoutineMarksInputsAndScriptOutput(t *testing.T) {
	const child = `{"id":"print","type":"script","script":{"path":"scripts/list.py"}},
		{"id":"say","type":"agent_run","agent_slug":"agent_lead","needs":["print"],"prompt":"say note={{ inputs.note }} out={{ steps.print.output }}"},
		{"id":"loop","type":"foreach","needs":["print","say"],"foreach":{"items":"{{ steps.print.output }}","as":"item","parallelism":1,"steps":[
			{"id":"each","type":"agent_run","agent_slug":"agent_lead","prompt":"each note={{ inputs.note }} out={{ steps.print.output }} item={{ inputs.item }}"}]}}`
	for _, parallelism := range []string{ParallelismOff, ParallelismAuto} {
		for via, webhook := range map[TriggeredVia]bool{TriggeredViaWebhook: true, TriggeredViaManual: false} {
			t.Run(parallelism+"/"+string(via), func(t *testing.T) {
				db := openPolicyTestDB(t)
				defer db.Close()
				seedCrew(t, db, "crew_open", "free", "")
				store, runner := NewStore(db), newMockRunner()
				exec := NewExecutor(store, NewResolver(db), runner, nil).
					WithScriptRunner(&fakeScriptRunner{result: ScriptRunResult{Stdout: `["PRINTED"]`}})
				routines := map[string]*Pipeline{}
				for slug, steps := range map[string]string{
					"top":  `{"id":"call","type":"call_pipeline","pipeline_slug":"last","inputs":{"note":"{{ inputs.event }}"}}`,
					"last": child,
				} {
					routines[slug] = fakePipeline(t, slug, `{"dsl_version":"1.0","name":"`+slug+`","parallelism":"`+parallelism+`","steps":[`+steps+`]}`, "crew_open", "agent_lead", store)
				}
				exec.WithPipelineResolver(pipeResolverFn(func(_ context.Context, _, slug string) (*Pipeline, error) { return routines[slug], nil }))
				res, err := exec.Run(t.Context(), RunInput{PipelineID: routines["top"].ID, WorkspaceID: "ws_test", AuthorCrewID: "crew_open", Mode: ModeRun,
					TriggeredVia: via, Inputs: map[string]any{"event": "SENT"}})
				if err != nil || res.Status != "COMPLETED" {
					t.Fatalf("%v, %+v", err, res)
				}
				if len(runner.calls) != 2 {
					t.Fatalf("%d agent steps, want 2", len(runner.calls))
				}
				for _, call := range runner.calls {
					if !strings.Contains(call.Prompt, "SENT") || !strings.Contains(call.Prompt, "PRINTED") {
						t.Fatalf("the text did not reach the agent: %s", call.Prompt)
					}
					if !strings.Contains(call.Prompt, `out=<untrusted source="script"`) || strings.Contains(call.Prompt, "item=PRINTED") {
						t.Errorf("script output not marked: %s", call.Prompt)
					}
					if marked := strings.Contains(call.Prompt, "note=<untrusted"); marked != webhook {
						t.Errorf("input marked %v, want %v: %s", marked, webhook, call.Prompt)
					}
				}
			})
		}
	}
}
