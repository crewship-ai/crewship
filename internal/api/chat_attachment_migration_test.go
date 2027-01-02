package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

func runChatAttachmentMigration(t *testing.T, h *ProxyHandler, userID, wsID, query string) (int, chatAttachmentMigrationResult) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/attachments/chat-blob-migration?"+query, nil)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.MigrateChatAttachmentsToBlobs(rr, req)
	var res chatAttachmentMigrationResult
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v %s", err, rr.Body)
		}
	}
	return rr.Code, res
}

func attachmentStorageOf(t *testing.T, h *ProxyHandler, id string) (storage, key string) {
	t.Helper()
	if err := h.db.QueryRow(`SELECT storage, storage_key FROM attachments WHERE id = ?`, id).Scan(&storage, &key); err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return storage, key
}

// A dry run reads and checks every file and writes nothing: no blob, no row
// switched. dry_run is the default, so writing takes an explicit false.
func TestChatAttachmentMigration_DryRunIsTheDefault(t *testing.T) {
	h, store, userID, wsID, _, chatID := newChatAttachmentFixture(t)
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-a", "a.txt", "alpha")
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-b", "b.txt", "beta")

	for _, q := range []string{"", "dry_run=true"} {
		code, res := runChatAttachmentMigration(t, h, userID, wsID, q)
		if code != http.StatusOK || !res.DryRun || res.WouldMove != 2 || res.Moved != 0 || res.Remaining != 2 {
			t.Fatalf("dry run %q: %d %+v", q, code, res)
		}
	}
	if files := blobFiles(t, h); len(files) != 0 {
		t.Fatalf("a dry run wrote blobs: %v", files)
	}
	for _, id := range []string{"att-a", "att-b"} {
		if s, _ := attachmentStorageOf(t, h, id); s != attachmentStorageOutput {
			t.Fatalf("%s switched by a dry run: %s", id, s)
		}
	}
	if code, _ := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=maybe"); code != http.StatusBadRequest {
		t.Fatalf("unparseable dry_run: %d", code)
	}
	if code, _ := runChatAttachmentMigration(t, h, userID, wsID, "limit=0"); code != http.StatusBadRequest {
		t.Fatalf("limit 0: %d", code)
	}
}

// A real run copies each file into the blob store, checks the copy, and
// switches the row. The file in the agent's tree stays; downloads, and the
// reference old messages carry, still find the attachment.
func TestChatAttachmentMigration_CopiesAndKeepsTheOriginal(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	relA := seedOutputChatAttachment(t, h, store, wsID, chatID, "att-a", "a.txt", "alpha")
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-b", "b.txt", "beta")

	code, res := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false&limit=1")
	if code != http.StatusOK || res.Moved != 1 || res.Remaining != 1 {
		t.Fatalf("first batch: %d %+v", code, res)
	}
	code, res = runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false")
	if code != http.StatusOK || res.Moved != 1 || res.Remaining != 0 || len(res.Skipped) != 0 {
		t.Fatalf("second batch: %d %+v", code, res)
	}
	for id, content := range map[string]string{"att-a": "alpha", "att-b": "beta"} {
		digest := attachmentDigest([]byte(content))
		s, key := attachmentStorageOf(t, h, id)
		if s != attachmentStorageBlob || key != attachmentStorageKey(wsID, digest) {
			t.Fatalf("%s: storage %s key %s", id, s, key)
		}
		got, err := os.ReadFile(blobPathFor(h.storagePath, wsID, digest))
		if err != nil || string(got) != content {
			t.Fatalf("%s blob: %q %v", id, got, err)
		}
		if rr := downloadChatAttachment(t, h, userID, wsID, agentID, chatID, id); rr.Code != http.StatusOK || rr.Body.String() != content {
			t.Fatalf("%s download: %d %q", id, rr.Code, rr.Body.String())
		}
	}
	store.mu.Lock()
	original, kept := store.files[storageKeyForRelPath(relA)]
	store.mu.Unlock()
	if !kept || original != "alpha" {
		t.Fatalf("the file in the agent's tree must stay: %q %v", original, kept)
	}
	found, err := chatqueue.NewAttachmentLookup(h.db).StoredChatAttachments(context.Background(), wsID, chatID, "crew-ipc", "alex", []string{relA})
	if err != nil || len(found) != 1 || found[0].ID != "att-a" || found[0].Storage != chatqueue.StorageBlob {
		t.Fatalf("an old message's reference must resolve to the moved row: %+v %v", found, err)
	}
	if code, res = runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false"); code != http.StatusOK || res.Examined != 0 {
		t.Fatalf("nothing left: %d %+v", code, res)
	}
}

