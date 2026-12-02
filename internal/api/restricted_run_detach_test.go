//go:build linux

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/restricteddispatch"
)

// Chat recovery, PRD 6.0 O4 (owner decision): a restricted chat run continues
// after its viewer leaves (switching conversation, navigating away, a hard
// reload all end the POST that streams it) and its reply is saved. Only the
// explicit Stop cancels it. The restricted history reports the run state.

// heldTextSession is a runner session the test finishes on demand.
type heldTextSession struct {
	mu     sync.Mutex
	output string
	done   chan struct{}
	once   sync.Once
}

func (s *heldTextSession) Output(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.output, nil
}
func (s *heldTextSession) Done() <-chan struct{} { return s.done }
func (s *heldTextSession) Stop(string)           {}
func (s *heldTextSession) finish(text string) {
	s.mu.Lock()
	s.output += `{"type":"text","text":"` + text + `"}` + "\n" + `{"type":"done"}` + "\n"
	s.mu.Unlock()
	s.once.Do(func() { close(s.done) })
}

type detachRig struct {
	router    *Router
	workspace string
	token     string
	sessions  chan *heldTextSession
}

func newDetachRig(t *testing.T) *detachRig {
	t.Helper()
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	workspace := seedTestWorkspace(t, db, owner)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('detach-crew',?,'Crew','detach-crew')`, workspace)
	seedAgentRow(t, db, "detach-agent", workspace, "detach-crew", "Detach", "detach-agent", "AGENT")
	execOrFatal(t, db, `UPDATE agents SET restricted_execution_profile='responses_text',llm_provider='OPENAI',llm_model='fixture-model' WHERE id='detach-agent'`)
	cipher, err := encryption.Encrypt("synthetic-detach-key")
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, db, `INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,created_by) VALUES('detach-key',?,'Key',?,'API_KEY','OPENAI',?)`, workspace, cipher, owner)
	execOrFatal(t, db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('detach-grant','detach-agent','detach-key','OPENAI_API_KEY')`)
	store := access.Store{DB: db}
	const user = "detach-human"
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@detach.test")
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, user, workspace, user)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('detach-chat',?,'detach-agent',?,'private')`, workspace, user)
	member, err := store.Membership(t.Context(), user, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Replace(t.Context(), owner, user, workspace, "restricted", member, []access.Right{{Kind: "agent", ID: "detach-agent", Operation: "run"}, {Kind: "agent", ID: "detach-agent", Operation: "discover"}, {Kind: "agent", ID: "detach-agent", Operation: "chat"}}); err != nil {
		t.Fatal(err)
	}
	const secret = "restricted-detach-router-jwt-secret"
	validator, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	session, err := sessions.NewDBStore(db).Create(t.Context(), user, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	token, err := validator.IssueAccessToken(user, session.ID, user, user+"@detach.test")
	if err != nil {
		t.Fatal(err)
	}
	rig := &detachRig{workspace: workspace, token: token, sessions: make(chan *heldTextSession, 4)}
	runner := &restricteddispatch.TextRunner{Authority: restricteddispatch.Authority{Store: store}, MaxOutputTokens: 128}
	runner.StartSession = func(ctx context.Context, handle string) (restricteddispatch.TextSession, error) {
		if _, err := store.Resolve(ctx, handle); err != nil {
			return nil, err
		}
		s := &heldTextSession{done: make(chan struct{})}
		rig.sessions <- s
		return s, nil
	}
	rig.router, err = NewRouter(db, secret, newTestLogger(), WithRestrictedTextRunner(runner), WithInternalToken("synthetic-detach-token"))
	if err != nil {
		t.Fatal(err)
	}
	return rig
}

func (r *detachRig) request(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path+"?workspace_id="+r.workspace, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.token)
	rec := httptest.NewRecorder()
	r.router.ServeHTTP(rec, req)
	return rec
}

// startRun sends a message and returns the held session plus a channel that
// closes when the POST handler has returned.
func (r *detachRig) startRun(t *testing.T, ctx context.Context, content string) (*heldTextSession, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- r.request(ctx, http.MethodPost, "/api/v1/chats/detach-chat/restricted-run", `{"content":"`+content+`"}`)
	}()
	select {
	case s := <-r.sessions:
		return s, finished
	case rec := <-finished:
		t.Fatalf("run never started: %d %s", rec.Code, rec.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("run never started")
	}
	return nil, nil
}

type restrictedHistory struct {
	Messages []map[string]string `json:"messages"`
	Revision int64               `json:"revision"`
	RunState chatrunstate.State  `json:"run_state"`
}

func (r *detachRig) history(t *testing.T) restrictedHistory {
	t.Helper()
	rec := r.request(context.Background(), http.MethodGet, "/api/v1/chats/detach-chat/messages", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("history %d %s", rec.Code, rec.Body.String())
	}
	var h restrictedHistory
	if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRestrictedRun_SurvivesViewerLeavingAndSavesReply(t *testing.T) {
	rig := newDetachRig(t)
	viewer, leave := context.WithCancel(context.Background())
	session, finished := rig.startRun(t, viewer, "QUESTION")

	if h := rig.history(t); h.RunState.Status != chatrunstate.Running {
		t.Fatalf("run state while working = %+v, want running", h.RunState)
	}
	before := rig.history(t).Revision

	// The person switches conversation / reloads: the streaming request ends.
	leave()
	time.Sleep(150 * time.Millisecond)
	session.finish("SAVED_AFTER_LEAVING")
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("detached run never finished")
	}

	h := rig.history(t)
	if len(h.Messages) != 2 || h.Messages[1]["role"] != "assistant" || h.Messages[1]["content"] != "SAVED_AFTER_LEAVING" {
		t.Fatalf("history after return = %+v, want the question and exactly one saved reply", h.Messages)
	}
	if h.RunState.Status != chatrunstate.Completed || h.RunState.PartialSaved {
		t.Fatalf("run state after return = %+v, want completed", h.RunState)
	}
	if h.Revision <= before || h.RunState.LastMessageID != h.Messages[1]["id"] {
		t.Fatalf("revision %d (before %d), last id %q", h.Revision, before, h.RunState.LastMessageID)
	}
}

func TestRestrictedRun_ExplicitStopCancels(t *testing.T) {
	rig := newDetachRig(t)
	_, finished := rig.startRun(t, context.Background(), "STOP_ME")

	if rec := rig.request(context.Background(), http.MethodPost, "/api/v1/chats/detach-chat/restricted-run/stop", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("stop %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("explicit stop did not end the run")
	}
	// A stopped restricted attempt is revoked, which withdraws its question
	// from the restricted history as before; no reply is ever saved.
	h := rig.history(t)
	if len(h.Messages) != 0 || h.RunState.Status != chatrunstate.Stopped || h.RunState.PartialSaved {
		t.Fatalf("after stop = %+v / %+v, want no saved reply and stopped", h.Messages, h.RunState)
	}
	// Nothing left to stop.
	if rec := rig.request(context.Background(), http.MethodPost, "/api/v1/chats/detach-chat/restricted-run/stop", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second stop %d", rec.Code)
	}
}

func TestRestrictedRun_SecondSendWhileRunningIsRefused(t *testing.T) {
	rig := newDetachRig(t)
	session, finished := rig.startRun(t, context.Background(), "FIRST")
	rec := rig.request(context.Background(), http.MethodPost, "/api/v1/chats/detach-chat/restricted-run", `{"content":"SECOND"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "run_in_progress") {
		t.Fatalf("overlapping send %d %s", rec.Code, rec.Body.String())
	}
	session.finish("ONE")
	<-finished
}
