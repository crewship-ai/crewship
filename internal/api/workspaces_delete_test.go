package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

// Tests for DELETE /api/v1/workspaces/{id} (#866.2).
//
// This is a destructive, irreversible-feeling action (soft-delete with
// cascade), so the guards are the contract: OWNER-only, type-the-slug
// confirmation, and a refusal to delete the caller's only workspace.
// RED-first — these pin every guard before the cascade is trusted.

func deleteRig(t *testing.T) (*WorkspaceHandler, string, string) {
	t.Helper()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID) // user is OWNER, slug "test"
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewWorkspaceHandler(db, logger)
	return h, userID, wsID
}

func deleteReq(t *testing.T, userID, wsID, role, confirmSlug string) *http.Request {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"confirm_slug": confirmSlug})
	req := httptest.NewRequest("DELETE", "/api/v1/workspaces/"+wsID, bytes.NewReader(body))
	return withWorkspaceUser(req, userID, wsID, role)
}

// Guard 1: only OWNER may delete. A workspace ADMIN (who clears the
// route-level roleManage gate) must still be refused inside the handler.
func TestWorkspaceDelete_NonOwner_Forbidden(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, wsID, "ADMIN", "test"))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	// Workspace must be untouched.
	var deletedAt sql.NullString
	if err := h.db.QueryRow("SELECT deleted_at FROM workspaces WHERE id = ?", wsID).Scan(&deletedAt); err != nil {
		t.Fatalf("query: %v", err)
	}
	if deletedAt.Valid {
		t.Fatalf("workspace was soft-deleted despite 403")
	}
}

// The error paths emit RFC 7807 problem+json (#890): the correct
// Content-Type plus the full {type,title,status,detail,instance} object —
// not the legacy {error} shape or a bare application/json.
func TestWorkspaceDelete_ErrorIsProblemJSON(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	rr := httptest.NewRecorder()
	// Non-owner → 403, a representative error path.
	h.Delete(rr, deleteReq(t, userID, wsID, "ADMIN", "test"))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}
	var prob struct {
		Type     string `json:"type"`
		Title    string `json:"title"`
		Status   int    `json:"status"`
		Detail   string `json:"detail"`
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &prob); err != nil {
		t.Fatalf("unmarshal problem: %v", err)
	}
	if prob.Status != http.StatusForbidden || prob.Detail == "" || prob.Title == "" || prob.Type == "" {
		t.Errorf("problem body incomplete: %+v", prob)
	}
}

// Guard 2: the typed slug must match. A wrong slug is a 400, no delete.
func TestWorkspaceDelete_WrongSlug_BadRequest(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	// Give the OWNER a second workspace so the last-workspace guard
	// doesn't mask the slug check.
	seedOtherWorkspace(t, h, "ws-other", "other", userID)

	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, wsID, "OWNER", "wrong-slug"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}
	var deletedAt sql.NullString
	_ = h.db.QueryRow("SELECT deleted_at FROM workspaces WHERE id = ?", wsID).Scan(&deletedAt)
	if deletedAt.Valid {
		t.Fatalf("workspace was soft-deleted despite slug mismatch")
	}
}

// Guard 3: refuse deleting the caller's only workspace.
func TestWorkspaceDelete_OnlyWorkspace_Conflict(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, wsID, "OWNER", "test"))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	var deletedAt sql.NullString
	_ = h.db.QueryRow("SELECT deleted_at FROM workspaces WHERE id = ?", wsID).Scan(&deletedAt)
	if deletedAt.Valid {
		t.Fatalf("only workspace was soft-deleted")
	}
}

