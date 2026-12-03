package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// fakeRerunStarter answers each start with result once release is closed.
type fakeRerunStarter struct {
	starts   atomic.Int32
	release  chan struct{}
	result   ws.RerunResult
	startErr error
	mu       sync.Mutex
	got      []ws.RerunRequest
	content  []string
}

func (f *fakeRerunStarter) StartChatRerun(_ context.Context, _, _, content string, req ws.RerunRequest, _ auth.OriginalCredential) (<-chan ws.RerunResult, error) {
	if f.startErr != nil {
		return nil, f.startErr
	}
	f.starts.Add(1)
	f.mu.Lock()
	f.got = append(f.got, req)
	f.content = append(f.content, content)
	f.mu.Unlock()
	out := make(chan ws.RerunResult, 1)
	go func() {
		if f.release != nil {
			<-f.release
		}
		out <- f.result
	}()
	return out, nil
}

func admitted() ws.RerunResult {
	return ws.RerunResult{Admission: &ws.RerunAdmission{RunID: "run-2", TriggerMessageID: "msg-u", SupersededMessageIDs: []string{"msg-a"}, Revision: 5}}
}

type rerunFixture struct {
	db     *sql.DB
	user   string
	wsID   string
	chatID string
}

func newRerunFixture(t *testing.T) rerunFixture {
	t.Helper()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedCrewRow(t, db, "crew-r", wsID, "C", "c-rerun")
	seedAgentRow(t, db, "agent-r", wsID, "crew-r", "A", "a-rerun", "AGENT")
	seedAgentRow(t, db, "agent-other", wsID, "crew-r", "B", "b-rerun", "AGENT")
	const chatID = "chat-rerun"
	if _, err := db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title) VALUES (?, 'agent-r', ?, ?, 'r')`, chatID, wsID, userID); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	return rerunFixture{db: db, user: userID, wsID: wsID, chatID: chatID}
}

func (f rerunFixture) do(t *testing.T, h *ChatRerunHandler, route, agentID, key, body string, mutate ...func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/chats/"+f.chatID+"/"+route, strings.NewReader(body))
	req.SetPathValue("agentId", agentID)
	req.SetPathValue("chatId", f.chatID)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req = withWorkspaceUser(req, f.user, f.wsID, "OWNER")
	for _, m := range mutate {
		req = m(req)
	}
	rr := httptest.NewRecorder()
	if route == "edit-last" {
		h.EditLast(rr, req)
	} else {
		h.AnswerAgain(rr, req)
	}
	return rr
}

func TestChatRerun_AcceptedAndIdempotentRetry(t *testing.T) {
	f := newRerunFixture(t)
	starter := &fakeRerunStarter{result: admitted()}
	h := NewChatRerunHandler(f.db, starter, nil)
	body := `{"turn_id":"msg-a","expected_revision":4}`

	first := f.do(t, h, "answer-again", "agent-r", "key-1", body)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first: %d %s", first.Code, first.Body)
	}
	var accepted RerunAccepted
	if err := json.Unmarshal(first.Body.Bytes(), &accepted); err != nil || accepted.Status != "accepted" || accepted.Kind != ws.RerunAnswerAgain || accepted.RunID != "run-2" || accepted.Revision != 5 || len(accepted.SupersededMessageIDs) != 1 {
		t.Fatalf("202 body = %s (%v)", first.Body, err)
	}
	if starter.got[0].TurnID != "msg-a" || starter.got[0].ExpectedRevision == nil || *starter.got[0].ExpectedRevision != 4 || starter.got[0].Kind != ws.RerunAnswerAgain {
		t.Fatalf("start request = %+v", starter.got[0])
	}

	// Retry (a double click, or a retry after a lost response): same body,
	// same result, no second run — also from a fresh handler (restart).
	for _, handler := range []*ChatRerunHandler{h, NewChatRerunHandler(f.db, starter, nil)} {
		again := f.do(t, handler, "answer-again", "agent-r", "key-1", body)
		if again.Code != http.StatusAccepted || again.Header().Get("Idempotent-Replayed") != "true" || strings.TrimSpace(again.Body.String()) != strings.TrimSpace(first.Body.String()) {
			t.Fatalf("retry: %d %q %s", again.Code, again.Header().Get("Idempotent-Replayed"), again.Body)
		}
	}
	if n := starter.starts.Load(); n != 1 {
		t.Fatalf("retries started %d runs, want 1", n)
	}
	// The same key with another body is a client bug.
	if rr := f.do(t, h, "answer-again", "agent-r", "key-1", `{"turn_id":"msg-b"}`); rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "idempotency_key_reused") {
		t.Fatalf("reused key: %d %s", rr.Code, rr.Body)
	}
}

func TestChatRerun_DoubleClickStartsOneRun(t *testing.T) {
	f := newRerunFixture(t)
	starter := &fakeRerunStarter{result: admitted(), release: make(chan struct{})}
	h := NewChatRerunHandler(f.db, starter, nil)
	body := `{"message_id":"msg-u","content":"what about the blimp","expected_revision":4}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = f.do(t, h, "edit-last", "agent-r", "key-dbl", body).Code
		}()
	}
	waitFor := time.Now().Add(2 * time.Second)
	for starter.starts.Load() == 0 && time.Now().Before(waitFor) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(starter.release)
	wg.Wait()
	if codes[0] != http.StatusAccepted || codes[1] != http.StatusAccepted || starter.starts.Load() != 1 {
		t.Fatalf("codes %v, starts %d", codes, starter.starts.Load())
	}
	if starter.content[0] != "what about the blimp" || starter.got[0].Kind != ws.RerunEditLast || starter.got[0].TurnID != "msg-u" {
		t.Fatalf("edit start = %+v %q", starter.got[0], starter.content[0])
	}
}

