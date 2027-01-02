package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

// fakeChatSubmitter stands in for the hub: it saves the human turn the way the
// chat bridge does (a conversation_messages row) and answers its id.
type fakeChatSubmitter struct {
	h       *ChatStartHandler
	calls   atomic.Int32
	err     error // returned instead of saving, when set
	saveErr error // saved, then returned (the answer was lost)
	// hold, when set, blocks the send of a message with content holdContent
	// until it is closed (a slow cold start).
	hold        chan struct{}
	holdContent string
	lastOpt     atomic.Pointer[ws.ChatMessageOption]
	// queueBusy plays an agent busy with another run: a send that opted in
	// (QueueIfBusy) is queued in the chat's real queue under its client
	// message id, as the bridge does, and any other is refused with
	// agent_busy.
	queueBusy bool
	// answer, when set, is returned as is (a duplicate client message id).
	answer *ws.SubmitResult
}

func (f *fakeChatSubmitter) SubmitChatMessage(ctx context.Context, userID, chatID, content string, opt ws.ChatMessageOption) (ws.SubmitResult, error) {
	f.lastOpt.Store(&opt)
	if f.hold != nil && content == f.holdContent {
		select {
		case <-f.hold:
		case <-ctx.Done():
			return ws.SubmitResult{}, ctx.Err()
		}
	}
	n := f.calls.Add(1)
	if f.answer != nil {
		return *f.answer, f.err
	}
	if f.queueBusy {
		if !opt.QueueIfBusy {
			return ws.SubmitResult{}, ws.ErrAgentBusy
		}
		item, _, err := chatqueue.NewStore(f.h.db).EnqueueItem(ctx, chatqueue.NewItem{ChatID: chatID, UserID: userID, Content: content, ClientMessageID: opt.ClientMessageID})
		if err != nil {
			return ws.SubmitResult{}, err
		}
		return ws.SubmitResult{Queued: true, QueuedItemID: item.ID}, nil
	}
	if f.err != nil {
		return ws.SubmitResult{}, f.err
	}
	id := "msg-" + chatID + "-" + string(rune('0'+n))
	if _, err := f.h.db.ExecContext(ctx, `INSERT INTO conversation_messages (id, session_id, agent_id, role, content) SELECT ?, ?, agent_id, 'user', ? FROM chats WHERE id = ?`, id, chatID, content, chatID); err != nil {
		return ws.SubmitResult{}, err
	}
	if f.saveErr != nil {
		return ws.SubmitResult{}, f.saveErr
	}
	return ws.SubmitResult{MessageID: id}, nil
}

func (f *fakeChatSubmitter) ChatRunActive(string, string) bool { return false }

func newChatStartFixture(t *testing.T, ipc http.HandlerFunc) (*ChatStartHandler, *fakeChatSubmitter, string, string, string) {
	t.Helper()
	sock := ""
	if ipc != nil {
		sock = newUnixIPCServer(t, ipc)
	}
	proxy := newProxyHandlerForTest(t, sock)
	userID := seedTestUser(t, proxy.db)
	wsID := seedTestWorkspace(t, proxy.db, userID)
	if _, err := proxy.db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('crew-st', ?, 'Crew', 'crew-st')`, wsID); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
	if _, err := proxy.db.Exec(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, status) VALUES ('agent-st', ?, 'crew-st', 'Scout', 'scout', 'IDLE'), ('agent-other', ?, 'crew-st', 'Opsy', 'opsy', 'IDLE')`, wsID, wsID); err != nil {
		t.Fatalf("seed agents: %v", err)
	}
	fake := &fakeChatSubmitter{}
	h := NewChatStartHandler(proxy.db, newTestLogger(), proxy, fake)
	fake.h = h
	return h, fake, userID, wsID, "agent-st"
}

type chatStartReq struct {
	key, content string
	send         bool
	queueIfBusy  bool
	// clientMessageID, when set, is sent as client_message_id.
	clientMessageID string
	files           map[string]string
	agentID         string
	userID          string
	role            string
}

