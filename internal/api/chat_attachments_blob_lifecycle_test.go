package api

import (
	"os"
	"testing"
	"time"
)

// seedRawBlobChatRow records a chat attachment row naming content in the blob
// tree, writing the blob, with the given state and age.
func seedRawBlobChatRow(t *testing.T, h *ProxyHandler, ws, chat, id, content, state, createdAt string) string {
	t.Helper()
	sha, key, err := storeAttachmentBlob(h.storagePath, ws, []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO attachments
		(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, storage, created_at)
		VALUES (?, ?, 'chat', ?, ?, 'text/plain', ?, ?, ?, ?, 'blob', ?)`,
		id, ws, chat, id+".txt", len(content), sha, key, state, createdAt); err != nil {
		t.Fatal(err)
	}
	return sha
}

func blobPresent(h *ProxyHandler, ws, sha string) bool {
	_, err := os.Stat(blobPathFor(h.storagePath, ws, sha))
	return err == nil
}

// A blob chat row is a reference like any content-addressed row: while one
// names a digest, the blob stays. An output chat row is not: its bytes are in
// the agent's tree, so it never pins a blob.
func TestAttachmentRefcount_BlobChatRowsCount(t *testing.T) {
	h, store, _, wsID, _, chatID := newChatAttachmentFixture(t)
	sha := seedRawBlobChatRow(t, h, wsID, chatID, "att-ref", "shared", attachmentStateStored, "2026-12-08T00:00:00Z")
	if free, err := attachmentBlobIsUnreferenced(t.Context(), h.db, wsID, sha); err != nil || free {
		t.Fatalf("a blob chat row does not pin its blob (free=%v err=%v)", free, err)
	}
	// The storage column decides, not the key: a blob row whose storage_key
	// drifted (a hand edit, an old restore) still pins its blob.
	if _, err := h.db.Exec(`UPDATE attachments SET storage_key = 'drifted/key' WHERE id = 'att-ref'`); err != nil {
		t.Fatal(err)
	}
	if free, err := attachmentBlobIsUnreferenced(t.Context(), h.db, wsID, sha); err != nil || free {
		t.Fatalf("a blob chat row with a drifted key does not pin its blob (free=%v err=%v)", free, err)
	}
	if _, err := h.db.Exec(`DELETE FROM attachments WHERE id = 'att-ref'`); err != nil {
		t.Fatal(err)
	}
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-out", "o.txt", "shared")
	if free, err := attachmentBlobIsUnreferenced(t.Context(), h.db, wsID, sha); err != nil || !free {
		t.Fatalf("an output chat row pins a blob (free=%v err=%v)", free, err)
	}
}

// The unpublished-row collector removes a stale pending blob row, and the
// blob only when no other row names it.
func TestReclaimUnpublishedChatAttachments_BlobRows(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	other := seedSecondChatForAttachment(t, h, wsID, userID, agentID)
	old := "2026-01-01T00:00:00Z"
	shared := seedRawBlobChatRow(t, h, wsID, chatID, "att-pend-shared", "shared bytes", attachmentStatePending, old)
	seedRawBlobChatRow(t, h, wsID, other, "att-live", "shared bytes", attachmentStateStored, old)
	alone := seedRawBlobChatRow(t, h, wsID, chatID, "att-pend-alone", "alone bytes", attachmentStatePending, old)
	fresh := seedRawBlobChatRow(t, h, wsID, chatID, "att-pend-fresh", "fresh bytes", attachmentStatePending,
		time.Now().UTC().Format(time.RFC3339))

	if n := reclaimUnpublishedChatAttachments(t.Context(), h.db, newTestLogger(), h.storagePath, time.Hour); n != 2 {
		t.Fatalf("reclaimed %d, want 2", n)
	}
	var left []string
	rows, err := h.db.Query(`SELECT id FROM attachments ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if len(left) != 2 || left[0] != "att-live" || left[1] != "att-pend-fresh" {
		t.Fatalf("rows left %v, want [att-live att-pend-fresh]", left)
	}
	if !blobPresent(h, wsID, shared) {
		t.Error("the collector removed a blob a stored row still names")
	}
	if blobPresent(h, wsID, alone) {
		t.Error("the collector left an unreferenced blob")
	}
	if !blobPresent(h, wsID, fresh) {
		t.Error("the collector removed a blob inside the grace period")
	}
	if got := store.deletedPaths(); len(got) != 0 {
		t.Errorf("the collector called the IPC delete for blob rows: %v", got)
	}
}

// Deleting a chat reclaims the blobs only its own rows named; a blob another
// chat still names stays.
func TestDeleteChat_ReclaimsBlobAttachments(t *testing.T) {
	h, userID, wsID := covAUHandler(t)
	h.storagePath = t.TempDir()
	seedChatForDelete(t, h, wsID, "agent-dcb", "chat-dcb-1", userID)
	seedChatForDelete(t, h, wsID, "agent-dcb", "chat-dcb-2", userID)
	p := &ProxyHandler{db: h.db, storagePath: h.storagePath}
	only := seedRawBlobChatRow(t, p, wsID, "chat-dcb-1", "att-only", "only this chat", attachmentStateStored, "2026-12-08T00:00:00Z")
	shared := seedRawBlobChatRow(t, p, wsID, "chat-dcb-1", "att-shared-1", "both chats", attachmentStateStored, "2026-12-08T00:00:00Z")
	seedRawBlobChatRow(t, p, wsID, "chat-dcb-2", "att-shared-2", "both chats", attachmentStateStored, "2026-12-08T00:00:00Z")

	if rr := deleteChatReq(t, h, userID, wsID, "MEMBER", "agent-dcb", "chat-dcb-1"); rr.Code != 204 {
		t.Fatalf("delete chat: %d %s", rr.Code, rr.Body.String())
	}
	if blobPresent(p, wsID, only) {
		t.Error("the chat's own blob survived the chat")
	}
	if !blobPresent(p, wsID, shared) {
		t.Error("deleting one chat removed a blob another chat names")
	}
}

// The retention pass that removes an abandoned first-send chat reclaims its
// blob attachments too.
func TestChatStartRetention_ReclaimsBlobAttachments(t *testing.T) {
	h, _, _, wsID, _ := newChatStartFixture(t, nil)
	_, out := doChatStart(t, h, wsID, chatStartReq{key: "key-ret-blob", files: map[string]string{"plan.txt": "abandoned plan"}})
	chatID, _ := out["chat_id"].(string)
	if chatID == "" {
		t.Fatalf("no chat: %v", out)
	}
	sha := attachmentDigest([]byte("abandoned plan"))
	if !blobPresent(h.proxy, wsID, sha) {
		t.Fatal("the first send did not store the blob")
	}
	chatStateExec(t, h.db, `UPDATE chat_start_requests SET created_at = '2026-01-01T00:00:00.000Z' WHERE client_request_id = 'key-ret-blob'`)
	if _, n, err := expireChatStartRequests(t.Context(), h.db, newTestLogger(), h.proxy.storagePath, chatStartKeyRetention, time.Now()); err != nil || n != 1 {
		t.Fatalf("abandoned=%d err=%v", n, err)
	}
	if blobPresent(h.proxy, wsID, sha) {
		t.Error("the abandoned chat's blob survived it")
	}
}
