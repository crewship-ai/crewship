package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// A file uploaded into a private chat and shared with the crew reaches the
// crew's members by its id, with no chat metadata; a file kept in the chat
// does not; nobody outside the crew reaches either; the generic file routes
// keep refusing the chat's folder. Production router, fake crewshipd.
func TestCrewSharedFilesThroughTheRouter(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew-sf", ws, "Finance", "finance")
	agent := seedAgentRow(t, db, "agent-sf", ws, crew, "Alex", "alex", "AGENT")
	for _, u := range []struct{ id, role string }{
		{"u-alice", "MANAGER"}, {"u-bob", "MEMBER"}, {"u-vera", "VIEWER"}, {"u-out", "MEMBER"},
		{"u-mia", "MANAGER"}, {"u-max", "MANAGER"},
	} {
		execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, u.id, u.id+"@x", u.id)
		execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, ?)`, "m-"+u.id, ws, u.id, u.role)
	}
	execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-a', ?, 'u-alice'), ('cm-b', ?, 'u-bob'), ('cm-v', ?, 'u-vera'), ('cm-m', ?, 'u-mia')`, crew, crew, crew, crew)
	execOrFatal(t, db, `INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility, title) VALUES ('chat-secret-x', ?, ?, 'u-alice', 'private', 'Salary talk')`, ws, agent)

	var mu sync.Mutex
	stored := map[string][]byte{}
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/files/save"):
			b, _ := io.ReadAll(r.Body)
			stored[p] = b
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/files/download"):
			b, ok := stored[p]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	const secret = "test-secret-for-jwt-signing-32chars!!"
	// Uploads land in the blob store under a real storage root.
	storageRoot := t.TempDir()
	router, err := NewRouter(db, secret, newTestLogger(), WithSocketPath(sock), WithStoragePath(storageRoot))
	if err != nil {
		t.Fatal(err)
	}
	v, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	do := func(user string, req *http.Request) *httptest.ResponseRecorder {
		t.Helper()
		sess, err := sessions.NewDBStore(db).Create(context.Background(), user, "test", "127.0.0.1", auth.RefreshTokenTTL)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := v.IssueAccessToken(user, sess.ID, user, user+"@x")
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}
	upload := func(user, name, content, share string) map[string]any {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", name)
		_, _ = fw.Write([]byte(content))
		if share != "" {
			_ = mw.WriteField("share", share)
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent+"/chats/chat-secret-x/attachments?workspace_id="+ws, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rr := do(user, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("upload %s: %d %s", name, rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	get := func(user, path string) *httptest.ResponseRecorder {
		return do(user, httptest.NewRequest(http.MethodGet, path, nil))
	}

	shared := upload("u-alice", "plan.xlsx", "shared-bytes", "crew")
	private := upload("u-alice", "notes.txt", "private-bytes", "")
	if a, _ := shared["audience"].(map[string]any); a["kind"] != "crew" || a["crew_id"] != crew {
		t.Fatalf("shared upload audience: %v", shared["audience"])
	}
	if a, _ := private["audience"].(map[string]any); a["kind"] != "chat" {
		t.Fatalf("default upload audience: %v", private["audience"])
	}
	// A re-upload of the same file asking for the chat keeps the earlier share.
	if again := upload("u-alice", "plan.xlsx", "shared-bytes", "chat"); again["id"] != shared["id"] || again["audience"].(map[string]any)["kind"] != "crew" {
		t.Fatalf("re-upload narrowed the share: %v", again)
	}

	list := "/api/v1/crews/" + crew + "/shared-files?workspace_id=" + ws
	file := func(id any) string {
		return "/api/v1/crews/" + crew + "/shared-files/" + url.PathEscape(id.(string)) + "?workspace_id=" + ws
	}
	if rr := get("u-alice", list); !strings.Contains(rr.Body.String(), `"can_open":true`) {
		t.Fatalf("the sharer cannot open the file: %s", rr.Body)
	}
	for _, user := range []string{"u-bob", "u-vera"} {
		rr := get(user, list)
		body := rr.Body.String()
		if rr.Code != http.StatusOK || !strings.Contains(body, "plan.xlsx") || strings.Contains(body, "notes.txt") {
			t.Fatalf("%s lists shared files: %d %s", user, rr.Code, body)
		}
		// Nobody opened it yet: a colleague is told up front it only downloads.
		if !strings.Contains(body, `"can_open":false`) {
			t.Fatalf("%s may open a file its sharer has not opened: %s", user, body)
		}
		for _, private := range []string{"chat-secret-x", "Salary talk", "attachments/"} {
			if strings.Contains(body, private) {
				t.Fatalf("%s's listing names the chat (%q): %s", user, private, body)
			}
		}
		if rr := get(user, file(shared["id"])); rr.Code != http.StatusOK || rr.Body.String() != "shared-bytes" || rr.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("%s downloads the shared file: %d %q", user, rr.Code, rr.Body.String())
		}
		if rr := get(user, file(private["id"])); rr.Code != http.StatusNotFound {
			t.Fatalf("%s downloads a file kept in the chat: %d", user, rr.Code)
		}
		// The generic route still refuses the chat's folder, shared file included.
		generic := "/api/v1/crews/" + crew + "/files/download?workspace_id=" + ws + "&path=" + url.QueryEscape(crew+"/alex/"+shared["path"].(string))
		if rr := get(user, generic); rr.Code != http.StatusNotFound {
			t.Fatalf("%s reaches the shared file through the chat's folder: %d", user, rr.Code)
		}
	}
	// Outside the crew: nothing.
	for _, p := range []string{list, file(shared["id"])} {
		if rr := get("u-out", p); rr.Code != http.StatusForbidden {
			t.Fatalf("outsider %s: %d %s", p, rr.Code, rr.Body.String())
		}
	}
	// Another workspace's crew id answers as a missing crew.
	other := "ws-other-sf"
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other-sf')`, other)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-own-other', ?, ?, 'OWNER')`, other, owner)
	if rr := get(owner, "/api/v1/crews/"+crew+"/shared-files?workspace_id="+other); rr.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace listing: %d", rr.Code)
	}
	// A file whose stored bytes changed is not served. The blob lies outside
	// every container, but the digest check still guards the bytes on disk.
	blob, err := attachmentBlobPath(storageRoot, ws, attachmentDigest([]byte("shared-bytes")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rr := get("u-bob", file(shared["id"])); rr.Code != http.StatusConflict || strings.Contains(rr.Body.String(), "tampered") {
		t.Fatalf("tampered shared file served: %d %s", rr.Code, rr.Body.String())
	}

	// In a group chat: another participant cannot widen the uploader's
	// choice by re-uploading the same file, and someone outside the crew
	// cannot share into it.
	execOrFatal(t, db, `UPDATE chats SET visibility='group' WHERE id='chat-secret-x'`)
	execOrFatal(t, db, `INSERT INTO chat_participants (chat_id, user_id, role) VALUES ('chat-secret-x', 'u-alice', 'owner'), ('chat-secret-x', 'u-mia', 'member'), ('chat-secret-x', 'u-max', 'member')`)
	if again := upload("u-mia", "notes.txt", "private-bytes", "crew"); again["id"] != private["id"] || again["audience"].(map[string]any)["kind"] != "chat" {
		t.Fatalf("a participant widened someone else's file: %v", again)
	}
	{
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "max.txt")
		_, _ = fw.Write([]byte("max"))
		_ = mw.WriteField("share", "crew")
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent+"/chats/chat-secret-x/attachments?workspace_id="+ws, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		if rr := do("u-max", req); rr.Code != http.StatusForbidden {
			t.Fatalf("share=crew from outside the crew: %d %s", rr.Code, rr.Body.String())
		}
	}

	// A bad share value is refused before anything is stored.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "x.txt")
	_, _ = fw.Write([]byte("x"))
	_ = mw.WriteField("share", "workspace")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent+"/chats/chat-secret-x/attachments?workspace_id="+ws, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if rr := do("u-alice", req); rr.Code != http.StatusBadRequest {
		t.Fatalf("share=workspace: %d", rr.Code)
	}
}
