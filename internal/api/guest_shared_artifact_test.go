package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A Guest views exactly the artifacts shared with them by name, through the
// real API boundary (NewRouter, CLI-token authentication, the restricted
// allowlist and the handlers over SQLite), and nothing else.

// guestArtifactMatrix is the shared Project of the RBAC matrix (pin v2,
// latest v3) with a comment on the pin, a Guest "guest" holding a Read grant
// by name and a second Guest "bystander" holding none.
func guestArtifactMatrix(t *testing.T) *rbacMatrix {
	t.Helper()
	m := newRBACMatrix(t, true)
	if rr := m.do("commenter", "POST", "/api/v1/pages/matrix/artifact/comments", `{"version":2,"path":"index.html","selector":"#hero","quote":"SECRET-V2","text":"INTERNAL-DISCUSSION"}`); rr.Code != 201 {
		t.Fatalf("seed comment %d %s", rr.Code, rr.Body)
	}
	seedInstanceUser(t, m.f.db, "bystander", "bystander@ex.com", rbacWS, "MEMBER")
	mustExec(t, m.f.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='bystander'`)
	m.tokens["bystander"] = mintTokenFor(t, m.f.db, "bystander", "guestscopebystander000000000")
	return m
}

// Neither the directory nor the pin depends on a private workflow runtime.
// Check the full wire shape so the share can never carry draft data or ACLs.
func TestGuestSharedArtifactCatalog(t *testing.T) {
	m := guestArtifactMatrix(t)
	mustExec(t, m.f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode)
		VALUES('other-guest','ws-new','guest','MEMBER','restricted')`)
	const path = "/api/v1/workspaces/" + rbacWS + "/restricted-pages"
	wantCode(t, m.do("guest", "GET", path, ""), 503, "action-only contract without runtime")
	wantCode(t, m.do("reader", "GET", path+"?include_shared=true", ""), 404, "trusted member")

	check := func(user, workspace string, shared bool) {
		t.Helper()
		rr := m.f.do(m.tokens[user], "GET", "/api/v1/workspaces/"+workspace+"/restricted-pages?include_shared=true", "")
		want := []map[string]any{}
		count := "0"
		if shared {
			want = append(want, map[string]any{"id": m.page, "name": "Matrix", "slug": "matrix", "shared_version": float64(2), "actions": []any{}})
			count = "1"
		}
		var rows []map[string]any
		if rr.Code != 200 || rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Total-Count") != count ||
			json.Unmarshal(rr.Body.Bytes(), &rows) != nil || !reflect.DeepEqual(rows, want) {
			t.Fatalf("%s/%s catalog = %d %.400s, want %v", workspace, user, rr.Code, rr.Body, want)
		}
		rr = m.f.do(m.tokens[user], "GET", "/api/v1/workspaces", "")
		var directory []struct {
			ID       string   `json:"id"`
			Surfaces []string `json:"restricted_surfaces"`
		}
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &directory) != nil {
			t.Fatalf("directory = %d %.300s", rr.Code, rr.Body)
		}
		for _, row := range directory {
			if row.ID == workspace {
				if slices.Contains(row.Surfaces, "pages") != shared {
					t.Fatalf("%s/%s surfaces = %v, want pages=%t", workspace, user, row.Surfaces, shared)
				}
				return
			}
		}
		t.Fatal("selected workspace missing")
	}
	check("guest", rbacWS, true)
	check("guest", "ws-new", false)
	check("bystander", rbacWS, false)
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"workspace","level":"read"}`), 200, "grant everyone")
	check("bystander", rbacWS, false)
	wantCode(t, m.do("author", "DELETE", "/api/v1/pages/matrix/grants?subject_type=user&subject=guest", ""), 200, "revoke")
	check("guest", rbacWS, false)
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"user","subject_id":"guest","level":"read"}`), 200, "share again")
	check("guest", rbacWS, true)
	mustExec(t, m.f.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, m.page)
	check("guest", rbacWS, false)
}

