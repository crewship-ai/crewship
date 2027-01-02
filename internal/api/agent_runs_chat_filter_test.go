package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The chat Files panel lists "Runs in this chat" with
// GET /agents/{id}/runs?chat_id=. The filter keeps one chat's runs, and a chat
// the caller may not read (or one of another agent) answers 404 like a chat
// that does not exist.
func TestListRuns_ChatFilter(t *testing.T) {
	db := setupTestDB(t)
	wsID := covACHSeed(t, db)
	seedAgentRow(t, db, "chatf-other-ag", wsID, "covach-crew", "B", "chatf-b", "AGENT")
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES ('chatf-member', 'm@example.com', 'Member')`)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('chatf-m2', ?, 'chatf-member', 'MEMBER')`, wsID)
	execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,mode,status,created_by,visibility,origin) VALUES
		('chatf-mine','covach-ag',?,'CHAT','ACTIVE','test-user-id','private','UI'),
		('chatf-else','covach-ag',?,'CHAT','ACTIVE','test-user-id','private','UI'),
		('chatf-b','chatf-other-ag',?,'CHAT','ACTIVE','test-user-id','private','UI')`, wsID, wsID, wsID)
	for i, run := range []struct{ id, chat string }{{"chatf-run-1", "chatf-mine"}, {"chatf-run-2", "chatf-mine"}, {"chatf-run-3", "chatf-else"}} {
		execOrFatal(t, db, `INSERT INTO journal_entries
			(id, workspace_id, agent_id, ts, entry_type, severity, actor_type, actor_id,
			 summary, payload, refs, trace_id, span_id, expires_at, priority)
			VALUES (?, ?, 'covach-ag', strftime('%Y-%m-%dT%H:%M:%fZ','now', ?), 'run.started', 'info', 'user', 'test-user-id',
			        'run started', json_object('trigger_type','USER','chat_id',?), '{}', ?, NULL, NULL, 'normal')`,
			"chatf-je-"+run.id, wsID, []string{"-3 minutes", "-2 minutes", "-1 minutes"}[i], run.chat, run.id)
	}

	h := NewAgentHandler(db, newTestLogger())
	call := func(userID, role, agentID, chatID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v1/agents/"+agentID+"/runs?chat_id="+chatID, nil)
		req.SetPathValue("agentId", agentID)
		ctx := withUser(req.Context(), &AuthUser{ID: userID})
		req = req.WithContext(withWorkspace(ctx, wsID, role))
		rr := httptest.NewRecorder()
		h.ListRuns(rr, req)
		return rr
	}

	rr := call("test-user-id", "OWNER", "covach-ag", "chatf-mine")
	if rr.Code != http.StatusOK {
		t.Fatalf("own chat: status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var runs []runResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &runs); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(runs) != 2 || runs[0].ID != "chatf-run-2" || runs[1].ID != "chatf-run-1" {
		t.Fatalf("chat filter = %+v, want chatf-run-2, chatf-run-1", runs)
	}
	for _, r := range runs {
		if r.ChatID == nil || *r.ChatID != "chatf-mine" {
			t.Errorf("run %s chat_id = %v, want chatf-mine", r.ID, r.ChatID)
		}
	}

	// A member outside the chat's audience learns nothing about it.
	if rr := call("chatf-member", "MEMBER", "covach-ag", "chatf-mine"); rr.Code != http.StatusNotFound {
		t.Fatalf("outside the audience: status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
	// Another agent's chat is not this agent's, even for the owner.
	if rr := call("test-user-id", "OWNER", "covach-ag", "chatf-b"); rr.Code != http.StatusNotFound {
		t.Fatalf("another agent's chat: status = %d, want 404", rr.Code)
	}
	// A chat that does not exist.
	if rr := call("test-user-id", "OWNER", "covach-ag", "chatf-none"); rr.Code != http.StatusNotFound {
		t.Fatalf("missing chat: status = %d, want 404", rr.Code)
	}
}
