package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

func assertDefaultCraftAssignment(t *testing.T, db *sql.DB, agentID string, want int) {
	t.Helper()
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM agent_skills a JOIN skills s ON s.id = a.skill_id
		WHERE a.agent_id = ? AND a.enabled = 1
		  AND s.vendor = 'crewship' AND s.slug = 'crewship-craft' AND s.source = 'BUNDLED'
	`, agentID).Scan(&count)
	if err != nil || count != want {
		t.Fatalf("default Craft assignments for %q = %d, want %d, err=%v", agentID, count, want, err)
	}
}

func TestCreateAgent_DefaultCraftFailureRollsBack(t *testing.T) {
	r := newCovACRig(t)
	execOrFatal(t, r.db, `CREATE TRIGGER refuse_craft_binding BEFORE INSERT ON agent_skills
		BEGIN SELECT RAISE(ABORT, 'binding refused'); END`)
	rec := httptest.NewRecorder()
	r.h.Create(rec, r.req(t, "ADMIN", `{"name":"Agent","slug":"craft-rollback","crew_id":"crew-ac"}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var agents, skills int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE slug='craft-rollback'`).Scan(&agents); err != nil || agents != 0 {
		t.Fatalf("agent persisted after assignment failure: %d, %v", agents, err)
	}
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM skills WHERE vendor='crewship' AND slug='crewship-craft'`).Scan(&skills); err != nil || skills != 0 {
		t.Fatalf("catalogue seed persisted after assignment failure: %d, %v", skills, err)
	}
}