func doChatStart(t *testing.T, h *ChatStartHandler, wsID string, in chatStartReq) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	var contentType string
	if len(in.files) > 0 {
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("client_request_id", in.key)
		_ = mw.WriteField("content", in.content)
		if in.send {
			_ = mw.WriteField("send", "true")
		}
		if in.queueIfBusy {
			_ = mw.WriteField("queue_if_busy", "true")
		}
		for name, data := range in.files {
			fw, err := mw.CreateFormFile("file", name)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte(data))
		}
		_ = mw.Close()
		contentType = mw.FormDataContentType()
	} else {
		fields := map[string]any{"client_request_id": in.key, "content": in.content, "send": in.send, "queue_if_busy": in.queueIfBusy}
		if in.clientMessageID != "" {
			fields["client_message_id"] = in.clientMessageID
		}
		_ = json.NewEncoder(&body).Encode(fields)
		contentType = "application/json"
	}
	agentID := in.agentID
	if agentID == "" {
		agentID = "agent-st"
	}
	role := in.role
	if role == "" {
		role = "MANAGER"
	}
	r := httptest.NewRequest("POST", "/api/v1/agents/"+agentID+"/chats/start", &body)
	r.Header.Set("Content-Type", contentType)
	r.SetPathValue("agentId", agentID)
	if in.userID != "-" {
		user := in.userID
		if user == "" {
			user = "test-user-id"
		}
		r = withWorkspaceUser(r, user, wsID, role)
	}
	rr := httptest.NewRecorder()
	h.Start(rr, r)
	out := map[string]any{}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr, out
}

func chatStartCount(t *testing.T, h *ChatStartHandler, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// Same key twice: one chat, one message, the second answer names both.
func TestChatStart_SameKeyTwiceIsOneChatOneMessage(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	req := chatStartReq{key: "key-double-click", content: "Find overdue loans", send: true}

	first, a := doChatStart(t, h, wsID, req)
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body=%s", first.Code, first.Body.String())
	}
	second, b := doChatStart(t, h, wsID, req)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200; body=%s", second.Code, second.Body.String())
	}
	if a["chat_id"] == "" || a["chat_id"] != b["chat_id"] || a["message_id"] == "" || a["message_id"] != b["message_id"] {
		t.Fatalf("answers differ: %v vs %v", a, b)
	}
	if b["replayed"] != true || b["state"] != "sent" {
		t.Fatalf("second answer = %v, want replayed sent", b)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message sent %d times, want 1", got)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE agent_id = 'agent-st'`); n != 1 {
		t.Fatalf("chats = %d, want 1", n)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM conversation_messages WHERE session_id = ?`, a["chat_id"]); n != 1 {
		t.Fatalf("messages = %d, want 1", n)
	}
	var origin string
	_ = h.db.QueryRow(`SELECT origin FROM chats WHERE id = ?`, a["chat_id"]).Scan(&origin)
	if origin != "UI" {
		t.Fatalf("origin = %q, want UI", origin)
	}
}

// A double click lands two requests at once: still one chat, one message.
func TestChatStart_ConcurrentSameKey(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	req := chatStartReq{key: "key-concurrent", content: "Hello", send: true}
	var wg sync.WaitGroup
	ids := make([]any, 4)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, out := doChatStart(t, h, wsID, req)
			ids[i] = out["message_id"]
		}(i)
	}
	wg.Wait()
	for _, id := range ids {
		if id == nil || id != ids[0] {
			t.Fatalf("message ids differ: %v", ids)
		}
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message sent %d times, want 1", got)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE agent_id = 'agent-st'`); n != 1 {
		t.Fatalf("chats = %d, want 1", n)
	}
}

