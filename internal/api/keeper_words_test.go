package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
)

// What an agent asked for, the command it wanted to run and the Keeper's reason
// can repeat a person's chat. The journal, which every member reads, records
// the outcome. The words stay in the database: a role alone does not open them, so
// neither the Keeper log nor the live channel of the admins carries them.
func TestKeeperDecisionKeepsItsWordsInTheDatabase(t *testing.T) {
	for _, decision := range []keeper.Decision{keeper.DecisionAllow, keeper.DecisionDeny} {
		t.Run(string(decision), func(t *testing.T) {
			db := setupTestDB(t)
			ws, crew, agent, credential := seedKeeperFixture(t, db)
			writer := newKeeperTestJournal(t, db)
			live := &covKReqBroadcaster{}
			h := NewKeeperHandler(db, "synthetic-internal", &mockEvaluator{resp: keeper.GatekeeperResponse{Decision: string(decision), Reason: "zebra-reason", RiskScore: 3}}, keeperEventsLogger()).
				WithSecrets(&mockSecretGetter{secrets: map[string]string{credential: "synthetic"}}).
				WithContainer(&mockContainerExec{output: "done", execID: "e1"}).
				WithBroadcaster(live)
			h.SetJournal(writer)

			body, _ := json.Marshal(map[string]string{"workspace_id": ws, "requesting_crew_id": crew, "requesting_agent_id": agent, "credential_id": credential, "intent": "zebra-intent"})
			h.HandleRequest(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/internal/keeper/request", strings.NewReader(string(body))))
			if w := doKeeperExecute(h, keeperExecuteBody{RequestingAgentID: agent, RequestingCrewID: crew, WorkspaceID: ws, CredentialID: credential,
				Intent: "zebra-intent", Command: "gh pr list --search zebra-command", ContainerID: "test-container"}); w.Code != http.StatusOK {
				t.Fatalf("execute = %d %s", w.Code, w.Body)
			}
			if err := writer.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}

			var total, worded, decided int
			if err := db.QueryRow(`SELECT COUNT(*),COALESCE(SUM(payload LIKE '%zebra%' OR summary LIKE '%zebra%'),0),COALESCE(SUM(json_extract(payload,'$.decision')=? AND json_extract(payload,'$.risk_score')=3),0)
				FROM journal_entries WHERE entry_type='keeper.decision'`, string(decision)).Scan(&total, &worded, &decided); err != nil || total != 2 || worded != 0 || decided != 2 {
				t.Errorf("journal: entries=%d with words=%d with outcome=%d %v", total, worded, decided, err)
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: "test-user-id"}), ws, "ADMIN"))
			log := httptest.NewRecorder()
			NewKeeperLogHandler(db, keeperEventsLogger()).List(log, req)
			frames, _ := json.Marshal(live.events)
			if !strings.Contains(log.Body.String(), string(decision)) || !strings.Contains(string(frames), string(decision)) {
				t.Errorf("the outcome is missing: %s %s", log.Body, frames)
			}
			var stored int
			if err := db.QueryRow(`SELECT COUNT(*) FROM keeper_requests WHERE intent='zebra-intent' AND reason='zebra-reason'`).Scan(&stored); err != nil || stored != 2 {
				t.Errorf("stored with words=%d %v", stored, err)
			}
			for where, got := range map[string]string{"Keeper log": log.Body.String(), "admin channel": string(frames)} {
				for _, word := range []string{"zebra-intent", "zebra-command", "zebra-reason"} {
					if strings.Contains(got, word) {
						t.Errorf("%s carries %s: %s", where, word, got)
					}
				}
			}
		})
	}
}