func TestChatRerun_SlowAdmissionAnswers503ThenTheRetryGetsIt(t *testing.T) {
	f := newRerunFixture(t)
	starter := &fakeRerunStarter{result: admitted(), release: make(chan struct{})}
	h := NewChatRerunHandler(f.db, starter, nil)
	h.admitWait = 20 * time.Millisecond
	body := `{"turn_id":"msg-a"}`
	if rr := f.do(t, h, "answer-again", "agent-r", "key-slow", body); rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "rerun_pending") {
		t.Fatalf("slow: %d %s", rr.Code, rr.Body)
	}
	close(starter.release)
	h.admitWait = 2 * time.Second
	if rr := f.do(t, h, "answer-again", "agent-r", "key-slow", body); rr.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body)
	}
	if starter.starts.Load() != 1 {
		t.Fatalf("starts = %d", starter.starts.Load())
	}
}

func TestChatRerun_ConflictsAre409WithReason(t *testing.T) {
	f := newRerunFixture(t)
	for _, reason := range []string{ws.RerunNotLastTurn, ws.RerunConversationChanged, ws.RerunRunActive} {
		t.Run(reason, func(t *testing.T) {
			starter := &fakeRerunStarter{result: ws.RerunResult{Err: &ws.RerunRefusal{Reason: reason, Message: "no", Revision: 7}}}
			h := NewChatRerunHandler(f.db, starter, nil)
			rr := f.do(t, h, "answer-again", "agent-r", "key-"+reason, `{"turn_id":"msg-a"}`)
			var conflict RerunConflict
			_ = json.Unmarshal(rr.Body.Bytes(), &conflict)
			if rr.Code != http.StatusConflict || conflict.Reason != reason || conflict.Revision != 7 || conflict.Error == "" {
				t.Fatalf("%d %s", rr.Code, rr.Body)
			}
			// A lasting refusal is the key's answer: the retry receives it and
			// starts nothing. A run still active is not kept, so the retry
			// tries again.
			wantStarts := int32(1)
			if reason == ws.RerunRunActive {
				wantStarts = 2
			}
			if again := f.do(t, h, "answer-again", "agent-r", "key-"+reason, `{"turn_id":"msg-a"}`); again.Code != http.StatusConflict || starter.starts.Load() != wantStarts {
				t.Fatalf("retry %d, starts %d, want %d", again.Code, starter.starts.Load(), wantStarts)
			}
		})
	}
	// A run already holding the chat's Stop key: 409 run_active, not stored.
	busy := &fakeRerunStarter{startErr: &ws.RerunRefusal{Reason: ws.RerunRunActive, Message: "running"}}
	h := NewChatRerunHandler(f.db, busy, nil)
	if rr := f.do(t, h, "answer-again", "agent-r", "key-busy", `{"turn_id":"msg-a"}`); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), ws.RerunRunActive) {
		t.Fatalf("run active: %d %s", rr.Code, rr.Body)
	}
	free := NewChatRerunHandler(f.db, &fakeRerunStarter{result: admitted()}, nil)
	if rr := f.do(t, free, "answer-again", "agent-r", "key-busy", `{"turn_id":"msg-a"}`); rr.Code != http.StatusAccepted {
		t.Fatalf("after the run ended the same key starts: %d %s", rr.Code, rr.Body)
	}
}

