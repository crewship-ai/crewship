package api

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// A chat the pass must refuse (here: a newer key for it) is marked skipped and
// read after the rest, so it cannot pin the batch window and keep every
// other abandoned chat from being cleaned.
func TestChatStartRetention_RefusedChatDoesNotPinTheWindow(t *testing.T) {
	h, _, _, wsID, _ := newChatStartFixture(t, nil)
	db := h.db
	prev := chatStartRetentionBatch
	chatStartRetentionBatch = 1
	t.Cleanup(func() { chatStartRetentionBatch = prev })

	_, out := doChatStart(t, h, wsID, chatStartReq{key: "key-ret-refused", send: false})
	refused, _ := out["chat_id"].(string)
	_, out = doChatStart(t, h, wsID, chatStartReq{key: "key-ret-later", send: false})
	later, _ := out["chat_id"].(string)
	chatStateExec(t, db, `UPDATE chat_start_requests SET created_at = '2026-01-01T00:00:00.000Z' WHERE client_request_id = 'key-ret-refused'`)
	chatStateExec(t, db, `UPDATE chat_start_requests SET created_at = '2026-01-02T00:00:00.000Z' WHERE client_request_id = 'key-ret-later'`)
	// A second, fresh key for the first chat: deleteAbandonedStartChat
	// re-checks under the lock and refuses it.
	chatStateExec(t, db, `INSERT INTO chat_start_requests (workspace_id, user_id, client_request_id, agent_id, chat_id, created_at)
		SELECT workspace_id, user_id, 'key-ret-refused-2', agent_id, chat_id, strftime('%Y-%m-%dT%H:%M:%fZ','now') FROM chat_start_requests WHERE client_request_id = 'key-ret-refused'`)

	for pass := 1; pass <= 2; pass++ {
		if _, _, err := expireChatStartRequests(t.Context(), db, newTestLogger(), t.TempDir(), chatStartKeyRetention, time.Now()); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE id = ?`, later); n != 0 {
		t.Fatal("the second abandoned chat was never reached: the refused one pinned the window")
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE id = ?`, refused); n != 1 {
		t.Fatal("the refused chat was removed")
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE chat_id = ? AND retention_skipped_at IS NOT NULL`, refused); n == 0 {
		t.Fatal("the refused chat was not marked skipped")
	}
}

func TestChatStartRetention_KeepsAcceptedAndUnprojectedKeys(t *testing.T) {
	h, _, userID, wsID, _ := newChatStartFixture(t, nil)
	db := h.db
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour

	_, sent := doChatStart(t, h, wsID, chatStartReq{key: "retained-first-send", content: "hi", send: true})
	_, pending := doChatStart(t, h, wsID, chatStartReq{key: "unprojected-send", send: false})
	sentID, _ := sent["chat_id"].(string)
	pendingID, _ := pending["chat_id"].(string)
	if sentID == "" || pendingID == "" {
		t.Fatalf("seed first-send keys: %+v %+v", sent, pending)
	}
	setAge := func(id string, age time.Duration) {
		t.Helper()
		chatStateExec(t, db, `UPDATE chat_start_requests SET created_at = ? WHERE chat_id = ?`,
			now.Add(-age).Format("2006-01-02T15:04:05.000Z"), id)
	}
	setAge(sentID, 8*day)
	setAge(pendingID, 31*day)
	queue := chatqueue.NewStore(db)
	if _, _, err := queue.EnqueueItem(t.Context(), chatqueue.NewItem{
		ChatID: pendingID, UserID: userID, Content: "accepted before projection", ClientMessageID: "first",
	}); err != nil {
		t.Fatal(err)
	}
	sweep := func(wantExpired int) {
		t.Helper()
		expired, abandoned, err := expireChatStartRequests(t.Context(), db, newTestLogger(), t.TempDir(), chatStartKeyRetention, now)
		if err != nil || expired != wantExpired || abandoned != 0 {
			t.Fatalf("expired=%d abandoned=%d err=%v, want expired=%d", expired, abandoned, err, wantExpired)
		}
	}
	sweep(0)
	setAge(sentID, 31*day)
	sweep(1)
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE chat_id = ?`, pendingID); n != 1 {
		t.Fatal("first-send mapping was lost before the queued send was projected")
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ?`, pendingID); n != 1 {
		t.Fatal("unprojected accepted message was deleted")
	}
}
