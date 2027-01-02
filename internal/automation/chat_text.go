package automation

import (
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
)

// ChatTextNotice tells the author of a rule what happens to the text of its
// event, or is empty when the event type never carries chat text.
func ChatTextNotice(eventType string) string {
	if !holdsRunText(eventType) && !chataudience.IsChatTextType(eventType) {
		return ""
	}
	return "When the event comes from a private or group chat, only the people who may read that chat see what this automation passes on. " +
		"A step that would send it elsewhere stops, an issue is opened without the text, " +
		"and a payload condition matches only on ids, flags, the status and figures of the run or command, such as the exit code or the size of the output, not on the chat, the text or the length of a message."
}

func holdsRunText(eventType string) bool {
	return chataudience.IsRunErrorType(eventType) || eventType == "run.agent_span" ||
		strings.HasPrefix(eventType, "pipeline.run.") || strings.HasPrefix(eventType, "pipeline.step.")
}

// chatTextFreeKeys are the payload fields of chat-text entries that hold no
// text and no judgement about it. A field that is not listed is left out.
var chatTextFreeKeys = []string{"agent_slug", "truncated", "total_bytes", "incomplete", "entries_considered",
	"assignment_id", "thread_id", "target_id", "target_slug", "from_slug", "state", "outcome", "exit_code", "message_type", "duration_ms", "escalation_type", "action", "agent_still_waiting"}

// runTextFreeKeys are the same for the end of a run and the entries of a
// routine run.
var runTextFreeKeys = []string{"run_id", "pipeline_id", "pipeline_slug", "step_id", "status", "run_status", "exit_code"}

// matchesOnText reports whether the rule matched only because of the text of
// the entry. Firing for one that not everybody may read would tell everybody
// who sees the run what that text says.
func matchesOnText(rule Resolved, e journal.Entry) bool {
	e = journal.WithholdText(e)
	keep := chatTextFreeKeys
	if holdsRunText(string(e.Type)) {
		keep = runTextFreeKeys
	} else if !chataudience.IsChatTextType(string(e.Type)) {
		return !rule.Matcher.Matches(e)
	}
	e.Summary, e.Refs = "", nil
	payload := map[string]any{}
	for _, k := range keep {
		if v, ok := e.Payload[k]; ok {
			payload[k] = v
		}
	}
	e.Payload = payload
	return !rule.Matcher.Matches(e)
}

// withholdChat makes the action from the entry as everybody in the workspace gets
// it, without the chat it names and what tells something about it. It reports
// whether the rule still matches: a rule that asks for such a chat by its id would
// tell everybody whenever something happens there.
func (it *intent) withholdChat() bool {
	e := journal.WithholdText(it.event)
	if !it.rule.Matcher.Matches(e) {
		return false
	}
	if it.actionKind == ActionKindIssue {
		it.issue = renderIssueIntent(it.rule, e)
		it.issue.Coalesced = it.coalesced
	} else {
		it.inputsJSON = renderInputsJSON(it.rule.Action.Inputs, e)
	}
	return true
}
