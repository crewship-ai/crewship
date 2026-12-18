package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// Instance-wide routes describe or change the server itself. They are for
// instance administrators only: no workspace role opens them, OWNER
// included, whatever workspace the caller names.

// instanceOnlyReads are the instance-wide reads that used to sit on the
// workspace admin floor (or, for instance settings, on MANAGER+). Listed
// explicitly so a route that drifts back onto a workspace gate fails here
// even if it also drops out of r.instanceRoutes.
var instanceOnlyReads = []string{
	"/api/v1/admin/health",
	"/api/v1/admin/log-level",
	"/api/v1/admin/rate-limits",
	"/api/v1/admin/security-posture",
	"/api/v1/admin/keeper/config",
	"/api/v1/admin/keeper/aux",
	"/api/v1/admin/keeper/judge/models",
	"/api/v1/admin/legacy-resources",
	"/api/v1/admin/backups/metrics",
	"/api/v1/system/aux-status",
	"/api/v1/system/keeper",
	"/api/v1/instance/settings",
	"/api/v1/instance/settings/{key}",
}

var routeParam = regexp.MustCompile(`\{[^}]+\}`)

// withWorkspaceQuery fills path parameters and names the caller's workspace.
func withWorkspaceQuery(pattern, ws string) string {
	return routeParam.ReplaceAllString(pattern, "x") + "?workspace_id=" + ws
}

// TestInstanceRoutes_OnlyInstanceAdmins walks every instance route — the
// explicit reads above and everything registered behind the instance gate —
// as a workspace MEMBER, a workspace ADMIN and a workspace OWNER who is not
// an instance admin, each naming their own workspace: every one is refused.
// An instance admin clears the gate on the reads.
func TestInstanceRoutes_OnlyInstanceAdmins(t *testing.T) {
	f := newInstanceFixture(t) // boss: instance admin + OWNER of ws-old; wsadmin: ADMIN of ws-old; carol: OWNER of ws-new
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	member := mintTokenFor(t, f.db, "mem", "instroutesmember000000000000")
	owner := mintTokenFor(t, f.db, "carol", "instroutesowner0000000000000")

	type route struct{ method, pattern string }
	var routes []route
	seen := map[route]bool{}
	add := func(rt route) {
		if !seen[rt] {
			seen[rt] = true
			routes = append(routes, rt)
		}
	}
	for _, p := range instanceOnlyReads {
		add(route{http.MethodGet, p})
	}
	for _, rt := range f.r.instanceRoutes {
		add(route{rt.Method, rt.Pattern})
	}
	for _, p := range instanceOnlyReads {
		if !seen[route{http.MethodGet, p}] {
			t.Fatalf("GET %s is not recorded as an instance route", p)
		}
	}
	for _, p := range instanceOnlyReads {
		found := false
		for _, rt := range f.r.instanceRoutes {
			if rt.Method == http.MethodGet && rt.Pattern == p {
				found = true
			}
		}
		if !found {
			t.Errorf("GET %s is not registered behind the instance gate", p)
		}
	}
	if len(routes) < 60 {
		t.Fatalf("only %d instance routes found; the walk is not seeing the instance surface", len(routes))
	}

	callers := []struct {
		name, token, ws string
	}{
		{"workspace MEMBER", member, "ws-old"},
		{"workspace ADMIN", f.wsAdmin, "ws-old"},
		{"workspace OWNER", owner, "ws-new"},
	}
	for _, c := range callers {
		for _, rt := range routes {
			body := ""
			if rt.method != http.MethodGet && rt.method != http.MethodDelete {
				body = "{}"
			}
			rr := f.do(c.token, rt.method, withWorkspaceQuery(rt.pattern, c.ws), body)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s %s %s = %d, want 403", c.name, rt.method, rt.pattern, rr.Code)
			}
		}
	}

	for _, p := range instanceOnlyReads {
		if p == "/api/v1/admin/keeper/judge/models" {
			continue // dials the configured judge; the refusals above are what matter
		}
		rr := f.do(f.boss, http.MethodGet, withWorkspaceQuery(p, "ws-old"), "")
		if rr.Code == http.StatusForbidden || rr.Code == http.StatusUnauthorized {
			t.Errorf("instance admin GET %s = %d, want to clear the instance gate: %s", p, rr.Code, rr.Body.String())
		}
	}
}

