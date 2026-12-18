package api

// skills_tenant_scope_test.go — a skill belongs to one workspace. A member of
// workspace B, at any role, can neither read, change, assign nor overwrite a
// skill workspace A owns. Bundled skills are visible everywhere and owned by
// no workspace; a skill the upgrade left without an owner is visible to the
// workspaces whose agents hold it and changeable by none.
//
// Everything runs through Router.ServeHTTP with real CLI tokens, so the
// middleware, route registration and handler are all on the path.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/skills"
)

type skillTenant struct {
	user, ws, agent, token string
}

type skillScopeWorld struct {
	t    *testing.T
	db   *sql.DB
	r    *Router
	a, b skillTenant
}

func newSkillScopeWorld(t *testing.T) *skillScopeWorld {
	t.Helper()
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	tenant := func(tag string) skillTenant {
		ten := skillTenant{user: "u-skscope-" + tag, ws: "ws-skscope-" + tag, agent: "ag-skscope-" + tag}
		execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, ten.user, ten.user+"@example.com", "User "+tag)
		execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ten.ws, "WS "+tag, "skscope-"+tag)
		execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, 'OWNER')`, "m-skscope-"+tag, ten.ws, ten.user)
		seedCrewRow(t, db, "crew-skscope-"+tag, ten.ws, "Crew "+tag, "crew-skscope-"+tag)
		seedAgentRow(t, db, ten.agent, ten.ws, "crew-skscope-"+tag, "Agent "+tag, "agent-skscope-"+tag, "AGENT")
		ten.token = mintTokenFor(t, db, ten.user, "skscope"+tag+strings.Repeat("0", 24))
		return ten
	}
	w := &skillScopeWorld{t: t, db: db, a: tenant("a"), b: tenant("b")}
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithOutputBasePath(t.TempDir()))
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	w.r = r

	// A's own skill, a bundled one, and an unowned one both workspaces use.
	execOrFatal(t, db, `INSERT INTO skills (id, name, slug, display_name, content, source, workspace_id)
		VALUES ('sk-owned-a', 'owned-a', 'owned-a', 'Owned by A', '# SECRET-OF-A', 'CUSTOM', ?)`, w.a.ws)
	execOrFatal(t, db, `INSERT INTO skills (id, name, slug, display_name, content, source)
		VALUES ('sk-bundled', 'bundled-one', 'bundled-one', 'Bundled', '# bundled', 'BUNDLED')`)
	execOrFatal(t, db, `INSERT INTO skills (id, name, slug, display_name, content, source)
		VALUES ('sk-unowned', 'unowned', 'unowned', 'Unowned', '# shared', 'CUSTOM')`)
	execOrFatal(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled) VALUES ('as-un-a', ?, 'sk-unowned', 1)`, w.a.agent)
	execOrFatal(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled) VALUES ('as-un-b', ?, 'sk-unowned', 1)`, w.b.agent)
	return w
}

func (w *skillScopeWorld) do(ten skillTenant, method, path, body string) *httptest.ResponseRecorder {
	w.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req := httptest.NewRequest(method, path+sep+"workspace_id="+ten.ws, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ten.token)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	w.r.ServeHTTP(rr, req)
	return rr
}

func (w *skillScopeWorld) listIDs(ten skillTenant) map[string]bool {
	w.t.Helper()
	rr := w.do(ten, "GET", "/api/v1/skills", "")
	if rr.Code != http.StatusOK {
		w.t.Fatalf("list skills as %s: %d %s", ten.ws, rr.Code, rr.Body.String())
	}
	var rows []skillResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil {
		w.t.Fatalf("decode list: %v", err)
	}
	ids := map[string]bool{}
	for _, row := range rows {
		ids[row.ID] = true
	}
	return ids
}

func (w *skillScopeWorld) skillRow(id string) (content, lifecycle string, exists bool) {
	w.t.Helper()
	err := w.db.QueryRow(`SELECT COALESCE(content, ''), lifecycle_state FROM skills WHERE id = ?`, id).Scan(&content, &lifecycle)
	if err == sql.ErrNoRows {
		return "", "", false
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return content, lifecycle, true
}

func TestSkillScope_OtherWorkspaceCannotReadOwnedSkill(t *testing.T) {
	w := newSkillScopeWorld(t)

	// Control: the owner reads it, content and all.
	if rr := w.do(w.a, "GET", "/api/v1/skills/sk-owned-a", ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "SECRET-OF-A") {
		t.Fatalf("owner read: %d %s", rr.Code, rr.Body.String())
	}
	if !w.listIDs(w.a)["sk-owned-a"] {
		t.Fatal("owner's list misses its own skill")
	}

	if rr := w.do(w.b, "GET", "/api/v1/skills/sk-owned-a", ""); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "SECRET-OF-A") {
		t.Fatalf("other workspace read A's skill: %d %s", rr.Code, rr.Body.String())
	}
	ids := w.listIDs(w.b)
	if ids["sk-owned-a"] {
		t.Fatal("other workspace's list contains A's skill")
	}
	if !ids["sk-bundled"] {
		t.Fatal("bundled skill missing from the other workspace's list")
	}
}

func TestSkillScope_OtherWorkspaceCannotChangeOwnedSkill(t *testing.T) {
	w := newSkillScopeWorld(t)

	for _, p := range []struct{ method, path string }{
		{"DELETE", "/api/v1/workspaces/" + w.b.ws + "/skills/sk-owned-a"},
		{"POST", "/api/v1/workspaces/" + w.b.ws + "/skills/sk-owned-a/archive"},
		{"POST", "/api/v1/workspaces/" + w.b.ws + "/skills/sk-owned-a/restore"},
	} {
		if rr := w.do(w.b, p.method, p.path, ""); rr.Code != http.StatusNotFound {
			t.Errorf("%s %s as the other workspace's OWNER = %d, want 404; body=%s", p.method, p.path, rr.Code, rr.Body.String())
		}
	}
	if content, lifecycle, ok := w.skillRow("sk-owned-a"); !ok || content != "# SECRET-OF-A" || lifecycle != "active" {
		t.Fatalf("A's skill changed: exists=%v content=%q lifecycle=%q", ok, content, lifecycle)
	}

	// Import under the same name is refused and leaves A's skill as it was.
	body := `{"content":"---\nname: owned-a\ndescription: replaced by another workspace\n---\n# PLANTED"}`
	if rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/import", body); rr.Code != http.StatusConflict {
		t.Fatalf("import over A's skill = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if content, _, _ := w.skillRow("sk-owned-a"); content != "# SECRET-OF-A" {
		t.Fatalf("A's skill content rewritten: %q", content)
	}

	// Assigning A's skill to B's own agent would hand B its content at run start.
	if rr := w.do(w.b, "POST", "/api/v1/agents/"+w.b.agent+"/skills", `{"skill_id":"sk-owned-a"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("assign A's skill to B's agent = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
	var held int
	if err := w.db.QueryRow(`SELECT COUNT(*) FROM agent_skills WHERE skill_id = 'sk-owned-a'`).Scan(&held); err != nil || held != 0 {
		t.Fatalf("A's skill assigned to %d agents (err %v)", held, err)
	}

	// Control: the owner can archive its own skill.
	if rr := w.do(w.a, "POST", "/api/v1/workspaces/"+w.a.ws+"/skills/sk-owned-a/archive", ""); rr.Code != http.StatusOK {
		t.Fatalf("owner archive = %d; body=%s", rr.Code, rr.Body.String())
	}
}

// Either the assignment commits first and the transfer removes it, or
// the transfer commits first and the assignment no longer sees the skill.
func TestSkillScope_AssignDuringOwnerTransfer(t *testing.T) {
	w := newSkillScopeWorld(t)
	seedInstanceAdmin(t, w.db, w.a.user)
	seedAgentRow(t, w.db, "ag-transfer", w.a.ws, "crew-skscope-a", "Transfer", "transfer", "AGENT")
	// Serialize SQLite statements while letting the two HTTP requests
	// interleave. The transfer holds the connection through its commit.
	w.db.SetMaxOpenConns(1)
	start := make(chan struct{})
	assigned := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		<-start
		assigned <- w.do(w.a, "POST", "/api/v1/agents/ag-transfer/skills", `{"skill_id":"sk-unowned"}`)
	}()
	req := httptest.NewRequest("POST", "/api/v1/admin/instance/skills/sk-unowned/owner",
		strings.NewReader(`{"workspace_id":"`+w.b.ws+`","detach_others":true}`))
	req.Header.Set("Authorization", "Bearer "+w.a.token)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	close(start)
	w.r.ServeHTTP(rr, req)
	add := <-assigned
	if rr.Code != http.StatusOK {
		t.Fatalf("transfer = %d: %s", rr.Code, rr.Body.String())
	}
	if add.Code != http.StatusCreated && add.Code != http.StatusNotFound {
		t.Fatalf("assignment = %d: %s", add.Code, add.Body.String())
	}
	var held int
	if err := w.db.QueryRow(`SELECT COUNT(*) FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		WHERE h.skill_id = 'sk-unowned' AND a.workspace_id = ?`, w.a.ws).Scan(&held); err != nil || held != 0 {
		t.Fatalf("assignments left with the previous holder = %d (err %v)", held, err)
	}
}

