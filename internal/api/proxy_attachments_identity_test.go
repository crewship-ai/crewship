package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Chat attachment IDENTITY (audit P0.2 / P0.3).
//
// Two properties are pinned here, and both were false before this change:
//
//   - one upload is one identity at one location. The blob path used to be
//     attachments/<chatId>/<filename>, so a second upload of `evidence.pdf`
//     with different bytes OVERWROTE the first. Two metadata rows then claimed
//     two different checksums for one file, and only the last bytes existed —
//     a message's path did not identify the version the agent read;
//   - a 201 means the row is durable. recordChatAttachment used to run AFTER
//     the write and was best-effort, so a failed INSERT was logged and the
//     endpoint still answered 201: bytes landed, nobody recorded them, and the
//     blob is outside the content-addressed reclaim sweep.
//
// The response SHAPE is a third invariant, pinned separately below: the
// composer reads {filename, size, path, agent_path}; the blob store added id
// and storage beside them.

// fakeCrewFileStore stands in for the crew file tree behind the IPC socket.
//
// A map rather than a temp directory on purpose: what these tests assert is
// that two uploads address two DIFFERENT keys, and a map makes an overwrite
// observable as "one key, last bytes win" without any filesystem semantics in
// the way.
type fakeCrewFileStore struct {
	mu sync.Mutex
	// files is keyed by the ?path= the API layer asked the IPC layer for —
	// i.e. the storage_key the row records.
	files map[string]string
	// saves counts every accepted write, so a test can prove a second upload
	// did not simply skip the write.
	saves int
	// deletes records every ?path= the delete route asked for, so a test can
	// assert WHAT was unlinked and not merely that something was.
	deletes []string
	// deleteStatus, when >= 400, is what the delete half answers instead of
	// removing anything — the storage layer refusing the unlink (a provisioned
	// tree the server uid cannot write, a stopped crew that owns it).
	deleteStatus int
	deleteBody   string
}

func newFakeCrewFileStore() *fakeCrewFileStore {
	return &fakeCrewFileStore{files: map[string]string{}}
}

func (s *fakeCrewFileStore) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/files/save"):
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.files[p] = string(body)
			s.saves++
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/files/delete"):
			// Like the real route, a crew's delete takes only keys of that crew.
			crew := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/crews/"), "/files/delete")
			if !strings.HasPrefix(p, crew+"/") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid path"})
				return
			}
			s.mu.Lock()
			status, errBody := s.deleteStatus, s.deleteBody
			// Recorded whatever the answer is, so a test can tell a removal
			// that was REFUSED from one that was never attempted.
			s.deletes = append(s.deletes, p)
			if status < 400 {
				// RemoveAll semantics, like the storage provider behind the
				// real route: a path that names a directory takes everything
				// under it, and a path that names nothing is still a success.
				delete(s.files, p)
				for k := range s.files {
					if strings.HasPrefix(k, p+"/") {
						delete(s.files, k)
					}
				}
			}
			s.mu.Unlock()
			if status >= 400 {
				writeJSON(w, status, map[string]string{"error": errBody})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/files/download"):
			s.mu.Lock()
			body, ok := s.files[p]
			s.mu.Unlock()
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, body)
		default:
			http.Error(w, "unexpected IPC call "+r.Method+" "+r.URL.Path, http.StatusNotImplemented)
		}
	})
}

func (s *fakeCrewFileStore) get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.files[key]
	return v, ok
}

func (s *fakeCrewFileStore) deletedPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deletes...)
}

