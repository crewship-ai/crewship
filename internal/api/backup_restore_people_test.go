package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/passwordstate"
)

// The administrator's account has another id than in the backup. A server that
// does not have the workspace refuses it and says what works instead. Where the
// workspace is, they confirm who they are and bring the others back in. Nothing
// starts by itself.
func TestBackup_Restore_AdministratorWithANewAccount(t *testing.T) {
	t.Setenv("CREWSHIP_PUBLIC_URL", "https://crewship.example.com")
	old := setupTestDB(t)
	owner := seedTestUser(t, old)
	ws := seedTestWorkspace(t, old, owner)
	execOrFatal(t, old, `UPDATE users SET hashed_password='$2a$synthetic-old-hash' WHERE id=?`, owner)
	execOrFatal(t, old, `INSERT INTO users(id,email,hashed_password,instance_role) VALUES('mate','mate@example.com','$2a$synthetic-mate-hash','ADMIN')`)
	execOrFatal(t, old, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-mate',?,'mate','ADMIN')`, ws)
	execOrFatal(t, old, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p',?,'p','P','{}','h')`, ws)
	execOrFatal(t, old, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,enabled) VALUES('s',?,'daily','p','0 9 * * *',1)`, ws)
	execOrFatal(t, old, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,fire_at,invoking_user_id) VALUES('waits',?,'p','p','2026-01-01T00:00:00Z','mate')`, ws)
	dir, err := backup.DefaultBackupsDir()
	if err != nil {
		t.Fatal(err)
	}
	created, err := backup.CreateBackup(t.Context(), old, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: dir, Actor: backup.Actor{UserID: owner, Role: "OWNER"}, NoEncrypt: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(created.Path) })

	h, admin, _ := provisionRig(t)
	execOrFatal(t, h.db, `UPDATE users SET email='Test@Example.com', instance_role='ADMIN', hashed_password='$2a$synthetic-new-hash' WHERE id=?`, admin)
	// The first person to restore has no workspace of their own yet.
	execOrFatal(t, h.db, `DELETE FROM workspaces`)
	execOrFatal(t, h.db, `UPDATE users SET id='new-admin' WHERE id=?`, admin)
	restore := NewBackupHandler(h.db, newTestLogger(), nil, "test")
	body := map[string]any{"path": created.Path}
	if rr := postRestore(t, restore, "new-admin", "", body); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "not on this server") || !strings.Contains(rr.Body.String(), "crewship recover") {
		t.Fatalf("a server without the workspace: %d %s", rr.Code, rr.Body)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspaces`); n != 0 {
		t.Fatal("the refused restore made a workspace")
	}
	execOrFatal(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES(?,'Test','test')`, ws)
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-new',?,'new-admin','OWNER')`, ws)
	asked := postRestore(t, restore, "new-admin", ws, body)
	var answer struct{ Error string }
	if err := json.Unmarshal(asked.Body.Bytes(), &answer); err != nil || asked.Code != http.StatusConflict || !strings.Contains(answer.Error, "Test@Example.com (new-admin)") {
		t.Fatalf("the question: %d %s", asked.Code, asked.Body)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM pipelines`); n != 0 {
		t.Fatal("something was restored before the answer")
	}
	_, code, _ := strings.Cut(answer.Error, "--confirm-people ")
	body["confirm_people"], _, _ = strings.Cut(code, " ")
	done := postRestore(t, restore, "new-admin", ws, body)
	if done.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", done.Code, done.Body)
	}
	var result backupRestoreResponse
	if err := json.Unmarshal(done.Body.Bytes(), &result); err != nil || result.InvitationsWaiting != 1 || result.SwitchedOff != 1 || result.WorkEnded != 1 || result.UsersCreated != 1 {
		t.Errorf("reported: %s", done.Body)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM pipeline_schedules WHERE enabled=0`); n != 1 {
		t.Error("the schedule starts by itself")
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM users WHERE id='new-admin' AND hashed_password='$2a$synthetic-new-hash'`); n != 1 {
		t.Error("the administrator's sign-in changed")
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM users WHERE id='mate' AND suspended_at IS NOT NULL AND hashed_password='!' AND instance_role IS NULL`); n != 1 {
		t.Error("the colleague came back with a way in")
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM instance_audit_logs WHERE action='instance.backup_people_confirmed'`); n != 1 {
		t.Errorf("%d audit entries about the confirmation", n)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	list := httptest.NewRecorder()
	h.List(list, req.WithContext(withUser(req.Context(), &AuthUser{ID: "new-admin"})))
	if !strings.Contains(list.Body.String(), `"id":"`+ws+`"`) || !strings.Contains(list.Body.String(), `"OWNER"`) {
		t.Fatalf("the administrator sees %s", list.Body)
	}
	if got := provisionReq(t, h, "new-admin", ws, "OWNER", `{"email":"fresh@example.com","role":"MEMBER"}`); got.Code >= 300 {
		t.Errorf("inviting somebody: %d %s", got.Code, got.Body)
	}

	// The colleague: checked, reactivated, approved, and only then a password.
	var invitation, role string
	if err := h.db.QueryRow(`SELECT id,role FROM workspace_invitations WHERE email='mate@example.com'`).Scan(&invitation, &role); err != nil || role != "ADMIN" {
		t.Fatalf("invitation: %q %v", role, err)
	}
	approve := `{"workspace_id":"` + ws + `","email":"mate@example.com","role":"ADMIN"}`
	if rr, _ := approveInvitation(t, h, "new-admin", invitation, approve); rr.Code != http.StatusConflict {
		t.Fatalf("approved while suspended: %d %s", rr.Code, rr.Body)
	}
	execOrFatal(t, h.db, `UPDATE users SET suspended_at=NULL WHERE id='mate'`)
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE user_id='mate'`); n != 0 {
		t.Fatal("a member before accepting")
	}
	rr, approved := approveInvitation(t, h, "new-admin", invitation, approve)
	if rr.Code != http.StatusOK || approved.UserID != "mate" || approved.SetupURL == "" {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	if code := redeemSetup(t, h, setupToken(t, approved.SetupURL)); code != http.StatusOK {
		t.Fatalf("setup: %d", code)
	}
	if rr := acceptInvitationAs(t, h, "mate", `{"invitation_id":"`+invitation+`"}`); rr.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", rr.Code, rr.Body)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE user_id='mate' AND workspace_id=? AND role='ADMIN'`, ws); n != 1 {
		t.Error("the colleague is not back")
	}
	// Even now nothing of theirs starts until somebody turns it on.
	if n := invitationCount(t, h.db, `SELECT (SELECT COUNT(*) FROM pipeline_schedules WHERE enabled=1)+(SELECT COUNT(*) FROM pending_runs WHERE status='pending')`); n != 0 {
		t.Errorf("%d thing(s) start by themselves once the colleague is back", n)
	}
}