// The upload fails after the chat exists: the answer names the chat, the retry
// with the same key finishes it, and nothing is duplicated.
func TestChatStart_FailureBetweenCreateAndAttachmentResumes(t *testing.T) {
	var ipcCalls atomic.Int32
	h, fake, _, wsID, _ := newChatStartFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		// The first send's files go to the blob store; nothing may reach the
		// agent's output tree through crewshipd.
		ipcCalls.Add(1)
		writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
	})
	// The seam: a storage root that cannot hold a directory makes the blob
	// write fail after the chat exists.
	goodRoot := h.proxy.storagePath
	badRoot := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badRoot, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.proxy.SetStoragePath(badRoot)
	prepare := chatStartReq{key: "key-attach-retry", files: map[string]string{"Loan book.xlsx": "PK\x03\x04"}}

	rr, out := doChatStart(t, h, wsID, prepare)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("failed upload status = %d; body=%s", rr.Code, rr.Body.String())
	}
	chatID, _ := out["chat_id"].(string)
	if chatID == "" {
		t.Fatalf("failure must name the chat: %s", rr.Body.String())
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM attachments WHERE chat_id = ?`, chatID); n != 0 {
		t.Fatalf("failed upload left %d attachment rows", n)
	}

	h.proxy.SetStoragePath(goodRoot)
	for i := 0; i < 2; i++ { // the retry, and a repeat of it
		rr, out = doChatStart(t, h, wsID, prepare)
		if rr.Code != http.StatusOK || out["chat_id"] != chatID {
			t.Fatalf("retry %d: status=%d chat=%v want %s; body=%s", i, rr.Code, out["chat_id"], chatID, rr.Body.String())
		}
		atts, _ := out["attachments"].([]any)
		if len(atts) != 1 {
			t.Fatalf("retry %d: attachments = %v", i, out["attachments"])
		}
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM attachments WHERE chat_id = ? AND state = 'stored'`, chatID); n != 1 {
		t.Fatalf("stored attachments = %d, want 1", n)
	}

	rr, out = doChatStart(t, h, wsID, chatStartReq{key: "key-attach-retry", content: "Read the loan book", send: true})
	if rr.Code != http.StatusOK || out["chat_id"] != chatID || out["state"] != "sent" {
		t.Fatalf("send: status=%d out=%v", rr.Code, out)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats WHERE agent_id = 'agent-st'`); n != 1 {
		t.Fatalf("chats = %d, want 1", n)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message sent %d times, want 1", got)
	}
	if n := ipcCalls.Load(); n != 0 {
		t.Fatalf("the first send called crewshipd IPC %d time(s); its files belong in the blob store", n)
	}
	var storage string
	if err := h.db.QueryRow(`SELECT storage FROM attachments WHERE chat_id = ?`, chatID).Scan(&storage); err != nil || storage != attachmentStorageBlob {
		t.Fatalf("storage = %q (%v), want blob", storage, err)
	}
}

// The message was saved but the answer was lost (timeout): the retry finds the
// saved message and does not send again.
func TestChatStart_LostAnswerIsNotSentTwice(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.saveErr = context.DeadlineExceeded
	req := chatStartReq{key: "key-lost-answer", content: "Hi", send: true}

	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || out["state"] != "sending" {
		t.Fatalf("first: status=%d out=%v", rr.Code, out)
	}
	fake.saveErr = nil
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusOK || again["state"] != "sent" || again["chat_id"] != out["chat_id"] || again["message_id"] == "" {
		t.Fatalf("retry: status=%d out=%v", rr.Code, again)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message sent %d times, want 1", got)
	}
}

// F11: the agent is free but the server has no run place. The refusal is a
// 429 server_capacity, not agent_busy, and a retry may still send.
func TestChatStart_ServerCapacityRefusesWith429(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.err = fmt.Errorf("agent a1: %w: %w", ws.ErrServerCapacity, ws.ErrAgentBusy)
	req := chatStartReq{key: "key-server-full", content: "Hi", send: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusTooManyRequests || out["code"] != ws.ServerCapacityCode || out["chat_id"] == "" {
		t.Fatalf("server full: status=%d out=%v", rr.Code, out)
	}
	fake.err = fmt.Errorf("agent a1: %w: %w: %w", ws.ErrCrewCapacity, ws.ErrServerCapacity, ws.ErrAgentBusy)
	rr, crew := doChatStart(t, h, wsID, chatStartReq{key: "key-crew-full", content: "Hi", send: true})
	if text, _ := crew["error"].(string); rr.Code != http.StatusTooManyRequests || crew["code"] != ws.ServerCapacityCode || crew[ws.CapacityScopeKey] != ws.CapacityScopeCrew || !strings.Contains(text, "crew") {
		t.Fatalf("crew full: status=%d out=%v", rr.Code, crew)
	}
	fake.err = nil
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusOK || again["chat_id"] != out["chat_id"] || again["state"] != "sent" {
		t.Fatalf("retry: status=%d out=%v", rr.Code, again)
	}
}

// A refusal that saved nothing keeps the chat and lets the retry send.
func TestChatStart_BusyThenRetrySends(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.err = ws.ErrAgentBusy
	req := chatStartReq{key: "key-busy-retry", content: "Hi", send: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusConflict || out["code"] != "agent_busy" || out["chat_id"] == "" {
		t.Fatalf("busy: status=%d out=%v", rr.Code, out)
	}
	fake.err = nil
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusOK || again["chat_id"] != out["chat_id"] || again["state"] != "sent" {
		t.Fatalf("retry: status=%d out=%v", rr.Code, again)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM conversation_messages WHERE session_id = ?`, out["chat_id"]); n != 1 {
		t.Fatalf("messages = %d, want 1", n)
	}
}

