package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

const journalMark = "ZEBRA7731"

type journalReaders struct {
	*testing.T
	h     *JournalHandler
	ws    string
	roles map[string]string
}

// journalRoutineRuns are id, how it was started, the origin, the run that called
// it and the run it repeats. A routine written in a chat passes the origin of
// that chat on to all its runs.
var journalRoutineRuns = [][5]string{
	{"routine", "schedule", "", "jr-schedule"},
	{"routine-private", "call_pipeline", "from-private"},
	{"routine-called", "call_pipeline"},
	{"routine-written-scheduled", "schedule", "from-private", "jr-schedule"},
	{"routine-written-manual", "manual", "from-private"},
	{"routine-written-webhook", "webhook", "from-private"},
	{"routine-written-automation", "automation", "from-private", "jr-rule"},
	{"routine-written-issue", "issue", "from-private", "JR-91"},
	{"routine-child", "call_pipeline", "from-private", "routine-written-scheduled"},
	{"routine-child-private", "call_pipeline", "from-private", "routine-private"},
	{"routine-replay", "manual", "from-private", "routine-child", "routine-child"},
	{"routine-replay-private", "manual", "from-private", "routine-private", "routine-private"},
	{"routine-replay-lost", "manual", "", "gone", "gone"},
	{"routine-from-issue", "call_pipeline", "from-issue"},
	{"routine-from-channel", "call_pipeline", "from-channel"},
	{"routine-wake", "wake_check", "from-private"},
	{"routine-blank", ""},
	{"routine-unknown", "imported"},
	{"routine-unknown-issue", "imported", "from-issue"},
	{"routine-unknown-private", "imported", "from-private"},
	{"routine-blank-child", "call_pipeline", "", "routine-blank"},
	{"routine-unknown-child", "call_pipeline", "", "routine-unknown"},
	{"routine-blank-replay", "manual", "", "routine-blank", "routine-blank"},
	{"routine-unknown-replay", "manual", "", "routine-unknown", "routine-unknown"},
	{"routine-unknown-child-replay", "manual", "", "routine-unknown-child", "routine-unknown-child"},
	{"routine-nobody", "manual", "from-private"},
	{"routine-once", "schedule", "from-private", "pnd_once_p"},
	{"routine-deferred-event", "schedule", "from-private", "pnd-older"},
	{"routine-event-unlinked", "automation", "from-private", "jr-rule"},
	{"routine-event-forged", "automation", "from-private", "jr-rule"},
	{"routine-event-older", "automation", "from-private", "jr-rule"},
	{"routine-event-theirs", "automation", "from-private", "jr-rule"},
	{"routine-event-theirs-child", "call_pipeline", "from-private", "routine-event-theirs"},
	{"routine-event-theirs-replay", "manual", "from-private", "routine-event-theirs", "routine-event-theirs"},
	{"routine-event-group", "automation", "", "jr-rule"},
	{"routine-event-sealed", "automation", "", "jr-rule"},
	{"routine-issue-asked", "issue", "", "JR-92"},
	{"routine-issue-asked-child", "call_pipeline", "", "routine-issue-asked"},
	{"routine-issue-unknown", "issue", "", "JR-93"},
	{"routine-issue-unproven", "issue", "", "JR-94"},
}

// journalStartedRuns is who reads the runs whose start needs more than its name
// to prove where the inputs came from. The routine was written in the chat of
// "author"; the event came from one of "participant".
func journalStartedRuns() map[string][]string {
	managers := []string{"admin", "manager", "test-user-id"}
	author, theirs := append([]string{"author"}, managers...), append([]string{"participant"}, managers...)
	group := append([]string{"author", "participant"}, managers...)
	return map[string][]string{
		"routine-once":   append([]string{"member", "viewer", "guest"}, group...),
		"routine-nobody": managers, "routine-deferred-event": managers,
		"routine-event-unlinked": managers, "routine-event-forged": managers, "routine-event-older": managers,
		"routine-event-theirs": theirs, "routine-event-theirs-child": theirs, "routine-event-theirs-replay": theirs,
		"routine-event-group": group, "routine-event-sealed": {"author", "test-user-id"},
		"routine-issue-asked": author, "routine-issue-asked-child": author, "routine-issue-unknown": managers, "routine-issue-unproven": managers,
	}
}