// Happy path: OWNER + correct slug + a second workspace exists → the
// workspace and its crews/agents are soft-deleted and membership rows
// removed.
func TestWorkspaceDelete_Success_CascadeSoftDelete(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	seedOtherWorkspace(t, h, "ws-other", "other", userID)
	seedCrew(t, h.db, "c1", wsID, "Crew 1", "c1")
	seedAgent(t, h.db, "a1", wsID, "c1", "Agent 1", "a1")
	mustExec(t, h.db, `INSERT INTO artifact_addresses(name,workspace_id,created_at) VALUES('its-name',?,'2026-01-01T00:00:00Z'),('other-name','ws-other','2026-01-01T00:00:00Z')`, wsID)

	for ws, id := range map[string]string{wsID: "own", "ws-other": "other"} {
		mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,'App',?,'{}')`, id+"-app", ws, id+"-app", userID)
		mustExec(t, h.db, `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,token_hash,ttl_days,expires_at,created_at,link_issued_at) VALUES(?,?,?,'C','c@example.com',?,30,'2099-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, id, ws, id+"-app", id)
	}

	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, wsID, "OWNER", "test"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var linked string
	if err := h.db.QueryRow("SELECT group_concat(id) FROM artifact_client_recipients WHERE revoked_at IS NULL OR token_hash IS NOT NULL").Scan(&linked); err != nil || linked != "other" {
		t.Fatalf("client links left: %q %v", linked, err)
	}

	// Workspace soft-deleted.
	var wsDel sql.NullString
	if err := h.db.QueryRow("SELECT deleted_at FROM workspaces WHERE id = ?", wsID).Scan(&wsDel); err != nil {
		t.Fatalf("query ws: %v", err)
	}
	if !wsDel.Valid {
		t.Fatalf("workspace deleted_at not set")
	}
	// Crew soft-deleted.
	var crewDel sql.NullString
	if err := h.db.QueryRow("SELECT deleted_at FROM crews WHERE id = ?", "c1").Scan(&crewDel); err != nil {
		t.Fatalf("query crew: %v", err)
	}
	if !crewDel.Valid {
		t.Fatalf("crew deleted_at not set")
	}
	// Agent soft-deleted.
	var agentDel sql.NullString
	if err := h.db.QueryRow("SELECT deleted_at FROM agents WHERE id = ?", "a1").Scan(&agentDel); err != nil {
		t.Fatalf("query agent: %v", err)
	}
	if !agentDel.Valid {
		t.Fatalf("agent deleted_at not set")
	}
	// Membership rows removed.
	var memberCount int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM workspace_members WHERE workspace_id = ?", wsID).Scan(&memberCount); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if memberCount != 0 {
		t.Fatalf("workspace_members not removed: %d rows", memberCount)
	}

	// Its short addresses are free again; those of others stay.
	var names string
	if err := h.db.QueryRow("SELECT group_concat(name) FROM artifact_addresses").Scan(&names); err != nil || names != "other-name" {
		t.Fatalf("addresses left: %q %v", names, err)
	}

	// Deleted workspace must no longer surface in the owner's List.
	listReq := httptest.NewRequest("GET", "/api/v1/workspaces", nil)
	listReq = listReq.WithContext(withUser(listReq.Context(), &AuthUser{ID: userID}))
	lr := httptest.NewRecorder()
	h.List(lr, listReq)
	if lr.Code != http.StatusOK {
		t.Fatalf("list status = %d", lr.Code)
	}
	var rows []workspaceResponse
	if err := json.Unmarshal(lr.Body.Bytes(), &rows); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	for _, row := range rows {
		if row.ID == wsID {
			t.Fatalf("deleted workspace still in List")
		}
	}
}

// A workspace id with no live row is a 404 (guards run before cascade).
func TestWorkspaceDelete_Missing_NotFound(t *testing.T) {
	h, userID, _ := deleteRig(t)
	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, "no-such-ws", "OWNER", "whatever"))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// SetHub wires the realtime hub used to broadcast workspace.deleted /
// crew.deleted after a successful cascade (#881).
func TestWorkspaceDelete_SetHub_AssignsHub(t *testing.T) {
	h, _, _ := deleteRig(t)
	if h.hub != nil {
		t.Fatal("hub should be nil pre-SetHub")
	}
	hub := ws.NewHub(slog.New(slog.NewTextHandler(os.Stderr, nil)), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	h.SetHub(hub)
	if h.hub != hub {
		t.Fatalf("hub = %p, want %p", h.hub, hub)
	}
}

// With a hub attached, a successful delete runs the broadcast path
// (crew.deleted per crew + workspace.deleted) without blocking — the
// hub's broadcast channel is buffered, so no Run() loop is required for
// the handler to complete. Guards against a regression that would
// deadlock the request on a realtime send.
func TestWorkspaceDelete_WithHub_BroadcastsAndSucceeds(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	hub := ws.NewHub(slog.New(slog.NewTextHandler(os.Stderr, nil)), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	h.SetHub(hub)
	seedOtherWorkspace(t, h, "ws-other", "other", userID)
	seedCrew(t, h.db, "c1", wsID, "Crew 1", "c1")

	done := make(chan int, 1)
	go func() {
		rr := httptest.NewRecorder()
		h.Delete(rr, deleteReq(t, userID, wsID, "OWNER", "test"))
		done <- rr.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delete handler blocked on broadcast (hub send deadlock)")
	}

	var del sql.NullString
	if err := h.db.QueryRow("SELECT deleted_at FROM workspaces WHERE id = ?", wsID).Scan(&del); err != nil {
		t.Fatalf("query: %v", err)
	}
	if !del.Valid {
		t.Fatalf("workspace not soft-deleted")
	}
}

// A grant written without an id (a template deploy before the fix, or a
// restore of a backup taken then) used to make the revoke in the delete
// cascade fail, so the workspace answered 500 and could not be deleted. The
// id is now filled on insert and the delete revokes the grant.
func TestWorkspaceDelete_RevokesAGrantWrittenWithoutAnID(t *testing.T) {
	h, userID, wsID := deleteRig(t)
	seedOtherWorkspace(t, h, "ws-other", "other", userID)
	seedCrew(t, h.db, "c1", wsID, "Crew 1", "c1")
	seedAgent(t, h.db, "a1", wsID, "c1", "Agent 1", "a1")
	if _, err := h.db.Exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by)
		VALUES ('k1', ?, 'K1', 'enc', ?)`, wsID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO agent_credentials (agent_id, credential_id, env_var_name)
		VALUES ('a1', 'k1', 'K1')`); err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	h.Delete(rr, deleteReq(t, userID, wsID, "OWNER", "test"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var left int
	if err := h.db.QueryRow(`SELECT count(*) FROM agent_credentials WHERE agent_id = 'a1'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("grants left = %d, %v", left, err)
	}
}
