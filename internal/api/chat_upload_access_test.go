package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The agent list and detail say who may share a chat file with the agent's
// crew, and the upload answers the same.
func TestAgentSaysWhoMayShareChatFilesWithItsCrew(t *testing.T) {
	proxy := newProxyHandlerForTest(t, "")
	db := proxy.db
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	agent, _ := seedChatForAttachment(t, proxy, ws, owner)
	for _, q := range []string{
		`INSERT INTO agents (id, workspace_id, name, slug, status) VALUES ('agent-solo', '` + ws + `', 'S', 'solo', 'IDLE')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u-in','in@example.com','In'),('u-out','out@example.com','Out')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('wm-in','` + ws + `','u-in','MEMBER','trusted'),('wm-out','` + ws + `','u-out','MEMBER','trusted')`,
		`INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-in','crew-ipc','u-in')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status) VALUES ('chat-in','` + agent + `','` + ws + `','u-in','ACTIVE'),('chat-out','` + agent + `','` + ws + `','u-out','ACTIVE')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	h := NewAgentHandler(db, newTestLogger())
	for _, tc := range []struct {
		name, user, chat, role string
		want                   bool
	}{
		{"owner", owner, "chat-ipc", "OWNER", true},
		{"admin outside the crew", "u-out", "chat-out", "ADMIN", true},
		{"manager in the crew", "u-in", "chat-in", "MANAGER", true},
		{"manager outside the crew", "u-out", "chat-out", "MANAGER", false},
		{"member in the crew", "u-in", "chat-in", "MEMBER", false},
		{"viewer in the crew", "u-in", "chat-in", "VIEWER", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.Exec(`UPDATE workspace_members SET role=? WHERE user_id=?`, tc.role, tc.user); err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			h.List(rr, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/agents", nil), tc.user, ws, tc.role))
			var list []map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 2 {
				t.Fatalf("list = %s (%v)", rr.Body, err)
			}
			for _, row := range list {
				if got, want := row["current_user_can_share_files"], row["id"] == agent && tc.want; got != want {
					t.Errorf("list: %v says %v, want %v", row["id"], got, want)
				}
			}
			for id, want := range map[string]bool{agent: tc.want, "agent-solo": false} {
				req := httptest.NewRequest("GET", "/api/v1/agents/"+id, nil)
				req.SetPathValue("agentId", id)
				rr := httptest.NewRecorder()
				h.Get(rr, withWorkspaceUser(req, tc.user, ws, tc.role))
				var row map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &row); err != nil || row["current_user_can_share_files"] != want {
					t.Errorf("detail of %s says %v, want %v (%d)", id, row["current_user_can_share_files"], want, rr.Code)
				}
			}
			rr = httptest.NewRecorder()
			proxy.AgentChatAttachment(rr, withWorkspaceUser(sharedUploadRequest(t, agent, tc.chat), tc.user, ws, tc.role))
			if (rr.Code == http.StatusCreated) != tc.want {
				t.Errorf("upload shared with the crew = %d %s, want allowed=%v", rr.Code, rr.Body, tc.want)
			}
		})
	}
}

func sharedUploadRequest(t *testing.T, agent, chat string, seenCrew ...string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("share", "crew")
	for _, id := range seenCrew {
		_ = mw.WriteField("share_crew_id", id)
	}
	part, err := mw.CreateFormFile("file", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("hello"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("agentId", agent)
	req.SetPathValue("chatId", chat)
	return req
}

// An agent without a crew cannot start, so it would never read the file. Only
// someone who may use the conversation learns that; reading, listing and
// deleting answer as before.
func TestUploadToAgentWithoutCrewSaysWhy(t *testing.T) {
	proxy := newProxyHandlerForTest(t, "")
	db := proxy.db
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, q := range []string{
		`INSERT INTO agents (id, workspace_id, name, slug, status) VALUES ('agent-solo', '` + ws + `', 'S', 'solo', 'IDLE')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u-other','o@example.com','O')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('wm-o','` + ws + `','u-other','MANAGER','trusted')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status) VALUES ('chat-solo', 'agent-solo', '` + ws + `', '` + owner + `', 'ACTIVE')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	call := func(f http.HandlerFunc, method, user, role string) (int, map[string]any) {
		req := attachmentUploadRequest(t, "agent-solo", "chat-solo", "a.txt", "hello")
		req.Method = method
		req.SetPathValue("attachmentId", "missing")
		rr := httptest.NewRecorder()
		f(rr, withWorkspaceUser(req, user, ws, role))
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return rr.Code, body
	}
	if code, body := call(proxy.AgentChatAttachment, "POST", owner, "OWNER"); code != http.StatusConflict || body["code"] != "agent_without_crew" {
		t.Errorf("upload = %d %v, want 409 agent_without_crew", code, body)
	}
	if code, body := call(proxy.AgentChatAttachment, "POST", "u-other", "MANAGER"); code != http.StatusNotFound || body["error"] != "Chat not found" || body["code"] != nil {
		t.Errorf("upload to someone else's conversation = %d %v, want the plain 404", code, body)
	}
	for name, f := range map[string]http.HandlerFunc{"list": proxy.ListAgentChatAttachments, "download": proxy.DownloadAgentChatAttachment, "delete": proxy.DeleteAgentChatAttachment} {
		if code, body := call(f, "GET", owner, "OWNER"); code != http.StatusNotFound || body["error"] != "Chat not found" {
			t.Errorf("%s = %d %v, want the plain 404", name, code, body)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&n); err != nil || n != 0 {
		t.Errorf("a refused upload left %d rows (%v)", n, err)
	}
}

// A shared file goes only to the crew its uploader was shown. An older client
// that names no crew shares as before.
func TestSharedUploadGoesOnlyToTheCrewThePersonSaw(t *testing.T) {
	proxy := newProxyHandlerForTest(t, "")
	db := proxy.db
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	agent, chat := seedChatForAttachment(t, proxy, ws, owner)
	for _, q := range []string{
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-new', '` + ws + `', 'New', 'new')`,
		`UPDATE agents SET crew_id='crew-new' WHERE id='` + agent + `'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(seen ...string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		proxy.AgentChatAttachment(rr, withWorkspaceUser(sharedUploadRequest(t, agent, chat, seen...), owner, ws, "OWNER"))
		return rr
	}
	count := func() (n int) {
		if err := db.QueryRow(`SELECT COUNT(*) FROM attachments`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rr := upload("crew-ipc")
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != http.StatusForbidden || body["code"] != "crew_members_only" || count() != 0 {
		t.Errorf("the crew the agent left: %d %s, %d rows; want 403 crew_members_only and none", rr.Code, rr.Body, count())
	}
	for _, seen := range [][]string{{"crew-new"}, nil} {
		if rr := upload(seen...); rr.Code != http.StatusCreated {
			t.Errorf("seen %v: %d %s, want 201", seen, rr.Code, rr.Body)
		}
	}
	var shared string
	if err := db.QueryRow(`SELECT COALESCE(shared_crew_id,'') FROM attachments`).Scan(&shared); err != nil || shared != "crew-new" {
		t.Errorf("shared with %q (%v), want crew-new", shared, err)
	}
}
