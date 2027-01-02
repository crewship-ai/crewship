package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/journal"
)

// oneConnection leaves the pool a single connection, so any statement issued
// while a result set is still open cannot proceed. The returned context ends
// that wait; finished fails the test if it had to.
func oneConnection(t *testing.T, db *sql.DB) (ctx context.Context, finished func()) {
	t.Helper()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx, func() {
		t.Helper()
		if ctx.Err() != nil {
			t.Fatal("waited for a second connection while holding the first")
		}
	}
}

func wantCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Errorf("got %d, want %d: %s", n, want, query)
	}
}

func TestInternalListCredentials_RecordsUseAfterTheCursorCloses(t *testing.T) {
	h, db, userID, wsID := covICRig(t)
	for _, id := range []string{"cursor-cred-1", "cursor-cred-2"} {
		enc, err := encryption.Encrypt("sk-" + id)
		if err != nil {
			t.Fatal(err)
		}
		covICSeedAICred(t, db, wsID, userID, id, enc, nil)
	}
	covICSeedAICred(t, db, wsID, userID, "cursor-cred-bad", "not-decryptable", nil)
	ctx, finished := oneConnection(t, db)
	req := httptest.NewRequest(http.MethodGet, "/x?include_values=true&workspace_id="+wsID, nil).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:9999"
	rr := httptest.NewRecorder()
	h.ListCredentials(rr, req)
	finished()
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "sk-cursor-cred-1") || !strings.Contains(rr.Body.String(), "sk-cursor-cred-2") {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	wantCount(t, db, 2, `SELECT COUNT(*) FROM credentials WHERE id LIKE 'cursor-cred-%' AND last_used_at IS NOT NULL`)
	wantCount(t, db, 0, `SELECT COUNT(*) FROM credentials WHERE id = 'cursor-cred-bad' AND last_used_at IS NOT NULL`)
}

func TestGetMyCards_AuditsAfterTheCursorCloses(t *testing.T) {
	r := peerTestSetup(t)
	r.seedCard(t, r.userID, "self profile")
	ctx, finished := oneConnection(t, r.db)
	req := r.req(t, http.MethodGet, "", nil)
	ctx = context.WithValue(ctx, ctxWorkspaceID, r.wsID)
	ctx = context.WithValue(ctx, ctxUser, &AuthUser{ID: r.userID})
	rr := httptest.NewRecorder()
	r.privacy.GetMyCards(rr, req.WithContext(ctx))
	finished()
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "self profile") {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	wantCount(t, r.db, 1, `SELECT COUNT(*) FROM peer_card_audit WHERE action = 'read' AND target_user_id = ?`, r.userID)
}

func TestListAllCrewIntegrations_MigratesAfterTheCursorCloses(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	for _, id := range []string{"cursor-crew-1", "cursor-crew-2"} {
		seedCrewRow(t, db, id, wsID, id, id)
		execOrFatal(t, db, `UPDATE crews SET mcp_config_json = ? WHERE id = ?`,
			`{"mcpServers":{"slack":{"command":"npx","args":["slack"]}}}`, id)
	}
	ctx, finished := oneConnection(t, db)
	req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx)
	rr := httptest.NewRecorder()
	NewIntegrationHandler(db, newTestLogger()).ListAllCrewIntegrations(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
	finished()
	if rr.Code != http.StatusOK || strings.Count(rr.Body.String(), `"name":"slack"`) != 2 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	wantCount(t, db, 0, `SELECT COUNT(*) FROM crews WHERE mcp_config_json IS NOT NULL`)
}

func TestAutoAssignCredentials_InsertsAfterTheCursorCloses(t *testing.T) {
	setTestEncryptionKey(t)
	r := newPersonaTestRig(t)
	// Two logins: a metered key next to a login is left out (#5991), and
	// this test is about inserting more than one row after the cursor.
	covPSTSeedAnthropicCred(t, r, "c-key", "CLAUDE_CODE_OAUTH_TOKEN", "AI_CLI_TOKEN", "oauth-x")
	covPSTSeedAnthropicCred(t, r, "c-oauth", "ANTHROPIC_OAUTH", "AI_CLI_TOKEN", "oauth-y")
	emitter := &covPSTRecordingEmitter{}
	ctx, finished := oneConnection(t, r.h.db)
	autoAssignCredentials(ctx, r.h.db, r.h.logger, emitter, r.wsID, r.agentID, "2026-06-04T00:00:00Z")
	finished()
	if n := emitter.typeCount(journal.EntryCredentialAutoAssignFailed); n != 0 {
		t.Errorf("recorded %d failures", n)
	}
	wantCount(t, r.h.db, 2, `SELECT COUNT(*) FROM agent_credentials WHERE agent_id = ?`, r.agentID)
}
