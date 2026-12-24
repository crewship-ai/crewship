package api

import (
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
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

func installedSkillBySlug(list []installedSkillResponse, slug string) *installedSkillResponse {
	for i := range list {
		if list[i].Slug == slug {
			return &list[i]
		}
	}
	return nil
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
	if err := r.db.QueryRow(`SELECT a.skill_id FROM agent_skills a JOIN skills s ON s.id = a.skill_id
		WHERE a.agent_id = ? AND s.slug = 'crewship-craft'`, agent.ID).Scan(&skillID); err != nil {
		t.Fatal(err)
	}
	req := r.req(t, "ADMIN", "")
	req.SetPathValue("agentId", agent.ID)
	req.SetPathValue("skillId", skillID)
	config := &InternalHandler{db: r.db}
	first, err := config.resolveInstalledSkills(req, agent.ID)
	firstCraft := installedSkillBySlug(first, "crewship-craft")
	if err != nil || len(first) != len(bundled.DefaultAgentSkills) || firstCraft == nil ||
		!strings.Contains(firstCraft.Content, `version: "1.16.0"`) ||
		!strings.Contains(firstCraft.Content, "read_range") || !strings.Contains(firstCraft.Content, "formulas: true") ||
		!strings.Contains(firstCraft.Content, "formula_not_allowed") {
		t.Fatalf("first-run skills: %v (%v)", first, err)
	}
	excel := installedSkillBySlug(first, "crewship-excel")
	if excel == nil {
		t.Fatal("first run lacks the bundled Excel guide")
	}
	if !strings.Contains(excel.Content, `version: "1.5.0"`) || !strings.Contains(excel.Content, "Live Sheet from Files") {
		t.Fatal("first run lacks the current Excel guide for open workbooks")
	}
	// What is particular to one application is in its kind guide, which the
	// playbook sends the agent to.
	guides := ""
	for _, kind := range []string{"word", "sheet", "cad", "figcraft", "pdf", "presentation"} {
		guide, err := kindguide.Lookup(kind)
		if err != nil || !strings.Contains(firstCraft.Content, "`"+kind+"`") {
			t.Fatalf("playbook does not send the agent to the %s guide (%v)", kind, err)
		}
		guides += guide.Content
	}
	for _, guide := range []string{firstCraft.Content + guides, excel.Content} {
		for _, term := range []string{"Prefer MCP", "craft_tools", "crewship agent craft tools", "next_offset", "insert_chart", "set_column_width", "set_row_height"} {
			if !strings.Contains(guide, term) {
				t.Errorf("first-run guide missing %q", term)
			}
		}
	}
	for _, term := range []string{"bookmark_list", "measure_info", "print_readiness", "comment_list", "redact_apply", "drawing.inspect", "command.batch", "read_document"} {
		if !strings.Contains(guides, term) {
			t.Errorf("missing Craft guidance for %q", term)
		}
	}
	for _, slug := range bundled.DefaultAgentSkills {
		if installedSkillBySlug(first, slug) == nil {
			t.Fatalf("default skill %q missing from first run: %v", slug, first)
		}
	}

	source, err := fs.ReadFile(bundled.FS(), "crewship/crewship-craft/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	customBody := strings.Replace(string(source), "name: crewship-craft", "name: custom-craft", 1)
	customBody += "\nRead the attached sheet first.\n"
	importer := skills.NewImporter(r.db, newTestLogger())
	copy, err := importer.Import(t.Context(), r.wsID, r.userID, skills.ImportRequest{Content: customBody})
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
	custom := installedSkillBySlug(after, "custom-craft")
	if err != nil || len(after) != len(bundled.DefaultAgentSkills) || installedSkillBySlug(after, "crewship-craft") != nil ||
		custom == nil || !strings.Contains(custom.Content, "Read the attached sheet first.") {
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
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM skills WHERE vendor='crewship'`).Scan(&skills); err != nil || skills != 0 {
		t.Fatalf("catalogue seed persisted after assignment failure: %d, %v", skills, err)
	}
}