func TestChatStart_Auth(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-anon-0001", content: "x", send: true, userID: "-"})
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rr.Code)
		}
	})
	t.Run("restricted member keeps the standard flow", func(t *testing.T) {
		h, fake, _, wsID, _ := newChatStartFixture(t, nil)
		if _, err := h.db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('guest', 'g@example.com', 'G')`); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('m-guest', ?, 'guest', 'MEMBER', 'restricted')`, wsID); err != nil {
			t.Fatal(err)
		}
		rr, out := doChatStart(t, h, wsID, chatStartReq{key: "key-restricted", content: "x", send: true, userID: "guest", role: "MEMBER"})
		if rr.Code != http.StatusForbidden || out["code"] != "restricted_member" {
			t.Fatalf("status=%d out=%v", rr.Code, out)
		}
		if fake.calls.Load() != 0 || chatStartCount(t, h, `SELECT COUNT(*) FROM chats`) != 0 {
			t.Fatal("a refused request created or sent something")
		}
	})
	t.Run("not a workspace member", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		if _, err := h.db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('stranger', 's@example.com', 'S')`); err != nil {
			t.Fatal(err)
		}
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-stranger", content: "x", send: true, userID: "stranger"})
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rr.Code)
		}
	})
	t.Run("files need the create role", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-viewer-files", role: "VIEWER", files: map[string]string{"a.txt": "a"}})
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rr.Code)
		}
	})
	t.Run("a multipart start without the create role is refused before its body is read", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		body := &countingReader{r: strings.NewReader("--x\r\n")}
		r := httptest.NewRequest("POST", "/api/v1/agents/agent-st/chats/start", body)
		r.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		r.SetPathValue("agentId", "agent-st")
		r = withWorkspaceUser(r, "test-user-id", wsID, "VIEWER")
		rr := httptest.NewRecorder()
		h.Start(rr, r)
		if rr.Code != http.StatusForbidden || body.n != 0 {
			t.Fatalf("status = %d after reading %d bytes, want 403 before any", rr.Code, body.n)
		}
	})
	t.Run("unknown agent", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-unknown-agent", content: "x", send: true, agentID: "nope"})
		if rr.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rr.Code)
		}
	})
	t.Run("a key reused for another agent is a conflict", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		if rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-two-agents", content: "x", send: true}); rr.Code != http.StatusCreated {
			t.Fatalf("first status = %d", rr.Code)
		}
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "key-two-agents", content: "x", send: true, agentID: "agent-other"})
		if rr.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", rr.Code)
		}
	})
	t.Run("another person's key is not shared", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		if _, err := h.db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('u2', 'u2@example.com', 'U2')`); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m2', ?, 'u2', 'MEMBER')`, wsID); err != nil {
			t.Fatal(err)
		}
		_, a := doChatStart(t, h, wsID, chatStartReq{key: "key-shared-0001", content: "x", send: true})
		_, b := doChatStart(t, h, wsID, chatStartReq{key: "key-shared-0001", content: "x", send: true, userID: "u2", role: "MEMBER"})
		if a["chat_id"] == nil || b["chat_id"] == nil || a["chat_id"] == b["chat_id"] {
			t.Fatalf("two people with one key must get two chats: %v %v", a, b)
		}
	})
	t.Run("invalid key", func(t *testing.T) {
		h, _, _, wsID, _ := newChatStartFixture(t, nil)
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: "short", content: "x", send: true})
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rr.Code)
		}
	})
}

