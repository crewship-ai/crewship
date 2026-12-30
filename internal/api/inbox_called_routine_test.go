package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

type needsHumanAgent struct{}

func (needsHumanAgent) RunStep(context.Context, pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	return pipeline.AgentStepResult{Output: "---HANDOFF---\nsummary: MARK asks\noutcome: NEEDS_HUMAN\nconfidence: high\n---END HANDOFF---"}, nil
}

// A routine calls a second one and that one a third. What the called routines
// write belongs to the run a person can open: everybody who may read that run
// reads the message, and its link leads to it.
func TestInboxShowsWhatCalledRoutinesWrite(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	roles := map[string]string{owner: "OWNER", "cr-admin": "ADMIN", "cr-manager": "MANAGER", "cr-member": "MEMBER", "cr-viewer": "VIEWER"}
	for user, role := range roles {
		if user != owner {
			execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
			execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+user, ws, user, role)
		}
	}
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('cr-crew',?,'Crew','cr-crew')`, ws)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('cr-agent',?,'cr-crew','Agent','cr-agent')`, ws)
	tell := func(name string) string {
		return `{"id":"tell","type":"notify","notify":{"to":"workspace","title":"MARK ` + name + `","body":"MARK body ` + name + `"}}`
	}
	for slug, steps := range map[string]string{
		"first":  tell("first") + `,{"id":"call","type":"call_pipeline","pipeline_slug":"second"}`,
		"second": tell("second") + `,{"id":"call","type":"call_pipeline","pipeline_slug":"third"}`,
		"third":  tell("third") + `,{"id":"ask","type":"agent_run","agent_slug":"cr-agent","prompt":"Ask"}`,
	} {
		execOrFatal(t, db, `INSERT INTO pipelines(id,author_crew_id,author_agent_id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,'cr-crew','cr-agent',?,?,?,?,?)`,
			"p-"+slug, ws, slug, slug, `{"dsl_version":"1.0","name":"`+slug+`","steps":[`+steps+`]}`, "h-"+slug)
	}
	approveCalledRoutines(t, db)
	h := NewPipelineHandler(db, newTestLogger(), needsHumanAgent{}, nil)
	h.SetRunStore(pipeline.NewRunStore(db))
	res, err := h.newExecutor().Run(t.Context(), pipeline.RunInput{PipelineID: "p-first", WorkspaceID: ws, Mode: pipeline.ModeRun, InvokingUserID: owner, TriggeredVia: pipeline.TriggeredViaManual})
	if err != nil || res.Status != "COMPLETED" {
		t.Fatalf("run: %+v, %v", res, err)
	}

	inboxHandler := NewInboxHandler(db, newTestLogger(), nil)
	for user, role := range roles {
		rec := httptest.NewRecorder()
		inboxHandler.List(rec, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/api/v1/inbox", nil), user, ws, role))
		var got struct {
			Items []struct {
				Kind    string         `json:"kind"`
				Title   string         `json:"title"`
				Body    string         `json:"body_md"`
				Payload map[string]any `json:"payload"`
			} `json:"rows"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			t.Fatalf("%s: %d %s", role, rec.Code, rec.Body)
		}
		seen := []string{}
		for _, item := range got.Items {
			seen = append(seen, item.Kind+": "+item.Title+" / "+item.Body)
			if item.Kind == "message" && item.Payload["pipeline_run_id"] != res.RunID {
				t.Errorf("LINK %s: %q leads to run %v, want %s", role, item.Title, item.Payload["pipeline_run_id"], res.RunID)
			}
		}
		slices.Sort(seen)
		t.Logf("SEEN %s: %s", role, strings.Join(seen, " | "))
		want := []string{"message: MARK first / MARK body first", "message: MARK second / MARK body second", "message: MARK third / MARK body third"}
		if slices.Contains([]string{"OWNER", "ADMIN", "MANAGER"}, role) {
			want = append(want, "run_needs_human: Routine first needs your input / MARK asks")
		}
		if !slices.Equal(seen, want) {
			t.Errorf("TEXT %s sees %q, want %q", role, seen, want)
		}
	}
}
