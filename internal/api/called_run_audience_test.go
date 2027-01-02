package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// A routine written in a chat and run by a schedule stays open, and so does a
// routine its agent calls.
func TestRoutineCalledFromAScheduledRunFollowsThatRun(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-schedule", "schedule", "some-schedule", "")
	db := rig.h.db
	h := NewPipelineHandler(db, newTestLogger(), &stubRunner{output: "done"}, nil)
	h.runTokenSecret = "called-run-test-secret"
	h.SetRunStore(pipeline.NewRunStore(db))
	var origin string
	if err := db.QueryRow(`SELECT chat_origin_id FROM pipeline_runs WHERE id=?`, rig.run).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	for run, outside := range map[string]int{"ra-schedule": http.StatusOK, rig.run: http.StatusForbidden} {
		step := "step-of-" + run
		execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id) VALUES(?,?,?,'ROUTINE',?,'step')`, "chat-"+step, rig.workspace, rig.agent, run)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES(?,?,?,?,'run.started','orchestrator','started',json_object('trigger_type','ROUTINE','chat_id',?,'chat_origin_id',?,'host_admitted',json('true')))`,
			"start-"+step, rig.workspace, rig.agent, step, "chat-"+step, origin)
		req := httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"workspace_id": rig.workspace, "slug": "private-origin", "invoking_crew_id": rig.crew,
			"invoking_agent_id": rig.agent, "source_run_id": step, "inputs": map[string]any{"note": "x"}}))
		req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(
			internaltoken.DeriveAgentRunKey(h.runTokenSecret, rig.workspace, rig.crew), rig.workspace, rig.agent, step))
		rr := httptest.NewRecorder()
		h.InternalRun(rr, req)
		var result struct {
			RunID string `json:"run_id"`
		}
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &result) != nil || result.RunID == "" {
			t.Fatalf("called from %s: %d %s", run, rr.Code, rr.Body)
		}
		for user, want := range map[string]int{"ra-owner": http.StatusOK, "author": http.StatusOK, "ra-member": outside, "ra-manager": http.StatusOK} {
			if got := rig.call(user, http.MethodGet, "/pipeline-runs/"+result.RunID, ""); got.Code != want {
				t.Errorf("%s opens the routine called from %s: %d, want %d", user, run, got.Code, want)
			}
		}
	}
}