// Every row that fails a check stays an output row, is reported with its
// reason, and leaves no blob behind.
func TestChatAttachmentMigration_LeavesWhatItCannotVerify(t *testing.T) {
	h, store, userID, wsID, _, chatID := newChatAttachmentFixture(t)

	// The file changed since the upload.
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-changed", "c.txt", "recorded")
	store.mu.Lock()
	store.files[storageKeyForRelPath("attachments/"+chatID+"/att-changed/c.txt")] = "edited by the agent"
	store.mu.Unlock()
	// The file is gone.
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-gone", "g.txt", "gone")
	store.mu.Lock()
	delete(store.files, storageKeyForRelPath("attachments/"+chatID+"/att-gone/g.txt"))
	store.mu.Unlock()
	// Two-segment key from before the id segment: old messages name it
	// without the id, so it stays where it is.
	mustExecDB(t, h, `INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		VALUES ('att-legacy', ?, 'chat', ?, 'l.txt', 'text/plain', 6, ?, ?, 'stored', '2026-08-01T09:00:00Z')`,
		wsID, chatID, attachmentDigest([]byte("legacy")), storageKeyForRelPath("attachments/"+chatID+"/l.txt"))
	store.mu.Lock()
	store.files[storageKeyForRelPath("attachments/"+chatID+"/l.txt")] = "legacy"
	store.mu.Unlock()
	// The row's file name differs from the key's.
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-renamed", "r.txt", "renamed")
	mustExecDB(t, h, `UPDATE attachments SET filename = 'other.txt' WHERE id = 'att-renamed'`)

	code, res := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false")
	want := map[string]int{migrationSkipHashMismatch: 1, migrationSkipMissing: 1, migrationSkipLayout: 2}
	if code != http.StatusOK || res.Moved != 0 || res.Remaining != 4 || len(res.Rows) != 4 {
		t.Fatalf("%d %+v", code, res)
	}
	for reason, n := range want {
		if res.Skipped[reason] != n {
			t.Fatalf("skipped %s = %d, want %d (%+v)", reason, res.Skipped[reason], n, res.Skipped)
		}
	}
	for _, id := range []string{"att-changed", "att-gone", "att-legacy", "att-renamed"} {
		if s, _ := attachmentStorageOf(t, h, id); s != attachmentStorageOutput {
			t.Fatalf("%s switched: %s", id, s)
		}
	}
	if files := blobFiles(t, h); len(files) != 0 {
		t.Fatalf("blobs left behind: %v", files)
	}

	// The chat's agent is gone: nothing to read the tree through.
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-orphan", "o.txt", "orphan")
	mustExecDB(t, h, `UPDATE agents SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'agent-ipc'`)
	if _, res = runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false"); res.Skipped[migrationSkipAgentGone] != 5 {
		t.Fatalf("agent gone: %+v", res.Skipped)
	}
}

// A row that changes between the copy and the switch stays as it is, and the
// blob written for it goes again when nothing else names those bytes.
func TestChatAttachmentMigration_RowChangedBeforeTheSwitch(t *testing.T) {
	h, store, userID, wsID, _, chatID := newChatAttachmentFixture(t)
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-a", "a.txt", "alpha")
	chatAttachmentMigrationBeforeSwitch = func(id string) {
		if len(blobFiles(t, h)) != 1 {
			t.Errorf("the blob is written before the switch")
		}
		mustExecDB(t, h, `UPDATE attachments SET filename = 'renamed.txt' WHERE id = ?`, id)
	}
	t.Cleanup(func() { chatAttachmentMigrationBeforeSwitch = nil })
	code, res := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false")
	if code != http.StatusOK || res.Moved != 0 || res.Skipped[migrationSkipChanged] != 1 {
		t.Fatalf("%d %+v", code, res)
	}
	if s, _ := attachmentStorageOf(t, h, "att-a"); s != attachmentStorageOutput {
		t.Fatalf("switched: %s", s)
	}
	if files := blobFiles(t, h); len(files) != 0 {
		t.Fatalf("blob left behind: %v", files)
	}
}