// Entries stored before the words were left out are readable by owners and
// admins only. Everything else about the Keeper stays open to members.
func TestStoredKeeperDecisionWordsAreForAdmins(t *testing.T) {
	db := setupTestDB(t)
	ws, _, agent, _ := seedKeeperFixture(t, db)
	people := map[string]string{"kw-viewer": "VIEWER", "kw-member": "MEMBER", "kw-admin": "ADMIN", "kw-owner": "OWNER"}
	for user, role := range people {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+user, ws, user, role)
	}
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('kw-chat',?,?,'kw-owner','private')`, ws, agent)
	for id, tc := range map[string]struct {
		kind, summary, payload string
		open                   bool
		chat                   string
	}{
		"kw-intent":   {"keeper.decision", "entry", `{"decision":"ALLOW","intent":"zebra"}`, false, ""},
		"kw-command":  {"keeper.decision", "entry", `{"decision":"ALLOW","command":"zebra"}`, false, ""},
		"kw-reason":   {"keeper.decision", "entry", `{"decision":"DENY","reason":"zebra"}`, false, ""},
		"kw-outcome":  {"keeper.decision", "entry", `{"decision":"DENY","risk_score":3}`, true, ""},
		"kw-settings": {"keeper.decision", "entry", `{"rule":"gov_model_revoke_safety","reason":"credential revoked"}`, true, ""},
		"kw-note":     {"keeper.decision", "credential escalation resolved as DENY for agent a1: zebra", `{"decision":"DENY"}`, false, ""},
		"kw-ruling":   {"keeper.decision", "credential escalation resolved as DENY for agent a1", `{"decision":"DENY"}`, true, ""},
		"kw-behavior": {"hook.blocked", "behavior monitor blocked next tool call (sampled)", `{"source":"behaviorhook_sampled","message":"zebra"}`, false, ""},
		"kw-blocked":  {"hook.blocked", "behavior monitor blocked next tool call (sampled)", `{"source":"behaviorhook_sampled"}`, true, ""},
		"kw-refused":  {"keeper.decision", "keeper denied credential ask", `{"decision":"deny"}`, true, "kw-chat"},
		"kw-refusal":  {"keeper.decision", "keeper denied credential ask", `{"decision":"deny","reason":"zebra"}`, false, "kw-chat"},
		"kw-approval": {"approval.requested", "approval requested: ephemeral_hire — hire ephemeral agent A: zebra", `{"kind":"ephemeral_hire"}`, false, ""},
		"kw-ask":      {"approval.requested", "approval requested: ephemeral_hire", `{"kind":"ephemeral_hire"}`, true, ""},
		"kw-hook":     {"hook.blocked", "hook h1 blocked pre_memory_write", `{"hook_id":"h1","message":"policy"}`, true, ""},
	} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'keeper',?,?,json_object('chat_id',?))`, id, ws, tc.kind, tc.summary, tc.payload, tc.chat)
		// That an approval was asked for is a fact everybody sees. Its words are not.
		fact := tc.kind == "approval.requested"
		for user, role := range people {
			want := tc.open || fact || role == "ADMIN" || role == "OWNER"
			if got, err := chataudience.CanReadDecisionJournal(t.Context(), db, ws, id, user); err != nil || got != want {
				t.Errorf("%s reads %s=%v %v, want %v", role, id, got, err, want)
			}
		}
		var payload map[string]any
		_ = json.Unmarshal([]byte(tc.payload), &payload)
		if got, err := (chataudience.JournalText{WorkspaceID: ws, EntryType: tc.kind, Summary: tc.summary, Payload: payload, Refs: map[string]any{"chat_id": tc.chat}}).IsWorkspaceWide(t.Context(), db); err != nil || got != (tc.open && !fact) {
			t.Errorf("%s broadcast=%v %v, want %v", id, got, err, tc.open && !fact)
		}
		if fact {
			told, _ := json.Marshal(journal.WithholdText(journal.Entry{Type: journal.EntryType(tc.kind), Summary: tc.summary, Payload: payload}))
			if strings.Contains(string(told), "zebra") {
				t.Errorf("%s tells everybody %s", id, told)
			}
		}
	}
}

// A request can be ruled on without the agent's words, an old one too. The note
// stays with the request; the journal and the log say how it ended.
func TestKeeperRulingKeepsTheNoteWithTheRequest(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential := seedKeeperFixture(t, db)
	writer := newKeeperTestJournal(t, db)
	h := newKeeperHandler(t, db)
	h.SetJournal(writer)
	execOrFatal(t, db, `INSERT INTO keeper_requests(id,request_type,requesting_agent_id,requesting_crew_id,credential_id,intent,decision,risk_score,created_at)
		VALUES('kw-req','access',?,?,?,'zebra-intent','ESCALATE',7,'2026-01-01T00:00:00Z')`, agent, crew, credential)
	rr := httptest.NewRecorder()
	h.HandleResolve(rr, resolveReq(t, ws, "ADMIN", "user-deciding", "kw-req", map[string]any{"decision": "DENY", "reason": "zebra-note"}))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "zebra-note") {
		t.Fatalf("resolve = %d %s", rr.Code, rr.Body)
	}
	if err := writer.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var summary, payload string
	if err := db.QueryRow(`SELECT summary,payload FROM journal_entries WHERE entry_type='keeper.decision'`).Scan(&summary, &payload); err != nil || strings.Contains(summary+payload, "zebra") || !strings.Contains(summary, "resolved as DENY") {
		t.Errorf("journal = %q %s %v", summary, payload, err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: "test-user-id"}), ws, "ADMIN"))
	log := httptest.NewRecorder()
	NewKeeperLogHandler(db, keeperEventsLogger()).List(log, req)
	if strings.Contains(log.Body.String(), "zebra") || !strings.Contains(log.Body.String(), `"decision":"DENY"`) {
		t.Errorf("Keeper log = %s", log.Body)
	}
	var note string
	if err := db.QueryRow(`SELECT reason FROM keeper_requests WHERE id='kw-req' AND intent='zebra-intent'`).Scan(&note); err != nil || note != "zebra-note" {
		t.Errorf("stored note = %q %v", note, err)
	}
}

