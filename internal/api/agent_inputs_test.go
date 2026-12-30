package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/skills"
)

const changedSkill = "---\nname: taught\ndescription: Another text for the same skill\nlicense: MIT\n---\n\nChanged.\n"

// A skill's text is what the agents holding it are told, so an import replaces
// it only for someone who may edit all of them.
func TestSkillImportRewritesOnlyWhatTheCallerMayEdit(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew_inputs", ws, "Eng", "eng")
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithOutputBasePath(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	tokens := map[string]string{
		"outsider": seedRoleMemberToken(t, db, ws, "outsider", "MANAGER", "inputoutsider00000000000"),
		"creator":  seedRoleMemberToken(t, db, ws, "creator", "MANAGER", "inputcreator000000000000"),
		"admin":    seedRoleMemberToken(t, db, ws, "admin", "ADMIN", "inputadmin00000000000000"),
	}
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,created_by_user_id) VALUES('a1',?,?,'A','one','creator'),('a2',?,?,'B','two',?)`, crew, ws, crew, ws, owner)
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,created_by_user_id,deleted_at) VALUES('gone',?,?,'C','gone',?,'2026-01-01')`, crew, ws, owner)
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,description,content,source,workspace_id) VALUES('sk1','taught','taught','taught','d','old','CUSTOM',?)`, ws)
	body := `{"content":"` + strings.ReplaceAll(changedSkill, "\n", `\n`) + `"}`
	for _, c := range []struct {
		held    string
		allowed []string
	}{
		{"", []string{"outsider", "creator", "admin"}},
		{"gone", []string{"outsider", "creator", "admin"}},
		{"a1", []string{"creator", "admin"}},
		{"a1,a2", []string{"admin"}},
	} {
		for who, token := range tokens {
			mustExec(t, db, `UPDATE skills SET content='old' WHERE id='sk1'`)
			mustExec(t, db, `DELETE FROM agent_skills`)
			for _, agent := range strings.Split(c.held, ",") {
				if agent != "" {
					mustExec(t, db, `INSERT INTO agent_skills(id,agent_id,skill_id) VALUES(?,?,'sk1')`, "h-"+agent, agent)
				}
			}
			req := httptest.NewRequest("POST", "/api/v1/workspaces/"+ws+"/skills/import", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req)
			code, text := http.StatusForbidden, "old"
			for _, name := range c.allowed {
				if name == who {
					code, text = http.StatusCreated, "Changed."
				}
			}
			if strings.Contains(rr.Body.String(), "agent") {
				t.Errorf("the refusal tells who holds the skill: %s", rr.Body)
			}
			var got string
			if err := db.QueryRow(`SELECT content FROM skills WHERE id='sk1'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if rr.Code != code || strings.TrimSpace(got) != text {
				t.Errorf("held by %q, %s: %d %s, stored %q; want %d and %q", c.held, who, rr.Code, rr.Body, got, code, text)
			}
		}
	}
}

