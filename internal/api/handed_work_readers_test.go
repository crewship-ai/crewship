package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// What agents handed to each other, asked each other and asked a person is read
// with the chat it comes from, in every place that shows it.
func TestHandedWorkReaders(t *testing.T) {
	m := newJournalReaders(t)
	managers := []string{"admin", "manager", "test-user-id"}
	author := append([]string{"author"}, managers...)
	group := append([]string{"participant"}, author...)
	everybody := append([]string{"member", "viewer", "guest"}, group...)
	now := time.Now().UTC().Format(time.RFC3339)
	issues := []struct{ id, via, by, chat, origin, at string }{
		{"jr-issue", "user_api", "admin", "", "", now},
		{"jr-web-issue", "user_api", "admin", "", "from-issue", now},
		{"jr-asked-issue", "user_api", "admin", "", "from-private", now},
		{"jr-old-issue", "user_api", "admin", "", "", "2026-01-01T00:00:00Z"},
		{"jr-reopened-issue", "user_api", "admin", "", "from-issue", "2026-01-01T00:00:00Z"},
		{"jr-restarted-issue", "user_api", "admin", "", "from-issue", now},
		{"jr-unproven-issue", "", "", "", "", now},
		{"jr-cron-issue", "agent_tool_call", "", "cron", "", now},
		{"jr-step-issue", "agent_tool_call", "", "step-routine", "", now},
		{"jr-private-step-issue", "agent_tool_call", "", "step-routine-private", "", now},
		{"jr-chat-issue", "agent_tool_call", "", "private", "from-issue", now},
		{"jr-recurring-issue", "recurring", "admin", "", "from-issue", now},
		{"jr-unknown-recurring-issue", "recurring", "admin", "", "from-nowhere", now},
	}
	m.exec(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('from-nowhere',?,'unknown','','','{}',?)`, m.ws, now)
	for _, issue := range issues {
		m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,authored_via,created_by_user_id,author_chat_id,chat_origin_id,created_at) VALUES(?,?,'jr-crew','jr-agent',?,'Issue','PLANNING',NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?)`,
			issue.id, m.ws, "trace-"+issue.id, issue.via, issue.by, issue.chat, issue.origin, issue.at)
		m.exec(`INSERT INTO chats(id,workspace_id,agent_id,mode) VALUES(?,?,'jr-agent','MISSION')`, issue.id, m.ws)
	}
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,mode) VALUES('jr-lost-issue',?,'jr-agent','MISSION')`, m.ws)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('for-agent',?,'jr-agent','AGENT')`, m.ws)
	// Somebody asked for work on it from a chat before it was started in the app.
	m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,chat_origin_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES('asked-earlier',?,'jr-restarted-issue','from-private','jr-agent','jr-peer',?,'COMPLETED','2099-01-01T00:00:00Z')`, m.ws, journalMark+`-asked-earlier"`)
	both := map[string][]string{
		"private": author, "group": group, "cron": everybody, "authorless": managers, "sealed": {"author", "test-user-id"},
		"jr-issue": everybody, "jr-web-issue": everybody, "jr-asked-issue": author,
		"jr-old-issue": managers, "jr-reopened-issue": managers, "jr-restarted-issue": managers, "jr-unproven-issue": managers, "jr-lost-issue": managers,
		"jr-cron-issue": everybody, "jr-step-issue": everybody, "jr-private-step-issue": managers, "jr-chat-issue": managers,
		"jr-recurring-issue": everybody, "jr-unknown-recurring-issue": managers, "for-agent": managers,
		"step-routine": everybody, "step-routine-written-scheduled": everybody, "step-routine-written-manual": everybody, "step-routine-written-webhook": everybody, "step-routine-child": everybody,
		"step-routine-private": author, "step-routine-replay-private": author, "step-routine-called": managers, "step-lost": managers,
		"step-routine-blank": managers, "step-routine-unknown": managers, "step-routine-unknown-child": managers, "step-routine-unknown-replay": managers,
	}
	for run, readers := range journalStartedRuns() {
		both["step-"+run] = readers
	}
	for chat := range both {
		mark := journalMark + "-" + chat
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,result_summary,created_at) VALUES(?,?,?,'jr-issue','jr-agent','jr-peer',?,'COMPLETED',?,'2099-01-01T00:00:00Z')`, "task-"+chat, m.ws, chat, mark+`"`, mark)
		m.exec(`INSERT INTO peer_conversations(id,workspace_id,crew_id,chat_id,from_agent_id,to_agent_id,question,response,status,created_at) VALUES(?,?,'jr-crew',?,'jr-agent','jr-peer',?,'answer','COMPLETED','2099-01-01T00:00:00Z')`, "peer-"+chat, m.ws, chat, mark+`"`)
		m.exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,status,created_at) VALUES(?,?,'jr-crew',?,'jr-peer',?,'CREDENTIAL','PENDING','2099-01-01T00:00:00Z')`, "ask-"+chat, m.ws, chat, "ask-"+mark+`"`)
	}
	// The origin a row keeps decides over the chat its run works in.
	origins := map[string][]string{"from-private": author, "from-issue": everybody, "from-channel": managers}
	for origin := range origins {
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,chat_origin_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES(?,?,'cron',?,'jr-agent','jr-peer',?,'COMPLETED','2099-01-01T00:00:00Z')`, "task-"+origin, m.ws, origin, journalMark+"-"+origin+`"`)
	}
	origins["asked-earlier"] = author
	// Work started in the app keeps its own origin, whatever the issue is.
	m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,chat_origin_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES('started-again',?,'jr-reopened-issue','from-issue','jr-agent','jr-peer',?,'COMPLETED','2099-01-01T00:00:00Z')`, m.ws, journalMark+`-started-again"`)
	origins["started-again"] = everybody
	assign, queries, inbox := &AssignmentHandler{db: m.h.db, logger: newTestLogger()}, &QueryHandler{db: m.h.db, logger: newTestLogger()}, &AgentInboxHandler{db: m.h.db, logger: newTestLogger()}
	for user := range m.roles {
		if user == "outsider" {
			continue
		}
		ask := func(serve http.HandlerFunc) *httptest.ResponseRecorder {
			req := m.request(t.Context(), user, "/?limit=100")
			req.SetPathValue("crewId", "jr-crew")
			req.SetPathValue("agentId", "jr-agent")
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", user, rr.Code, rr.Body)
			}
			return rr
		}
		check := func(place, body, prefix string, want map[string][]string) (seen int) {
			for source, readers := range want {
				got := strings.Contains(body, prefix+journalMark+"-"+source+`\"`)
				if got {
					seen++
				}
				if got != slices.Contains(readers, user) {
					t.Errorf("%s: %s shows the text from %s %v", user, place, source, got)
				}
			}
			return seen
		}
		tasks := ask(assign.List)
		seen := check("assignments", tasks.Body.String(), `"`, both) + check("assignments", tasks.Body.String(), `"`, origins)
		if total := tasks.Header().Get("X-Total-Count"); total != strconv.Itoa(seen) {
			t.Errorf("%s: lists %d assignments, counts %s", user, seen, total)
		}
		check("peer conversations", ask(queries.ListPeerConversations).Body.String(), `"`, both)
		// The overview shows the newest twenty.
		batch := map[string][]string{}
		overview := func() {
			for chat := range batch {
				m.exec(`UPDATE peer_conversations SET created_at='2100-01-01T00:00:00Z' WHERE id=?`, "peer-"+chat)
				m.exec(`UPDATE assignments SET created_at='2100-01-01T00:00:00Z' WHERE id=?`, "task-"+chat)
			}
			check("agent overview", ask(inbox.Handle).Body.String(), `"`, batch)
			m.exec(`UPDATE peer_conversations SET created_at='2099-01-01T00:00:00Z'`)
			m.exec(`UPDATE assignments SET created_at='2099-01-01T00:00:00Z'`)
			clear(batch)
		}
		for chat, readers := range both {
			if batch[chat] = readers; len(batch) == 10 {
				overview()
			}
		}
		overview()
		check("questions", ask(queries.ListEscalations).Body.String(), "ask-", both)
		standup := ask(queries.Standup).Body.String()
		check("standup conversations", standup, `\"`, both)
		check("standup questions", standup, "ask-", both)
	}
}