// A workspace that took over the slug of a renamed one does not get its data.
func TestBackup_Restore_SlugOfAnotherWorkspaceIsNotEnough(t *testing.T) {
	h, user, ws, path := restoreRig(t)
	execOrFatal(t, h.db, `UPDATE workspaces SET slug='renamed' WHERE id=?`, ws)
	execOrFatal(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('taker','Taker','test')`)
	execOrFatal(t, h.db, `INSERT INTO users(id,email) VALUES('taker-owner','taker@example.com')`)
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-taker','taker','taker-owner','OWNER')`)
	body := map[string]any{"path": path}
	if rr := postRestore(t, h, "taker-owner", "taker", body); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "instance administrator") {
		t.Fatalf("somebody else's workspace: %d %s", rr.Code, rr.Body)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspaces`); n != 2 {
		t.Fatal("something was restored")
	}
	// Whoever runs both may.
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-both','taker',?,'OWNER')`, user)
	if ok, err := administersBundleSource(t.Context(), h.db, path, "taker", user); err != nil || !ok {
		t.Fatalf("the owner of both: %t %v", ok, err)
	}
}

// The account of somebody a restore added has no password. The mark that says
// so is not one, and no link is made while the account is suspended.
func TestRestoredPersonHasNoWayIn(t *testing.T) {
	t.Setenv("CREWSHIP_PUBLIC_URL", "https://crewship.example.com")
	h, admin, ws := provisionRig(t)
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password,suspended_at) VALUES('added','added@example.com',?,'2026-12-27T00:00:00Z')`, passwordstate.Unset)
	instance := NewInstanceAdminHandler(h.db, newTestLogger(), nil, nil, nil)
	link := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.SetPathValue("userId", "added")
		rr := httptest.NewRecorder()
		instance.IssueSetupLink(rr, req.WithContext(withUser(req.Context(), &AuthUser{ID: admin})))
		return rr
	}
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"setup link": link(),
		"add member": provisionReq(t, h, admin, ws, "OWNER", `{"email":"added@example.com","role":"MEMBER"}`),
	} {
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "suspended") {
			t.Errorf("%s for a suspended account: %d %s", name, rr.Code, rr.Body)
		}
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM verification_tokens`) + invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE user_id='added'`); n != 0 {
		t.Error("a refused request left a link or a membership")
	}
	for _, state := range []string{"suspended", "reactivated"} {
		for _, password := range []string{passwordstate.Unset, "", " "} {
			if _, _, err := checkAndLockoutOnFail(t.Context(), h.db, "added@example.com", password, time.Now()); !errors.Is(err, ErrInvalidCredentials) {
				t.Errorf("%s, password %q: %v", state, password, err)
			}
		}
		execOrFatal(t, h.db, `UPDATE users SET suspended_at=NULL WHERE id='added'`)
	}
	if rr := link(); rr.Code != http.StatusOK {
		t.Errorf("setup link once reactivated: %d %s", rr.Code, rr.Body)
	}
}
