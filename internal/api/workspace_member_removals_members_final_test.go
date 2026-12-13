package api

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

func memberRemovalLedger(t *testing.T, db *sql.DB, ws, user string) (removedAt string, removedBy sql.NullString, ok bool) {
	t.Helper()
	err := db.QueryRow(`SELECT removed_at, removed_by FROM workspace_member_removals WHERE workspace_id=? AND user_id=?`, ws, user).Scan(&removedAt, &removedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", removedBy, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return removedAt, removedBy, true
}

// Removing a member through the API remembers it, and a workspace restore of
// a backup made before the removal does not let the person back in.
func TestRemoveMemberWritesLedger_RestoreKeepsMemberOut(t *testing.T) {
	h, owner, ws := membershipRig(t)
	seedOtherUser(t, h, "u-removed", "removed@example.com")
	if _, err := h.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-removed', ?, 'u-removed', 'ADMIN')`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-removed', ?, 'Crew', 'crew-removed')`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-removed', 'crew-removed', 'u-removed')`); err != nil {
		t.Fatal(err)
	}

	const passphrase = "synthetic-member-removal-api-passphrase"
	actor := backup.Actor{UserID: owner, Email: "test@example.com", Role: "OWNER"}
	created, err := backup.CreateBackup(t.Context(), h.db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := memberRemovalLedger(t, h.db, ws, "u-removed"); ok {
		t.Fatal("calibration: a ledger row exists before any removal")
	}

	req := withWorkspaceUser(httptest.NewRequest("DELETE", "/api/v1/workspaces/"+ws+"/members/m-removed", nil), owner, ws, "OWNER")
	req.SetPathValue("memberId", "m-removed")
	rr := httptest.NewRecorder()
	h.RemoveMember(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("remove = %d: %s", rr.Code, rr.Body.String())
	}
	removedAt, removedBy, ok := memberRemovalLedger(t, h.db, ws, "u-removed")
	if !ok {
		t.Fatal("the removal was not recorded")
	}
	if !removedBy.Valid || removedBy.String != owner {
		t.Fatalf("removed_by = %v, want %s", removedBy, owner)
	}
	at, err := time.Parse(time.RFC3339Nano, removedAt)
	if err != nil {
		t.Fatalf("removed_at %q: %v", removedAt, err)
	}
	if !at.After(created.Manifest.CreatedAt) {
		t.Fatalf("removed_at %s is not after the backup %s", at, created.Manifest.CreatedAt)
	}

	result, err := backup.RestoreBackup(t.Context(), h.db, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor})
	if err != nil && !errors.Is(err, backup.ErrNoOpRestore) {
		t.Fatal(err)
	}
	if result == nil || result.RevokedRowsKept["workspace_members"] != 1 || result.RevokedRowsKept["crew_members"] != 1 {
		t.Fatalf("restore did not report the kept removal: %+v", result)
	}

	gate := httptest.NewRequest("GET", "/api/v1/crews?workspace_id="+ws, nil)
	gate = gate.WithContext(withUser(gate.Context(), &AuthUser{ID: "u-removed"}))
	gateRR := httptest.NewRecorder()
	reached := false
	(&AuthMiddleware{db: h.db}).RequireWorkspace(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).ServeHTTP(gateRR, gate)
	if reached || gateRR.Code != http.StatusForbidden {
		t.Fatalf("removed member passed RequireWorkspace after restore: status=%d reached=%v", gateRR.Code, reached)
	}
	var crewRows int
	if err := h.db.QueryRow(`SELECT count(*) FROM crew_members WHERE user_id='u-removed'`).Scan(&crewRows); err != nil {
		t.Fatal(err)
	}
	if crewRows != 0 {
		t.Fatalf("removed member is back in %d crew(s)", crewRows)
	}
}

// Accepting an invitation makes the person a member again, so the removal no
// longer stands.
func TestInvitationAcceptClearsMemberRemoval(t *testing.T) {
	db := setupTestDB(t)
	inviter, workspace := seedInviter(t, db)
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('back-user','back@example.test'),('other-user','other@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES(?,'back-user','2026-12-01T00:00:00.000000000Z',?),(?,'other-user','2026-12-01T00:00:00.000000000Z',?)`, workspace, inviter, workspace, inviter)
	seedInvitation(t, db, "come-back", workspace, inviter, "back@example.test", "MEMBER", time.Now().Add(time.Hour), nil)
	router, err := NewRouter(db, "member-removal-accept-test-secret-long", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	token := mintTokenFor(t, db, "back-user", "comeback"+strings.Repeat("0", 40))
	request := httptest.NewRequest("POST", "/api/v1/auth/invitation/accept", strings.NewReader(`{"token":"tok-come-back"}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("accept = %d: %s", response.Code, response.Body.String())
	}
	if _, _, ok := memberRemovalLedger(t, db, workspace, "back-user"); ok {
		t.Fatal("rejoining through an invitation left the removal in place")
	}
	if _, _, ok := memberRemovalLedger(t, db, workspace, "other-user"); !ok {
		t.Fatal("another person's removal was cleared")
	}
}

// A later removal moves removed_at forward; an earlier one never moves it
// back.
func TestRecordMemberRemovalKeepsLatest(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	execOrFatal(t, db, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES(?,'someone','2999-01-01T00:00:00.000000000Z',NULL)`, ws)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := recordMemberRemovalTx(t.Context(), tx, ws, "someone", owner); err != nil {
		t.Fatal(err)
	}
	if err := recordMemberRemovalTx(t.Context(), tx, ws, "fresh", owner); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if at, _, _ := memberRemovalLedger(t, db, ws, "someone"); at != "2999-01-01T00:00:00.000000000Z" {
		t.Fatalf("an earlier removal moved removed_at back: %s", at)
	}
	if _, by, ok := memberRemovalLedger(t, db, ws, "fresh"); !ok || by.String != owner {
		t.Fatalf("a first removal was not recorded: %v %v", ok, by)
	}
}