// Work of a mission created through the public API is open like work created in
// the app. A copy is as open as its source.
func TestMissionCreatedByAPersonReaders(t *testing.T) {
	m := newJournalReaders(t)
	m.exec(`UPDATE agents SET agent_role='LEAD' WHERE id='jr-agent'`)
	h := &MissionHandler{db: m.h.db, logger: newTestLogger()}
	send := func(serve http.HandlerFunc, mission, body string) string {
		t.Helper()
		req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "manager", m.ws, "MANAGER")
		req.SetPathValue("crewId", "jr-crew")
		req.SetPathValue("missionId", mission)
		rr := httptest.NewRecorder()
		serve(rr, req)
		var made struct{ ID string }
		if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &made) != nil || made.ID == "" {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		return made.ID
	}
	made := send(h.Create, "", `{"title":"Plan","lead_agent_id":"jr-agent"}`)
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status) VALUES('jr-unproven',?,'jr-crew','jr-agent','unproven','Plan','COMPLETED')`, m.ws)
	for id, open := range map[string]bool{made: true, send(h.Clone, made, ""): true, send(h.Clone, "jr-unproven", ""): false} {
		m.exec(`INSERT INTO peer_conversations(id,workspace_id,crew_id,chat_id,from_agent_id,to_agent_id,question,status,created_at) VALUES(?,?,'jr-crew',?,'jr-agent','jr-peer','text','COMPLETED',datetime('now'))`, "talk-"+id, m.ws, id)
		for user, want := range map[string]bool{"member": open, "viewer": open, "manager": true} {
			var got bool
			if err := m.h.db.QueryRow(`SELECT `+chataudience.PeerConversationReadSQL("pc")+` FROM peer_conversations pc WHERE pc.id=?`, append(chataudience.HandedWorkReadArgs(user), "talk-"+id)...).Scan(&got); err != nil || got != want {
				t.Errorf("%s reads the work of %s %v %v, want %v", user, id, got, err, want)
			}
		}
	}
}
