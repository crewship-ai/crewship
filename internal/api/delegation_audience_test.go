package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/episodic"
)

// What one agent asks another carries the chat it started in, so people read it
// with that chat at every place it is listed. The agents still get their work.
func TestDelegatedWorkFollowsChatAudience(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, u := range []string{"dw-author", "dw-other"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u, u+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+u, ws, u)
	}
	seedCrewRow(t, db, "dw-crew", ws, "Crew", "dw-crew")
	for _, a := range []string{"dw-from", "dw-to"} {
		execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,'dw-crew',?,?)`, a, ws, a, a)
	}
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('dw-person',?,'dw-from','dw-author')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('dw-cron',?,'dw-from','CRON')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id) VALUES('dw-old',?,'dw-from')`, ws)
	execOrFatal(t, db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title) VALUES('dw-issue',?,'dw-crew','dw-from','dw-trace','Issue')`, ws)

	// kind -> chat, mission; "gone" is a deleted chat, "old" names no author.
	rows := []struct{ kind, chat, mission string }{{"person", "dw-person", ""}, {"cron", "dw-cron", ""}, {"gone", "dw-deleted", ""}, {"old", "dw-old", ""}, {"issue", "dw-person", "dw-issue"}}
	for _, x := range rows {
		if x.mission == "" {
			execOrFatal(t, db, `INSERT INTO peer_conversations(id,workspace_id,crew_id,chat_id,from_agent_id,to_agent_id,question,response,status,created_at) VALUES(?,?,'dw-crew',?,'dw-from','dw-to',?,'ok','COMPLETED','2099-01-01T00:00:00Z')`,
				"pc-"+x.kind, ws, x.chat, "zebra-"+x.kind)
			execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,'dw-crew','dw-from','peer.conversation','agent',?,'{}',json_object('chat_id',?))`,
				"jp-"+x.kind, ws, "zebra-"+x.kind, x.chat)
			execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,'dw-crew','dw-to','run.started','orchestrator','started',json_object('question',?,'chat_id',?),'{}')`,
				"jr-"+x.kind, ws, "zebra-"+x.kind, x.chat)
		}
		// Deleting a chat deletes its assignments, so "gone" has no row.
		if x.kind != "gone" {
			execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status) VALUES(?,?,?,NULLIF(?,''),'dw-from','dw-to',?,'COMPLETED')`,
				"a-"+x.kind, ws, x.chat, x.mission, "zebra-"+x.kind)
		}
		// The terminal entry names only the assignment.
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,'dw-crew','dw-to','assignment.failed','orchestrator',?,'{}',json_object('assignment_id',?))`,
			"ja-"+x.kind, ws, "zebra-"+x.kind, "a-"+x.kind)
	}

	execOrFatal(t, db, `INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,source_run_id,created_at) VALUES('dw-esc',?,'dw-crew','dw-person','dw-from','yak-person','TEXT','dw-run','2099-01-01T00:00:00Z')`, ws)

	// This one names only its chat, not a verified run.
	execOrFatal(t, db, `INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,created_at) VALUES('dw-plain',?,'dw-crew','dw-person','dw-from','plain question','TEXT','2099-01-01T00:00:00Z')`, ws)

	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "dw-person", "dw-author", nil)
	if err != nil {
		t.Fatal(err)
	}
	proof, _ := json.Marshal(map[string]any{"trigger_type": "USER", "chat_id": "dw-person", "trigger_message_id": "dw-message", "human_authority": receipt})
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('dw-start',?,'dw-from','dw-run','run.started','orchestrator','started',?)`, ws, string(proof))

	jh := NewJournalHandler(db, newTestLogger(), noopEmitter{})
	qh := NewQueryHandler(db, nil, nil, hybridTestMaster, newTestLogger())
	ah := &AssignmentHandler{db: db, logger: newTestLogger()}
	ih := NewAgentInboxHandler(db, newTestLogger())
	for _, tc := range []struct{ user, role, kinds string }{
		{owner, "OWNER", "person cron gone old issue"}, {"dw-author", "MEMBER", "person cron issue"}, {"dw-other", "MEMBER", "cron"}} {
		read := func(serve http.HandlerFunc, path string) string {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, path, nil), tc.user, ws, tc.role)
			req.SetPathValue("crewId", "dw-crew")
			req.SetPathValue("id", "dw-from")
			req.SetPathValue("agentId", "dw-from")
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", path, rr.Code, rr.Body)
			}
			return rr.Body.String()
		}
		if got := strings.Contains(read(qh.Standup, "/"), "yak-person"); got != strings.Contains(tc.kinds, "person") {
			t.Errorf("%s standup: escalation visible=%v", tc.user, got)
		}
		for where, got := range map[string]struct {
			body  string
			issue bool
		}{
			"journal peer":       {read(jh.List, "/api/v1/journal?entry_type=peer.conversation"), false},
			"journal run":        {read(jh.List, "/api/v1/journal?entry_type=run.started"), false},
			"journal assignment": {read(jh.List, "/api/v1/journal?entry_type=assignment.failed"), true},
			"peer list":          {read(qh.ListPeerConversations, "/"), false},
			"assignments":        {read(ah.List, "/"), true},
			"agent inbox":        {read(ih.Handle, "/"), false},
			"standup":            {read(qh.Standup, "/"), false},
		} {
			for _, x := range rows {
				if (x.kind == "issue" && !got.issue) || (x.kind == "gone" && where == "assignments") {
					continue
				}
				want := strings.Contains(tc.kinds, x.kind)
				if strings.Contains(got.body, "zebra-"+x.kind) != want {
					t.Errorf("%s %s: %s visible=%v, want %v", tc.user, where, x.kind, !want, want)
				}
			}
		}
	}

	// The inbox counts what the person finds in the lists; a manager also finds
	// every question to a person, because they may answer it.
	execOrFatal(t, db, `UPDATE assignments SET status='PENDING' WHERE workspace_id=?`, ws)
	seedInstanceUser(t, db, "dw-manager", "dw-manager@example.com", ws, "MANAGER")
	for _, tc := range []struct {
		user, role             string
		assignments, questions int
	}{{owner, "OWNER", 4, 2}, {"dw-author", "MEMBER", 3, 2}, {"dw-manager", "MANAGER", 4, 1}, {"dw-other", "MEMBER", 1, 0}} {
		count := func(agent string) (got agentInboxResponse) {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), tc.user, ws, tc.role)
			req.SetPathValue("agentId", agent)
			rr := httptest.NewRecorder()
			ih.Handle(rr, req)
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || len(got.Unavailable) != 0 {
				t.Fatalf("%s inbox: %v %s", tc.user, err, rr.Body)
			}
			return got
		}
		if got := count("dw-to").AssignmentsOpen; got != tc.assignments {
			t.Errorf("%s: %d open assignments, want %d", tc.user, got, tc.assignments)
		}
		if got := count("dw-from").EscalationsOpen; got != tc.questions {
			t.Errorf("%s: %d open questions, want %d", tc.user, got, tc.questions)
		}
	}

	// Agents: the crew report and recall hold only what the whole crew may read.
	// The assignment itself reaches the run that acts for the person of its chat.
	guard := NewInternalHandler(db, hybridTestMaster, newTestLogger())
	agent := func(h http.HandlerFunc, path string, run ...string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(hybridTestMaster, ws, "dw-crew"))
		req.SetPathValue("assignmentId", "a-person")
		if len(run) == 1 {
			req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(hybridTestMaster, ws, "dw-crew"), ws, "dw-from", run[0]))
		}
		rr := httptest.NewRecorder()
		guard.requireInternal(guard.agentRead(h)).ServeHTTP(rr, req)
		return rr.Body.String()
	}
	if report := agent(qh.Standup, "/api/v1/internal/standup?crew_id=dw-crew"); strings.Contains(report, "zebra-person") || strings.Contains(report, "zebra-old") || strings.Contains(report, "yak-person") || !strings.Contains(report, "zebra-cron") {
		t.Errorf("agent standup = %s", report)
	}
	if work := agent(ah.Get, "/api/v1/internal/assignments/a-person?workspace_id="+ws, "dw-run"); !strings.Contains(work, "zebra-person") {
		t.Errorf("a party to the work cannot read it: %s", work)
	}
	if work := agent(ah.Get, "/api/v1/internal/assignments/a-person?workspace_id="+ws); strings.Contains(work, "zebra-person") {
		t.Errorf("a caller nobody can name reads a private assignment: %s", work)
	}
	hits, err := episodic.HybridRecall(context.Background(), db, stubHybridEmbedder{}, episodic.Query{WorkspaceID: ws, AgentID: "dw-from", CrewID: "dw-crew", Scope: episodic.ScopeCrewShared, QueryText: "zebra", K: 20})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(hits)
	if strings.Contains(string(raw), "zebra-person") || strings.Contains(string(raw), "zebra-gone") || strings.Contains(string(raw), "zebra-old") || !strings.Contains(string(raw), "zebra-cron") {
		t.Errorf("recall = %s", raw)
	}
}