// A slow first send (cold start) holds only its own key: requests with other
// keys, which could have shared a lock stripe before, finish meanwhile; the
// slow one's duplicate waits and then replays its outcome.
func TestChatStart_SlowSendDoesNotBlockOtherKeys(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.hold, fake.holdContent = make(chan struct{}), "slow"
	slow := make(chan map[string]any, 2)
	go func() {
		_, out := doChatStart(t, h, wsID, chatStartReq{key: "key-slow-0001", content: "slow", send: true})
		slow <- out
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.inflightMu.Lock()
		n := len(h.inflight)
		h.inflightMu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow request never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	go func() {
		_, out := doChatStart(t, h, wsID, chatStartReq{key: "key-slow-0001", content: "slow", send: true})
		slow <- out
	}()
	for i := 0; i < 8; i++ {
		done := make(chan struct{})
		go func(i int) {
			defer close(done)
			rr, out := doChatStart(t, h, wsID, chatStartReq{key: "key-fast-000" + string(rune('0'+i)), content: "fast", send: true})
			if rr.Code != http.StatusCreated || out["state"] != "sent" {
				t.Errorf("fast request %d: %d %v", i, rr.Code, out)
			}
		}(i)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d with another key waited for the slow send", i)
		}
	}
	close(fake.hold)
	a, b := <-slow, <-slow
	if a["message_id"] == nil || a["message_id"] != b["message_id"] {
		t.Fatalf("slow request and its duplicate answered %v and %v", a, b)
	}
	if got := chatStartCount(t, h, `SELECT COUNT(*) FROM conversation_messages WHERE content = 'slow'`); got != 1 {
		t.Fatalf("slow message saved %d times, want 1", got)
	}
}

// The first message is bound to the session that sent it, as on the socket:
// its run and a credential wait end when that session is revoked.
func TestChatStart_SendIsBoundToTheSession(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	source := auth.OriginalCredential{UserID: "test-user-id", Kind: "cli_token", ID: "tok-1", Binding: "sha256:" + strings.Repeat("a", 64), UserAuthorityRevision: "1"}
	var body bytes.Buffer
	_ = json.NewEncoder(&body).Encode(map[string]any{"client_request_id": "key-bound", "content": "Find overdue loans", "send": true})
	r := httptest.NewRequest("POST", "/api/v1/agents/agent-st/chats/start", &body)
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("agentId", "agent-st")
	r = withWorkspaceUser(r, "test-user-id", wsID, "MANAGER")
	r = r.WithContext(auth.WithOriginalCredential(r.Context(), source))
	rr := httptest.NewRecorder()
	h.Start(rr, r)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if got := fake.lastOpt.Load(); got == nil || got.ReceivedAt.IsZero() || got.OriginalCredential != source {
		t.Fatalf("send carried %+v, want the session credential %+v", got, source)
	}
}

// An opted-in first send whose agent is busy elsewhere is queued: 202
// state "queued" with the item id, recorded against the key, so a retry with
// the same key answers the same item and never queues a second copy.
func TestChatStart_QueuedIsAcceptedAndRetryIsIdempotent(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	req := chatStartReq{key: "key-queued-first", content: "Hi", send: true, queueIfBusy: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || out["state"] != "queued" || out["item_id"] == nil || out["chat_id"] == "" || out["message_id"] != nil {
		t.Fatalf("queued: status=%d out=%v", rr.Code, out)
	}
	if opt := fake.lastOpt.Load(); opt == nil || !opt.QueueIfBusy || opt.ClientMessageID != req.key {
		t.Fatalf("the opt-in and the key as client message id did not reach the send: %+v", opt)
	}
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || again["state"] != "queued" || again["item_id"] != out["item_id"] || again["chat_id"] != out["chat_id"] || again["replayed"] != true {
		t.Fatalf("retry: status=%d out=%v", rr.Code, again)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message submitted %d times, want 1 (one queue item)", got)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE chat_id = ? AND queued_item_id = ? AND message_id IS NULL`, out["chat_id"], out["item_id"]); n != 1 {
		t.Fatalf("queued key rows = %d, want 1", n)
	}
	// The queued chat is a real chat the person was told about: listed.
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chats c WHERE c.id = ? AND `+chatStartVisibleSQL, out["chat_id"]); n != 1 {
		t.Fatal("a chat whose first message is queued must be listed")
	}

	// The queue ran the message: the item left the queue and the key now
	// answers it as sent.
	if _, err := h.db.Exec(`DELETE FROM chat_queued_messages WHERE id = ?`, out["item_id"]); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO conversation_messages (id, session_id, agent_id, role, content) VALUES ('msg-from-queue', ?, 'agent-st', 'user', 'Hi')`, out["chat_id"]); err != nil {
		t.Fatal(err)
	}
	rr, sent := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusOK || sent["state"] != "sent" || sent["message_id"] != "msg-from-queue" || sent["chat_id"] != out["chat_id"] {
		t.Fatalf("after the queue ran: status=%d out=%v", rr.Code, sent)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message submitted %d times after the queue ran, want 1", got)
	}
}

