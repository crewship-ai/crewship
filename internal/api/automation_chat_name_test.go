package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/journal"
)

// Everybody sees that a run started, but not in which private chat. A rule reads
// it the same way: the id of the chat gets into no input, issue or note about the
// event, and no rule can ask for it.
func TestAutomationDoesNotNameAClosedChat(t *testing.T) {
	m := newRunReaders(t)
	mustExec(t, m.f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin) VALUES('name-cron','sweep-agent',?,NULL,'Nightly','private','CRON')`, rbacWS)
	fire := func(e journal.Entry, equals map[string]any) (string, string) {
		queue, opener := &queuedRuns{}, &recordingIssueOpener{}
		reg := automation.NewRegistry(nil, queue, automation.Options{})
		reg.SetEventReaders(automation.DBEventReaders(m.f.db))
		reg.SetIssueOpener(opener)
		text := "{{ event.payload.length_chars }} {{ event.payload.trigger_type }}"
		for _, field := range journal.ChatIDFields {
			text += "{{ event.payload." + field + " }}"
		}
		rule := automation.Resolved{PipelineID: "p", PipelineSlug: "p", Automation: automation.Automation{ID: "a", WorkspaceID: rbacWS, EventType: string(e.Type), Enabled: true, MaxPerHour: 10,
			Matcher: automation.Matcher{PayloadEquals: equals}, Action: automation.Action{Inputs: map[string]any{"in": text}}}}
		issue := rule
		issue.ID, issue.ActionKind = "i", automation.ActionKindIssue
		issue.Action = automation.Action{Issue: &automation.IssueAction{CrewSlug: "crew", Title: "T " + text, Body: text}}
		reg.Load([]automation.Resolved{rule, issue})
		reg.Observer([]journal.Entry{e})
		reg.Flush(t.Context())
		var run, opened string
		for i := range queue.inputs {
			run += queue.inputs[i] + queue.metadata[i]
		}
		for _, in := range opener.got {
			opened += in.Title + in.Body
		}
		return run, opened
	}
	for _, chat := range []string{"sweep-chat", "gone-chat", "name-cron"} {
		for _, field := range []string{"chat_id", "current_chat_id", "assigned_by_chat"} {
			for _, inRefs := range []bool{false, true} {
				if inRefs && field != "chat_id" {
					continue
				}
				e := journal.Entry{ID: "e", WorkspaceID: rbacWS, Type: journal.EntryRunStarted, TraceID: "r", Summary: "run started",
					Payload: map[string]any{field: chat, "trigger_type": "USER", "length_chars": 731}}
				if inRefs {
					e.Refs = map[string]any{"chat_id": chat}
				}
				// Only the chat an entry comes from can prove to be shared.
				open := chat == "name-cron" && field == "chat_id"
				run, issue := fire(e, nil)
				for what, got := range map[string]string{"run": run, "issue": issue} {
					if !strings.Contains(got, "USER") || strings.Contains(got, chat) != open || strings.Contains(got, "731") != open {
						t.Errorf("%s of %s in %s: %q, want its name %v", what, chat, field, got, open)
					}
				}
				if run, issue := fire(e, map[string]any{field: chat}); (run+issue != "") != open {
					t.Errorf("a rule on %s=%s fired: %q %q", field, chat, run, issue)
				}
				if run, _ := fire(e, map[string]any{"length_chars": 731}); (run != "") != open {
					t.Errorf("a rule on the length of a message in %s fired: %q", chat, run)
				}
				if run, _ := fire(e, map[string]any{"trigger_type": "USER"}); run == "" {
					t.Errorf("a rule on what everybody sees did not fire for %s", chat)
				}
			}
		}
	}
	// An entry that is closed itself: its size is not a condition either.
	e := journal.Entry{ID: "e", WorkspaceID: rbacWS, Type: journal.EntryChatAgentResponse, Summary: "x", Refs: map[string]any{"chat_id": "sweep-chat"},
		Payload: map[string]any{"length_chars": 731, "truncated": false}}
	if run, issue := fire(e, map[string]any{"length_chars": 731}); run+issue != "" {
		t.Errorf("a rule on the length of a private reply fired: %q %q", run, issue)
	}
	if run, _ := fire(e, map[string]any{"truncated": false}); run == "" {
		t.Error("a rule on a flag of a private reply did not fire")
	}
}
