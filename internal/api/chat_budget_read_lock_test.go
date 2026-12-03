package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// The chat list asks agentRunBlock once per agent and the page asks for every
// agent at once. Its budget read must be a read transaction: a default
// BeginTx takes the write lock, so the list waited behind any writer (and
// behind the other agents' lists) up to the busy timeout.
func TestAgentRunBlockDoesNotWaitForTheWriteLock(t *testing.T) {
	db, user, ws, _, agent := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-6")
	// An adapter readiness has no opinion on, so the budget read is reached
	// (a missing model credential answers before it).
	execOrFatal(t, db, `UPDATE agents SET cli_adapter='SOME_FUTURE_CLI' WHERE id=?`, agent)
	block, err := agentRunBlock(withWorkspaceUser(httptest.NewRequest("GET", "/", nil), user, ws, "OWNER"), db, ws, agent)
	if err != nil || block != "" {
		t.Fatalf("fixture: the agent can run: %q %v", block, err)
	}
	writer, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	defer writer.Rollback()
	if _, err := writer.Exec(`UPDATE agents SET status=status WHERE id=?`, agent); err != nil {
		t.Fatalf("writer holds the lock: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := withWorkspaceUser(httptest.NewRequest("GET", "/", nil).WithContext(ctx), user, ws, "OWNER")
	start := time.Now()
	if _, err = agentRunBlock(req, db, ws, agent); err != nil {
		t.Fatalf("agentRunBlock while a writer holds the lock: %v (after %v)", err, time.Since(start))
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("agentRunBlock waited %v for the write lock", waited)
	}
}

// The run preflight reads the same budgets when a chat opens.
func TestChatRunPreflightDoesNotWaitForTheWriteLock(t *testing.T) {
	db, user, ws, _, agent := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-6")
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('lock-chat',?,?,?,'private')`, ws, agent, user)
	writer, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	defer writer.Rollback()
	if _, err := writer.Exec(`UPDATE agents SET status=status WHERE id=?`, agent); err != nil {
		t.Fatalf("writer holds the lock: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := &Router{db: db, logger: newTestLogger()}
	req := withWorkspaceUser(httptest.NewRequest("GET", "/", nil).WithContext(ctx), user, ws, "OWNER")
	req.SetPathValue("chatId", "lock-chat")
	rr := httptest.NewRecorder()
	start := time.Now()
	r.chatRunPreflight(rr, req)
	waited := time.Since(start)
	var got chatRunPreflightResponse
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
		t.Fatalf("preflight while a writer holds the lock: %d %s (after %v)", rr.Code, rr.Body.String(), waited)
	}
	if waited > time.Second {
		t.Fatalf("preflight waited %v for the write lock", waited)
	}
}
