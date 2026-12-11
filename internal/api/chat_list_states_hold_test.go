package api

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

// The agent's run block (credentials plus budgets) only changes a running
// session, so a page with no running chat must not read it: the chat page
// reloads every agent's list several times per chat turn.
func TestHoldChatStatesSkipsRunBlockWithoutRunningChat(t *testing.T) {
	db, user, ws, _, agent := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-6")
	// Reach the budget read, then make it fail: any call to agentRunBlock
	// now logs the advisory WARN.
	execOrFatal(t, db, `UPDATE agents SET cli_adapter='SOME_FUTURE_CLI' WHERE id=?`, agent)
	execOrFatal(t, db, `DROP TABLE budget_limits`)
	var logs bytes.Buffer
	h := &AgentHandler{db: db, logger: slog.New(slog.NewTextHandler(&logs, nil))}
	req := withWorkspaceUser(httptest.NewRequest("GET", "/", nil), user, ws, "OWNER")

	states := map[string]*chatLiveState{"idle-1": {PendingAsk: true}}
	if err := h.holdChatStates(req, ws, agent, []string{"idle-1", "idle-2"}, states); err != nil {
		t.Fatalf("holdChatStates: %v", err)
	}
	if strings.Contains(logs.String(), "cannot tell whether the agent can run") {
		t.Fatalf("agentRunBlock ran for a page with no running chat: %s", logs.String())
	}
	if s := states["idle-1"]; s.Held != "" || s.Running {
		t.Fatalf("idle chat changed: %+v", s)
	}

	// A running chat still asks, so the failure is logged as before.
	states["run-1"] = &chatLiveState{Running: true}
	if err := h.holdChatStates(req, ws, agent, []string{"idle-1", "run-1"}, states); err != nil {
		t.Fatalf("holdChatStates: %v", err)
	}
	if !strings.Contains(logs.String(), "cannot tell whether the agent can run") {
		t.Fatalf("agentRunBlock did not run for a running chat")
	}
}

// A running chat of an agent that cannot run is still held.
func TestHoldChatStatesHoldsRunningChatOfBlockedAgent(t *testing.T) {
	db, user, ws, _, agent := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-6")
	req := withWorkspaceUser(httptest.NewRequest("GET", "/", nil), user, ws, "OWNER")
	block, err := agentRunBlock(req, db, ws, agent)
	if err != nil || block != chatRunHeldMissingCredential {
		t.Fatalf("fixture: the agent has no model credential: %q %v", block, err)
	}
	h := &AgentHandler{db: db, logger: newTestLogger()}
	states := map[string]*chatLiveState{"run-1": {Running: true}, "idle-1": {}}
	if err := h.holdChatStates(req, ws, agent, []string{"run-1", "idle-1"}, states); err != nil {
		t.Fatalf("holdChatStates: %v", err)
	}
	if s := states["run-1"]; s.Running || s.Held != chatRunHeldMissingCredential {
		t.Fatalf("running chat not held: %+v", s)
	}
	if s := states["idle-1"]; s.Running || s.Held != "" {
		t.Fatalf("idle chat changed: %+v", s)
	}
}
