package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// Signup redeems only a presented invitation token matching the new email.

// seedInviter creates a workspace and its OWNER, and returns both ids.
func seedInviter(t *testing.T, db *sql.DB) (userID, wsID string) {
	t.Helper()
	userID, wsID = "inviter-user", "inviter-ws"
	if _, err := db.Exec(
		`INSERT INTO users (id, email, full_name) VALUES (?, 'inviter@example.com', 'Inviter')`, userID); err != nil {
		t.Fatalf("seed inviter: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Inviter WS', 'inviter-ws')`, wsID); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('inviter-m', ?, ?, 'OWNER')`,
		wsID, userID); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	return userID, wsID
}

func seedInvitation(t *testing.T, db *sql.DB, id, wsID, inviter, email, role string, expires time.Time, acceptedAt any) {
	t.Helper()
	if _, err := db.Exec(`
		INSERT INTO workspace_invitations (id, workspace_id, email, role, invited_by, token, expires_at, accepted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, wsID, email, role, inviter, invitationTokenHash("tok-"+id), expires.UTC().Format(time.RFC3339), acceptedAt); err != nil {
		t.Fatalf("seed invitation %s: %v", id, err)
	}
}

func TestSignup_ConsumesPendingInvitation(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	inviter, wsID := seedInviter(t, db)
	seedInvitation(t, db, "inv1", wsID, inviter, "invitee@example.com", "MANAGER",
		time.Now().Add(24*time.Hour), nil)

	rr := signupWithInvitationProof(t, h, "invitee@example.com", "tok-inv1")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", rr.Code, rr.Body.String())
	}

	var role string
	err := db.QueryRow(`
		SELECT wm.role FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE wm.workspace_id = ? AND u.email = 'invitee@example.com'`, wsID).Scan(&role)
	if err != nil {
		t.Fatalf("invitee not placed in the inviting workspace: %v", err)
	}
	if role != "MANAGER" {
		t.Errorf("role = %q, want MANAGER (the invited role)", role)
	}

	var acceptedAt sql.NullString
	if err := db.QueryRow(`SELECT accepted_at FROM workspace_invitations WHERE id = 'inv1'`).Scan(&acceptedAt); err != nil {
		t.Fatalf("read invitation: %v", err)
	}
	if !acceptedAt.Valid {
		t.Error("invitation left pending — a second signup attempt would try to redeem it again")
	}

	// An invited person joins the workspace that invited them and gets no
	// empty workspace of their own (#3006): on an instance onboarding many
	// people, those piled up in every Admin list.
	if n := ownedWorkspaces(t, db, "invitee@example.com"); n != 0 {
		t.Errorf("OWNER memberships = %d, want 0: an invited signup gets no workspace of its own", n)
	}
	var personal int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE name = 'Enum Probe''s Workspace'`).Scan(&personal); err != nil {
		t.Fatalf("count personal: %v", err)
	}
	if personal != 0 {
		t.Errorf("created %d personal workspace(s), want 0", personal)
	}
}

// ownedWorkspaces counts the workspaces email is OWNER of.
func ownedWorkspaces(t *testing.T, db *sql.DB, email string) int {
	t.Helper()
	var owned int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE u.email = ? AND wm.role = 'OWNER'`, email).Scan(&owned); err != nil {
		t.Fatalf("count owned: %v", err)
	}
	return owned
}

// A signup with nothing to redeem still gets a workspace to work in.
func TestSignup_WithoutInvitation_GetsItsOwnWorkspace(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	seedTestUser(t, db)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	if rr := signupForEnumTest(t, h, "solo@example.com"); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rr.Code)
	}
	if n := ownedWorkspaces(t, db, "solo@example.com"); n != 1 {
		t.Errorf("OWNER memberships = %d, want 1", n)
	}
	// It is that person's own space, kept apart from shared ones in Admin.
	var kind string
	if err := db.QueryRow(`SELECT w.kind FROM workspaces w
		JOIN workspace_members wm ON wm.workspace_id = w.id JOIN users u ON u.id = wm.user_id
		WHERE u.email = 'solo@example.com'`).Scan(&kind); err != nil {
		t.Fatalf("read kind: %v", err)
	}
	if kind != "personal" {
		t.Errorf("kind = %q, want personal", kind)
	}
	// The switcher reads it from the list, to show it as their personal account.
	var uid string
	if err := db.QueryRow(`SELECT id FROM users WHERE email = 'solo@example.com'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	NewWorkspaceHandler(db, newTestLogger()).List(rr, requestWithUser("GET", "/api/v1/workspaces", uid, ""))
	var list []struct {
		ID              string `json:"id"`
		Kind            string `json:"kind"`
		PersonalOwnerID string `json:"personal_owner_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v body=%s", err, rr.Body.String())
	}
	if len(list) != 1 || list[0].Kind != "personal" || list[0].PersonalOwnerID != uid {
		t.Fatalf("listed = %+v, want one personal workspace of %s", list, uid)
	}
	// Someone who joins it later as an owner too sees it as solo's, not
	// their own: the switcher must not file it under their personal account.
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name, created_at, updated_at) VALUES ('u-late', 'late@example.com', 'Late Owner', strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+1 minute'), strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+1 minute'))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('m-late', ?, 'u-late', 'OWNER', strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+1 minute'), strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+1 minute'))`, list[0].ID); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	NewWorkspaceHandler(db, newTestLogger()).List(rr, requestWithUser("GET", "/api/v1/workspaces", "u-late", ""))
	list = nil
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v body=%s", err, rr.Body.String())
	}
	if len(list) != 1 || list[0].PersonalOwnerID != uid {
		t.Errorf("late owner sees %+v, want it still %s's", list, uid)
	}
}