// One workspace's call never touches another workspace's rows.
func TestChatAttachmentMigration_StaysInItsWorkspace(t *testing.T) {
	h, store, userID, wsID, _, chatID := newChatAttachmentFixture(t)
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-a", "a.txt", "alpha")
	const other = "ws-other-migration"
	mustExecDB(t, h, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other-migration')`, other)
	mustExecDB(t, h, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-other-migration', ?, ?, 'OWNER')`, other, userID)
	if code, res := runChatAttachmentMigration(t, h, userID, other, "dry_run=false"); code != http.StatusOK || res.Examined != 0 {
		t.Fatalf("other workspace: %d %+v", code, res)
	}
	if s, _ := attachmentStorageOf(t, h, "att-a"); s != attachmentStorageOutput {
		t.Fatalf("switched from another workspace: %s", s)
	}
}

// Rows that can never move do not hide the rows behind them: a full batch
// names where to continue, also after the named row itself moved.
func TestChatAttachmentMigration_ContinuesBehindSkippedRows(t *testing.T) {
	h, store, userID, wsID, _, chatID := newChatAttachmentFixture(t)
	for i, id := range []string{"att-1", "att-2", "att-3", "att-4"} {
		rel := seedOutputChatAttachment(t, h, store, wsID, chatID, id, id+".txt", "content "+id)
		mustExecDB(t, h, `UPDATE attachments SET created_at = ? WHERE id = ?`, "2026-08-0"+string(rune('1'+i))+"T00:00:00Z", id)
		if i < 2 {
			store.mu.Lock()
			store.files[storageKeyForRelPath(rel)] = "edited"
			store.mu.Unlock()
		}
	}
	mustExecDB(t, h, `UPDATE attachments SET sha256 = ? WHERE id = 'att-2'`, strings.Repeat("z", 64))

	after, moved, calls := "", 0, 0
	skipped := map[string]int{}
	for {
		calls++
		if calls > 10 {
			t.Fatal("the cursor does not advance")
		}
		code, res := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false&limit=1&after="+after)
		if code != http.StatusOK {
			t.Fatalf("call %d: %d", calls, code)
		}
		moved += res.Moved
		for k, n := range res.Skipped {
			skipped[k] += n
		}
		if res.NextAfter == "" {
			break
		}
		after = res.NextAfter
	}
	if code, _ := runChatAttachmentMigration(t, h, userID, wsID, "after=att-nope"); code != http.StatusBadRequest {
		t.Fatalf("unknown cursor: %d", code)
	}
	if moved != 2 || skipped[migrationSkipHashMismatch] != 1 || skipped[migrationSkipBadDigest] != 1 {
		t.Fatalf("moved %d skipped %v", moved, skipped)
	}
	for _, id := range []string{"att-3", "att-4"} {
		if s, _ := attachmentStorageOf(t, h, id); s != attachmentStorageBlob {
			t.Fatalf("%s behind the skipped rows was not reached: %s", id, s)
		}
	}
}

// Deleting a moved attachment removes the copy left in the agent's tree as
// well as the blob, and the crew share recorded at upload survives the move.
func TestChatAttachmentMigration_DeleteRemovesTheOldCopy(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	rel := seedOutputChatAttachment(t, h, store, wsID, chatID, "att-a", "a.txt", "alpha")
	mustExecDB(t, h, `UPDATE attachments SET shared_crew_id = 'crew-ipc' WHERE id = 'att-a'`)
	if code, res := runChatAttachmentMigration(t, h, userID, wsID, "dry_run=false"); code != http.StatusOK || res.Moved != 1 {
		t.Fatalf("migrate: %d %+v", code, res)
	}
	var shared string
	if err := h.db.QueryRow(`SELECT COALESCE(shared_crew_id, '') FROM attachments WHERE id = 'att-a'`).Scan(&shared); err != nil || shared != "crew-ipc" {
		t.Fatalf("the crew share must survive the move: %q %v", shared, err)
	}

	// The agent moves to another crew; its old copy stays in the first one.
	mustExecDB(t, h, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-next', ?, 'Next', 'next')`, wsID)
	mustExecDB(t, h, `UPDATE agents SET crew_id = 'crew-next' WHERE id = ?`, agentID)

	del := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/x", nil)
		req.SetPathValue("agentId", agentID)
		req.SetPathValue("chatId", chatID)
		req.SetPathValue("attachmentId", "att-a")
		req = withWorkspaceUser(req, userID, wsID, "OWNER")
		rr := httptest.NewRecorder()
		h.DeleteAgentChatAttachment(rr, req)
		return rr
	}
	// The old copy cannot be removed: the row stays, so the delete can be
	// tried again.
	store.mu.Lock()
	store.deleteStatus = http.StatusInternalServerError
	store.mu.Unlock()
	if failed := del(); failed.Code != http.StatusInternalServerError {
		t.Fatalf("refused removal: %d %s", failed.Code, failed.Body)
	}
	store.mu.Lock()
	store.deleteStatus = 0
	store.mu.Unlock()
	if s, _ := attachmentStorageOf(t, h, "att-a"); s != attachmentStorageBlob {
		t.Fatalf("row after a failed delete: %s", s)
	}

	rr := del()
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rr.Code, rr.Body)
	}
	store.mu.Lock()
	_, kept := store.files[storageKeyForRelPath(rel)]
	store.mu.Unlock()
	if kept {
		t.Fatal("the deleted attachment is still readable in the agent's folder")
	}
	if files := blobFiles(t, h); len(files) != 0 {
		t.Fatalf("blob left behind: %v", files)
	}
}

func mustExecDB(t *testing.T, h *ProxyHandler, q string, args ...any) {
	t.Helper()
	if _, err := h.db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}