func TestGuestReadsOnlyTheSharedVersionOfAnArtifactSharedByName(t *testing.T) {
	m := guestArtifactMatrix(t)
	if rr := m.do("reader", "GET", "/api/v1/pages/matrix/artifact", ""); !strings.Contains(rr.Body.String(), "INTERNAL-DISCUSSION") {
		t.Fatalf("control: a trusted reader sees the comment: %d %.300s", rr.Code, rr.Body)
	}
	rr := m.do("guest", "GET", "/api/v1/pages/matrix/artifact", "")
	var view struct {
		CanWrite   bool              `json:"can_write"`
		CanShare   bool              `json:"can_share"`
		CanComment bool              `json:"can_comment"`
		Comments   []json.RawMessage `json:"comments"`
		Versions   []json.RawMessage `json:"versions"`
	}
	if rr.Code != 200 || rbacMarkers(rr.Body.String()) != "2" || json.Unmarshal(rr.Body.Bytes(), &view) != nil {
		t.Fatalf("guest read of the shared pin: %d %.300s", rr.Code, rr.Body)
	}
	if strings.Contains(rr.Body.String(), "INTERNAL-DISCUSSION") || strings.Contains(rr.Body.String(), "commenter") || len(view.Comments) != 0 {
		t.Errorf("guest received the workspace discussion: %.400s", rr.Body)
	}
	if view.CanWrite || view.CanShare || view.CanComment || len(view.Versions) != 1 {
		t.Errorf("guest view advertised more than the pin: %+v", view)
	}
	for _, q := range []string{"?version=1", "?version=3", "?version=99"} {
		wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact"+q, ""), 404, "guest other version "+q)
	}
	// An Edit grant row naming a Guest (stored before Guests were refused it)
	// still serves only the pin.
	mustExec(t, m.f.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES(?,'user','guest','write','author',datetime('now'))`, m.page)
	if rr := m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""); rr.Code != 200 || rbacMarkers(rr.Body.String()) != "2" {
		t.Fatalf("guest with an Edit row left the pin: %d %.200s", rr.Code, rr.Body)
	}
	// A Guest the artifact was not shared with gets nothing.
	wantCode(t, m.do("bystander", "GET", "/api/v1/pages/matrix/artifact", ""), 404, "unshared guest")
}

// Every surface outside the shared pin stays closed to a Guest that holds a
// Read grant, including the ones a workspace VIEWER reaches.
func TestGuestWithSharedArtifactReachesNothingElse(t *testing.T) {
	m := guestArtifactMatrix(t)
	ws := "/api/v1/workspaces/" + rbacWS
	for _, path := range []string{
		"/api/v1/pages/matrix/artifact/versions",
		"/api/v1/pages/matrix/artifact/comments",
		"/api/v1/pages/matrix/artifact/data/sales?version=2",
		"/api/v1/pages/matrix/artifact/library",
		"/api/v1/pages/matrix/artifact/library-pin/files",
		"/api/v1/pages/matrix/artifact/slides",
		"/api/v1/pages/matrix/export",
		"/api/v1/pages/matrix/grants",
		"/api/v1/pages/matrix",
		"/api/v1/pages",
		ws + "/members",
		ws + "/invitations",
		"/api/v1/issues",
		"/api/v1/journal",
		"/api/v1/ws-token",
	} {
		rr := m.do("guest", "GET", path, "")
		if rr.Code != 404 {
			t.Errorf("guest GET %s: HTTP %d, want 404", path, rr.Code)
		}
		if strings.Contains(rr.Body.String(), "SECRET-V") || strings.Contains(rr.Body.String(), "@ex.com") {
			t.Errorf("guest GET %s leaked content: %.200s", path, rr.Body)
		}
	}
	for _, s := range rbacActionSurfaces(3, 2) {
		if rr := m.do("guest", s.method, s.path, s.body); rr.Code != 404 {
			t.Errorf("guest %s: HTTP %d, want 404", s.name, rr.Code)
		}
	}
	wantCode(t, m.do("guest", "POST", "/api/v1/workspaces", `{"name":"Mine","slug":"guest-mine"}`), 403, "guest workspace creation")
}

// Ending the share ends the Guest's read at the next request, and an
// "everyone in this workspace" grant never stands in for a grant by name.
func TestGuestLosesSharedArtifactWhenTheGrantEnds(t *testing.T) {
	m := guestArtifactMatrix(t)
	wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""), 200, "guest before revoke")
	wantCode(t, m.do("author", "DELETE", "/api/v1/pages/matrix/grants?subject_type=user&subject=guest", ""), 200, "revoke guest grant")
	wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""), 404, "guest after revoke")
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"workspace","level":"read"}`), 200, "grant everyone")
	wantCode(t, m.do("member", "GET", "/api/v1/pages/matrix/artifact", ""), 200, "control: member through everyone")
	wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""), 404, "guest through everyone")
	// Unsharing the Project (no pin) ends the read as well.
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"user","subject_id":"guest","level":"read"}`), 200, "grant guest again")
	wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""), 200, "guest after new grant")
	mustExec(t, m.f.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, m.page)
	wantCode(t, m.do("guest", "GET", "/api/v1/pages/matrix/artifact", ""), 404, "guest after unshare")
}

func TestPageGrantRefusesLevelsAGuestCannotUse(t *testing.T) {
	m := guestArtifactMatrix(t)
	for _, level := range []string{"comment", "write"} {
		rr := m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"user","subject_id":"bystander","level":"`+level+`"}`)
		if rr.Code != http.StatusConflict {
			t.Errorf("%s grant to a guest: HTTP %d %s, want 409", level, rr.Code, rr.Body)
		}
	}
	var n int
	if err := m.f.db.QueryRow(`SELECT count(*) FROM page_grants WHERE subject_id='bystander'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused guest grants stored %d rows (%v)", n, err)
	}
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"user","subject_id":"bystander","level":"read"}`), 200, "read grant to a guest")
	wantCode(t, m.do("author", "PUT", "/api/v1/pages/matrix/grants", `{"subject_type":"user","subject_id":"member","level":"comment"}`), 200, "control: comment grant to a member")
	wantCode(t, m.do("bystander", "GET", "/api/v1/pages/matrix/artifact", ""), 200, "guest after read grant")
}