func (s *fakeCrewFileStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.files))
	for k := range s.files {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// uploadResponse is the exact wire shape the composer consumes. Decoding into
// a struct would hide an added or renamed field, so the shape test below reads
// the raw object; this type is for the tests that only need the values.
type uploadResponse struct {
	Filename  string `json:"filename"`
	Size      int    `json:"size"`
	Path      string `json:"path"`
	AgentPath string `json:"agent_path"`
	ID        string `json:"id"`
	Storage   string `json:"storage"`
}

// newChatAttachmentFixture wires a handler to a fake crew file store and seeds
// the (crew, agent, chat) triple the upload route needs.
func newChatAttachmentFixture(t *testing.T) (h *ProxyHandler, store *fakeCrewFileStore, userID, wsID, agentID, chatID string) {
	t.Helper()
	store = newFakeCrewFileStore()
	sock := newUnixIPCServer(t, store.handler())
	h = newProxyHandlerForTest(t, sock)
	userID = seedTestUser(t, h.db)
	wsID = seedTestWorkspace(t, h.db, userID)
	agentID, chatID = seedChatForAttachment(t, h, wsID, userID)
	return h, store, userID, wsID, agentID, chatID
}

func uploadChatAttachment(t *testing.T, h *ProxyHandler, userID, wsID, agentID, chatID, filename, content string) (int, uploadResponse, string) {
	t.Helper()
	req := attachmentUploadRequest(t, agentID, chatID, filename, content)
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.AgentChatAttachment(rr, req)
	var out uploadResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out, rr.Body.String()
}

// seedOutputChatAttachment records a chat attachment the way uploads were
// stored before the blob store: bytes in the agent's output tree (the fake
// crew file store) and a row with the default storage, 'output'. It returns the
// agent-relative path. Rows like this exist on every instance and must keep
// working unchanged.
func seedOutputChatAttachment(t *testing.T, h *ProxyHandler, store *fakeCrewFileStore, wsID, chatID, id, filename, content string) string {
	t.Helper()
	rel := "attachments/" + chatID + "/" + id + "/" + filename
	store.mu.Lock()
	store.files[storageKeyForRelPath(rel)] = content
	store.mu.Unlock()
	if _, err := h.db.Exec(`
		INSERT INTO attachments
			(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes,
			 sha256, storage_key, state, created_at)
		VALUES (?, ?, 'chat', ?, ?, 'text/plain; charset=utf-8', ?, ?, ?, 'stored', '2026-08-01T09:00:00Z')`,
		id, wsID, chatID, filename, len(content), attachmentDigest([]byte(content)), storageKeyForRelPath(rel)); err != nil {
		t.Fatalf("seed output attachment: %v", err)
	}
	return rel
}

// blobFiles lists the files under the handler's blob tree.
func blobFiles(t *testing.T, h *ProxyHandler) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(filepath.Join(h.storagePath, "attachments"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// Two uploads of one filename with different bytes are two attachments. Each
// resolves to its OWN checksum and its own id, and neither blob is overwritten
// — the blob is named by the digest, so different bytes cannot share it.
func TestChatAttachment_SameFilenameDifferentBytesKeepBothIdentities(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)

	codeA, respA, bodyA := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "evidence.pdf", "bytes-A")
	if codeA != http.StatusCreated {
		t.Fatalf("first upload status = %d, want 201; body=%s", codeA, bodyA)
	}
	codeB, respB, bodyB := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "evidence.pdf", "bytes-B")
	if codeB != http.StatusCreated {
		t.Fatalf("second upload status = %d, want 201; body=%s", codeB, bodyB)
	}
	if respA.Path == respB.Path || respA.ID == respB.ID {
		t.Fatalf("both uploads share an identity (%q/%q, %q/%q) — a message's reference cannot say which version the agent read",
			respA.Path, respB.Path, respA.ID, respB.ID)
	}
	for _, tc := range []struct {
		resp uploadResponse
		want string
	}{{respA, "bytes-A"}, {respB, "bytes-B"}} {
		var sha, storage string
		if err := h.db.QueryRow(`SELECT sha256, storage FROM attachments WHERE id = ?`, tc.resp.ID).Scan(&sha, &storage); err != nil {
			t.Fatal(err)
		}
		if storage != attachmentStorageBlob || attachmentDigest([]byte(tc.want)) != sha {
			t.Errorf("row %s: storage=%q sha=%s, want blob and the digest of %q", tc.resp.ID, storage, sha, tc.want)
		}
		if got, err := readAttachmentBlob(h.storagePath, wsID, sha); err != nil || string(got) != tc.want {
			t.Errorf("row %s resolves to %q (%v), want %q", tc.resp.ID, got, err, tc.want)
		}
		if want := "attachments/" + chatID + "/" + tc.resp.ID + "/evidence.pdf"; tc.resp.Path != want {
			t.Errorf("path = %q, want %q", tc.resp.Path, want)
		}
	}
	if got := blobFiles(t, h); len(got) != 2 {
		t.Errorf("blob tree holds %d file(s) %v, want 2", len(got), got)
	}
	if got := store.keys(); len(got) != 0 {
		t.Errorf("uploads wrote %v into the agent's output tree", got)
	}
}

