package automation

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

type recordingIssues struct{ got []IssueIntent }

func (o *recordingIssues) OpenIssue(_ context.Context, in IssueIntent) (bool, error) {
	o.got = append(o.got, in)
	return true, nil
}

// An issue is seen by more people than one person's chat, so a rule on chat text
// opens it without the text. A run keeps the text for the readers of the chat,
// see trigger_event. Neither is started because of the text.
func TestChatTextStaysOutOfWiderActions(t *testing.T) {
	audience := func(_ context.Context, e journal.Entry) (bool, string, error) {
		switch e.Refs["chat_id"] {
		case "cron":
			return true, "", nil
		case "broken":
			return true, "", errors.New("no answer")
		}
		return false, "person", nil
	}
	for _, tc := range []struct {
		name, chat string
		audience   EventReaders
		equals     map[string]any
		fires      bool
		text       bool
	}{
		{"person", "person", audience, nil, true, false},
		{"person, size condition", "person", audience, map[string]any{"truncated": false}, true, false},
		{"person, text condition", "person", audience, map[string]any{"content": "zebra"}, false, false},
		{"unreadable audience", "broken", audience, nil, true, false},
		{"nothing wired", "cron", nil, nil, true, false},
		{"scheduled run", "cron", audience, map[string]any{"content": "zebra"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routine := rule("routine", "ws_1", "chat.agent_response")
			routine.Matcher.PayloadEquals = tc.equals
			routine.Action.Inputs = map[string]any{"in": "{{ event.payload.content }}", "run": "{{ event.run_id }}"}
			issue := routine
			issue.ID, issue.ActionKind = "issue", ActionKindIssue
			issue.Action = Action{Issue: &IssueAction{CrewSlug: "crew", Title: "T {{ event.payload.content }}", Body: "{{ event.payload.content }}"}}
			enq, issues := &recordingEnqueuer{}, &recordingIssues{}
			reg := NewRegistry(nil, enq, Options{})
			reg.SetIssueOpener(issues)
			reg.SetEventReaders(tc.audience)
			reg.Load([]Resolved{routine, issue})
			e := entry("ws_1", "chat.agent_response", "")
			e.TraceID, e.Refs = "run_1", map[string]any{"chat_id": tc.chat}
			e.Payload = map[string]any{"content": "zebra", "truncated": false}
			reg.Observer([]journal.Entry{e})
			reg.Flush(context.Background())
			if (enq.n() == 1) != tc.fires || (len(issues.got) == 1) != tc.fires {
				t.Fatalf("runs=%d issues=%d, want fires=%v", enq.n(), len(issues.got), tc.fires)
			}
			if !tc.fires {
				return
			}
			in := enq.at(0).InputsJSON
			if open := strings.Contains(enq.at(0).MetadataJSON, `"open":true`); open != tc.text || !strings.Contains(in, "run_1") {
				t.Errorf("inputs = %s, readable by everybody %v, want %v", in, open, tc.text)
			}
			if strings.Contains(issues.got[0].Title+issues.got[0].Body, "zebra") != tc.text {
				t.Errorf("issue = %+v, want text=%v", issues.got[0], tc.text)
			}
		})
	}
	// The question an agent asks a person is chat text too, whatever its field.
	question := rule("question", "ws_1", "peer.escalation")
	question.Action.Inputs = map[string]any{"in": "{{ event.payload.reason }}{{ event.payload.context }}", "kind": "{{ event.payload.escalation_type }}"}
	enq := &recordingEnqueuer{}
	reg := NewRegistry(nil, enq, Options{})
	reg.SetEventReaders(audience)
	reg.Load([]Resolved{question})
	e := entry("ws_1", "peer.escalation", "")
	e.Refs, e.Payload = map[string]any{"chat_id": "person"}, map[string]any{"reason": "zebra", "context": "zebra", "escalation_type": "TEXT"}
	reg.Observer([]journal.Entry{e})
	reg.Flush(context.Background())
	if in, meta := enq.at(0).InputsJSON, enq.at(0).MetadataJSON; !strings.Contains(meta, `"open":false`) || !strings.Contains(in, "TEXT") {
		t.Errorf("escalation inputs = %s, %s", in, meta)
	}
	if ChatTextNotice("summary.generated") == "" || ChatTextNotice("peer.escalation") == "" || ChatTextNotice("mission.status_change") != "" {
		t.Error("the notice belongs to chat-text events only")
	}
}

// The notice, and the guide with it, names what a condition can match on: the
// figures of a command do, what was said and how long it was do not.
func TestTheNoticeSaysWhatAConditionMatchesOn(t *testing.T) {
	const kind = "exec.output_chunk"
	for _, tc := range []struct {
		field string
		value any
		word  string
		fires bool
	}{
		{"exit_code", 1, "exit code", true},
		{"total_bytes", 512, "size of the output", true},
		{"content", "zebra", "text", false},
		{"length_chars", 5, "length of a message", false},
	} {
		r := rule("r", "ws_1", kind)
		r.Matcher.PayloadEquals = map[string]any{tc.field: tc.value}
		e := entry("ws_1", kind, "")
		e.Refs, e.Payload = map[string]any{"chat_id": "person"}, map[string]any{tc.field: tc.value}
		if !r.Matcher.Matches(e) {
			t.Fatalf("%s: the rule does not match the whole entry", tc.field)
		}
		if fires := !matchesOnText(r, e); fires != tc.fires {
			t.Errorf("%s: a rule fires %v, want %v", tc.field, fires, tc.fires)
		}
		can, cannot, ok := strings.Cut(ChatTextNotice(kind), ", not on ")
		if side := map[bool]string{true: can, false: cannot}[tc.fires]; !ok || !strings.Contains(side, tc.word) {
			t.Errorf("%s: the notice does not say %q in the right place: %s", tc.field, tc.word, ChatTextNotice(kind))
		}
	}
}