// newJournalReaders is a workspace with one person per role, a guest, an owner
// of another workspace, and the author of a private chat.
func newJournalReaders(t *testing.T) *journalReaders {
	h, owner, ws, _ := newJournalHandlerTest(t)
	m := &journalReaders{T: t, h: h, ws: ws, roles: map[string]string{owner: "OWNER"}}
	m.exec(`INSERT INTO workspaces(id,name,slug) VALUES('jr-other-ws','Other','jr-other-ws')`)
	for _, u := range []struct{ id, role, mode, ws string }{
		{"author", "MEMBER", "trusted", ws}, {"participant", "MEMBER", "trusted", ws}, {"member", "MEMBER", "trusted", ws}, {"viewer", "VIEWER", "trusted", ws},
		{"manager", "MANAGER", "trusted", ws}, {"admin", "ADMIN", "trusted", ws}, {"guest", "VIEWER", "restricted", ws}, {"outsider", "OWNER", "trusted", "jr-other-ws"},
	} {
		m.exec(`INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, u.id, u.id+"@example.com", u.id)
		m.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES(?,?,?,?,?)`, "m-"+u.id, u.ws, u.id, u.role, u.mode)
		m.roles[u.id] = u.role
	}
	m.exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('jr-crew',?,'Crew','jr-crew')`, ws)
	m.exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('jr-agent',?,'jr-crew','Agent','jr-agent'),('jr-peer',?,'jr-crew','Peer','jr-peer')`, ws, ws)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES('private',?,'jr-agent','author','private','UI'),('group',?,'jr-agent','author','group','UI'),
		('cron',?,'jr-agent',NULL,'private','CRON'),('authorless',?,'jr-agent',NULL,'private','UI')`, ws, ws, ws, ws)
	m.exec(`INSERT INTO chat_participants(chat_id,user_id) VALUES('group','participant')`)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin,private_artifact_author_user_id) VALUES('sealed',?,'jr-agent','author','private','UI','author')`, ws)
	m.exec(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('from-private',?,'run-private','private','m','{}','2026-01-01T00:00:00Z')`, ws)
	m.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p',?,'p','P','{}','h')`, ws)
	m.exec(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES
		('from-issue',?,'web-admission:i','','','{"kind":"web_issue"}','2026-01-01T00:00:00Z'),('from-channel',?,'web-admission:c','','','{"kind":"web_channel"}','2026-01-01T00:00:00Z')`, ws, ws)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES('theirs',?,'jr-agent','participant','private','UI')`, ws)
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,identifier,chat_origin_id,authored_via,created_by_user_id) VALUES('jr-run-issue',?,'jr-crew','jr-agent','t91','Issue','PLANNING','JR-91',NULL,'user_api','admin'),('jr-run-asked',?,'jr-crew','jr-agent','t92','Asked','PLANNING','JR-92','from-private','user_api','admin'),
		('jr-run-unproven',?,'jr-crew','jr-agent','t94','Issue','PLANNING','JR-94',NULL,NULL,NULL)`, ws, ws, ws)
	m.exec(`INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('jr-schedule',?,'Nightly','p','0 0 * * *')`, ws)
	queued := func(id, run, via, metadata string) {
		m.exec(`INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,inputs_json,metadata_json,fire_at,status,triggered_via,fired_run_id) VALUES(?,?,'p','p','{}',?,'2026-01-01T00:00:00Z','fired',NULLIF(?,''),?)`, id, ws, metadata, via, run)
	}
	queued("pnd_once_p", "routine-once", "schedule", `{}`)
	queued("pnd-older", "routine-deferred-event", "", `{"automation_id":"jr-rule"}`)
	queued("pnd-open", "routine-written-automation", "automation", `{"trigger_event":{"id":"e","open":true}}`)
	queued("pnd-event-older", "routine-event-older", "automation", `{"automation_id":"jr-rule"}`)
	queued("pnd-theirs", "routine-event-theirs", "automation", `{"trigger_event":{"id":"e","open":false,"chat":"theirs"}}`)
	queued("pnd-group", "routine-event-group", "automation", `{"trigger_event":{"id":"e","open":false,"chat":"group"}}`)
	queued("pnd-sealed", "routine-event-sealed", "automation", `{"trigger_event":{"id":"e","open":false,"chat":"sealed"}}`)
	link := map[string]string{"routine-written-automation": "pnd-open", "routine-event-older": "pnd-event-older", "routine-event-theirs": "pnd-theirs", "routine-event-group": "pnd-group", "routine-event-sealed": "pnd-sealed",
		// The steps of a run can write its metadata.
		"routine-event-forged": `pnd-open","trigger_event":{"open":true},"x":"`}
	for _, r := range journalRoutineRuns {
		person := ""
		if (r[1] == "manual" || r[1] == "issue") && r[0] != "routine-nobody" {
			person = "admin"
		}
		m.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,chat_origin_id,triggered_by_id,replay_of,invoking_user_id,metadata_json,started_at,created_at,updated_at)
			VALUES(?,?,'p','p','completed','run',?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, r[0], ws, r[1], r[2], r[3], r[4], person, `{"pending_id":"`+link[r[0]]+`"}`)
		m.exec(`INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id) VALUES(?,?,'jr-agent','ROUTINE',?,'s')`, "step-"+r[0], ws, r[0])
	}
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_step_id) VALUES('step-lost',?,'jr-agent','ROUTINE','s')`, ws)
	return m
}