// A role speaks for one workspace, so a holder in another one is nobody's to
// edit here, an administrator's included.
func TestSkillHeldInAnotherWorkspaceIsNotReplaced(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	mustExec(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('ws_other','Other','other')`)
	crew := seedCrewRow(t, db, "crew_other", "ws_other", "Eng", "eng")
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,created_by_user_id) VALUES('far',?,'ws_other','A','far',?)`, crew, owner)
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,description,content,source,workspace_id) VALUES('sk1','taught','taught','taught','d','old','CUSTOM',?)`, ws)
	imp := skills.NewImporter(db, newTestLogger())
	imp.MayRewrite = mayRewriteSkill(owner, "OWNER")
	try := func() error {
		_, err := imp.Import(t.Context(), ws, owner, skills.ImportRequest{Content: changedSkill})
		return err
	}
	mustExec(t, db, `INSERT INTO agent_skills(id,agent_id,skill_id) VALUES('h1','far','sk1')`)
	if err := try(); !errors.Is(err, errSkillInUse) {
		t.Errorf("held elsewhere: %v", err)
	}
	mustExec(t, db, `DELETE FROM agent_skills`)
	if err := try(); err != nil {
		t.Errorf("held by nobody: %v", err)
	}
}

// A bulk import follows the same rule and goes on with the other skills.
func TestBulkSkillImportSkipsWhatTheCallerMayNotEdit(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew_bulk", ws, "Eng", "eng")
	seedRoleMemberToken(t, db, ws, "outsider", "MANAGER", "bulkoutsider000000000000")
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,created_by_user_id) VALUES('a1',?,?,'A','one',?)`, crew, ws, owner)
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,description,content,source,workspace_id) VALUES('sk1','taught','taught','taught','d','old','CUSTOM',?)`, ws)
	mustExec(t, db, `INSERT INTO agent_skills(id,agent_id,skill_id) VALUES('h1','a1','sk1')`)
	dir := t.TempDir()
	for name, text := range map[string]string{"taught": changedSkill, "fresh": strings.Replace(changedSkill, "name: taught", "name: fresh", 1)} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "SKILL.md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	imp := skills.NewImporter(db, newTestLogger())
	imp.MayRewrite = mayRewriteSkill("outsider", "MANAGER")
	res, err := imp.BulkImport(t.Context(), skills.BulkImportRequest{WorkspaceID: ws, LocalPath: dir})
	if err != nil {
		t.Fatal(err)
	}
	var old, fresh string
	if err := db.QueryRow(`SELECT content,(SELECT content FROM skills WHERE slug='fresh') FROM skills WHERE id='sk1'`).Scan(&old, &fresh); err != nil {
		t.Fatal(err)
	}
	if old != "old" || strings.TrimSpace(fresh) != "Changed." || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "may not replace this skill") {
		t.Errorf("stored %q and %q, skipped %+v", old, fresh, res.Skipped)
	}
}

// Making one's own agent the lead takes the role from the lead the crew has,
// which is a change of that agent too.
func TestPromotionNeedsTheRightToEditTheLeadItReplaces(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew_lead", ws, "Eng", "eng")
	h := NewAgentHandler(db, newTestLogger())
	for _, u := range []string{"outsider", "crew-admin"} {
		seedRoleMemberToken(t, db, ws, u, "MANAGER", "lead"+u+"000000000000")
	}
	mustExec(t, db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('m1',?,'crew-admin','ADMIN')`, crew)
	mustExec(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,agent_role,created_by_user_id) VALUES('lead',?,?,'Lead','lead','LEAD',?)`, crew, ws, owner)
	mustExec(t, db, `INSERT INTO agents(id,workspace_id,name,slug,agent_role,created_by_user_id) VALUES('of-outsider',?,'M','of-outsider','AGENT','outsider'),('of-crew-admin',?,'N','of-crew-admin','AGENT','crew-admin')`, ws, ws)
	for _, c := range []struct {
		who  string
		code int
		want string
	}{
		{"outsider", http.StatusForbidden, "LEAD/AGENT/"},
		{"crew-admin", http.StatusOK, "AGENT/LEAD/" + crew},
	} {
		req := withWorkspaceUser(httptest.NewRequest("PATCH", "/x", strings.NewReader(`{"crew_id":"`+crew+`","agent_role":"LEAD"}`)), c.who, ws, "MANAGER")
		req.SetPathValue("agentId", "of-"+c.who)
		rr := httptest.NewRecorder()
		h.Update(rr, req)
		var got string
		if err := db.QueryRow(`SELECT l.agent_role||'/'||a.agent_role||'/'||COALESCE(a.crew_id,'') FROM agents l, agents a WHERE l.id='lead' AND a.id=?`, "of-"+c.who).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if rr.Code != c.code || got != c.want {
			t.Errorf("%s: %d %s, stored %s; want %d and %s", c.who, rr.Code, rr.Body, got, c.code, c.want)
		}
	}
}