func TestSignup_IgnoresExpiredAndAcceptedInvitations(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	inviter, wsID := seedInviter(t, db)
	seedInvitation(t, db, "inv-expired", wsID, inviter, "late@example.com", "ADMIN",
		time.Now().Add(-1*time.Hour), nil)

	other := "other-ws"
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other-ws')`, other); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	seedInvitation(t, db, "inv-used", other, inviter, "late@example.com", "ADMIN",
		time.Now().Add(24*time.Hour), "2026-01-01T00:00:00Z")

	if rr := signupForEnumTest(t, h, "late@example.com"); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rr.Code)
	}

	var extra int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE u.email = 'late@example.com' AND wm.workspace_id IN (?, ?)`, wsID, other).Scan(&extra); err != nil {
		t.Fatalf("count: %v", err)
	}
	if extra != 0 {
		t.Errorf("placed into %d workspace(s) on expired/already-accepted invitations, want 0", extra)
	}
	// Nothing was redeemed, so the person still gets a workspace of their own.
	if n := ownedWorkspaces(t, db, "late@example.com"); n != 1 {
		t.Errorf("OWNER memberships = %d, want 1 when no invitation was live", n)
	}
}

// The collision branch must stay a total no-op. Redeeming invitations
// there would let anyone who knows an invited address join that
// workspace by POSTing signup — the account holder never consented, and
// the extra DB write would also be a timing tell.
func TestSignup_ExistingAccount_DoesNotRedeemInvitations(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	inviter, wsID := seedInviter(t, db)
	if _, err := db.Exec(
		`INSERT INTO users (id, email, full_name, hashed_password) VALUES ('u-taken', 'taken@example.com', 'Taken', 'x')`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	seedInvitation(t, db, "inv2", wsID, inviter, "taken@example.com", "ADMIN",
		time.Now().Add(24*time.Hour), nil)

	if rr := signupForEnumTest(t, h, "taken@example.com"); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rr.Code)
	}

	var members int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM workspace_members WHERE workspace_id = ? AND user_id = 'u-taken'`, wsID).Scan(&members); err != nil {
		t.Fatalf("count: %v", err)
	}
	if members != 0 {
		t.Errorf("collision branch redeemed the invitation (%d rows), want 0", members)
	}
}

// An invitation to a workspace deleted since is not a place to land: it is
// not redeemed, and the person gets a workspace of their own instead of
// signing in to nothing.
func TestSignup_InvitationToADeletedWorkspace_KeepsItsOwnWorkspace(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	inviter, wsID := seedInviter(t, db)
	seedInvitation(t, db, "inv-gone", wsID, inviter, "orphan@example.com", "MEMBER", time.Now().Add(24*time.Hour), nil)
	if _, err := db.Exec(`UPDATE workspaces SET deleted_at = datetime('now') WHERE id = ?`, wsID); err != nil {
		t.Fatal(err)
	}
	if rr := signupForEnumTest(t, h, "orphan@example.com"); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rr.Code)
	}
	if n := ownedWorkspaces(t, db, "orphan@example.com"); n != 1 {
		t.Errorf("OWNER memberships = %d, want 1: a deleted workspace is nowhere to land", n)
	}
}

// After signing up on an invitation the workspace list — what the app picks
// the current workspace from — holds the inviting workspace, so the person
// lands in it.
func TestSignup_InvitedPersonLandsInTheInvitingWorkspace(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	h := NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), sessions.NewDBStore(db), true)
	inviter, wsID := seedInviter(t, db)
	seedInvitation(t, db, "inv-land", wsID, inviter, "lands@example.com", "MEMBER", time.Now().Add(24*time.Hour), nil)
	if rr := signupWithInvitationProof(t, h, "lands@example.com", "tok-inv-land"); rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rr.Code)
	}
	var uid string
	if err := db.QueryRow(`SELECT id FROM users WHERE email = 'lands@example.com'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	NewWorkspaceHandler(db, newTestLogger()).List(rr, requestWithUser("GET", "/api/v1/workspaces", uid, ""))
	var list []struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v body=%s", err, rr.Body.String())
	}
	if len(list) != 1 || list[0].ID != wsID || list[0].Kind != "team" {
		t.Errorf("workspaces = %+v, want only the inviting workspace %s", list, wsID)
	}
}

func signupWithInvitationProof(t *testing.T, h *AuthHandler, email, token string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"full_name": "Invitation reader", "email": email, "password": "longenough1", "invitation_token": token})
	request := httptest.NewRequest("POST", "/api/v1/auth/signup", strings.NewReader(string(body)))
	response := httptest.NewRecorder()
	h.Signup(response, request)
	return response
}