func (m *journalReaders) exec(query string, args ...any) {
	m.Helper()
	if _, err := m.h.db.Exec(query, args...); err != nil {
		m.Fatal(err)
	}
}

func (m *journalReaders) entry(id, kind, run, summary string, payload, refs map[string]any) {
	m.Helper()
	p, _ := json.Marshal(payload)
	r, _ := json.Marshal(refs)
	m.exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs,trace_id) VALUES(?,?,?,?,'agent',?,?,?,NULLIF(?,''))`,
		id, m.ws, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), kind, summary, string(p), string(r), run)
}

func (m *journalReaders) request(ctx context.Context, user, path string) *http.Request {
	return withWorkspaceUser(httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil), user, m.ws, m.roles[user])
}

// list returns the ids a person gets and the whole answer.
func (m *journalReaders) list(user, path string) (map[string]bool, string) {
	m.Helper()
	rr := httptest.NewRecorder()
	m.h.List(rr, m.request(m.Context(), user, path))
	var body struct {
		Entries []struct {
			ID string `json:"id"`
		} `json:"entries"`
	}
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
		m.Fatalf("%s %s: %d %s", user, path, rr.Code, rr.Body)
	}
	got := map[string]bool{}
	for _, e := range body.Entries {
		got[e.ID] = true
	}
	return got, rr.Body.String()
}

func (m *journalReaders) get(user, id string) *httptest.ResponseRecorder {
	req := m.request(m.Context(), user, "/api/v1/journal/"+id)
	req.SetPathValue("id", id)
	rr := httptest.NewRecorder()
	m.h.Get(rr, req)
	return rr
}

func (m *journalReaders) auditedReader() *journalReaders {
	reader := *m
	reader.h = NewJournalHandler(auditedReaderDB(m.T, m.h.db), m.h.logger, m.h.journal)
	return &reader
}

// Every kind of entry that stores what was said, by the chat behind it. The
// list, the search, the count and the entry itself have to agree.
func TestJournalReadersOfChatText(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	chat := func(id string) map[string]any { return map[string]any{"chat_id": id} }
	run := func(id string, payload map[string]any) { m.entry("start-"+id, "run.started", id, "run", payload, nil) }
	run("run-private", chat("private"))
	run("run-chatless", nil)
	run("run-cron", chat("cron"))
	run("run-step-written", map[string]any{"chat_id": "step-routine-written-scheduled", "chat_origin_id": "from-private"})
	run("run-step-private", map[string]any{"chat_id": "step-routine-private", "chat_origin_id": "from-private"})
	run("run-issue", map[string]any{"chat_origin_id": "from-issue"})
	run("run-channel", map[string]any{"chat_origin_id": "from-channel"})
	run("run-handed", map[string]any{"chat_id": "cron", "chat_origin_id": "from-private"})
	for _, row := range []string{`('task-private','private',NULL)`, `('task-cron','cron',NULL)`, `('task-issue','private','jr-issue')`} {
		if strings.Contains(row, "jr-issue") {
			m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,authored_via,created_by_user_id) VALUES('jr-issue',?,'jr-crew','jr-agent','jr-issue-trace','Issue','PLANNING','user_api','admin')`, m.ws)
		}
		m.exec(`INSERT INTO assignments(id,chat_id,mission_id,workspace_id,assigned_by_id,assigned_to_id,task,status,created_at)
			SELECT column1,column2,column3,?,'jr-agent','jr-peer','task','COMPLETED','2026-01-01T00:00:00Z' FROM (VALUES `+row+`)`, m.ws)
	}
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,chat_origin_id,authored_via,created_by_user_id,created_at) VALUES('jr-web-issue',?,'jr-crew','jr-agent','jr-web-trace','Issue','PLANNING','from-issue','user_api','admin',datetime('now')),('jr-asked-issue',?,'jr-crew','jr-agent','jr-asked-trace','Issue','PLANNING','from-private','user_api','admin',datetime('now')),
		('jr-old-issue',?,'jr-crew','jr-agent','jr-old-trace','Issue','COMPLETED','from-issue','user_api','admin','2026-01-01T00:00:00Z')`, m.ws, m.ws, m.ws)
	m.exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,created_at) VALUES('ask-private',?,'jr-crew','private','jr-agent','why','2026-01-01T00:00:00Z')`, m.ws)

	managers := []string{"admin", "manager", "test-user-id"}
	author := append([]string{"author"}, managers...)
	sealed := []string{"author", "test-user-id"}
	group := append([]string{"participant"}, author...)
	// The route refuses the outsider earlier. Here they show that a role counts
	// only in its own workspace.
	everybody := append([]string{"member", "viewer", "guest", "outsider"}, group...)
	text := map[string]any{"content": journalMark}
	type entryCase struct {
		id, kind, run string
		payload, refs map[string]any
		readers       []string
	}
	cases := []entryCase{
		{"reply", "chat.agent_response", "", text, chat("private"), author},
		{"reply-group", "chat.agent_response", "", text, chat("group"), group},
		{"reply-cron", "chat.agent_response", "", text, chat("cron"), everybody},
		{"reply-deleted", "chat.agent_response", "", text, chat("gone"), managers},
		{"reply-authorless", "chat.agent_response", "", text, chat("authorless"), managers},
		{"output", "exec.output_chunk", "", text, chat("private"), author},
		{"output-by-run", "exec.output_chunk", "run-private", text, nil, author},
		{"output-chatless", "exec.output_chunk", "", text, chat(""), managers},
		{"output-cron", "exec.output_chunk", "run-cron", text, nil, everybody},
		{"output-handed", "exec.output_chunk", "run-handed", text, nil, author},
		{"output-lost", "exec.output_chunk", "run-lost", text, nil, managers},
		{"reply-nowhere", "chat.agent_response", "", text, nil, managers},
		{"reply-sealed", "chat.agent_response", "", text, chat("sealed"), sealed},
		{"reply-step", "chat.agent_response", "", text, chat("step-routine"), everybody},
		{"reply-step-private", "chat.agent_response", "", text, chat("step-routine-private"), author},
		{"reply-step-called", "chat.agent_response", "", text, chat("step-routine-called"), managers},
		{"reply-step-written-scheduled", "chat.agent_response", "", text, chat("step-routine-written-scheduled"), everybody},
		{"reply-step-written-manual", "chat.agent_response", "", text, chat("step-routine-written-manual"), everybody},
		{"reply-step-written-webhook", "chat.agent_response", "", text, chat("step-routine-written-webhook"), everybody},
		{"reply-step-written-automation", "chat.agent_response", "", text, chat("step-routine-written-automation"), everybody},
		{"reply-step-written-issue", "chat.agent_response", "", text, chat("step-routine-written-issue"), everybody},
		{"reply-step-child", "chat.agent_response", "", text, chat("step-routine-child"), everybody},
		{"reply-step-child-private", "chat.agent_response", "", text, chat("step-routine-child-private"), author},
		{"reply-step-replay", "chat.agent_response", "", text, chat("step-routine-replay"), everybody},
		{"reply-step-replay-private", "chat.agent_response", "", text, chat("step-routine-replay-private"), author},
		{"reply-step-replay-lost", "chat.agent_response", "", text, chat("step-routine-replay-lost"), managers},
		{"reply-step-from-issue", "chat.agent_response", "", text, chat("step-routine-from-issue"), everybody},
		{"reply-step-from-channel", "chat.agent_response", "", text, chat("step-routine-from-channel"), managers},
		{"reply-step-wake", "chat.agent_response", "", text, chat("step-routine-wake"), everybody},
		{"reply-step-blank", "chat.agent_response", "", text, chat("step-routine-blank"), managers},
		{"reply-step-unknown", "chat.agent_response", "", text, chat("step-routine-unknown"), managers},
		{"reply-step-unknown-issue", "chat.agent_response", "", text, chat("step-routine-unknown-issue"), managers},
		{"reply-step-unknown-private", "chat.agent_response", "", text, chat("step-routine-unknown-private"), managers},
		{"reply-step-blank-child", "chat.agent_response", "", text, chat("step-routine-blank-child"), managers},
		{"reply-step-unknown-child", "chat.agent_response", "", text, chat("step-routine-unknown-child"), managers},
		{"reply-step-blank-replay", "chat.agent_response", "", text, chat("step-routine-blank-replay"), managers},
		{"reply-step-unknown-replay", "chat.agent_response", "", text, chat("step-routine-unknown-replay"), managers},
		{"reply-step-unknown-child-replay", "chat.agent_response", "", text, chat("step-routine-unknown-child-replay"), managers},
		{"verdict-routine-blank", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "routine-blank"}, nil, managers},
		{"verdict-routine-unknown", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "routine-unknown"}, nil, managers},
		{"output-step-written", "exec.output_chunk", "run-step-written", text, nil, everybody},
		{"output-step-private", "exec.output_chunk", "run-step-private", text, nil, author},
		{"output-issue", "exec.output_chunk", "run-issue", text, nil, everybody},
		{"output-channel", "exec.output_chunk", "run-channel", text, nil, managers},
		{"verdict-routine-written", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "routine-written-manual"}, nil, everybody},
		{"reply-step-lost", "chat.agent_response", "", text, chat("step-lost"), managers},
		{"verdict", "summary.generated", "run-private", text, nil, author},
		{"verdict-routine", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "routine"}, nil, everybody},
		{"verdict-routine-private", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "routine-private"}, nil, author},
		{"verdict-routine-lost", "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": "gone"}, nil, managers},
		{"verdict-chatless", "summary.generated", "run-chatless", text, nil, managers},
		{"verdict-unknown", "summary.generated", "run-lost", text, nil, managers},
		{"peer", "peer.conversation", "", text, chat("private"), author},
		{"task", "assignment.completed", "", text, map[string]any{"assignment_id": "task-private"}, author},
		{"task-cron", "assignment.completed", "", text, map[string]any{"assignment_id": "task-cron"}, everybody},
		{"task-issue", "assignment.completed", "", text, map[string]any{"assignment_id": "task-issue"}, author},
		{"task-mission", "assignment.running", "", text, chat("jr-issue"), everybody},
		{"task-web-issue", "assignment.running", "", text, chat("jr-web-issue"), everybody},
		{"task-asked-issue", "assignment.running", "", text, chat("jr-asked-issue"), author},
		{"task-old-issue", "assignment.running", "", text, chat("jr-old-issue"), managers},
		{"task-gone", "assignment.completed", "", text, map[string]any{"chat_id": "jr-issue", "assignment_id": "task-gone"}, managers},
		{"task-nowhere", "assignment.completed", "", text, nil, managers},
		{"peer-nowhere", "peer.conversation", "run-cron", text, nil, managers},
		{"task-deleted", "assignment.completed", "run-chatless", text, map[string]any{"assignment_id": "task-gone"}, managers},
		{"question", "peer.escalation", "", text, map[string]any{"escalation_id": "ask-private"}, author},
		{"question-deleted", "peer.escalation", "", text, map[string]any{"escalation_id": "ask-gone"}, managers},
		{"search", "memory.searched", "run-private", map[string]any{"query": journalMark}, nil, author},
		{"search-counts", "memory.searched", "run-private", map[string]any{"hits": 3}, nil, everybody},
		{"credential", "keeper.request", "", map[string]any{"intent": journalMark}, nil, managers},
		{"credential-chatless", "keeper.request", "run-chatless", map[string]any{"intent": journalMark}, nil, managers},
		{"ruling", "keeper.decision", "run-private", map[string]any{"reason": journalMark}, nil, author},
		{"ruling-by-rule", "keeper.decision", "run-private", map[string]any{"reason": "settings", "rule": "r"}, nil, everybody},
		{"blocked", "hook.blocked", "run-private", map[string]any{"source": "behaviorhook_sampled", "message": journalMark}, nil, author},
		{"blocked-own-hook", "hook.blocked", "run-private", map[string]any{"message": "own"}, nil, everybody},
		{"answering", "run.started", "", map[string]any{"chat_id": "private", "question": journalMark}, nil, author},
		{"started", "run.started", "", chat("private"), nil, everybody},
		{"bad-user-message", "chat.user_message", "", map[string]any{"length": 7}, chat("private"), everybody},
	}
	for run, readers := range journalStartedRuns() {
		if len(readers) == len(everybody)-1 {
			readers = everybody
		}
		cases = append(cases, entryCase{"reply-step-" + run, "chat.agent_response", "", text, chat("step-" + run), readers},
			entryCase{"verdict-" + run, "summary.generated", "", map[string]any{"pipeline_id": "p", "run_id": run}, nil, readers})
	}
	// All entries first: one list per person then answers for every case. Reading
	// the growing journal again after each entry took minutes.
	for _, tc := range cases {
		m.entry(tc.id, tc.kind, tc.run, "zebra "+tc.id, tc.payload, tc.refs)
	}
	paths := []string{"/api/v1/journal?limit=500", "/api/v1/journal?q=zebra&limit=500"}
	listed := map[string]map[string]bool{}
	for user := range m.roles {
		for _, path := range paths {
			listed[user+" "+path], _ = reader.list(user, path)
		}
	}
	for _, tc := range cases {
		reads := map[string]bool{}
		for _, user := range tc.readers {
			reads[user] = true
		}
		for user := range m.roles {
			for _, path := range paths {
				want := reads[user]
				if strings.Contains(path, "q=") && (tc.id == "started" || tc.id == "bad-user-message") {
					// The entry is listed without the chat it names, and a search
					// does not find what the list leaves out.
					want = slices.Contains(author, user)
				}
				if strings.Contains(path, "q=") && strings.HasPrefix(tc.kind, "keeper.") {
					// The list gives the facts instead of this summary.
					want = false
				}
				if got := listed[user+" "+path]; got[tc.id] != want {
					t.Errorf("%s %s: %s listed %v, want %v", user, path, tc.id, got[tc.id], want)
				}
			}
			want := http.StatusNotFound
			if reads[user] {
				want = http.StatusOK
			}
			if rr := reader.get(user, tc.id); rr.Code != want {
				t.Errorf("%s: %s answers %d, want %d", user, tc.id, rr.Code, want)
			}
		}
	}
	countsMatch := func(when string) map[string]int {
		listed := map[string]int{}
		for user := range m.roles {
			for _, filter := range []string{"", "q=zebra&", "entry_type=chat.agent_response&", "entry_type=chat.agent_response&q=zebra&"} {
				got, _ := reader.list(user, "/api/v1/journal?"+filter+"limit=500")
				rr := httptest.NewRecorder()
				reader.h.Count(rr, m.request(t.Context(), user, "/api/v1/journal/count?"+filter))
				var count struct {
					Total int `json:"total"`
				}
				if json.Unmarshal(rr.Body.Bytes(), &count) != nil || count.Total != len(got) {
					t.Errorf("%s: %s %q counts %s, lists %d", when, user, filter, rr.Body, len(got))
				}
				listed[user+" "+filter] = len(got)
			}
		}
		return listed
	}
	before := countsMatch("with a private artifact")
	// Without one, owners, admins and managers read everything, and that is
	// decided once per request. Nothing changes for the others.
	m.exec(`DELETE FROM chats WHERE id='sealed'`)
	after := countsMatch("without a private artifact")
	for user := range m.roles {
		for _, filter := range []string{"", "q=zebra&"} {
			if m.roles[user] == "MANAGER" || m.roles[user] == "ADMIN" {
				if after[user+" "+filter] != after["test-user-id "+filter] {
					t.Errorf("%s %q lists %d, an owner %d", user, filter, after[user+" "+filter], after["test-user-id "+filter])
				}
			} else if user != "author" && after[user+" "+filter] != before[user+" "+filter] {
				t.Errorf("%s %q lists %d, before %d", user, filter, after[user+" "+filter], before[user+" "+filter])
			}
		}
	}
}

