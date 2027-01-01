package server

import (
	"context"
	"encoding/json"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/ws"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/harbormaster"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func TestVerifiedTextJournalBridgeSuppressesWorkspaceProjection(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('source-ws','Workspace','source-ws')`,
		`INSERT INTO agents(id,workspace_id,name,slug) VALUES('source-agent','source-ws','Agent','source-agent')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('source-crew','source-ws','Crew','source-crew')`,
		`INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('legacy-chat','source-ws','source-agent','CRON')`,
		`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,source_run_id,created_at) VALUES('private-source','source-ws','source-crew','private-chat','source-agent','private title','TEXT','verified-run','2026-10-16T12:00:00Z'),('legacy-source','source-ws','source-crew','legacy-chat','source-agent','legacy title','TEXT',NULL,'2026-10-16T12:00:00Z'),('credential-source','source-ws','source-crew','legacy-chat','source-agent','credential title','CREDENTIAL','verified-run','2026-10-16T12:00:00Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	broadcaster := newFakeBroadcaster()
	bridge := newJournalWSBridgeProjected(broadcaster, nil, func(entry journal.Entry) (journal.Entry, bool) {
		return broadcastEntry(context.Background(), db.DB, entry)
	})
	entries := []journal.Entry{}
	for _, id := range []string{"private-source", "legacy-source", "credential-source"} {
		entries = append(entries, journal.Entry{ID: id, WorkspaceID: "source-ws", Type: journal.EntryPeerEscalation, Summary: id, Refs: map[string]any{"escalation_id": id}})
	}
	// A following legacy entry proves the drain passed the withheld private row.
	bridge.observe(entries)
	broadcaster.waitForCalls(t, 2)
	calls := broadcaster.snapshot()
	if len(calls) != 2 {
		t.Fatalf("unexpected broad frames: %+v", calls)
	}
	for i, expected := range []string{"legacy-source", "credential-source"} {
		payload := calls[i].payload.(map[string]any)
		if payload["id"] != expected {
			t.Fatalf("private source broad journal frame: %+v", payload)
		}
	}
}

func TestVerifiedApprovalJournalBridgeSurvivesSourceHardDelete(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{`INSERT INTO workspaces(id,name,slug) VALUES('approval-ws','Approval','approval-ws')`, `INSERT INTO approvals_queue(id,workspace_id,requested_by,kind,reason,payload,status,created_at) VALUES('private-approval','approval-ws','agent','custom','Private approval reason','{"tool":"agent_run","gate_mode":"sync","correlation":{"trigger_type":"human_chat","run_id":"host-run","chat_id":"private-chat","trigger_message_id":"trigger"}}','pending','2026-10-16T12:00:00Z'),('legacy-approval','approval-ws','agent','custom','Legacy approval reason','{}','pending','2026-10-16T12:00:00Z')`} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	entry := journal.Entry{ID: "private-approval-event", WorkspaceID: "approval-ws", Type: journal.EntryApprovalRequest, Summary: "Private approval reason", Refs: map[string]any{"approval_id": "private-approval"}}
	if _, open := broadcastEntry(t.Context(), db.DB, entry); open {
		t.Fatal("verified approval escaped broad journal bridge")
	}
	if _, err := harbormaster.DeleteSources(t.Context(), db.DB, nil, "approval-ws", "aq.id=?", "private-approval"); err != nil {
		t.Fatal(err)
	}
	if _, open := broadcastEntry(t.Context(), db.DB, entry); open {
		t.Fatal("hard delete declassified approval journal event")
	}
	entry.Refs["approval_id"] = "legacy-approval"
	if _, open := broadcastEntry(t.Context(), db.DB, entry); !open {
		t.Fatal("legacy approval hidden")
	}
	entry.Type = journal.EntryApprovalSourceRetired
	entry.ActorType = journal.ActorSystem
	entry.Refs["approval_id"] = "private-approval"
	if _, open := broadcastEntry(t.Context(), db.DB, entry); open {
		t.Fatal("retirement marker escaped broad journal bridge")
	}
}

func TestVerifiedApprovalBridgePublishesOnlyCurrentAuthorizedChatHint(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{`INSERT INTO workspaces(id,name,slug) VALUES('hint-ws','Hint','hint-ws')`, `INSERT INTO users(id,email) VALUES('hint-owner','hint-owner@example.test'),('hint-hidden','hint-hidden@example.test')`, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('hint-owner-member','hint-ws','hint-owner','OWNER','trusted'),('hint-hidden-member','hint-ws','hint-hidden','MEMBER','trusted')`, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('hint-crew','hint-ws','Hint crew','hint-crew')`, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('hint-agent','hint-ws','hint-crew','Hint agent','hint-agent')`, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('hint-chat','hint-ws','hint-agent','hint-owner','private')`} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	receipt, err := chataudience.CaptureTrusted(t.Context(), db.DB, "hint-chat", "hint-owner", nil)
	if err != nil || receipt == nil {
		t.Fatalf("source receipt%v %v", receipt, err)
	}
	raw, _ := json.Marshal(map[string]any{"trigger_type": "USER", "chat_id": "hint-chat", "trigger_message_id": "hint-trigger", "human_authority": receipt})
	if _, err = db.Exec(`INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('hint-origin','hint-ws','hint-agent','hint-run','run.started','orchestrator','Host start',?)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(db.DB))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { hub.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	chatChannel := "chat-hints:hint-chat"
	journalChannel := "journal:hint-ws"
	if allowed, err := hub.CanSubscribeChannel(t.Context(), "hint-hidden", chatChannel); err != nil || allowed {
		t.Fatalf("hidden source subscriber admitted%v %v", allowed, err)
	}
	allowed := hub.AddObserver(chatChannel, "hint-owner", 16)
	defer hub.RemoveObserver(chatChannel, allowed)
	broad := hub.AddObserver(journalChannel, "hint-hidden", 16)
	defer hub.RemoveObserver(journalChannel, broad)
	bridge := newJournalWSBridgeForSources(db.DB, hub, nil)
	writer := journal.NewWriter(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)), journal.WriterOptions{FlushSize: 1})
	defer writer.Close()
	writer.AddReadObserver(bridge.observe)
	id, err := harbormaster.Enqueue(t.Context(), db.DB, writer, harbormaster.Request{WorkspaceID: "hint-ws", CrewID: "hint-crew", AgentID: "hint-agent", RequestedBy: "hint-agent", Kind: harbormaster.KindCustom, Reason: "Private source title", Payload: map[string]any{"tool": "agent_run", "args": map[string]any{}, "gate_mode": "sync", "correlation": map[string]any{"run_id": "hint-run", "chat_id": "hint-chat", "trigger_message_id": "hint-trigger", "trigger_type": "human_chat"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = writer.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case raw := <-allowed.Frames():
		var frame ws.ServerMessage
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "chat.entity_refs_changed" {
			t.Fatalf("authorized hint%s", raw)
		}
		payload, _ := json.Marshal(frame.Payload)
		if string(payload) != `{"contract_version":1}` {
			t.Fatalf("hint disclosed source%s", raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("authorized source hint missing")
	}
	// A following public event is a real drain barrier for both hidden-source
	// workspace suppression and no chat hint after generation invalidation.
	barrier := func(label string) {
		t.Helper()
		if _, err := writer.Emit(t.Context(), journal.Entry{WorkspaceID: "hint-ws", Type: journal.EntryRunStarted, ActorType: journal.ActorSystem, Summary: label}); err != nil {
			t.Fatal(err)
		}
		if err = writer.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case raw := <-broad.Frames():
			if !strings.Contains(string(raw), label) || strings.Contains(string(raw), id) {
				t.Fatalf("private workspace frame%s", raw)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("journal drain barrier missing")
		}
	}
	barrier("initial-public-barrier")
	if _, err = db.Exec(`UPDATE chats SET authority_generation='new-generation' WHERE id='hint-chat'`); err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Emit(t.Context(), journal.Entry{WorkspaceID: "hint-ws", Type: journal.EntryApprovalRequest, ActorType: journal.ActorAgent, Summary: "Old generation source", Refs: map[string]any{"approval_id": id}}); err != nil {
		t.Fatal(err)
	}
	barrier("generation-public-barrier")
	hub.Broadcast(chatChannel, ws.ServerMessage{Type: "test.sentinel", Channel: chatChannel})
	select {
	case raw := <-allowed.Frames():
		var frame ws.ServerMessage
		_ = json.Unmarshal(raw, &frame)
		if frame.Type != "test.sentinel" {
			t.Fatalf("stale generation announced source%s", raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("chat barrier missing")
	}
	if _, err = harbormaster.DeleteSources(t.Context(), db.DB, writer, "hint-ws", "aq.id=?", id); err != nil {
		t.Fatal(err)
	}
	barrier("retirement-public-barrier")
	hub.Broadcast(chatChannel, ws.ServerMessage{Type: "test.sentinel", Channel: chatChannel})
	select {
	case raw := <-allowed.Frames():
		var frame ws.ServerMessage
		_ = json.Unmarshal(raw, &frame)
		if frame.Type != "test.sentinel" {
			t.Fatalf("retired source announced%s", raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retired chat barrier missing")
	}
}

// The workspace journal channel reaches every member at once, so the text of a
// person's chat never goes on it; machine work and run metadata still do.
func TestJournalBridgeKeepsChatTextOffWorkspaceChannel(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('chat-ws','Chat','chat-ws')`,
		`INSERT INTO users(id,email,full_name) VALUES('chat-user','chat-user@example.com','User')`,
		`INSERT INTO agents(id,workspace_id,name,slug) VALUES('chat-agent','chat-ws','Agent','chat-agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('human-chat','chat-ws','chat-agent','chat-user','private')`,
		`INSERT INTO chats(id,workspace_id,agent_id,visibility,origin) VALUES('cron-chat','chat-ws','chat-agent','private','CRON')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, chat string
		kind       journal.EntryType
		want       bool
	}{
		{"reply in a person's chat", "human-chat", journal.EntryChatAgentResponse, false},
		{"reply in a deleted chat", "gone-chat", journal.EntryChatAgentResponse, false},
		{"reply in a scheduled run", "cron-chat", journal.EntryChatAgentResponse, true},
		{"run metadata", "human-chat", journal.EntryRunStarted, true},
		{"verdict on a person's chat", "human-chat", journal.EntrySummaryGenerated, false},
		{"verdict of unknown source", "", journal.EntrySummaryGenerated, false},
		{"reply without a chat", "", journal.EntryChatAgentResponse, false},
		{"output without a chat", "", journal.EntryExecOutputChunk, false},
		{"question to another agent without a chat", "", journal.EntryPeerConversation, false},
		{"assignment without a chat", "", journal.EntryAssignmentRun, false},
		{"approval without a chat", "", journal.EntryApprovalRequest, true},
		{"question to another agent", "human-chat", journal.EntryPeerConversation, false},
		{"question in a scheduled run", "cron-chat", journal.EntryPeerConversation, true},
		{"assignment from a person's chat", "human-chat", journal.EntryAssignmentCreate, false},
		{"assignment from a scheduled run", "cron-chat", journal.EntryAssignmentCreate, true},
		{"question to a person", "human-chat", journal.EntryPeerEscalation, false},
		{"question from a scheduled run", "cron-chat", journal.EntryPeerEscalation, true},
		{"verdict on a scheduled run", "cron-chat", journal.EntrySummaryGenerated, true},
	} {
		entry := journal.Entry{ID: tc.name, WorkspaceID: "chat-ws", Type: tc.kind, Summary: "text", Refs: map[string]any{"chat_id": tc.chat}}
		if _, got := broadcastEntry(t.Context(), db.DB, entry); got != tc.want {
			t.Errorf("%s: broadcast=%v, want %v", tc.name, got, tc.want)
		}
	}
	// A mission does not open the private chat its work was handed on from, and
	// a waiting approval says what for only when its source is shared.
	for _, statement := range []string{
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('chat-crew','chat-ws','Crew','chat-crew')`,
		`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title) VALUES('chat-issue','chat-ws','chat-crew','chat-agent','chat-trace','Issue')`,
		`INSERT INTO assignments(id,chat_id,mission_id,workspace_id,assigned_by_id,assigned_to_id,task,status) VALUES('chat-task','human-chat','chat-issue','chat-ws','chat-agent','chat-agent','task','COMPLETED')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	task := journal.Entry{WorkspaceID: "chat-ws", MissionID: "chat-issue", Type: journal.EntryAssignmentDone, Summary: "text", Refs: map[string]any{"assignment_id": "chat-task"}}
	if _, open := broadcastEntry(t.Context(), db.DB, task); open {
		t.Error("a mission opened work from a private chat")
	}
	for chat, want := range map[string]string{"": "approval requested", "human-chat": "approval requested", "cron-chat": "approval requested: tool — why"} {
		entry := journal.Entry{WorkspaceID: "chat-ws", Type: journal.EntryApprovalRequest, Summary: "approval requested: tool — why", Refs: map[string]any{"chat_id": chat}}
		if got, open := broadcastEntry(t.Context(), db.DB, entry); !open || got.Summary != want {
			t.Errorf("approval from %q says %q, want %q", chat, got.Summary, want)
		}
	}
}

// How a run was started has to be known before its text goes to everybody, also
// through the runs it called and the runs that repeat it.
func TestJournalBridgeNeedsAKnownStartOfARun(t *testing.T) {
	t.Parallel()
	db := testutil.MigratedDB(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
	exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('a','w','A','a')`)
	exec(`INSERT INTO users(id,email) VALUES('u','u@example.com')`)
	exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','w','p','P','{}','h')`)
	exec(`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('issue','w','web-admission:i','','','{"kind":"web_issue"}','2026-01-01T00:00:00Z')`)
	starts := map[string]bool{"": false, "imported": false, "Manual": false, "call_pipeline": false, "automation": false, "issue": false}
	for _, via := range []pipeline.TriggeredVia{pipeline.TriggeredViaManual, pipeline.TriggeredViaSchedule, pipeline.TriggeredViaWebhook, pipeline.TriggeredViaWakeCheck} {
		starts[string(via)] = true
	}
	run := func(id, via, origin, caller, replayOf string) {
		exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,chat_origin_id,triggered_by_id,replay_of,invoking_user_id,started_at) VALUES(?,'w','p','p','completed','run',?,NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),CASE WHEN ?='call_pipeline' THEN NULL ELSE 'u' END,'2026-01-01T00:00:00Z')`, id, via, origin, caller, replayOf, via)
		exec(`INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id) VALUES(?,'w','a','ROUTINE',?,'s')`, "step-"+id, id)
	}
	want := map[string]bool{"asked-by-issue": true, "imported-from-issue": false}
	run("asked-by-issue", "call_pipeline", "issue", "", "")
	run("imported-from-issue", "imported", "issue", "", "")
	// A manual or scheduled start nobody and nothing stands behind proves nothing.
	run("nobody", "manual", "", "", "")
	run("no-schedule", "schedule", "", "pnd-gone", "")
	exec(`UPDATE pipeline_runs SET invoking_user_id=NULL WHERE id IN ('nobody','no-schedule')`)
	want["nobody"], want["no-schedule"] = false, false
	for via, open := range starts {
		id := "via-" + via
		run(id, via, "", "", "")
		run(id+"-child", "call_pipeline", "", id, "")
		run(id+"-replay", "manual", "", id, id)
		run(id+"-child-replay", "manual", "", id+"-child", id+"-child")
		for _, suffix := range []string{"", "-child", "-replay", "-child-replay"} {
			want[id+suffix] = open
		}
	}
	for id, open := range want {
		reply := journal.Entry{WorkspaceID: "w", Type: journal.EntryChatAgentResponse, Summary: "text", Refs: map[string]any{"chat_id": "step-" + id}}
		if _, got := broadcastEntry(t.Context(), db.DB, reply); got != open {
			t.Errorf("reply in %q broadcast %v, want %v", id, got, open)
		}
		failed := journal.Entry{WorkspaceID: "w", Type: journal.EntryRunFailed, Refs: map[string]any{"chat_id": "step-" + id}, Payload: map[string]any{"error_message": "why"}}
		got, sent := broadcastEntry(t.Context(), db.DB, failed)
		if _, told := got.Payload["error_message"]; !sent || told != open {
			t.Errorf("failure of %q sent %v with its reason %v, want %v", id, sent, told, open)
		}
	}
}

// Everybody on the workspace channel hears that a notification went out. Its
// title goes along only when it cannot repeat a chat.
func TestNoticeTitleStaysOffTheWorkspaceChannel(t *testing.T) {
	db := testutil.MigratedDB(t)
	for category, want := range map[string]bool{"chat.replies": false, "agents.escalation": false, "issues.created": true} {
		entry, open := broadcastEntry(t.Context(), db.DB, journal.Entry{WorkspaceID: "ws", Type: journal.EntryNotificationDelivered, Summary: "Sent",
			Payload: map[string]any{"category": category, "title": "Asked", "target": "webhook"}})
		if _, title := entry.Payload["title"]; !open || title != want || entry.Payload["target"] != "webhook" {
			t.Errorf("%s: open %v, %v", category, open, entry.Payload)
		}
	}
}