func TestSkillScope_ImportIsOwnedByTheImportingWorkspace(t *testing.T) {
	w := newSkillScopeWorld(t)
	body := `{"content":"---\nname: b-only\ndescription: a skill workspace B writes for itself\n---\n# B-ONLY"}`
	rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/import", body)
	if rr.Code != http.StatusCreated {
		t.Fatalf("import = %d; body=%s", rr.Code, rr.Body.String())
	}
	var res struct {
		SkillID string `json:"skill_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || res.SkillID == "" {
		t.Fatalf("decode import: %v %s", err, rr.Body.String())
	}
	var owner sql.NullString
	if err := w.db.QueryRow(`SELECT workspace_id FROM skills WHERE id = ?`, res.SkillID).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner.String != w.b.ws {
		t.Fatalf("imported skill owned by %q, want %q", owner.String, w.b.ws)
	}
	if w.listIDs(w.a)[res.SkillID] {
		t.Fatal("workspace A lists the skill workspace B imported")
	}
	// Re-importing in B updates B's own skill.
	body = `{"content":"---\nname: b-only\ndescription: a skill workspace B writes for itself\n---\n# B-ONLY v2"}`
	if rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/import", body); rr.Code != http.StatusCreated {
		t.Fatalf("re-import = %d; body=%s", rr.Code, rr.Body.String())
	}
	if content, _, _ := w.skillRow(res.SkillID); !strings.Contains(content, "B-ONLY v2") {
		t.Fatalf("re-import did not update B's skill: %q", content)
	}
}

func TestSkillScope_BundledAndUnownedSkillsAreReadOnly(t *testing.T) {
	w := newSkillScopeWorld(t)

	// Unowned: both holding workspaces see it, neither may change it.
	for _, ten := range []skillTenant{w.a, w.b} {
		if !w.listIDs(ten)["sk-unowned"] {
			t.Errorf("%s holds the unowned skill but does not list it", ten.ws)
		}
		for _, p := range []struct{ method, path string }{
			{"DELETE", "/api/v1/workspaces/" + ten.ws + "/skills/sk-unowned"},
			{"POST", "/api/v1/workspaces/" + ten.ws + "/skills/sk-unowned/archive"},
		} {
			if rr := w.do(ten, p.method, p.path, ""); rr.Code != http.StatusForbidden {
				t.Errorf("%s %s = %d, want 403; body=%s", p.method, p.path, rr.Code, rr.Body.String())
			}
		}
		body := `{"content":"---\nname: unowned\ndescription: rewritten\n---\n# REWRITTEN"}`
		if rr := w.do(ten, "POST", "/api/v1/workspaces/"+ten.ws+"/skills/import", body); rr.Code != http.StatusConflict {
			t.Errorf("import over the unowned skill from %s = %d, want 409", ten.ws, rr.Code)
		}
	}
	if content, lifecycle, ok := w.skillRow("sk-unowned"); !ok || content != "# shared" || lifecycle != "active" {
		t.Fatalf("unowned skill changed: exists=%v content=%q lifecycle=%q", ok, content, lifecycle)
	}

	// Once B no longer holds it, B no longer sees it.
	execOrFatal(t, w.db, `DELETE FROM agent_skills WHERE id = 'as-un-b'`)
	if w.listIDs(w.b)["sk-unowned"] {
		t.Fatal("a workspace that does not hold the unowned skill still lists it")
	}
	if rr := w.do(w.b, "GET", "/api/v1/skills/sk-unowned", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("read of the unowned skill from a non-holder = %d, want 404", rr.Code)
	}

	// Bundled: listed and readable everywhere, deletable nowhere.
	if rr := w.do(w.b, "DELETE", "/api/v1/workspaces/"+w.b.ws+"/skills/sk-bundled", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("delete bundled = %d, want 403", rr.Code)
	}
	if rr := w.do(w.b, "POST", "/api/v1/agents/"+w.b.agent+"/skills", `{"skill_id":"sk-bundled"}`); rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
		t.Fatalf("assign bundled skill = %d; body=%s", rr.Code, rr.Body.String())
	}
}

// Every refused name gets the same answer, whoever holds it, and a name a
// bundled skill needs is refused even before the catalogue seeds it.
func TestSkillScope_RefusedNamesAnswerAlike(t *testing.T) {
	w := newSkillScopeWorld(t)
	// As before the catalogue has seeded the bundled skill.
	execOrFatal(t, w.db, `DELETE FROM skills WHERE slug = 'crewship-craft'`)
	for _, tc := range []struct{ name, content string }{
		{"owned-a", "---\nname: owned-a\ndescription: another workspace's name\n---\n# x"},
		{"crewship-craft", "---\nname: crewship-craft\ndescription: a bundled skill's name\n---\n# x"},
		{"vendor-squat", "---\nname: vendor-squat\nvendor: crewship\ndescription: the first-party vendor\n---\n# x"},
		{"vendor-squat-anthropic", "---\nname: vendor-squat-anthropic\nvendor: Anthropic\ndescription: the bundled skills' vendor\n---\n# x"},
		{"vendor-squat-wide", "---\nname: vendor-squat-wide\nvendor: \"ｃｒｅｗ\u200bｓｈｉｐ\"\ndescription: a look-alike of the first-party vendor\n---\n# x"},
		{"display-squat", "---\nname: display-squat\ndisplay_name: crewship-craft\ndescription: a bundled skill's name as the display name\n---\n# x"},
	} {
		body, _ := json.Marshal(map[string]string{"content": tc.content})
		rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/import", string(body))
		if rr.Code != http.StatusConflict {
			t.Errorf("%s: import = %d, want 409; body=%s", tc.name, rr.Code, rr.Body.String())
			continue
		}
		var problem struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &problem)
		if problem.Detail != skills.NameTakenDetail(tc.name) {
			t.Errorf("%s: detail = %q, want the shared message", tc.name, problem.Detail)
		}
	}
	var n int
	if err := w.db.QueryRow(`SELECT COUNT(*) FROM skills WHERE slug IN ('crewship-craft', 'vendor-squat', 'vendor-squat-anthropic', 'vendor-squat-wide', 'display-squat')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a reserved name was taken: %d rows (err %v)", n, err)
	}
}