// The middleware admission for the artifact route, replayed directly: only
// an artifact shared by name with this Guest passes.
func TestRestrictedSharedArtifactAdmission(t *testing.T) {
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "true")
	f := newRestrictedRouteFixture(t)
	db := f.router.db
	var owner string
	if err := db.QueryRow(`SELECT user_id FROM workspace_members WHERE workspace_id=? AND role='OWNER'`, f.workspace).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	seed := func(id string, private, shared int) {
		mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES(?,?,?,?,?,'{}',?)`, id, f.workspace, id, id, owner, private)
		mustExec(t, db, `INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version,shared_version,content_type) VALUES(?,?,2,?,'artifact_project')`, f.workspace, id, shared)
	}
	grant := func(page, subjectType, subject, level string) {
		mustExec(t, db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES(?,?,?,?,?,datetime('now'))`, page, subjectType, subject, level, owner)
	}
	seed("sa-shared", 0, 1)
	grant("sa-shared", "user", f.user, "read")
	seed("sa-sibling", 0, 1)
	seed("sa-everyone", 0, 1)
	grant("sa-everyone", "workspace", "", "read")
	seed("sa-unshared", 0, 0)
	grant("sa-unshared", "user", f.user, "read")
	seed("sa-private", 1, 1)
	grant("sa-private", "user", f.user, "read")
	// The route fixture already grants rt-shared to this guest. Check the
	// exact list in display-name order, including after a grant is revoked.
	checkCatalog := func(ids ...string) {
		t.Helper()
		catalog, err := NewPageHandler(db, nil, nil).sharedArtifactCatalog(t.Context(), f.user, f.workspace, false)
		if err != nil || len(catalog) != len(ids) {
			t.Fatalf("shared artifact directory = %+v, %v", catalog, err)
		}
		for i, id := range ids {
			if catalog[i].ID != id || catalog[i].SharedVersion != 1 || len(catalog[i].Actions) != 0 {
				t.Fatalf("unexpected shared artifact at index %d: %+v", i, catalog[i])
			}
		}
	}
	checkCatalog("sa-shared", "rt-shared")

	decide := func(slug, workspace string) (bool, int) {
		req := httptest.NewRequest(http.MethodGet, "/restricted-shared-artifact-probe", nil)
		req.Pattern = "GET /api/v1/pages/{slug}/artifact"
		req.SetPathValue("slug", slug)
		req.Header.Set("X-Workspace-ID", workspace)
		rr := httptest.NewRecorder()
		return f.router.authMw.restrictedRequest(rr, req, f.user), rr.Code
	}
	for _, c := range []struct {
		name, slug, workspace string
		allow                 bool
	}{
		{"shared by name", "sa-shared", f.workspace, true},
		{"shared by name, immutable id", "@sa-shared", f.workspace, true},
		{"sibling without grant", "sa-sibling", f.workspace, false},
		{"everyone in workspace", "sa-everyone", f.workspace, false},
		{"no shared version", "sa-unshared", f.workspace, false},
		{"private audience", "sa-private", f.workspace, false},
		{"other workspace", "sa-shared", "rt-other-ws", false},
		{"no workspace", "sa-shared", "", false},
		{"malformed id", "@bad/id", f.workspace, false},
	} {
		ok, code := decide(c.slug, c.workspace)
		if ok != c.allow || !ok && code != http.StatusNotFound {
			t.Errorf("%s: allow=%v code=%d, want allow=%v (404 on deny)", c.name, ok, code, c.allow)
		}
	}
	mustExec(t, db, `DELETE FROM page_grants WHERE page_id='sa-shared'`)
	checkCatalog("rt-shared")
	if ok, _ := decide("sa-shared", f.workspace); ok {
		t.Error("revoked grant still admitted")
	}
}

