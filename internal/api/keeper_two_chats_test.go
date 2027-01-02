package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
)

// chatWords answers with what was said in one chat only.
type chatWords map[string]string

func (c chatWords) Read(_ context.Context, chat string, _, _ int) ([]ConversationMessage, error) {
	return c.ReadTail(context.Background(), chat, 1)
}
func (c chatWords) ReadTail(_ context.Context, chat string, _ int) ([]ConversationMessage, error) {
	if c[chat] == "" {
		return nil, nil
	}
	return []ConversationMessage{{Role: "user", Content: c[chat]}}, nil
}

// readingJudge remembers what it was given to read.
type readingJudge struct {
	resp keeper.GatekeeperResponse
	read string
}

func (j *readingJudge) Evaluate(_ context.Context, req gatekeeper.EvalRequest) (keeper.GatekeeperResponse, error) {
	j.read = req.ConvHistory
	return j.resp, nil
}

// seedRunInChat starts a run of the agent, in its crew, in the chat.
func seedRunInChat(t *testing.T, db *sql.DB, ws, agent, run, chat string) {
	t.Helper()
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		SELECT ?,?,crew_id,id,?,'run.started','agent','started',json_object('chat_id',?) FROM agents WHERE id=?`,
		"start-"+run, ws, run, chat, agent)
}

// twoChats is an agent that talks with Anna and, more recently, with Boris. Each
// of them has a run, and one run belongs to no chat.
func twoChats(t *testing.T, db *sql.DB) (ws, crew, agent, credential string, writer *journal.Writer) {
	t.Helper()
	ws, crew, agent, credential = seedKeeperFixture(t, db)
	writer = newKeeperTestJournal(t, db)
	for i, person := range []string{"anna", "boris"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, person, person+"@example.com")
		execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,status,created_at) VALUES(?,?,?,?,'ACTIVE',?)`,
			"chat-"+person, agent, ws, person, []string{"2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"}[i])
	}
	execOrFatal(t, db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('colleague',?,?,'Colleague','colleague')`, crew, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,status,created_at) VALUES('chat-colleague','colleague',?,'boris','ACTIVE','2026-01-03T00:00:00Z')`, ws)
	for run, payload := range map[string]map[string]any{
		"run-anna": {"chat_id": "chat-anna"}, "run-anna-2": {"chat_id": "chat-anna"}, "run-boris": {"chat_id": "chat-boris"}, "run-none": {},
		"run-assigned": {"chat_id": "chat-colleague", "trigger_type": "ASSIGNMENT"}, "run-lost": {"chat_id": "deleted"},
	} {
		if _, err := writer.EmitSync(t.Context(), journal.Entry{WorkspaceID: ws, CrewID: crew, AgentID: agent, TraceID: run, Type: journal.EntryRunStarted, ActorType: journal.ActorAgent, ActorID: agent, Summary: "run started", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	return ws, crew, agent, credential, writer
}

var twoChatsSaid = chatWords{"chat-anna": "anna-words", "chat-boris": "boris-words", "chat-colleague": "colleague-words"}

// The judge reads the chat of the run that asks and no other. Without such a chat
// it reads none.
func TestTheJudgeReadsOnlyTheChatOfTheAskingRun(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential, _ := twoChats(t, db)
	gk := &readingJudge{resp: keeper.GatekeeperResponse{Decision: "ESCALATE", Reason: "said", RiskScore: 6}}
	h := newKeeperHandlerWithGK(t, db, gk).WithConversations(twoChatsSaid)
	reads := func(who, want string) {
		t.Helper()
		if want == "" && gk.read != "" || !strings.Contains(gk.read, want) || strings.Count(gk.read, "-words") > 1 {
			t.Errorf("%s: the judge reads %q, want %q", who, gk.read, want)
		}
		gk.read = "not asked"
	}
	for run, want := range map[string]string{"run-anna": "anna-words", "run-boris": "boris-words", "run-none": "", "run-assigned": "", "run-lost": "", "": ""} {
		if w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: "read the calendar of the team"}); w.Code != http.StatusOK {
			t.Fatalf("%q asks: %d %s", run, w.Code, w.Body)
		}
		reads("request of "+run, want)
		// The same command again within seconds is a retry, whichever run sends it.
		if w := doKeeperExecute(h, keeperExecuteBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: "read the calendar of the team", Command: "ls " + run, ContainerID: "container"}); w.Code != http.StatusOK {
			t.Fatalf("%q runs a command: %d %s", run, w.Code, w.Body)
		}
		reads("command of "+run, want)
	}

	// A person who tries a request has no run, and naming one gives no chat either.
	for _, run := range []string{"", "run-boris"} {
		w := httptest.NewRecorder()
		h.HandleAsk(w, askReq(t, ws, map[string]any{"requesting_agent_id": agent, "requesting_crew_id": crew, "credential_id": credential, "requesting_run_id": run, "intent": "read the calendar of the team"}))
		if w.Code != http.StatusOK {
			t.Fatalf("try a request: %d %s", w.Code, w.Body)
		}
		reads("tried request "+run, "")
	}

	// The same for a credential that does not exist yet. A chat the agent names is
	// no proof; its run token is.
	q := NewQueryHandler(db, nil, nil, "master", newTestLogger())
	q.SetCredentialAskJudge(h)
	for run, want := range map[string]string{"": "", "run-anna": "anna-words"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/escalations", jsonBody(map[string]string{
			"from_slug": "security-bot", "reason": "need it", "crew_id": crew, "workspace_id": ws, "chat_id": "chat-anna", "type": "CREDENTIAL",
			"actor_agent_id": agent, "source_run_id": run, "metadata": `{"name":"CALENDAR","type":"SECRET","security_level":2,"purpose":"read the calendar of the team"}`}))
		req = req.WithContext(context.WithValue(req.Context(), ctxInternalTokenWS, ws))
		if run != "" {
			req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey("master", ws, crew), ws, agent, run))
		}
		w := httptest.NewRecorder()
		q.CreateEscalation(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("ask of %q: %d %s", run, w.Code, w.Body)
		}
		reads("ask of "+run, want)
	}
}

