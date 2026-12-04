package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Chat recovery, PRD 6.0 O1: a failed history read reaches the browser as a
// coded 5xx with a request id, never as 200 with an empty list; a successful
// read passes the revision and run state through untouched.

func TestChatMessages_HistoryReadFailureIsCodedError(t *testing.T) {
	var ipcStatus atomic.Int32
	ipcStatus.Store(http.StatusInternalServerError)
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if status := int(ipcStatus.Load()); status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"Couldn't load this conversation","code":"chat_history_unavailable","request_id":"req_ipc"}`))
			return
		}
		_, _ = w.Write([]byte(`{"chat_id":"chat-rec","messages":[],"revision":0,"last_message_id":"","run_state":{"status":"idle","revision":0,"partial_saved":false}}`))
	}))
	h, userID, wsID, _, agentID := covProxyRig(t, sock)
	if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title) VALUES ('chat-rec', ?, ?, ?, 'x')`, agentID, wsID, userID); err != nil {
		t.Fatal(err)
	}
	get := func(handler *ProxyHandler) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/x", nil)
		req.SetPathValue("chatId", "chat-rec")
		req = withWorkspaceUser(req, userID, wsID, "OWNER")
		rr := httptest.NewRecorder()
		handler.ChatMessages(rr, req)
		return rr
	}

	rr := get(h)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the IPC 500 passed through", rr.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body["code"] != historyUnavailableCode || body["request_id"] != "req_ipc" || body["messages"] != nil {
		t.Fatalf("body = %v", body)
	}

	ipcStatus.Store(http.StatusOK)
	rr = get(h)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"run_state"`) || !strings.Contains(rr.Body.String(), `"revision":0`) {
		t.Fatalf("empty chat = %d %s", rr.Code, rr.Body.String())
	}

	down := NewProxyHandler(h.db, newTestLogger(), "/tmp/no-such-socket-chat-rec")
	rr = get(down)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("unreachable status = %d", rr.Code)
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body["code"] != historyUnavailableCode || !strings.HasPrefix(rr.Header().Get("X-Request-Id"), "req_") || body["request_id"] != rr.Header().Get("X-Request-Id") {
		t.Fatalf("unreachable body = %v header %q", body, rr.Header().Get("X-Request-Id"))
	}
}

// Chat v5: the versions mode reaches the transcript read as asked (1 or
// superseded); anything else is the plain read.
func TestChatMessages_PassesTheVersionsMode(t *testing.T) {
	queries := make(chan string, 8)
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query().Get("versions")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chat_id":"chat-ver","messages":[],"revision":0,"last_message_id":""}`))
	}))
	h, userID, wsID, _, agentID := covProxyRig(t, sock)
	if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title) VALUES ('chat-ver', ?, ?, ?, 'x')`, agentID, wsID, userID); err != nil {
		t.Fatal(err)
	}
	for asked, want := range map[string]string{"": "", "1": "1", "superseded": "superseded", "all": ""} {
		req := httptest.NewRequest("GET", "/x?versions="+asked, nil)
		req.SetPathValue("chatId", "chat-ver")
		req = withWorkspaceUser(req, userID, wsID, "OWNER")
		rr := httptest.NewRecorder()
		h.ChatMessages(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("versions=%q: %d %s", asked, rr.Code, rr.Body.String())
		}
		if got := <-queries; got != want {
			t.Fatalf("versions=%q reached the transcript read as %q, want %q", asked, got, want)
		}
	}
}