// A client that did not opt in (the CLI, older pages) keeps the agent_busy
// refusal: nothing is queued and a retry may send.
func TestChatStart_NoOptInKeepsAgentBusy(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	req := chatStartReq{key: "key-legacy-busy", content: "Hi", send: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusConflict || out["code"] != "agent_busy" || out["item_id"] != nil {
		t.Fatalf("legacy busy: status=%d out=%v", rr.Code, out)
	}
	if opt := fake.lastOpt.Load(); opt == nil || opt.QueueIfBusy {
		t.Fatalf("a send without the opt-in asked to queue: %+v", opt)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE queued_item_id IS NOT NULL`); n != 0 {
		t.Fatalf("queued keys = %d, want 0", n)
	}
}

// F12: the queue item is recorded against the key in a second write after
// the enqueue. When that write fails, the client still got 202 queued; its
// retry with the same key sends the same client message id, and the queue
// answers the item it already holds instead of queuing a second copy.
func TestChatStart_QueuedRetryAfterLostRecordQueuesOnce(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	if _, err := h.db.Exec(`CREATE TRIGGER fail_record_queued BEFORE UPDATE OF queued_item_id ON chat_start_requests
		BEGIN SELECT RAISE(ABORT, 'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	req := chatStartReq{key: "key-lost-record", content: "Hi", send: true, queueIfBusy: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || out["state"] != "queued" || out["item_id"] == nil {
		t.Fatalf("queued: status=%d out=%v", rr.Code, out)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE queued_item_id IS NOT NULL`); n != 0 {
		t.Fatalf("the failing record wrote %d rows", n)
	}
	if _, err := h.db.Exec(`DROP TRIGGER fail_record_queued`); err != nil {
		t.Fatal(err)
	}
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || again["state"] != "queued" || again["item_id"] != out["item_id"] || again["chat_id"] != out["chat_id"] {
		t.Fatalf("retry: status=%d out=%v, want the same queued item %v", rr.Code, again, out["item_id"])
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ?`, out["chat_id"]); n != 1 {
		t.Fatalf("queue items = %d, want 1", n)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE chat_id = ? AND queued_item_id = ?`, out["chat_id"], out["item_id"]); n != 1 {
		t.Fatalf("the retry did not record the item: %d rows", n)
	}
}

// A request's own client_message_id is the queue item's id for the sender;
// an id outside send_message's rule is refused before anything is created.
func TestChatStart_ClientMessageIDIsCarriedAndValidated(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	post := func(key, clientMessageID string) *httptest.ResponseRecorder {
		rr, _ := doChatStart(t, h, wsID, chatStartReq{key: key, content: "Hi", send: true, queueIfBusy: true, clientMessageID: clientMessageID})
		return rr
	}
	if rr := post("key-own-cmid", "cm:01J0-ab_c.d"); rr.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if opt := fake.lastOpt.Load(); opt == nil || opt.ClientMessageID != "cm:01J0-ab_c.d" {
		t.Fatalf("send carried %+v, want the request's client_message_id", opt)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_queued_messages WHERE client_message_id = 'cm:01J0-ab_c.d'`); n != 1 {
		t.Fatalf("queued under the client id: %d, want 1", n)
	}
	if rr := post("key-bad-cmid", "has space"); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid client_message_id: status %d, want 400", rr.Code)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE client_request_id = 'key-bad-cmid'`); n != 0 {
		t.Fatal("an invalid request created a chat")
	}
}

// Stale item: the queued first message was removed before it ran. A retry
// with the key answers a clear 409 queued_removed, never the old item id,
// and queues nothing again.
func TestChatStart_QueuedItemRemovedAnswersClearState(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	req := chatStartReq{key: "key-removed-item", content: "Hi", send: true, queueIfBusy: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || out["item_id"] == nil {
		t.Fatalf("queued: status=%d out=%v", rr.Code, out)
	}
	if _, err := h.db.Exec(`DELETE FROM chat_queued_messages WHERE id = ?`, out["item_id"]); err != nil {
		t.Fatal(err)
	}
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusConflict || again["code"] != "queued_removed" || again["chat_id"] != out["chat_id"] || again["item_id"] != nil {
		t.Fatalf("retry after removal: status=%d out=%v", rr.Code, again)
	}
	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("message submitted %d times, want 1", got)
	}
	if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_queued_messages WHERE chat_id = ?`, out["chat_id"]); n != 0 {
		t.Fatalf("the retry queued the removed message again: %d items", n)
	}
}

// The queue saves the first message and then deletes its row. A retry whose
// transcript read falls before the save and whose queue read falls after
// the delete must answer the saved message, not queued_removed.
func TestChatStart_QueuedRetryDuringDequeueAnswersSent(t *testing.T) {
	h, fake, _, wsID, _ := newChatStartFixture(t, nil)
	fake.queueBusy = true
	req := chatStartReq{key: "key-dequeue-race", content: "Hi", send: true, queueIfBusy: true}
	rr, out := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusAccepted || out["item_id"] == nil {
		t.Fatalf("queued: status=%d out=%v", rr.Code, out)
	}
	h.betweenQueuedReads = func() {
		h.betweenQueuedReads = nil
		if _, err := h.db.Exec(`INSERT INTO conversation_messages (id, session_id, agent_id, role, content) VALUES ('msg-raced', ?, 'agent-st', 'user', 'Hi')`, out["chat_id"]); err != nil {
			t.Error(err)
		}
		if _, err := h.db.Exec(`DELETE FROM chat_queued_messages WHERE id = ?`, out["item_id"]); err != nil {
			t.Error(err)
		}
	}
	rr, again := doChatStart(t, h, wsID, req)
	if rr.Code != http.StatusOK || again["state"] != "sent" || again["message_id"] != "msg-raced" {
		t.Fatalf("retry during dequeue: status=%d out=%v, want sent msg-raced", rr.Code, again)
	}
}

// Safe retry: the send repeated a client message id the server had already
// accepted (its earlier answer and record were lost). The original is
// answered and recorded against the key, marked duplicate, and nothing is
// sent again.
func TestChatStart_DuplicateClientMessageIDAnswersTheOriginal(t *testing.T) {
	for name, c := range map[string]struct {
		answer    ws.SubmitResult
		err       error
		status    int
		state     string
		code      string
		recordCol string
	}{
		"saved":       {answer: ws.SubmitResult{Duplicate: true, MessageID: "msg-orig"}, status: http.StatusOK, state: "sent", recordCol: "message_id"},
		"queued":      {answer: ws.SubmitResult{Duplicate: true, Queued: true, QueuedItemID: "cq_orig"}, status: http.StatusAccepted, state: "queued", recordCol: "queued_item_id"},
		"removed":     {answer: ws.SubmitResult{Duplicate: true, Removed: true, QueuedItemID: "cq_gone"}, status: http.StatusConflict, code: "queued_removed"},
		"in progress": {err: ws.ErrSendInProgress, status: http.StatusConflict, code: "in_progress"},
	} {
		t.Run(name, func(t *testing.T) {
			h, fake, _, wsID, _ := newChatStartFixture(t, nil)
			answer := c.answer
			fake.answer, fake.err = &answer, c.err
			rr, out := doChatStart(t, h, wsID, chatStartReq{key: "key-dup-" + strings.ReplaceAll(name, " ", "-"), content: "Hi", send: true, queueIfBusy: true, clientMessageID: "cm-dup"})
			if rr.Code != c.status {
				t.Fatalf("status %d, want %d: %s", rr.Code, c.status, rr.Body.String())
			}
			if c.code != "" {
				if out["code"] != c.code {
					t.Fatalf("code %v, want %s", out["code"], c.code)
				}
				return
			}
			if out["state"] != c.state || out["duplicate"] != true || out["replayed"] != true {
				t.Fatalf("answer %v, want state %s, duplicate", out, c.state)
			}
			if n := chatStartCount(t, h, `SELECT COUNT(*) FROM chat_start_requests WHERE `+c.recordCol+` IS NOT NULL AND chat_id = ?`, out["chat_id"]); n != 1 {
				t.Fatalf("the original was not recorded against the key (%s)", c.recordCol)
			}
		})
	}
}
