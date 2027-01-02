package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type listedChatState struct {
	ID              string  `json:"id"`
	PendingAsk      *bool   `json:"pending_ask"`
	PendingApproval *bool   `json:"pending_approval"`
	Running         *bool   `json:"running"`
	InterruptedAt   *string `json:"interrupted_at"`
	Held            *string `json:"held"`
}

func listChatsAs(t *testing.T, db *sql.DB, wsID, userID, role, query string) map[string]listedChatState {
	t.Helper()
	h := NewAgentHandler(db, newTestLogger())
	r := httptest.NewRequest("GET", "/api/v1/agents/agent-st/chats?"+query, nil)
	r.SetPathValue("agentId", "agent-st")
	r = withWorkspaceUser(r, userID, wsID, role)
	rr := httptest.NewRecorder()
	h.ListChats(rr, r)
	if rr.Code != http.StatusOK {
		t.Fatalf("list chats: %d %s", rr.Code, rr.Body.String())
	}
	var rows []listedChatState
	if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode: %v", err)
	}
	out := map[string]listedChatState{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

func chatStateExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// A chat the first-send endpoint created is not listed until its first
// message exists (N5): a failed file or workbook step leaves nothing visible.
func TestListChats_FirstSendChatHiddenUntilMessage(t *testing.T) {
	h, _, userID, wsID, _ := newChatStartFixture(t, nil)
	rr, out := doChatStart(t, h, wsID, chatStartReq{key: "key-hidden-1", send: false})
	if rr.Code != http.StatusCreated {
		t.Fatalf("prepare: %d %s", rr.Code, rr.Body.String())
	}
	chatID, _ := out["chat_id"].(string)
	if _, ok := listChatsAs(t, h.db, wsID, userID, "MANAGER", "")[chatID]; ok {
		t.Fatal("a prepared, never-sent chat is listed")
	}
	if rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-hidden-1", content: "hello", send: true}); rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
		t.Fatalf("send: %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := listChatsAs(t, h.db, wsID, userID, "MANAGER", "")[chatID]; !ok {
		t.Fatal("the chat is not listed after its first message")
	}
}

func TestListChats_LiveStates(t *testing.T) {
	h, _, userID, wsID, _ := newChatStartFixture(t, nil)
	db := h.db
	// An adapter readiness has no opinion on: nothing holds its runs, so
	// running stays what the journal says (TestListChats_HeldRunIsNotRunning
	// covers an agent that cannot run).
	chatStateExec(t, db, `UPDATE agents SET cli_adapter='SOME_FUTURE_CLI' WHERE id='agent-st'`)
	for _, id := range []string{"c-run", "c-int", "c-stop", "c-done", "c-ask", "c-appr", "c-idle"} {
		chatStateExec(t, db, `INSERT INTO chats (id, agent_id, workspace_id, created_by, status, origin) VALUES (?, 'agent-st', ?, ?, 'ACTIVE', 'UI')`, id, wsID, userID)
	}
	run := func(chat, runID string, entries ...[3]string) {
		chatStateExec(t, db, `INSERT INTO chat_run_audits (chat_id, run_id) VALUES (?, ?)`, chat, runID)
		for i, e := range entries {
			chatStateExec(t, db, `INSERT INTO journal_entries (id, workspace_id, agent_id, ts, entry_type, severity, actor_type, summary, payload, trace_id)
				VALUES (?, ?, 'agent-st', ?, ?, 'info', 'system', 's', ?, ?)`,
				runID+"-"+e[0]+"-"+string(rune('a'+i)), wsID, e[1], e[0], e[2], runID)
		}
	}
	run("c-run", "r1", [3]string{"run.started", "2026-12-02T10:00:00.000Z", "{}"})
	run("c-int", "r2", [3]string{"run.started", "2026-12-01T10:00:00.000Z", "{}"},
		[3]string{"run.cancelled", "2026-12-01T10:05:00.000Z", `{"metadata":{"stop_origin":"recovered_absence"}}`})
	run("c-stop", "r3", [3]string{"run.started", "2026-12-01T10:00:00.000Z", "{}"},
		[3]string{"run.cancelled", "2026-12-01T10:05:00.000Z", `{"metadata":{"stop_origin":"agent_stop"}}`})
	// An older run never closed, the latest one completed: not running.
	run("c-done", "r4a", [3]string{"run.started", "2026-11-01T10:00:00.000Z", "{}"})
	run("c-done", "r4b", [3]string{"run.started", "2026-12-01T10:00:00.000Z", "{}"},
		[3]string{"run.completed", "2026-12-01T10:01:00.000Z", "{}"})

	chatStateExec(t, db, `INSERT INTO escalations (id, workspace_id, crew_id, chat_id, from_agent_id, reason, status, type, created_at)
		VALUES ('e-ask', ?, 'crew-st', 'c-ask', 'agent-st', 'Which region?', 'PENDING', 'TEXT', '2026-12-02T09:00:00Z'),
		       ('e-appr', ?, 'crew-st', 'c-appr', 'agent-st', 'Needs a key', 'PENDING', 'CREDENTIAL', '2026-12-02T09:00:00Z'),
		       ('e-done', ?, 'crew-st', 'c-idle', 'agent-st', 'Old', 'RESOLVED', 'TEXT', '2026-12-01T09:00:00Z')`, wsID, wsID, wsID)
	chatStateExec(t, db, `INSERT INTO inbox_items (id, workspace_id, kind, source_id, title, target_role, state)
		VALUES ('i-ask', ?, 'escalation', 'e-ask', 'Q', NULL, 'unread'),
		       ('i-appr', ?, 'escalation', 'e-appr', 'A', 'MANAGER', 'unread'),
		       ('i-done', ?, 'escalation', 'e-done', 'Old', NULL, 'resolved')`, wsID, wsID, wsID)

	got := listChatsAs(t, db, wsID, userID, "MANAGER", "states=1")
	is := func(p *bool) bool { return p != nil && *p }
	check := func(id string, ask, appr, running bool, interrupted string) {
		t.Helper()
		s, ok := got[id]
		if !ok {
			t.Fatalf("%s not listed", id)
		}
		if s.PendingAsk == nil || s.PendingApproval == nil || s.Running == nil {
			t.Fatalf("%s: states missing with ?states=1: %+v", id, s)
		}
		at := ""
		if s.InterruptedAt != nil {
			at = *s.InterruptedAt
		}
		if is(s.PendingAsk) != ask || is(s.PendingApproval) != appr || is(s.Running) != running || at != interrupted {
			t.Errorf("%s = ask %v approval %v running %v interrupted %q; want %v %v %v %q", id,
				is(s.PendingAsk), is(s.PendingApproval), is(s.Running), at, ask, appr, running, interrupted)
		}
	}
	check("c-run", false, false, true, "")
	check("c-int", false, false, false, "2026-12-01T10:05:00.000Z")
	check("c-stop", false, false, false, "")
	check("c-done", false, false, false, "")
	check("c-ask", true, false, false, "")
	check("c-appr", false, true, false, "")
	check("c-idle", false, false, false, "")

	// The approval is addressed to managers: a member is not who it waits for.
	member := listChatsAs(t, db, wsID, userID, "MEMBER", "states=1")
	if s := member["c-appr"]; is(s.PendingApproval) {
		t.Error("a member is told an approval addressed to managers waits for them")
	}
	if s := member["c-ask"]; !is(s.PendingAsk) {
		t.Error("an untargeted question is not shown to a member who can read the chat")
	}

	// Without the flag the fields are absent: absent means "not asked".
	plain := listChatsAs(t, db, wsID, userID, "MANAGER", "")
	if s := plain["c-run"]; s.Running != nil || s.PendingAsk != nil {
		t.Errorf("states sent without ?states=1: %+v", s)
	}
}

func TestChatStartRetention_ExpiresKeysAndRemovesAbandonedChats(t *testing.T) {
	h, _, userID, wsID, _ := newChatStartFixture(t, nil)
	db := h.db
	// Sent: the key goes, the chat stays.
	if rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-ret-sent", content: "hi", send: true}); rr.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", rr.Code, rr.Body.String())
	}
	// Abandoned: prepared, never sent.
	_, out := doChatStart(t, h, wsID, chatStartReq{key: "key-ret-gone", send: false})
	gone, _ := out["chat_id"].(string)
	// Fresh and abandoned: still within the retention window, kept.
	_, out = doChatStart(t, h, wsID, chatStartReq{key: "key-ret-fresh", send: false})
	fresh, _ := out["chat_id"].(string)
	chatStateExec(t, db, `UPDATE chat_start_requests SET created_at = '2026-01-01T00:00:00.000Z' WHERE client_request_id IN ('key-ret-sent','key-ret-gone')`)

	root := t.TempDir()
	dir := filepath.Join(root, "crew-st", "scout", "attachments", gone)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	expired, abandoned, err := expireChatStartRequests(t.Context(), db, newTestLogger(), root, chatStartKeyRetention, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if expired != 1 || abandoned != 1 {
		t.Fatalf("expired %d abandoned %d, want 1 and 1", expired, abandoned)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE user_id = ?`, userID); n != 1 {
		t.Errorf("%d keys left, want only the fresh one", n)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE id = ?`, gone); n != 0 {
		t.Error("the abandoned chat survived")
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE id = ?`, fresh); n != 1 {
		t.Error("a chat within the retention window was removed")
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE agent_id = 'agent-st' AND id NOT IN (?, ?)`, gone, fresh); n != 1 {
		t.Error("the sent chat did not stay")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the abandoned chat's files were not removed: %v", err)
	}
}