// storageKeyForRelPath is a test-local convenience: the agent-relative path,
// prefixed with the crew/slug the fixture seeds — where an output row's bytes
// are.
func storageKeyForRelPath(rel string) string {
	return "crew-ipc/alex/" + rel
}

// Re-uploading the SAME bytes under the SAME name stays one attachment: the
// dedupe index exists so a retried or double-clicked upload cannot inflate the
// number of things that name one blob. A retry also repairs a blob a crash
// lost.
func TestChatAttachment_IdenticalReuploadIsOneIdentity(t *testing.T) {
	h, _, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)

	_, first, _ := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "notes.txt", "same")
	for _, p := range blobFiles(t, h) {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	code, second, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "notes.txt", "same")
	if code != http.StatusCreated {
		t.Fatalf("re-upload status = %d, want 201; body=%s", code, body)
	}
	if first.Path != second.Path || first.ID != second.ID {
		t.Errorf("identical re-upload moved the file: %q then %q — a retry must resolve to the "+
			"attachment that already exists", first.Path, second.Path)
	}
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE chat_id = ?`, chatID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("identical re-upload produced %d rows, want 1", n)
	}
	if got, err := readAttachmentBlob(h.storagePath, wsID, attachmentDigest([]byte("same"))); err != nil || string(got) != "same" {
		t.Errorf("the retry answered 201 without restoring the blob (%q, %v)", got, err)
	}
}

// The upload response keeps every key the composer reads and adds the id and
// the storage. For a blob attachment agent_path is empty: there is no file in
// the container to name.
func TestChatAttachment_ResponseShape(t *testing.T) {
	h, _, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)

	req := attachmentUploadRequest(t, agentID, chatID, "diagram.png", "\x89PNG")
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.AgentChatAttachment(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rr.Body.String())
	}
	// id and audience (who may use the file) were added for crew sharing,
	// storage (blob or output) for the blob store.
	want := []string{"agent_path", "audience", "filename", "id", "path", "size", "storage"}
	got := make([]string, 0, len(raw))
	for k := range raw {
		got = append(got, k)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("response keys = %v, want exactly %v", got, want)
	}

	var resp uploadResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Filename != "diagram.png" || resp.Size != 4 || resp.Storage != "blob" {
		t.Errorf("response = %+v", resp)
	}
	if want := "attachments/" + chatID + "/" + resp.ID + "/diagram.png"; resp.Path != want {
		t.Errorf("path = %q, want %q — the reference the message names", resp.Path, want)
	}
	if resp.AgentPath != "" {
		t.Errorf("agent_path = %q, want empty for an attachment outside the container", resp.AgentPath)
	}
}

// A metadata failure must not be able to produce a success, nor leave bytes
// that no row names.
func TestChatAttachment_MetadataFailureNeverReturnsSuccess(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)

	// The bluntest possible metadata failure: the table the row goes in is gone.
	if _, err := h.db.Exec(`DROP TABLE attachments`); err != nil {
		t.Fatalf("drop attachments: %v", err)
	}

	code, _, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "evidence.pdf", "orphan-bytes")
	if code == http.StatusCreated {
		t.Fatalf("upload answered 201 with no recorded metadata; body=%s", body)
	}
	if keys := store.keys(); len(keys) != 0 {
		t.Errorf("upload wrote %v into the output tree", keys)
	}
	if files := blobFiles(t, h); len(files) != 0 {
		t.Errorf("upload wrote blob(s) %v it could not record", files)
	}
}

// An identical re-upload onto a chat attachment stored the OLD way (in the
// agent's output tree) resolves to that row and changes nothing: no write into
// the tree, no IPC call, no conversion. Its messages name its path, and moving
// it is the migration's job. An unpublished old row, which nobody was ever
// shown, is adopted into the blob store instead.
func TestChatAttachment_ReuploadOntoAnOutputRow(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	rel := seedOutputChatAttachment(t, h, store, wsID, chatID, "att-old", "old.txt", "old bytes")

	code, resp, body := uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "old.txt", "old bytes")
	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", code, body)
	}
	if resp.ID != "att-old" || resp.Path != rel || resp.Storage != "output" || resp.AgentPath != "/output/alex/"+rel {
		t.Errorf("response = %+v, want the existing output row unchanged", resp)
	}
	var key, storage string
	if err := h.db.QueryRow(`SELECT storage_key, storage FROM attachments WHERE id = 'att-old'`).Scan(&key, &storage); err != nil {
		t.Fatal(err)
	}
	if key != storageKeyForRelPath(rel) || storage != attachmentStorageOutput {
		t.Errorf("row changed to key=%q storage=%q", key, storage)
	}
	if store.saves != 0 || len(blobFiles(t, h)) != 0 {
		t.Errorf("re-upload wrote something (ipc saves=%d, blobs=%v)", store.saves, blobFiles(t, h))
	}

	// The unpublished case.
	if _, err := h.db.Exec(`
		INSERT INTO attachments
			(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes,
			 sha256, storage_key, state, created_at)
		VALUES ('att-half', ?, 'chat', ?, 'half.txt', 'text/plain', 4, ?, ?, 'pending', '2026-08-01T09:00:00Z')`,
		wsID, chatID, attachmentDigest([]byte("half")), storageKeyForRelPath("attachments/"+chatID+"/att-half/half.txt")); err != nil {
		t.Fatal(err)
	}
	code, resp, body = uploadChatAttachment(t, h, userID, wsID, agentID, chatID, "half.txt", "half")
	if code != http.StatusCreated || resp.ID != "att-half" || resp.Storage != "blob" {
		t.Fatalf("adopt pending: status=%d resp=%+v body=%s", code, resp, body)
	}
	if err := h.db.QueryRow(`SELECT storage, state FROM attachments WHERE id = 'att-half'`).Scan(&storage, &key); err != nil {
		t.Fatal(err)
	}
	if storage != attachmentStorageBlob || key != attachmentStateStored {
		t.Errorf("adopted row storage=%q state=%q", storage, key)
	}
	if store.saves != 0 {
		t.Errorf("adoption wrote into the output tree")
	}
}

// An identical re-upload onto an old output-tree row writes nothing, yet its
// uploader can still share it with the crew, under the same rule as a fresh
// upload: only the uploader widens it, and nothing narrows it again.
func TestChatAttachment_ReuploadOntoAnOutputRowSharesWithTheCrew(t *testing.T) {
	h, store, userID, wsID, agentID, chatID := newChatAttachmentFixture(t)
	seedOutputChatAttachment(t, h, store, wsID, chatID, "att-old", "old.txt", "old bytes")
	if _, err := h.db.Exec(`UPDATE attachments SET uploaded_by_user_id = ? WHERE id = 'att-old'`, userID); err != nil {
		t.Fatal(err)
	}
	upload := func(share string) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "old.txt")
		_, _ = fw.Write([]byte("old bytes"))
		_ = mw.WriteField("share", share)
		_ = mw.Close()
		req := httptest.NewRequest("POST", "/api/v1/agents/"+agentID+"/chats/"+chatID+"/attachments", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.SetPathValue("agentId", agentID)
		req.SetPathValue("chatId", chatID)
		rr := httptest.NewRecorder()
		h.AgentChatAttachment(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
		return rr.Code, rr.Body.String()
	}
	shared := func() string {
		t.Helper()
		var crew sql.NullString
		if err := h.db.QueryRow(`SELECT shared_crew_id FROM attachments WHERE id = 'att-old'`).Scan(&crew); err != nil {
			t.Fatal(err)
		}
		return crew.String
	}
	if code, body := upload("crew"); code != http.StatusCreated || !strings.Contains(body, `"kind":"crew"`) {
		t.Fatalf("share on re-upload: %d %s", code, body)
	}
	if shared() == "" {
		t.Fatal("the re-upload did not share the row with the crew")
	}
	if code, body := upload("chat"); code != http.StatusCreated || !strings.Contains(body, `"kind":"crew"`) || shared() == "" {
		t.Fatalf("a re-upload narrowed the share: %d %s", code, body)
	}
	if store.saves != 0 || len(blobFiles(t, h)) != 0 {
		t.Errorf("re-upload wrote something (ipc saves=%d, blobs=%v)", store.saves, blobFiles(t, h))
	}
}
