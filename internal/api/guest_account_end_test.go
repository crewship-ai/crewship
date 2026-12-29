package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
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
	var guestReason int
	if err := f.db.QueryRow(`SELECT count(*) FROM user_sessions WHERE user_id='visitor' AND revoked_reason=?`, reasonGuestAccessEnded).Scan(&guestReason); err != nil || guestReason != 1 {
		t.Errorf("ended session carries the guest reason %d times (%v), want 1", guestReason, err)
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

// Deleting a workspace removes its memberships without a departure; a Guest
// who belonged only there loses the account just as on removal.
func TestDeletingWorkspaceEndsItsGuestAccounts(t *testing.T) {
	for _, route := range []string{"workspace", "instance"} {
		t.Run(route, func(t *testing.T) {
			f := newInstanceFixture(t)
			g := seedGuest(t, f, "visitor")
			seedInstanceUser(t, f.db, "twofold", "twofold@ex.com", "ws-old", "VIEWER")
			mustExec(t, f.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='twofold'`)
			mustExec(t, f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('m-twofold-ws-new','ws-new','twofold','VIEWER','restricted')`)
			if route == "workspace" {
				// The workspace route refuses deleting the owner's only workspace.
				mustExec(t, f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-boss-ws-new','ws-new','boss','OWNER')`)
				wantCode(t, f.do(f.boss, "DELETE", "/api/v1/workspaces/ws-old", `{"confirm_slug":"ws-old"}`), 200, "delete workspace")
			} else {
				wantCode(t, f.do(f.boss, "DELETE", "/api/v1/admin/instance/workspaces/ws-old", `{"confirm_slug":"ws-old"}`), 204, "instance delete workspace")
			}
			wantCode(t, f.do(g.session, "GET", "/api/v1/workspaces", ""), 401, "guest session after workspace delete")
			wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 401, "guest CLI token after workspace delete")
			var visitor, twofold bool
			if err := f.db.QueryRow(`SELECT (SELECT suspended_at IS NOT NULL FROM users WHERE id='visitor'),(SELECT suspended_at IS NOT NULL FROM users WHERE id='twofold')`).Scan(&visitor, &twofold); err != nil {
				t.Fatal(err)
			}
			if !visitor || twofold {
				t.Fatalf("after workspace delete: only-here guest suspended=%v, guest with another workspace suspended=%v", visitor, twofold)
			}
		})
	}
}

// The floor Suspend keeps: the instance owner and the last active instance
// administrator are never suspended by a departure. The membership still
// goes, and the skipped end is audited.
func TestGuestAccountEndSparesInstanceOwnerAndLastAdmin(t *testing.T) {
	for _, guard := range []string{"instance_owner", "last_instance_admin", "unresolved_owner"} {
		t.Run(guard, func(t *testing.T) {
			f := newInstanceFixture(t)
			seedGuest(t, f, "visitor")
			if guard == "instance_owner" {
				t.Setenv(backup.InstanceOwnerEmailEnv, "visitor@ex.com")
			} else {
				if guard == "unresolved_owner" {
					t.Setenv(backup.InstanceOwnerEmailEnv, "unclaimed@ex.com")
				}
				mustExec(t, f.db, `UPDATE users SET instance_role=CASE id WHEN 'visitor' THEN 'ADMIN' ELSE NULL END`)
			}
			wantCode(t, f.do(f.boss, "DELETE", "/api/v1/workspaces/ws-old/members/m-visitor-ws-old", ""), 200, "remove guest")
			var suspended bool
			var members, skipped int
			if err := f.db.QueryRow(`SELECT (SELECT suspended_at IS NOT NULL FROM users WHERE id='visitor'),
				(SELECT count(*) FROM workspace_members WHERE user_id='visitor'),
				(SELECT count(*) FROM instance_audit_logs WHERE action='instance.guest_account_end_skipped' AND entity_id='visitor')`).Scan(&suspended, &members, &skipped); err != nil {
				t.Fatal(err)
			}
			if suspended || members != 0 || skipped != 1 {
				t.Fatalf("%s: suspended=%v memberships=%d skipped audits=%d", guard, suspended, members, skipped)
			}
		})
	}
}

// The 24 hour cap holds at validation, for tokens issued before the cap or
// before the account became a Guest, and a Guest never holds the ADMIN tier.
func TestGuestCLITokenLifetimeIsEnforcedAtValidation(t *testing.T) {
	f := newInstanceFixture(t)
	g := seedGuest(t, f, "visitor")
	wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 200, "fresh guest token")
	mustExec(t, f.db, `UPDATE cli_tokens SET created_at=datetime('now','-25 hours'), expires_at=NULL WHERE user_id IN ('visitor','wsadmin')`)
	wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 401, "guest token older than a day")
	wantCode(t, f.do(f.wsAdmin, "GET", "/api/v1/workspaces", ""), 200, "control: an old token of a trusted member")
	mustExec(t, f.db, `UPDATE cli_tokens SET created_at=? WHERE user_id='visitor'`, time.Now().UTC().Add(-2*time.Hour).Format(time.RFC3339))
	wantCode(t, f.do(g.cli, "GET", "/api/v1/workspaces", ""), 200, "guest token within a day (RFC 3339 created_at)")

	wantCode(t, f.do(g.session, "POST", "/api/v1/auth/cli-token", `{"name":"admin","tier":"ADMIN"}`), 403, "guest ADMIN tier")
	for _, seconds := range []string{"-1", "1000000000000"} {
		wantCode(t, f.do(g.session, "POST", "/api/v1/auth/cli-token", `{"name":"bad","expires_in_seconds":`+seconds+`}`), 400, "expires_in_seconds "+seconds)
	}
}

