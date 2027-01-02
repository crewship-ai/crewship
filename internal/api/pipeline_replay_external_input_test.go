package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type replayPromptRunner struct{ prompts []string }

func (r *replayPromptRunner) RunStep(_ context.Context, req pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	r.prompts = append(r.prompts, req.Prompt)
	return pipeline.AgentStepResult{Output: "ok"}, nil
}

func (r *replayPromptRunner) AgentAccess(context.Context, string, string, string) (pipeline.AgentAccess, error) {
	return pipeline.AgentAccess{ID: "replay-agent", Hash: "same"}, nil
}

// A replay runs with the rights of the person who starts it, and still knows
// that its inputs came in through a webhook: they stay marked in the prompt and
// the run keeps the restricted outbound access.
func TestReplayKeepsTheOriginOfItsInputs(t *testing.T) {
	const definition = `{"dsl_version":"1.0","name":"origin","egress_targets":["replay-origin.invalid"],"steps":[
		{"id":"say","type":"agent_run","agent_slug":"replay-agent","prompt":"event: {{ inputs.event }} note: {{ inputs.note }}"},
		{"id":"get","type":"http","http":{"method":"GET","url":"http://replay-origin.invalid/"}}]}`
	for _, via := range []pipeline.TriggeredVia{pipeline.TriggeredViaWebhook, pipeline.TriggeredViaManual, pipeline.TriggeredViaSchedule} {
		t.Run(string(via), func(t *testing.T) {
			external := via == pipeline.TriggeredViaWebhook
			h, db, operator, ws := runsHandlerRig(t)
			runner := &replayPromptRunner{}
			h.SetRunner(runner)
			store := pipeline.NewRunStore(db)
			h.SetRunStore(store)
			execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug,network_mode) VALUES('replay-crew',?,'Crew','replay-crew','free')`, ws)
			execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('replay-agent',?,'replay-crew','Agent','replay-agent')`, ws)
			seedVersionedPipeline(t, db, ws, "replay_origin", "origin")
			execOrFatal(t, db, `UPDATE pipelines SET definition_json=?,author_crew_id='replay-crew' WHERE id='replay_origin'`, definition)
			execOrFatal(t, db, `UPDATE pipeline_versions SET definition_json=? WHERE pipeline_id='replay_origin' AND version=(SELECT head_version FROM pipelines WHERE id='replay_origin')`, definition)
			approveStoredRoutines(t, db)
			seedRunRow(t, db, ws, "replay_origin", "origin", "original", "failed")
			execOrFatal(t, db, `UPDATE pipeline_runs SET triggered_via=?,inputs_json='{"event":"words from the sender","note":"n"}' WHERE id='original'`, string(via))
			// The one who started it, or the plan it belongs to.
			execOrFatal(t, db, `UPDATE pipeline_runs SET invoking_user_id=? WHERE triggered_via='manual'`, operator)
			execOrFatal(t, db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('replay-plan',?,'Plan','replay_origin','0 1 * * *')`, ws)
			execOrFatal(t, db, `UPDATE pipeline_runs SET triggered_by_id='replay-plan' WHERE triggered_via='schedule'`)

			// check reads the run a call started and returns its id.
			check := func(name, id, source, text string) string {
				t.Helper()
				rec, err := store.Get(t.Context(), id)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if rec.ReplayOf != source || rec.InvokingUserID != operator || rec.InvocationAuthority != pipeline.RoutineBatchAuthority || rec.TriggeredVia != pipeline.TriggeredViaManual {
					t.Errorf("%s: replay does not belong to the person who started it: %+v", name, rec)
				}
				if len(runner.prompts) != 1 || !strings.Contains(runner.prompts[0], text) {
					t.Fatalf("%s: prompts = %q (%s)", name, runner.prompts, rec.ErrorMessage)
				}
				if got := strings.Contains(runner.prompts[0], "<untrusted"); got != external {
					t.Errorf("%s: marked %v, want %v: %s", name, got, external, runner.prompts[0])
				}
				if got := strings.Contains(rec.ErrorMessage, "network policy is 'restricted'"); got != external {
					t.Errorf("%s: restricted outbound access %v, want %v: %s", name, got, external, rec.ErrorMessage)
				}
				runner.prompts = nil
				return id
			}
			post := func(serve http.HandlerFunc, run, body string) []byte {
				t.Helper()
				req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/replay", strings.NewReader(body)), operator, ws, "OWNER")
				req.SetPathValue("runId", run)
				rr := httptest.NewRecorder()
				serve(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
				}
				return rr.Body.Bytes()
			}
			replay := func(run, body string) string {
				t.Helper()
				var res struct {
					RunID string `json:"run_id"`
				}
				if err := json.Unmarshal(post(h.ReplayRun, run, body), &res); err != nil {
					t.Fatal(err)
				}
				return res.RunID
			}
			first := check("replay", replay("original", `{}`), "original", "words from the sender")
			second := check("replay of a replay", replay(first, `{}`), first, "words from the sender")
			// A changed input may still hold the sender's words under another name.
			changed := check("changed inputs", replay(second, `{"inputs":{"note":"words from the sender"}}`), second, "note: ")
			check("replay of changed inputs", replay(changed, `{}`), changed, "note: ")

			var bulk struct {
				Results []struct {
					NewRunID string `json:"new_run_id"`
				} `json:"results"`
			}
			if err := json.Unmarshal(post(h.BulkReplayRuns, "", `{"run_ids":["original"]}`), &bulk); err != nil || len(bulk.Results) != 1 {
				t.Fatalf("bulk = %+v %v", bulk, err)
			}
			check("bulk", bulk.Results[0].NewRunID, "original", "words from the sender")
		})
	}
}
