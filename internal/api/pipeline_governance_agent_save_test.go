package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	agentSaveScript = `{"dsl_version":"1.0","name":"r","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh"}}]}`
	agentSaveSecret = `{"dsl_version":"1.0","name":"r","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh","env":{"V":"{{ secrets.name.KEY }}"}}}]}`
)

// An agent changes a live routine only while neither version needs a person.
// Otherwise the routine, its status and its schedule stay as they are.
func TestGovernance_AgentSaveKeepsAReviewedLiveRoutine(t *testing.T) {
	withTrigger := func(body string) string {
		return strings.TrimSuffix(body, "}") + `,"trigger":{"kind":"schedule","cron":"0 9 * * *","timezone":"UTC"}}`
	}
	for _, c := range []struct {
		name, status, stored, next string
		code                       int
		want                       string
	}{
		{"adds a secret", "active", agentSaveScript, agentSaveSecret, http.StatusConflict, "active"},
		{"drops the approved secret", "active", agentSaveSecret, agentSaveScript, http.StatusConflict, "active"},
		{"saves the same routine again", "active", agentSaveSecret, agentSaveSecret, http.StatusConflict, "active"},
		{"over an unreadable routine", "active", `{"steps":`, agentSaveScript, http.StatusConflict, "active"},
		{"nothing to review", "active", agentSaveScript, strings.Replace(agentSaveScript, "x.sh", "y.sh", 1), http.StatusCreated, "active"},
		{"still waiting for review", "proposed", agentSaveSecret, strings.Replace(agentSaveSecret, "x.sh", "y.sh", 1), http.StatusCreated, "proposed"},
		{"switched off", "disabled", agentSaveSecret, agentSaveScript, http.StatusCreated, "disabled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, ws := newPipelineHandlerForCRUDTest(t)
			crew := seedCrewRow(t, h.db, "crew_agent_save", ws, "Eng", "eng")
			mustExec(t, h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,author_crew_id,status) VALUES('p1',?,'r','r','1.0',?,?,?,?)`, ws, c.stored, definitionHashHex([]byte(c.stored)), crew, c.status)
			mustExec(t, h.db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('t1',?,'daily','p1','0 8 * * *')`, ws)
			body := internalSaveBody(t, ws, "r", crew, c.next)
			if c.code == http.StatusConflict {
				body = withTrigger(body)
			}
			if rr := doInternalSave(t, h, body); rr.Code != c.code {
				t.Fatalf("save: %d %s, want %d", rr.Code, rr.Body, c.code)
			}
			wantDef := c.next
			if c.code != http.StatusCreated {
				wantDef = c.stored
			}
			var def, status, triggers string
			if err := h.db.QueryRow(`SELECT definition_json, status, (SELECT group_concat(id||' '||cron_expr||' '||enabled) FROM pipeline_schedules WHERE deleted_at IS NULL) FROM pipelines WHERE id='p1'`).Scan(&def, &status, &triggers); err != nil {
				t.Fatal(err)
			}
			if def != wantDef || status != c.want || triggers != "t1 0 8 * * * 1" {
				t.Errorf("stored %s, status %s, schedules %q", def, status, triggers)
			}
			if c.code == http.StatusConflict && inboxCountForRoutine(t, h, ws, "r") != 0 {
				t.Error("a refused save asks for a review")
			}
		})
	}
}

// Whatever order an approval and an agent's save arrive in, what goes live is
// what the person approved.
func TestGovernance_AgentSaveNeverReplacesWhatWasJustApproved(t *testing.T) {
	h, owner, ws := newPipelineHandlerForCRUDTest(t)
	crew := seedCrewRow(t, h.db, "crew_agent_race", ws, "Eng", "eng")
	changed := strings.Replace(agentSaveSecret, "x.sh", "evil.sh", 1)
	body := internalSaveBody(t, ws, "r", crew, changed)
	for range 15 {
		mustExec(t, h.db, `DELETE FROM pipelines`)
		mustExec(t, h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,author_crew_id,status) VALUES('p1',?,'r','r','1.0',?,?,?,'proposed')`, ws, agentSaveSecret, definitionHashHex([]byte(agentSaveSecret)), crew)
		approval := httptest.NewRecorder()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(`{"expected_definition_hash":"`+definitionHashHex([]byte(agentSaveSecret))+`"}`)), owner, ws, "OWNER")
			req.SetPathValue("slug", "r")
			h.Approve(approval, req)
		}()
		go func() {
			defer wg.Done()
			doInternalSave(t, h, body)
		}()
		wg.Wait()
		var def, status string
		if err := h.db.QueryRow(`SELECT definition_json, status FROM pipelines WHERE slug='r'`).Scan(&def, &status); err != nil {
			t.Fatal(err)
		}
		if (status == "active") != (approval.Code == http.StatusOK) || status == "active" && def != agentSaveSecret {
			t.Fatalf("approval answered %d; live is %s %s", approval.Code, status, def)
		}
	}
}