// From the high level up the judge has to find support in the conversation. A run
// without one is decided by a person, whatever the judge says.
func TestWithoutAChatAHighCredentialGoesToAPerson(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential, _ := twoChats(t, db)
	h := newKeeperHandlerWithGK(t, db, gatekeeper.New(&kp2Provider{content: `{"decision":"ALLOW","reason":"fine","risk":2}`}, "judge", newTestLogger())).WithConversations(twoChatsSaid)
	for level, want := range map[int]map[string]string{
		2: {"run-anna": "ALLOW", "run-none": "ALLOW", "run-assigned": "ALLOW"},
		3: {"run-anna": "ALLOW", "run-none": "ESCALATE", "run-assigned": "ESCALATE", "": "ESCALATE"},
		4: {"run-anna": "ESCALATE", "run-none": "ESCALATE"},
	} {
		execOrFatal(t, db, `UPDATE credentials SET security_level=? WHERE id=?`, level, credential)
		for run, decision := range want {
			w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: "restart the web server of the staging environment"})
			var got keeper.RequestResult
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || string(got.Decision) != decision {
				t.Errorf("level %d, %q: %d %s, want %s", level, run, w.Code, w.Body, decision)
			}
		}
	}
}

// The run that asked reads the reason, at once and when it asks again. No other
// run does, and a request without a record of what the judge read gives only the
// decision.
func TestTheReasonOfTheJudgeStaysInItsChat(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential, writer := twoChats(t, db)
	gk := &readingJudge{resp: keeper.GatekeeperResponse{Decision: "ESCALATE", Reason: "zebra", RiskScore: 6}}
	h := newKeeperHandlerWithGK(t, db, gk).WithConversations(twoChatsSaid)
	h.SetJournal(writer)

	ask := func(run string) string {
		w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: "use of " + run})
		var got keeper.RequestResult
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.Decision != "ESCALATE" || got.Reason != "zebra" {
			t.Fatalf("%s asked: %d %s", run, w.Code, w.Body)
		}
		if err := writer.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		return got.RequestID
	}
	poll := func(id, run string) string {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/internal/keeper/request/"+id+"?agent_id="+agent+"&run_id="+run, nil)
		r.SetPathValue("requestId", id)
		w := httptest.NewRecorder()
		h.GetRequest(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"risk_score":6`) || !strings.Contains(w.Body.String(), `"decision":"`) {
			t.Fatalf("%s polls %s: %d %s", run, id, w.Code, w.Body)
		}
		return w.Body.String()
	}

	ofAnna, ofNone := ask("run-anna"), ask("run-none")
	for id, run := range map[string]string{ofAnna: "run-anna", ofNone: "run-none"} {
		if got := poll(id, run); !strings.Contains(got, "zebra") || !strings.Contains(got, "use of "+run) {
			t.Errorf("%s lost its reason: %s", run, got)
		}
	}
	for _, run := range []string{"", "run-boris", "run-anna-2", "run-none", "missing"} {
		if got := poll(ofAnna, run); strings.Contains(got, "zebra") || strings.Contains(got, "use of") {
			t.Errorf("%q polls the request of another run: %s", run, got)
		}
	}

	// A request of an earlier version: nothing says which chat the judge read, not
	// even when the agent has only one now.
	execOrFatal(t, db, `INSERT INTO keeper_requests(id,request_type,requesting_agent_id,requesting_crew_id,requesting_run_id,credential_id,intent,decision,reason,risk_score,created_at)
		VALUES('old','access',?,?,'run-anna',?,'use of run-anna','ESCALATE','zebra',6,'2026-01-01T00:00:01Z')`, agent, crew, credential)
	old := func(when string) {
		t.Helper()
		if got := poll("old", "run-anna"); strings.Contains(got, "zebra") || !strings.Contains(got, "use of run-anna") {
			t.Errorf("%s: an old request says %s", when, got)
		}
	}
	old("without an entry")
	if _, err := writer.EmitSync(t.Context(), journal.Entry{WorkspaceID: ws, CrewID: crew, AgentID: agent, TraceID: "run-anna", Type: journal.EntryKeeperDecision, ActorType: journal.ActorKeeper, ActorID: "keeper", Summary: "keeper ESCALATE", Payload: map[string]any{"request_id": "old", "decision": "ESCALATE"}}); err != nil {
		t.Fatal(err)
	}
	old("with an entry of that version")

	// What the entry records about the judge is for the server only.
	entries, _, err := journal.List(t.Context(), db, journal.Query{WorkspaceID: ws, Types: []journal.EntryType{journal.EntryKeeperDecision}, Limit: 20})
	if err != nil || len(entries) != 3 {
		t.Fatalf("entries: %d %v", len(entries), err)
	}
	for _, e := range entries {
		if raw, _ := json.Marshal(e); strings.Contains(string(raw), "judge_read") || strings.Contains(string(raw), "chat-anna") {
			t.Errorf("the journal names what the judge read: %s", raw)
		}
	}

	// A person's note answers the request, so the run that made it gets the note.
	another := ask("run-anna")
	for _, id := range []string{ofAnna, another} {
		execOrFatal(t, db, `UPDATE keeper_requests SET decision='ALLOW',reason='note for Anna',resolved_by_user_id='anna',decided_at=strftime('%Y-%m-%dT%H:%M:%SZ','now') WHERE id=?`, id)
	}
	if got := poll(ofAnna, "run-anna"); !strings.Contains(got, "note for Anna") {
		t.Errorf("Anna's run lost the note: %s", got)
	}
	if got := poll(ofAnna, "run-boris"); strings.Contains(got, "note for Anna") {
		t.Errorf("Boris's run got the note: %s", got)
	}
	use := func(run, approval string) string {
		w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agent, RequestingCrewID: crew, RequestingRunID: run, WorkspaceID: ws, CredentialID: credential, Intent: "use of the approval", ApprovalRequestID: approval})
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ALLOW"`) {
			t.Fatalf("%s uses the approval: %d %s", run, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if got := use("run-boris", ofAnna); strings.Contains(got, "note for Anna") {
		t.Errorf("Boris's run got the note with the approval: %s", got)
	}
	if got := use("run-anna", another); !strings.Contains(got, "note for Anna") {
		t.Errorf("Anna's run lost the note with the approval: %s", got)
	}

	// The run is over, so nobody can ask in its name any more.
	if _, err := writer.EmitSync(t.Context(), journal.Entry{WorkspaceID: ws, CrewID: crew, AgentID: agent, TraceID: "run-none", Type: journal.EntryRunCompleted, ActorType: journal.ActorAgent, ActorID: agent, Summary: "run ended"}); err != nil {
		t.Fatal(err)
	}
	if got := poll(ofNone, "run-none"); strings.Contains(got, "zebra") {
		t.Errorf("a finished run still reads: %s", got)
	}
}
