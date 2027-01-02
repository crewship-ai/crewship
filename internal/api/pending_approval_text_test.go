package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Everyone still finds every open approval. Its text is for the people who may
// read the run and for those who can decide it.
func TestPendingApprovalTextFollowsTheRunAudience(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.share(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	for token, x := range map[string][2]string{"ra-gate": {rig.run, "gate"}, "ra-held": {rig.run, pipeline.CrewshipApprovalStepKey("held", "x")}, "ra-open": {"ra-manual", "gate"}} {
		execOrFatal(t, rig.h.db, `INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,prompt,status,timeout_at,decision_form_json)
			VALUES(?,?,?,?,'approval',?,'pending','2099-01-01T00:00:00Z','{"title":"MARK-FORM"}')`, token, rig.workspace, x[0], x[1], "MARK-PROMPT")
	}
	reads := map[string]string{"ra-member": "ra-open", "ra-viewer": "ra-open"}
	for _, user := range runAudienceReaders {
		reads[user] = "ra-gate ra-held ra-open"
	}
	for user, readable := range reads {
		rr := rig.call(user, http.MethodGet, "/pipelines/waitpoints", "")
		var rows []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil || len(rows) != 3 {
			t.Fatalf("%s sees %d approvals: %s", user, len(rows), rr.Body)
		}
		for _, row := range rows {
			token, _ := row["token"].(string)
			name := "ra-gate"
			if row["pipeline_run_id"] == "ra-manual" {
				name = "ra-open"
			} else if row["step_id"] != "gate" {
				name = "ra-held"
			}
			want := strings.Contains(readable, name)
			if (row["prompt"] == "MARK-PROMPT") != want || (row["decision_form"] != nil) != want || (row["prompt_withheld"] == true) == want || row["callback_available"] != false || token == "" {
				t.Errorf("%s on %s: %v, text wanted: %v", user, name, row, want)
			}
		}
	}
}