// The history and the audit trail of the Keeper say who, what and how it ended.
func TestKeeperHistoryAndAuditCarryNoWords(t *testing.T) {
	h, db := newAuditHandler(t)
	ws, crew, agent, credential := seedKeeperFixture(t, db)
	execOrFatal(t, db, `INSERT INTO keeper_request_events(id,request_id,workspace_id,seq,state,request_type,requesting_agent_id,requesting_crew_id,credential_id,intent,command,reason,risk_score,actor_type,recorded_at)
		VALUES('kw-e','kw-r',?,1,'ALLOW','execute',?,?,?,'zebra-intent','zebra-command','zebra-reason',4,'keeper','2026-01-01T00:00:00Z')`, ws, agent, crew, credential)
	history := doKeeperEvents(t, NewKeeperLogHandler(db, newTestLogger()), "test-user-id", ws, "OWNER", "kw-r")
	trail, _ := json.Marshal(auditListSource(t, h, ws, "keeper"))
	for where, got := range map[string]string{"history": history.Body.String(), "audit": string(trail)} {
		if strings.Contains(got, "zebra") || !strings.Contains(got, "ALLOW") || !strings.Contains(got, "execute") {
			t.Errorf("%s = %s", where, got)
		}
	}
}

func TestJudgeGave(t *testing.T) {
	warn := "WARN"
	for answer, want := range map[string]bool{`text {"decision":"warn"} text`: true, `{"decision":"ALLOW"}`: false, `}{`: false, "": false} {
		if judgeGave(answer, &warn) != want || judgeGave(answer, nil) {
			t.Errorf("%q", answer)
		}
	}
}

// Asking the judge and running a review say how it ended. What the judge wrote
// about it can repeat a chat of the agent, and asking is no right to that chat.
func TestAskingTheJudgeAnswersWithoutItsWords(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, credential := seedKeeperFixture(t, db)
	gk := &mockEvaluator{resp: keeper.GatekeeperResponse{Decision: "ESCALATE", Reason: "zebra-reason", RiskScore: 6}}
	h := newKeeperHandlerWithGK(t, db, gk)
	w := httptest.NewRecorder()
	h.HandleAsk(w, askReq(t, ws, map[string]any{"requesting_agent_id": agent, "requesting_crew_id": crew, "credential_id": credential, "intent": "rotate the certificate of the build server"}))
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("ask = %d %s", w.Code, w.Body)
	}
	id, _ := got["request_id"].(string)
	if id == "" || got["decision"] != "ESCALATE" || got["risk_score"] != 6.0 || got["security_level"] != 2.0 || len(got) != 4 {
		t.Errorf("ask answered %s", w.Body)
	}
	var stored string
	if err := db.QueryRow(`SELECT reason FROM keeper_requests WHERE id=?`, id).Scan(&stored); err != nil || stored != "zebra-reason" {
		t.Errorf("stored reason %q %v", stored, err)
	}
	w = httptest.NewRecorder()
	h.HandleAsk(w, askReq(t, ws, map[string]any{"requesting_agent_id": agent, "requesting_crew_id": crew, "credential_id": "missing", "intent": "rotate the certificate"}))
	if w.Code < 400 || !strings.Contains(w.Body.String(), "error") {
		t.Errorf("a refused question = %d %s", w.Code, w.Body)
	}

	for _, slot := range []string{"skill-review", "behavior", "memory-health", "negative-learning"} {
		reviews, _ := newReviewTestHandler(t)
		w := httptest.NewRecorder()
		reviews.Run(w, reviewReq(slot, ""))
		got := map[string]any{}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", slot, w.Code, w.Body)
		}
		if got["request_id"] == nil || got["decision"] == nil || got["risk_score"] == nil || len(got) != 3 {
			t.Errorf("%s answered %s", slot, w.Body)
		}
	}
}