// A CLI token an instance admin narrowed below instance:admin carries the
// person's workspace role and nothing instance-wide: not the instance reads,
// not the instance-wide people list, not a workspace they are not in.
func TestInstanceAdmin_NarrowedTokenIsNotInstanceWide(t *testing.T) {
	f := newInstanceFixture(t)
	const plain = "crewship_cli_instnarrowboss00000000000"
	mustExec(t, f.db, `INSERT INTO cli_tokens (id, user_id, name, token_hash, scopes, created_at) VALUES ('clt-boss-narrow', 'boss', 'narrow', ?, '["agents:write"]', datetime('now'))`, sha256Hex(plain))

	if rr := f.do(plain, "GET", "/api/v1/admin/health?workspace_id=ws-old", ""); rr.Code != http.StatusForbidden {
		t.Errorf("narrowed token GET /admin/health = %d, want 403", rr.Code)
	}
	rr := f.do(plain, "GET", "/api/v1/admin/users?workspace_id=ws-old", "")
	if got := rr.Header().Get(adminScopeHeader); got == adminScopeInstance {
		t.Errorf("narrowed token listed people with scope %q, want the workspace's", got)
	}
	if strings.Contains(rr.Body.String(), `"carol"`) {
		t.Errorf("narrowed token sees a person from another workspace: %s", rr.Body.String())
	}
	if rr := f.do(plain, "GET", "/api/v1/admin/keeper/governance?workspace_id=ws-new", ""); rr.Code != http.StatusForbidden {
		t.Errorf("narrowed token reached a workspace it is not in: %d", rr.Code)
	}
	// The same person with a full session-equivalent token still can.
	if rr := f.do(f.boss, "GET", "/api/v1/admin/keeper/governance?workspace_id=ws-new", ""); rr.Code != http.StatusOK {
		t.Errorf("unscoped instance admin token GET governance of ws-new = %d, want 200", rr.Code)
	}
}

// A workspace ADMIN may not read or end the sessions of, or unlock, an
// instance administrator (named or env owner) who is a member of their
// workspace. An instance admin may; and the workspace ADMIN keeps those
// powers over an ordinary member.
func TestAdminPeople_WorkspaceAdminCannotActOnAnInstanceAdmin(t *testing.T) {
	f := newInstanceFixture(t)
	seedInstanceUser(t, f.db, "ia", "ia@ex.com", "ws-old", "MEMBER")
	mustExec(t, f.db, `UPDATE users SET instance_role = 'ADMIN' WHERE id = 'ia'`)
	seedInstanceUser(t, f.db, "envowner", "envowner@ex.com", "ws-old", "MANAGER")
	t.Setenv(backup.InstanceOwnerEmailEnv, "EnvOwner@Ex.com")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")

	actions := []struct{ method, path string }{
		{"GET", "/api/v1/admin/users/%s/sessions"},
		{"POST", "/api/v1/admin/users/%s/sessions/revoke-all"},
		{"POST", "/api/v1/admin/users/%s/unlock"},
	}
	for _, target := range []string{"ia", "envowner"} {
		for _, a := range actions {
			path := strings.Replace(a.path, "%s", target, 1) + "?workspace_id=ws-old"
			if rr := f.do(f.wsAdmin, a.method, path, ""); rr.Code != http.StatusForbidden {
				t.Errorf("workspace ADMIN %s %s = %d, want 403", a.method, path, rr.Code)
			}
		}
	}
	for _, a := range actions {
		path := strings.Replace(a.path, "%s", "mem", 1) + "?workspace_id=ws-old"
		if rr := f.do(f.wsAdmin, a.method, path, ""); rr.Code < 200 || rr.Code > 299 {
			t.Errorf("workspace ADMIN %s %s on a member = %d, want 2xx: %s", a.method, path, rr.Code, rr.Body.String())
		}
		path = strings.Replace(a.path, "%s", "ia", 1) + "?workspace_id=ws-old"
		if rr := f.do(f.boss, a.method, path, ""); rr.Code < 200 || rr.Code > 299 {
			t.Errorf("instance admin %s %s = %d, want 2xx: %s", a.method, path, rr.Code, rr.Body.String())
		}
	}
}

// Granting instance power re-reads both sides in the grant's transaction: a
// guest cannot be named, and an actor who no longer administers the instance
// (removed after the gate let the request in) cannot name anyone.
func TestInstanceGrantAdmin_RechecksActorAndRefusesGuests(t *testing.T) {
	f := newInstanceFixture(t)
	seedInstanceUser(t, f.db, "guest", "guest@ex.com", "", "")
	mustExec(t, f.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('m-guest', 'ws-old', 'guest', 'MEMBER', 'restricted')`)
	wantCode(t, f.do(f.boss, "PUT", "/api/v1/admin/instance/admins/guest", ""), http.StatusConflict, "name a guest")

	// carol passed the gate a moment ago; her instance role is gone now.
	h := NewInstanceAdminHandler(f.db, newTestLogger(), nil, nil, nil)
	req := httptest.NewRequest("PUT", "/api/v1/admin/instance/admins/wsadmin", nil)
	req.SetPathValue("userId", "wsadmin")
	req = req.WithContext(context.WithValue(withUser(req.Context(), &AuthUser{ID: "carol", Email: "carol@ex.com"}), ctxInstanceAdmin, true))
	rr := httptest.NewRecorder()
	h.GrantAdmin(rr, req)
	wantCode(t, rr, http.StatusForbidden, "a stale instance admin names someone")
	var role string
	if err := f.db.QueryRow(`SELECT COALESCE(instance_role, '') FROM users WHERE id = 'wsadmin'`).Scan(&role); err != nil || role != "" {
		t.Fatalf("wsadmin instance_role = %q (err %v), want none", role, err)
	}
}