// A session whose run started while the agent has no model credential is
// held, not running, and so is a session whose message waits for one (B9).
func TestListChats_HeldRunIsNotRunning(t *testing.T) {
	h, _, userID, wsID, _ := newChatStartFixture(t, nil)
	db := h.db
	chatStateExec(t, db, `UPDATE agents SET cli_adapter='CLAUDE_CODE', llm_provider='ANTHROPIC', llm_model='claude-sonnet-4-5' WHERE id='agent-st'`)
	for _, id := range []string{"c-held", "c-wait", "c-idle"} {
		chatStateExec(t, db, `INSERT INTO chats (id, agent_id, workspace_id, created_by, status, origin) VALUES (?, 'agent-st', ?, ?, 'ACTIVE', 'UI')`, id, wsID, userID)
	}
	chatStateExec(t, db, `INSERT INTO chat_run_audits (chat_id, run_id) VALUES ('c-held', 'r-held')`)
	chatStateExec(t, db, `INSERT INTO journal_entries (id, workspace_id, agent_id, ts, entry_type, severity, actor_type, summary, payload, trace_id)
		VALUES ('r-held-start', ?, 'agent-st', '2026-12-03T10:00:00.000Z', 'run.started', 'info', 'system', 's', '{}', 'r-held')`, wsID)
	chatStateExec(t, db, `INSERT INTO chat_credential_waits (chat_id, message_id, user_id, agent_id, provider, state, created_at, updated_at, authority)
		VALUES ('c-wait', 'm-1', ?, 'agent-st', 'ANTHROPIC', 'waiting', '2026-12-03T10:00:00Z', '2026-12-03T10:00:00Z', '')`, userID)
	// It waits for a run place, not for a model login.
	chatStateExec(t, db, `INSERT INTO chat_credential_waits (chat_id, message_id, user_id, agent_id, provider, state, created_at, updated_at, authority, reason)
		VALUES ('c-idle', 'm-2', ?, 'agent-st', '', 'waiting', '2026-12-03T10:00:00Z', '2026-12-03T10:00:00Z', '', 'place')`, userID)

	got := listChatsAs(t, db, wsID, userID, "MANAGER", "states=1")
	for _, id := range []string{"c-held", "c-wait"} {
		s := got[id]
		if s.Running == nil || *s.Running || s.Held == nil || *s.Held != "missing_credential" {
			t.Fatalf("%s: running %v held %v", id, s.Running, s.Held)
		}
	}
	if s := got["c-idle"]; s.Held != nil || s.Running == nil || *s.Running {
		t.Fatalf("idle session: running %v held %v", s.Running, s.Held)
	}
}