// Folder access never reaches a Guest, so it is refused like a non-Read grant.
func TestFolderACLRefusesGuests(t *testing.T) {
	f := newInstanceFixture(t)
	seedGuest(t, f, "visitor")
	mustExec(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('guest-folder-crew','ws-old','Crew','guest-folder-crew')`)
	mustExec(t, f.db, `INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('guest-folder','ws-old','guest-folder','Folder','guest-folder-crew',datetime('now'),datetime('now'))`)
	seedInstanceUser(t, f.db, "folder-manager", "manager@example.test", "ws-old", "MANAGER")
	mustExec(t, f.db, `INSERT INTO crew_members(crew_id,user_id,role) VALUES('guest-folder-crew','folder-manager','MANAGER')`)
	manager := mintTokenFor(t, f.db, "folder-manager", "foldermanager000000000000000")
	const path = "/api/v1/page-folders/guest-folder/acl?workspace_id=ws-old&recipient_options=1"
	for _, id := range []string{"", "visitor", "wsadmin"} {
		rr := f.do(manager, "GET", path+"&recipient_id="+id, "")
		var result pageFolderACLDocument
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &result) != nil {
			t.Fatalf("manager: %d %s", rr.Code, rr.Body)
		}
		levels, found := result.RecipientLevels[id]
		if id == "" && len(result.RecipientLevels) != 0 || id != "" && (!found || len(result.RecipientLevels) != 1) || id == "visitor" && len(levels) != 0 || id == "wsadmin" && len(levels) != 2 {
			t.Fatalf("manager selected %q: %v", id, result.RecipientLevels)
		}
	}
	options := f.do(f.boss, "GET", path, "")
	var doc pageFolderACLDocument
	if options.Code != 200 || json.Unmarshal(options.Body.Bytes(), &doc) != nil || len(doc.RecipientLevels["visitor"]) != 0 || len(doc.RecipientLevels["wsadmin"]) != 2 {
		t.Fatalf("folder choices: %d %s", options.Code, options.Body)
	}
	rr := f.do(f.boss, "PUT", "/api/v1/page-folders/guest-folder/acl?workspace_id=ws-old", `{"subject_type":"user","subject_id":"visitor","can_write":false}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("folder ACL for a guest: HTTP %d %s, want 409", rr.Code, rr.Body)
	}
	wantCode(t, f.do(f.boss, "PUT", "/api/v1/page-folders/guest-folder/acl?workspace_id=ws-old", `{"subject_type":"user","subject_id":"wsadmin","can_write":false}`), 200, "control: folder ACL for a member")
}