// Whoever reads the journal after each of two entries gets every entry at once
// and only what they may read, whatever they read before.
func TestJournalReadersAfterEachEntry(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	private := map[string]bool{"author": true, "manager": true, "member": false, "guest": false}
	entries := []struct {
		id, chat string
		reads    func(user string) bool
	}{
		{"first", "private", func(user string) bool { return private[user] }},
		{"second", "cron", func(string) bool { return true }},
	}
	check := func(written int) {
		t.Helper()
		for user := range private {
			listed := map[string]map[string]bool{}
			for _, path := range []string{"/api/v1/journal?limit=500", "/api/v1/journal?q=zebra&limit=500"} {
				listed[path], _ = reader.list(user, path)
			}
			total := 0
			for i, e := range entries {
				want := i < written && e.reads(user)
				if want {
					total++
				}
				for path, got := range listed {
					if got[e.id] != want {
						t.Errorf("after %d entries: %s %s: %s listed %v, want %v", written, user, path, e.id, got[e.id], want)
					}
				}
				status := http.StatusNotFound
				if want {
					status = http.StatusOK
				}
				if rr := reader.get(user, e.id); rr.Code != status {
					t.Errorf("after %d entries: %s: %s answers %d, want %d", written, user, e.id, rr.Code, status)
				}
			}
			rr := httptest.NewRecorder()
			reader.h.Count(rr, m.request(t.Context(), user, "/api/v1/journal/count?q=zebra"))
			// An error has no total, which must not pass for none.
			var count struct {
				Total *int `json:"total"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &count); rr.Code != http.StatusOK || err != nil || count.Total == nil || *count.Total != total {
				t.Errorf("after %d entries: %s counts %d %s, want %d", written, user, rr.Code, rr.Body, total)
			}
		}
	}
	check(0)
	for i, e := range entries {
		m.entry(e.id, "chat.agent_response", "", "zebra "+e.id, map[string]any{"content": journalMark}, map[string]any{"chat_id": e.chat})
		check(i + 1)
	}
}

// Everybody sees that a run failed or that an approval waits. The text can repeat
// the chat, so it follows the chat, and a search does not find it for the others.
func TestJournalReadersOfWithheldText(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	failed := map[string]any{"exit_code": 1, "error_message": journalMark}
	m.entry("start-private", "run.started", "private-run", "run", map[string]any{"chat_id": "private"}, nil)
	m.entry("start-chatless", "run.started", "chatless-run", "run", nil, nil)
	m.entry("start-cron", "run.started", "cron-run", "run", map[string]any{"chat_id": "cron"}, nil)
	m.entry("start-sealed", "run.started", "sealed-run", "run", map[string]any{"chat_id": "sealed"}, nil)
	managers := []string{"manager", "admin", "test-user-id"}
	author := append([]string{"author"}, managers...)
	for run, readers := range map[string][]string{"private-run": author, "sealed-run": {"author", "test-user-id"}, "chatless-run": managers, "lost-run": managers, "": managers, "cron-run": nil} {
		m.entry("end-"+run, "run.failed", run, "failed", failed, nil)
		m.entry("ask-"+run, "approval.requested", run, "approval requested: tool — "+journalMark, map[string]any{"exit_code": 1}, nil)
		for user := range m.roles {
			reads := run == "cron-run" || slices.Contains(readers, user)
			listed, _ := reader.list(user, "/api/v1/journal?limit=500")
			found, _ := reader.list(user, "/api/v1/journal?q="+journalMark)
			for _, id := range []string{"end-" + run, "ask-" + run} {
				if !listed[id] || found[id] != reads {
					t.Errorf("%s: %s listed %v found %v, want found %v", user, id, listed[id], found[id], reads)
				}
				rr := reader.get(user, id)
				if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), journalMark) != reads || !strings.Contains(rr.Body.String(), `"exit_code":1`) {
					t.Errorf("%s: %s answers %d %s, want text %v", user, id, rr.Code, rr.Body, reads)
				}
				_, body := reader.list(user, "/api/v1/journal?limit=1&entry_type="+map[bool]string{true: "run.failed", false: "approval.requested"}[strings.HasPrefix(id, "end-")])
				if strings.Contains(body, journalMark) != reads {
					t.Errorf("%s: the list shows the text of %s %v, want %v", user, id, !reads, reads)
				}
			}
		}
		m.exec(`DELETE FROM journal_entries WHERE id IN (?,?)`, "end-"+run, "ask-"+run)
	}
}

// The record of a notification repeats its title: the name of a chat, or what an
// agent asked. Records written before the chat was kept have no source.
func TestJournalReadersOfNoticeTitles(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	managers := []string{"manager", "admin", "test-user-id"}
	for id, tc := range map[string]struct {
		category string
		refs     map[string]any
		readers  []string
	}{
		"reply":      {"chat.replies", map[string]any{"chat_id": "private"}, append([]string{"author"}, managers...)},
		"older":      {"chat.replies", nil, managers},
		"escalation": {"agents.escalation", nil, managers},
		"issue":      {"issues.created", nil, nil},
	} {
		m.entry("notice-"+id, "notification.delivered", "", "Sent to webhook", map[string]any{"category": tc.category, "title": journalMark, "target": "webhook"}, tc.refs)
		for user := range m.roles {
			reads := tc.readers == nil || slices.Contains(tc.readers, user)
			rr := reader.get(user, "notice-"+id)
			if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), journalMark) != reads || !strings.Contains(rr.Body.String(), `"target":"webhook"`) {
				t.Errorf("%s: %s answers %d %s, want title %v", user, id, rr.Code, rr.Body, reads)
			}
			if found, _ := reader.list(user, "/api/v1/journal?q="+journalMark); found["notice-"+id] != reads {
				t.Errorf("%s: search finds %s %v, want %v", user, id, !reads, reads)
			}
		}
	}
}

// The live stream applies the same rule to its replay and to entries written
// after the person subscribed.
func TestJournalReadersOfTheLiveStream(t *testing.T) {
	for user, want := range map[string]bool{"author": true, "manager": true, "admin": true, "member": false, "viewer": false, "participant": false} {
		t.Run(user, func(t *testing.T) {
			m := newJournalReaders(t)
			notifier := &authorityStreamEmitter{emitRecorder: m.h.journal.(*emitRecorder), notify: make(chan struct{})}
			m.h.journal = notifier
			at := func(offset time.Duration) string {
				return time.Now().UTC().Add(offset).Format("2006-01-02T15:04:05.000Z")
			}
			reply := func(id string, offset time.Duration) {
				m.exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,?,'chat.agent_response','agent','reply','{}','{"chat_id":"private"}')`, id, m.ws, at(offset))
			}
			seedJournalRow(t, m.h, "stream-run", m.ws, string(journal.EntryRunStarted), "info", "run", time.Now().UTC().Add(-2*time.Minute))
			reply("stream-replayed", -time.Minute)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			rec, first := httptest.NewRecorder(), true
			m.h.Stream(&authorityStreamWriter{ResponseRecorder: rec, afterFlush: func() {
				if !first {
					cancel()
					return
				}
				first = false
				reply("stream-live", time.Second)
				seedJournalRow(t, m.h, "stream-later-run", m.ws, string(journal.EntryRunStarted), "info", "run", time.Now().UTC().Add(2*time.Second))
				close(notifier.notify)
			}}, m.request(ctx, user, "/api/v1/journal/stream"))
			for id, visible := range map[string]bool{"stream-run": true, "stream-later-run": true, "stream-replayed": want, "stream-live": want} {
				if strings.Contains(rec.Body.String(), id) != visible {
					t.Errorf("%s visible %v, want %v", id, !visible, visible)
				}
			}
		})
	}
}

// A new installation has no table statistics, so the run behind an entry has to
// be found by its trace without them.
func TestJournalReadersFindTheRunByItsTrace(t *testing.T) {
	m := newJournalReaders(t)
	for _, q := range []string{`DELETE FROM sqlite_stat1`, `ANALYZE sqlite_schema`} {
		if _, err := m.h.db.Exec(q); err != nil && !strings.Contains(err.Error(), "no such table") {
			t.Fatal(err)
		}
	}
	q, err := m.h.journalQuery(m.request(t.Context(), "member", "/api/v1/journal"), m.ws)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := m.h.db.Query(`EXPLAIN QUERY PLAN SELECT id FROM journal_entries WHERE workspace_id='w' AND `+q.SourceAudienceSQL+` AND NOT `+q.WithheldTextSQL, append(q.SourceAudienceArgs, q.WithheldTextArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lookups []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, " started") {
			lookups = append(lookups, detail)
		}
	}
	sort.Strings(lookups)
	if len(lookups) == 0 {
		t.Fatal("no lookup of the run in the plan")
	}
	for _, detail := range lookups {
		if !strings.Contains(detail, "trace_id=?") {
			t.Errorf("reads run starts without the trace: %s", detail)
		}
	}
}