func TestChatRerun_RequestChecks(t *testing.T) {
	f := newRerunFixture(t)
	starter := &fakeRerunStarter{result: admitted()}
	h := NewChatRerunHandler(f.db, starter, nil)
	scoped := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), ctxTokenScopes, stringSet{"agents:read": {}}))
	}
	stranger := func(r *http.Request) *http.Request {
		return r.WithContext(withUser(r.Context(), &AuthUser{ID: "someone-else"}))
	}
	cases := []struct {
		name, route, agent, key, body string
		mutate                        []func(*http.Request) *http.Request
		code                          int
	}{
		{"missing key", "answer-again", "agent-r", "", `{"turn_id":"a"}`, nil, http.StatusBadRequest},
		{"key too long", "answer-again", "agent-r", strings.Repeat("k", 129), `{"turn_id":"a"}`, nil, http.StatusBadRequest},
		{"no turn", "answer-again", "agent-r", "k", `{}`, nil, http.StatusBadRequest},
		{"unknown field", "answer-again", "agent-r", "k", `{"turn_id":"a","x":1}`, nil, http.StatusBadRequest},
		{"empty edit", "edit-last", "agent-r", "k", `{"message_id":"m","content":"  "}`, nil, http.StatusBadRequest},
		{"other agent's path", "answer-again", "agent-other", "k", `{"turn_id":"a"}`, nil, http.StatusNotFound},
		{"no access", "answer-again", "agent-r", "k", `{"turn_id":"a"}`, []func(*http.Request) *http.Request{stranger}, http.StatusNotFound},
		{"scoped token", "edit-last", "agent-r", "k", `{"message_id":"m","content":"x"}`, []func(*http.Request) *http.Request{scoped}, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if rr := f.do(t, h, c.route, c.agent, c.key, c.body, c.mutate...); rr.Code != c.code {
				t.Fatalf("%d %s, want %d", rr.Code, rr.Body, c.code)
			}
		})
	}
	if starter.starts.Load() != 0 {
		t.Fatal("a refused request started a run")
	}
	if rr := f.do(t, NewChatRerunHandler(f.db, nil, nil), "answer-again", "agent-r", "k", `{"turn_id":"a"}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("no runtime: %d", rr.Code)
	}
}

func TestChatRerun_ContextSummary(t *testing.T) {
	f := newRerunFixture(t)
	h := NewChatRerunHandler(f.db, nil, nil)
	get := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.SetPathValue("agentId", "agent-r")
		req.SetPathValue("chatId", f.chatID)
		req = withWorkspaceUser(req, f.user, f.wsID, "OWNER")
		rr := httptest.NewRecorder()
		h.ContextSummary(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("context summary: %d %s", rr.Code, rr.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	if got := get(); got["available"] != false {
		t.Fatalf("empty = %+v", got)
	}
	store := conversation.NewStore(t.TempDir(), newTestLogger(), conversation.WithDB(f.db))
	if err := store.RecordContextSummary(context.Background(), f.chatID, "run-9", 14, "Earlier: the zeppelin is red."); err != nil {
		t.Fatal(err)
	}
	if got := get(); got["available"] != true || got["summary"] != "Earlier: the zeppelin is red." || got["summarized_messages"] != float64(14) || got["run_id"] != "run-9" {
		t.Fatalf("summary = %+v", got)
	}
}

// blockingStartStarter blocks inside StartChatRerun for one content, the way
// a slow admission check does, and answers every other start at once.
type blockingStartStarter struct {
	fakeRerunStarter
	slowContent string
	entered     chan struct{}
	unblock     chan struct{}
}

func (b *blockingStartStarter) StartChatRerun(ctx context.Context, user, chat, content string, req ws.RerunRequest, cred auth.OriginalCredential) (<-chan ws.RerunResult, error) {
	if content == b.slowContent {
		close(b.entered)
		<-b.unblock
	}
	return b.fakeRerunStarter.StartChatRerun(ctx, user, chat, content, req, cred)
}

// The handler lock covers only the in-flight map: a start that blocks for
// one key does not hold requests with other keys.
func TestChatRerun_SlowStartDoesNotBlockOtherKeys(t *testing.T) {
	f := newRerunFixture(t)
	starter := &blockingStartStarter{fakeRerunStarter: fakeRerunStarter{result: admitted()}, slowContent: "slow", entered: make(chan struct{}), unblock: make(chan struct{})}
	h := NewChatRerunHandler(f.db, starter, nil)
	slow := make(chan int, 1)
	go func() {
		slow <- f.do(t, h, "edit-last", "agent-r", "key-slow-start", `{"message_id":"msg-u","content":"slow"}`).Code
	}()
	<-starter.entered
	fast := make(chan int, 1)
	go func() { fast <- f.do(t, h, "answer-again", "agent-r", "key-other", `{"turn_id":"msg-a"}`).Code }()
	select {
	case code := <-fast:
		if code != http.StatusAccepted {
			t.Fatalf("other key: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request with another key waited for the blocked start")
	}
	close(starter.unblock)
	if code := <-slow; code != http.StatusAccepted {
		t.Fatalf("slow key: %d", code)
	}
}

// A rerun refused because a run is active or the agent is busy is not the
// key's answer: once the agent is free the same key starts. A lasting
// refusal (not the last turn) is kept.
func TestRerunOutcome_BusyIsNotKept(t *testing.T) {
	for _, c := range []struct {
		err  error
		keep bool
	}{
		{&ws.RerunRefusal{Reason: ws.RerunRunActive, Message: "running"}, false},
		{&ws.RerunRefusal{Reason: ws.RerunAgentBusy, Message: "busy"}, false},
		{ws.ErrAgentBusy, false},
		{&ws.RerunRefusal{Reason: ws.RerunNotLastTurn, Message: "not last"}, true},
	} {
		status, _, keep := rerunOutcome(ws.RerunAnswerAgain, ws.RerunResult{Err: c.err})
		if status != http.StatusConflict || keep != c.keep {
			t.Errorf("%v: status %d keep %v, want 409 keep %v", c.err, status, keep, c.keep)
		}
	}
}
