package api

import (
	"net/http"
	"testing"
	"time"
)

// Guest accounts at the real API boundary (NewRouter, real session and
// CLI-token authentication, the restricted allowlist and the handlers over
// SQLite): removing a Guest's last membership ends the account at once.

type guestCredentials struct {
	session string // access token of a browser sign-in
	sid     string
	cli     string
}

// seedGuest adds a restricted (Guest) member to ws-old with a browser
// session and a CLI token.
func seedGuest(t *testing.T, f *instanceFixture, id string) guestCredentials {
	t.Helper()
	seedInstanceUser(t, f.db, id, id+"@ex.com", "ws-old", "VIEWER")
	mustExec(t, f.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id=?`, id)
	s, err := f.r.sessionsStore.Create(t.Context(), id, "guest-test", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.r.authMw.validator.IssueAccessToken(id, s.ID, id, id+"@ex.com")
	if err != nil {
		t.Fatal(err)
	}
	return guestCredentials{session: tok, sid: s.ID, cli: mintTokenFor(t, f.db, id, "guestscope"+id+"000000000000")}
}

func TestRemovingLastGuestMembershipEndsTheAccount(t *testing.T) {
	f := newInstanceFixture(t)
	g := seedGuest(t, f, "visitor")
	wantCode(t, f.do(g.session, "GET", "/api/v1/workspaces", ""), 200, "guest session before removal")
	wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 200, "guest CLI token before removal")
	wantCode(t, f.do(g.session, "POST", "/api/v1/workspaces", `{"name":"Mine","slug":"guest-mine"}`), 403, "guest workspace creation")

	wantCode(t, f.do(f.boss, "DELETE", "/api/v1/workspaces/ws-old/members/m-visitor-ws-old", ""), 200, "remove guest")

	for name, tok := range map[string]string{"session": g.session, "cli": g.cli} {
		wantCode(t, f.do(tok, "GET", "/api/v1/workspaces", ""), 401, name+" list after removal")
		wantCode(t, f.do(tok, "GET", "/api/v1/ws-token", ""), 401, name+" ws-token after removal")
		wantCode(t, f.do(tok, "POST", "/api/v1/workspaces", `{"name":"Mine","slug":"guest-mine-`+name+`"}`), 401, name+" workspace creation after removal")
	}
	var suspended, reason string
	if err := f.db.QueryRow(`SELECT COALESCE(suspended_at,''),COALESCE(suspended_reason,'') FROM users WHERE id='visitor'`).Scan(&suspended, &reason); err != nil || suspended == "" || reason != guestAccountEndedReason {
		t.Fatalf("former guest account not ended: suspended=%q reason=%q err=%v", suspended, reason, err)
	}
	var liveSessions, liveTokens, workspaces int
	if err := f.db.QueryRow(`SELECT (SELECT count(*) FROM user_sessions WHERE user_id='visitor' AND revoked_at IS NULL),
		(SELECT count(*) FROM cli_tokens WHERE user_id='visitor' AND revoked_at IS NULL),
		(SELECT count(*) FROM workspaces WHERE slug LIKE 'guest-mine%')`).Scan(&liveSessions, &liveTokens, &workspaces); err != nil {
		t.Fatal(err)
	}
	if liveSessions != 0 || liveTokens != 0 || workspaces != 0 {
		t.Fatalf("after removal: %d live sessions (refresh tokens), %d live CLI tokens, %d workspaces created", liveSessions, liveTokens, workspaces)
	}
	var audits int
	if err := f.db.QueryRow(`SELECT count(*) FROM instance_audit_logs WHERE action='instance.user_suspended' AND entity_id='visitor'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("ending the account wrote %d instance audit rows (%v), want 1", audits, err)
	}
}

func TestInstanceAdminRemovingLastGuestMembershipEndsTheAccount(t *testing.T) {
	f := newInstanceFixture(t)
	g := seedGuest(t, f, "visitor")
	wantCode(t, f.do(f.boss, "DELETE", "/api/v1/admin/instance/workspaces/ws-old/members/visitor", ""), 204, "instance removal")
	wantCode(t, f.do(g.session, "GET", "/api/v1/workspaces", ""), 401, "session after instance removal")
	wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 401, "CLI token after instance removal")
}

// A Guest who still belongs somewhere stays a Guest there, and a person who
// is also a trusted member elsewhere keeps that standing: only the end of the
// last membership ends the account.
func TestRemovingGuestMembershipKeepsAccountWithOtherMemberships(t *testing.T) {
	for _, mode := range []string{"restricted", "trusted"} {
		t.Run(mode, func(t *testing.T) {
			f := newInstanceFixture(t)
			g := seedGuest(t, f, "visitor")
			mustExec(t, f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m-visitor-ws-new','ws-new','visitor','VIEWER',?)`, mode)
			wantCode(t, f.do(f.boss, "DELETE", "/api/v1/workspaces/ws-old/members/m-visitor-ws-old", ""), 200, "remove from one workspace")
			wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 200, "CLI token with another membership")
			var suspended bool
			if err := f.db.QueryRow(`SELECT suspended_at IS NOT NULL FROM users WHERE id='visitor'`).Scan(&suspended); err != nil || suspended {
				t.Fatalf("account with another membership suspended=%v err=%v", suspended, err)
			}
		})
	}
}

func TestGuestCLITokenAlwaysExpiresWithinADay(t *testing.T) {
	f := newInstanceFixture(t)
	g := seedGuest(t, f, "visitor")
	for _, body := range []string{`{"name":"forever"}`, `{"name":"month","expires_in_seconds":2592000}`} {
		rr := f.do(g.session, "POST", "/api/v1/auth/cli-token", body)
		if rr.Code != http.StatusOK && rr.Code != http.StatusCreated {
			t.Fatalf("guest token %s: HTTP %d %s", body, rr.Code, rr.Body)
		}
	}
	rows, err := f.db.Query(`SELECT name, COALESCE(expires_at,'') FROM cli_tokens WHERE user_id='visitor' AND name IN ('forever','month')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var name, expires string
		if err := rows.Scan(&name, &expires); err != nil {
			t.Fatal(err)
		}
		seen++
		at, err := time.Parse(time.RFC3339, expires)
		if err != nil || at.After(time.Now().Add(guestTokenMaxLifetime+time.Minute)) {
			t.Errorf("guest token %q expires %q, want within %s", name, expires, guestTokenMaxLifetime)
		}
	}
	if seen != 2 {
		t.Fatalf("issued %d guest tokens, want 2", seen)
	}
}
