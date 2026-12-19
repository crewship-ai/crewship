package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// A trusted execution profile permits reading a conversation. Only the creator
// can bind a new Sheet, even when the reader administers the workspace.
func TestWorkbookChatCreatorPreflightAndInitialize(t *testing.T) {
	f, h, ctx := craftNativeHTTPFixture(t)
	cfg := mooring.NativeStoreConfig{Application: "gridcraft", Format: mooring.NativeFormatWorkbook, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Validate: craftWorkbookValidate}
	d := newCraftNativeDocumentsHTTP(h, map[string]craftNativeApplication{"gridcraft": {Store: cfg, EditorURL: "/_editor/b/" + cfg.EditorBundle + "/index.html"}})
	agents := NewAgentHandler(f.db, newTestLogger())
	router := &Router{db: f.db}
	f.seedCrew(t, "engineering", "Engineering", "engineering")
	mustExec(t, f.db, `INSERT INTO agents(id,workspace_id,name,slug,crew_id) VALUES('alex',?,'Alex','alex','engineering')`, f.wsID)
	const path = "/api/v1/agents/alex/chats?workspace_id="
	create := func(id string) {
		t.Helper()
		req := httptest.NewRequest("POST", path+f.wsID, strings.NewReader(`{"session_id":"`+id+`","origin":"UI"}`)).WithContext(ctx)
		req.SetPathValue("agentId", "alex")
		w := httptest.NewRecorder()
		agents.CreateChat(w, req)
		if w.Code != 201 {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
	}
	preflight := func(id string, visible, owner bool) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/chats/"+id+"/execution-profile?workspace_id="+f.wsID, nil).WithContext(ctx)
		req.SetPathValue("chatId", id)
		w := httptest.NewRecorder()
		router.executionProfile(w, req)
		var profile restrictedChatModeResponse
		if visible && (w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &profile) != nil || profile.Mode != "trusted") || !visible && w.Code != 404 {
			t.Fatalf("profile %q: %d %s", id, w.Code, w.Body)
		}
		req = httptest.NewRequest("GET", path+f.wsID+"&chat_id="+id, nil).WithContext(ctx)
		req.SetPathValue("agentId", "alex")
		w = httptest.NewRecorder()
		agents.ListChats(w, req)
		var rows []struct {
			ID      string `json:"id"`
			Creator *bool  `json:"created_by_caller"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil ||
			visible && (len(rows) != 1 || rows[0].ID != id || rows[0].Creator == nil || *rows[0].Creator != owner) ||
			!visible && len(rows) != 0 {
			t.Fatalf("list %q: %d %s", id, w.Code, w.Body)
		}
	}
	initialize := func(page, id string, status int, code string) {
		t.Helper()
		f.seedPage(t, page, page, page, f.userID, "")
		req := httptest.NewRequest("POST", "/api/v1/pages/@"+page+"/craft/initialize", bytes.NewReader(craftTestWorkbook(t, "xlsx", page))).WithContext(ctx)
		req.SetPathValue("slug", "@"+page)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Craft-Metadata", base64.RawURLEncoding.EncodeToString([]byte(`{"application_id":"gridcraft"}`)))
		req.Header.Set("X-Craft-Chat", id)
		w := httptest.NewRecorder()
		d.initialize(w, req)
		if status == 500 && (strings.Contains(w.Body.String(), "created_by") || strings.Contains(w.Body.String(), id)) {
			t.Fatal("lookup failure exposed SQL or chat data")
		}
		if w.Code != status || code != "" && !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
			t.Fatalf("%s: %d %s", page, w.Code, w.Body)
		}
		var versions, refs, files, reservations int
		if err := f.db.QueryRow(`SELECT (SELECT count(*) FROM artifact_versions WHERE page_id=?),
			(SELECT count(*) FROM artifact_chat_refs WHERE page_id=?),
			(SELECT count(*) FROM agent_files WHERE page_id=?),
			(SELECT count(*) FROM artifact_storage_reservations)`, page, page, page).Scan(&versions, &refs, &files, &reservations); err != nil {
			t.Fatal(err)
		}
		want := 0
		if status == 201 {
			want = 1
		}
		if versions != want || refs != want || files != want || reservations != 0 {
			t.Fatalf("%s: versions %d refs %d files %d reservations %d", page, versions, refs, files, reservations)
		}
	}

	create("other-chat")
	create("fresh-chat")
	preflight("fresh-chat", true, true)
	initialize("owned", "fresh-chat", 201, "")

	foreign := DemoMailboxChatID(f.wsID, "alex", "paul")
	mustExec(t, f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,origin) VALUES(?,'alex',?,?,'UI')`, foreign, f.wsID, f.adminID)
	mustExec(t, f.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id=?`, f.userID)
	preflight(foreign, true, false)
	// The same reader can attach a plain file. That permission alone must
	// never be enough to publish an artifact reference in the conversation.
	proxy := &ProxyHandler{db: f.db, logger: newTestLogger()}
	req := httptest.NewRequest("POST", "/attachments", nil).WithContext(ctx)
	if _, ok := proxy.resolveChatScope(httptest.NewRecorder(), req, "alex", foreign, f.wsID); !ok {
		t.Fatal("expected ordinary attachment access for the workspace administrator")
	}
	initialize("readable", foreign, 404, "chat_not_found")
	mustExec(t, f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id=?`, f.userID)
	preflight(foreign, false, false)
	initialize("denied", foreign, 404, "chat_not_found")

	preflight("other-chat", true, true)
	mustExec(t, f.db, `DELETE FROM chats WHERE id='other-chat'`)
	preflight("other-chat", false, false)
	initialize("deleted", "other-chat", 404, "chat_not_found")
	mustExec(t, f.db, `INSERT INTO workspaces(id,name,slug) VALUES('elsewhere','Second','second')`)
	mustExec(t, f.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('second','elsewhere','Alex','alex')`)
	mustExec(t, f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by) VALUES('another','second','elsewhere',?)`, f.userID)
	preflight("another", false, false)
	initialize("elsewhere", "another", 404, "chat_not_found")

	// Fail just the owner lookup in this isolated fixture. No SQL details
	// or identifiers should be emitted to logs or returned to the caller.
	mustExec(t, f.db, `ALTER TABLE chats RENAME COLUMN created_by TO unavailable_creator`)
	var logs bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	initialize("lookup-error", "fresh-chat", 500, "server_chat_owner")
	if !strings.Contains(logs.String(), "step=chat_owner") || strings.Contains(logs.String(), "created_by") || strings.Contains(logs.String(), "fresh-chat") {
		t.Fatalf("unexpected owner lookup log: %s", &logs)
	}
}
