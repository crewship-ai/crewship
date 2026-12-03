package api

import (
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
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

func TestCreateAgent_DefaultCraftCanBeReplaced(t *testing.T) {
	r := newCovACRig(t)
	const body = `{"name":"Analyst","slug":"craft-analyst","crew_id":"crew-ac"}`
	rec := httptest.NewRecorder()
	r.h.Create(rec, r.req(t, "ADMIN", body))
	var agent agentResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &agent); rec.Code != http.StatusCreated || err != nil {
		t.Fatalf("create: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	assertDefaultCraftAssignment(t, r.db, agent.ID, 1)
	var skillID string
	if err := r.db.QueryRow("SELECT skill_id FROM agent_skills WHERE agent_id = ?", agent.ID).Scan(&skillID); err != nil {
		t.Fatal(err)
	}
	req := r.req(t, "ADMIN", "")
	req.SetPathValue("agentId", agent.ID)
	req.SetPathValue("skillId", skillID)
	config := &InternalHandler{db: r.db}
	first, err := config.resolveInstalledSkills(req, agent.ID)
	if err != nil || len(first) != 1 || !strings.Contains(first[0].Content, `version: "1.4.0"`) ||
		!strings.Contains(first[0].Content, "read_range") || !strings.Contains(first[0].Content, "formulas: true") ||
		!strings.Contains(first[0].Content, "formula_not_allowed") {
		t.Fatalf("first-run skills: %v (%v)", first, err)
	}

	source, err := fs.ReadFile(bundled.FS(), "crewship/crewship-craft/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	custom := strings.Replace(string(source), "name: crewship-craft", "name: custom-craft", 1)
	custom += "\nRead the attached sheet first.\n"
	importer := skills.NewImporter(r.db, newTestLogger())
	copy, err := importer.Import(t.Context(), r.wsID, r.userID, skills.ImportRequest{Content: custom})
	if err != nil || copy.SkillID == skillID || copy.Slug != "custom-craft" {
		t.Fatalf("import copy: %+v (%v)", copy, err)
	}
	rec = httptest.NewRecorder()
	r.h.RemoveSkill(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("unassign: %d %s", rec.Code, rec.Body.String())
	}
	add := r.req(t, "ADMIN", `{"skill_id":"`+copy.SkillID+`"}`)
	add.SetPathValue("agentId", agent.ID)
	rec = httptest.NewRecorder()
	r.h.AddSkill(rec, add)
	if rec.Code != http.StatusCreated {
		t.Fatalf("assign copy: %d %s", rec.Code, rec.Body.String())
	}

	if err := bundled.Install(t.Context(), r.db, newTestLogger()); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	r.h.Create(rec, r.req(t, "ADMIN", body))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate create: %d %s", rec.Code, rec.Body.String())
	}
	assertDefaultCraftAssignment(t, r.db, agent.ID, 0)
	after, err := config.resolveInstalledSkills(req, agent.ID)
	if err != nil || len(after) != 1 || after[0].Slug != "custom-craft" ||
		!strings.Contains(after[0].Content, "Read the attached sheet first.") {
		t.Fatalf("skills after replacement and upgrade: %v (%v)", after, err)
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