// Deleting a workspace deletes the skills it owns, so their names do not stay
// taken, and leaves bundled and unowned skills alone.
func TestSkillScope_WorkspaceDeletionRemovesOwnedSkills(t *testing.T) {
	w := newSkillScopeWorld(t)
	tx, err := w.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := softDeleteWorkspaceTx(context.Background(), tx, w.a.ws, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("delete workspace: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := w.skillRow("sk-owned-a"); ok {
		t.Error("the deleted workspace's skill survived")
	}
	for _, id := range []string{"sk-bundled", "sk-unowned"} {
		if _, _, ok := w.skillRow(id); !ok {
			t.Errorf("%s was deleted with the workspace", id)
		}
	}
	body := `{"content":"---\nname: owned-a\ndescription: the name is free again\n---\n# B"}`
	if rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/import", body); rr.Code != http.StatusCreated {
		t.Fatalf("import of the freed name = %d; body=%s", rr.Code, rr.Body.String())
	}
}

// An instance administrator gives an unowned skill to one workspace.
func TestSetSkillOwner(t *testing.T) {
	w := newSkillScopeWorld(t)
	seedInstanceAdmin(t, w.db, w.a.user)
	path := "/api/v1/admin/instance/skills/%s/owner"
	post := func(ten skillTenant, skill, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", fmt.Sprintf(path, skill), strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+ten.token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		w.r.ServeHTTP(rr, req)
		return rr
	}
	give := `{"workspace_id":"` + w.b.ws + `"}`
	if rr := post(w.b, "sk-unowned", give); rr.Code != http.StatusForbidden {
		t.Fatalf("non-admin = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	if rr := post(w.a, "sk-unowned", give); rr.Code != http.StatusConflict {
		t.Fatalf("held by another workspace, no detach = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	for skill, want := range map[string]int{"sk-owned-a": http.StatusConflict, "sk-bundled": http.StatusConflict, "sk-none": http.StatusNotFound} {
		if rr := post(w.a, skill, give); rr.Code != want {
			t.Errorf("%s = %d, want %d; body=%s", skill, rr.Code, want, rr.Body.String())
		}
	}
	if rr := post(w.a, "sk-unowned", `{"workspace_id":"ws-missing"}`); rr.Code != http.StatusNotFound {
		t.Errorf("missing workspace = %d, want 404", rr.Code)
	}
	rr := post(w.a, "sk-unowned", `{"workspace_id":"`+w.b.ws+`","detach_others":true}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("give = %d; body=%s", rr.Code, rr.Body.String())
	}
	var owner sql.NullString
	if err := w.db.QueryRow(`SELECT workspace_id FROM skills WHERE id = 'sk-unowned'`).Scan(&owner); err != nil || owner.String != w.b.ws {
		t.Fatalf("owner = %v (err %v), want %s", owner, err, w.b.ws)
	}
	var held int
	if err := w.db.QueryRow(`SELECT COUNT(*) FROM agent_skills WHERE skill_id = 'sk-unowned' AND agent_id = ?`, w.a.agent).Scan(&held); err != nil || held != 0 {
		t.Fatalf("workspace A still holds the skill: %d (err %v)", held, err)
	}
	if !w.listIDs(w.b)["sk-unowned"] || w.listIDs(w.a)["sk-unowned"] {
		t.Fatal("after the change only workspace B should list the skill")
	}
	if rr := w.do(w.b, "POST", "/api/v1/workspaces/"+w.b.ws+"/skills/sk-unowned/archive", ""); rr.Code != http.StatusOK {
		t.Fatalf("new owner archive = %d; body=%s", rr.Code, rr.Body.String())
	}
	var meta string
	if err := w.db.QueryRow(`SELECT metadata FROM instance_audit_logs WHERE action = 'skill.owner_set' AND entity_id = 'sk-unowned'`).Scan(&meta); err != nil ||
		!strings.Contains(meta, `"detached_agent_ids":["`+w.a.agent+`"]`) || !strings.Contains(meta, `"detached_workspace_ids":["`+w.a.ws+`"]`) {
		t.Fatalf("audit metadata = %s (err %v), want the detached agent and workspace", meta, err)
	}
}

// An owned skill another workspace's live agents still hold (B's agents
// would run whatever A writes) can be repaired by an instance administrator.
// Deleted agents and agents of deleted workspaces are neither counted nor
// detached.
func TestSetSkillOwner_OwnedButHeldElsewhere(t *testing.T) {
	w := newSkillScopeWorld(t)
	seedInstanceAdmin(t, w.db, w.a.user)
	post := func(skill, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/admin/instance/skills/"+skill+"/owner", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+w.a.token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		w.r.ServeHTTP(rr, req)
		return rr
	}
	seedCrewRow(t, w.db, "crew-skscope-gone", w.b.ws, "Crew gone", "crew-skscope-gone")
	seedAgentRow(t, w.db, "ag-skscope-gone", w.b.ws, "crew-skscope-gone", "Gone", "agent-skscope-gone", "AGENT")
	execOrFatal(t, w.db, `UPDATE agents SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'ag-skscope-gone'`)
	execOrFatal(t, w.db, `INSERT INTO skills (id, name, slug, display_name, content, source, workspace_id)
		VALUES ('sk-a-held-b', 'a-held-b', 'a-held-b', 'A held by B', '# a', 'CUSTOM', ?)`, w.a.ws)
	execOrFatal(t, w.db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled) VALUES
		('as-ahb-b', ?, 'sk-a-held-b', 1), ('as-ahb-gone', 'ag-skscope-gone', 'sk-a-held-b', 1),
		('as-owned-gone', 'ag-skscope-gone', 'sk-owned-a', 1)`, w.b.agent)

	// Only a deleted agent of B holds A's skill: nothing to repair.
	if rr := post("sk-owned-a", `{"workspace_id":"`+w.b.ws+`","detach_others":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("owned, held only by a deleted agent = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	if rr := post("sk-a-held-b", `{"workspace_id":"`+w.a.ws+`"}`); rr.Code != http.StatusConflict {
		t.Fatalf("owned, held by B, no detach = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	rr := post("sk-a-held-b", `{"workspace_id":"`+w.a.ws+`","detach_others":true}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"detached_assignments":1`) {
		t.Fatalf("keep A, detach B = %d; body=%s", rr.Code, rr.Body.String())
	}
	for id, want := range map[string]int{"as-ahb-b": 0, "as-ahb-gone": 1} {
		var n int
		if err := w.db.QueryRow(`SELECT COUNT(*) FROM agent_skills WHERE id = ?`, id).Scan(&n); err != nil || n != want {
			t.Errorf("%s rows = %d (err %v), want %d", id, n, err, want)
		}
	}
	if rr := post("sk-a-held-b", `{"workspace_id":"`+w.b.ws+`","detach_others":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("owned, no longer held elsewhere = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}
