package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// seedChatForAttachment seeds a crew, an agent with slug "alex" and one chat.
func seedChatForAttachment(t *testing.T, h *ProxyHandler, wsID, userID string) (agentID, chatID string) {
	t.Helper()
	const crewID, slug = "crew-ipc", "alex"
	agentID, chatID = "agent-ipc", "chat-ipc"
	if _, err := h.db.Exec(
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'Crew', 'crew-ipc-slug')`,
		crewID, wsID); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
	if _, err := h.db.Exec(
		`INSERT INTO agents (id, workspace_id, crew_id, name, slug, status) VALUES (?, ?, ?, 'A', ?, 'IDLE')`,
		agentID, wsID, crewID, slug); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := h.db.Exec(
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status) VALUES (?, ?, ?, ?, 'ACTIVE')`,
		chatID, agentID, wsID, userID); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	return agentID, chatID
}

func attachmentUploadRequest(t *testing.T, agentID, chatID, filename, content string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/v1/agents/"+agentID+"/chats/"+chatID+"/attachments", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("agentId", agentID)
	req.SetPathValue("chatId", chatID)
	return req
}

// ipcCallRecorder is a crewshipd stand-in that records every call it gets.
// A chat upload must make none: the bytes go to the blob store, never into the
// agent's output tree through the IPC file routes.
func ipcCallRecorder(t *testing.T) (sock string, calls func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	sock = newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path)
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
	}))
	return sock, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// A chat upload writes the blob store and nothing else: no IPC call, a stored
// row with storage = 'blob' at the content-addressed key, and the bytes under
// <root>/attachments/<workspace>/. The response carries the id and no agent
// path, because there is no file in the container.
func TestAgentChatAttachment_StoresInBlobStoreWithoutIPC(t *testing.T) {
	sock, calls := ipcCallRecorder(t)
	h := newProxyHandlerForTest(t, sock)
	userID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, userID)
	agentID, chatID := seedChatForAttachment(t, h, wsID, userID)

	req := attachmentUploadRequest(t, agentID, chatID, "notes.txt", "hello")
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.AgentChatAttachment(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("a chat upload called crewshipd IPC %v; it must write only the blob store", got)
	}
	var id, key, state, storage, sha string
	if err := h.db.QueryRow(
		`SELECT id, storage_key, state, storage, sha256 FROM attachments WHERE chat_id = ? AND filename = ?`,
		chatID, "notes.txt").Scan(&id, &key, &state, &storage, &sha); err != nil {
		t.Fatalf("no metadata row for a save that succeeded: %v", err)
	}
	if storage != attachmentStorageBlob || state != attachmentStateStored {
		t.Errorf("storage=%q state=%q, want blob/stored", storage, state)
	}
	if want := attachmentStorageKey(wsID, sha); key != want {
		t.Errorf("storage_key = %q, want the content-addressed %q", key, want)
	}
	data, err := readAttachmentBlob(h.storagePath, wsID, sha)
	if err != nil || string(data) != "hello" {
		t.Fatalf("blob = %q, %v", data, err)
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["id"] != id || resp["storage"] != "blob" || resp["agent_path"] != "" ||
		resp["path"] != "attachments/"+chatID+"/"+id+"/notes.txt" {
		t.Errorf("response = %v", resp)
	}
}

// A blob write that fails leaves no row behind, and the composer gets an
// error that names the attachment. Without storage configured the upload is
// refused before any row exists — it never falls back to the output tree.
func TestAgentChatAttachment_FailedBlobWriteLeavesNoRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		root   func(t *testing.T) string
		status int
	}{
		{"storage root is not a directory", func(t *testing.T) string {
			p := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}, http.StatusInternalServerError},
		{"no storage configured", func(*testing.T) string { return "" }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock, calls := ipcCallRecorder(t)
			h := newProxyHandlerForTest(t, sock)
			h.SetStoragePath(tc.root(t))
			userID := seedTestUser(t, h.db)
			wsID := seedTestWorkspace(t, h.db, userID)
			agentID, chatID := seedChatForAttachment(t, h, wsID, userID)

			req := withWorkspaceUser(attachmentUploadRequest(t, agentID, chatID, "Sešit1.xlsx", "PK\x03\x04"), userID, wsID, "MANAGER")
			rr := httptest.NewRecorder()
			h.AgentChatAttachment(rr, req)
			if rr.Code != tc.status || !strings.Contains(strings.ToLower(rr.Body.String()), "attachment") {
				t.Fatalf("status = %d body=%s, want %d naming the attachment", rr.Code, rr.Body.String(), tc.status)
			}
			if got := calls(); len(got) != 0 {
				t.Fatalf("failed upload called IPC %v", got)
			}
			var rows int
			if err := h.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE chat_id = ?`, chatID).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Errorf("failed save recorded %d attachment row(s); a row must never outlive a write that did not land", rows)
			}
		})
	}
}
