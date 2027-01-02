package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// Tool-enabled Codex uses the crew container boundary on every server, so no
// selection path refuses it and readiness never reports a block.
func TestCodexSelectionUsesContainerBoundary(t *testing.T) {
	rig := newCovACRig(t)
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
	createAgentWith(t, rig, "existing", "CODEX_CLI")
	createAgentWith(t, rig, "other", "CLAUDE_CODE")
	rec := httptest.NewRecorder()
	rig.h.Create(rec, rig.req(t, "OWNER", `{"crew_id":"`+rig.crewID+`","name":"new","slug":"new","agent_role":"AGENT","cli_adapter":"CODEX_CLI","tool_profile":"CODING"}`))
	if rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	patch := func(slug, body string) {
		t.Helper()
		var id string
		if err := rig.db.QueryRow("SELECT id FROM agents WHERE slug=?", slug).Scan(&id); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("PATCH", "/api/v1/agents/"+id, strings.NewReader(body))
		req.SetPathValue("agentId", id)
		rec := httptest.NewRecorder()
		rig.h.Update(rec, withWorkspaceUser(req, rig.userID, rig.wsID, "OWNER"))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	patch("existing", `{"tool_profile":"FULL"}`)
	patch("other", `{"cli_adapter":"CODEX_CLI","tool_profile":"CODING"}`)

	h, ws, _ := newInternalStatusCovHandler(t)
	crew := seedCrewRow(t, h.db, "crew-cov-1", ws, "Crew Cov", "crew-cov")
	rec = httptest.NewRecorder()
	h.CreateAgent(rec, httptest.NewRequest("POST", "/api/v1/internal/agents?workspace_id="+ws, strings.NewReader(`{"name":"Agent","cli_adapter":"CODEX_CLI","crew_id":"`+crew+`"}`)))
	if rec.Code >= 300 {
		t.Fatalf("internal create: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCodexReadinessReportsSupported(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	h := NewCrewHandler(db, newTestLogger())
	for _, mode := range []string{"danger-full-access", ""} {
		t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", mode)
		rec := httptest.NewRecorder()
		h.List(rec, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/crews?codex_readiness=new", nil), user, ws, "OWNER"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"supported"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
}