func TestGuestRecipientChoicesMatchAdmission(t *testing.T) {
	m := guestArtifactMatrix(t)
	path := "/api/v1/pages/matrix/grants"
	read := func(actor, id string) map[string][]string {
		t.Helper()
		rr := m.do(actor, "GET", path+"?recipient_options=1&recipient_id="+id, "")
		var doc pageGrantsWire
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &doc) != nil || strings.Contains(rr.Body.String(), "access_mode") {
			t.Fatalf("choices: %d %s", rr.Code, rr.Body)
		}
		return doc.RecipientLevels
	}
	m.tokens["limited"] = mintIngressScopedToken(t, m.f.db, "wsadmin", "recipientoptions000000000000", "agents:read")
	for _, actor := range []string{"author", "limited"} {
		if choices := read(actor, ""); len(choices) != 0 {
			t.Fatalf("%s received bulk choices: %v", actor, choices)
		}
		if choices := read(actor, "bystander"); len(choices) != 1 || !slices.Equal(choices["bystander"], []string{"read"}) {
			t.Fatalf("%s selected choices: %v", actor, choices)
		}
		if choices := read(actor, "missing"); len(choices) != 0 {
			t.Fatalf("outside directory: %v", choices)
		}
	}
	mustExec(t, m.f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('elsewhere','ws-new','member','MEMBER','restricted')`)
	choices := read("wsadmin", "")
	for _, user := range []string{"bystander", "member", "reader"} {
		single := read("author", user)
		if len(single) != 1 || !slices.Equal(choices[user], single[user]) || slices.Contains(single[user], "produce") {
			t.Fatalf("inconsistent choices for %s: %v / %v", user, choices[user], single)
		}
	}
	if !slices.Equal(choices["member"], []string{"read"}) || !slices.Contains(choices["reader"], "comment") {
		t.Fatalf("choices: %v", choices)
	}
	for _, level := range []string{"comment", "write"} {
		wantCode(t, m.do("author", "PUT", path, `{"subject_type":"user","subject_id":"member","level":"`+level+`"}`), 409, "unavailable level")
	}
	mustExec(t, m.f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('mixed-crew',?,'Crew','mixed-crew')`, rbacWS)
	mustExec(t, m.f.db, `INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('mixed-folder',?,'mixed-folder','Folder','mixed-crew',datetime('now'),datetime('now'))`, rbacWS)
	wantCode(t, m.do("wsadmin", "PUT", "/api/v1/page-folders/mixed-folder/acl", `{"subject_type":"user","subject_id":"member","can_write":false}`), 409, "folder access")
	wantCode(t, m.do("author", "PUT", path, `{"subject_type":"user","subject_id":"member","level":"read"}`), 200, "share pin")
	for _, level := range []string{"comment", "write"} {
		wantCode(t, m.do("author", "PUT", path, `{"subject_type":"user","subject_id":"member","replace_levels":["read"],"level":"`+level+`"}`), 409, "guest replacement")
	}
	pin := m.do("member", "GET", "/api/v1/pages/matrix/artifact?version=2", "")
	wantCode(t, pin, 200, "read shared version")
	if got := rbacMarkers(pin.Body.String()); got != "2" {
		t.Fatalf("version markers: %s", got)
	}
	mustExec(t, m.f.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, m.page)
	if len(read("author", "bystander")["bystander"]) != 0 {
		t.Fatal("offered an unpinned version")
	}
	wantCode(t, m.do("author", "PUT", path, `{"subject_type":"user","subject_id":"bystander","level":"read"}`), 409, "no shared pin")
}
