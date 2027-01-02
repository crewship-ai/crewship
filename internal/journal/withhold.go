package journal

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// QuotingFields are the payload fields that may repeat a chat in an entry whose
// fact everybody sees.
var QuotingFields = []string{"error_message", "error_message_preview", "inputs_preview", "output_preview", "reason"}

// ChatIDFields is every field of an entry that holds the id of a chat, as a path
// in its payload or its references. An entry that has one is given without it to
// everybody who may not read that chat. A new field with the id of a chat
// belongs here; TestChatIDFieldsAreListed looks for ones that do not.
var ChatIDFields = []string{"chat_id", "current_chat_id", "assigned_by_chat", "routine_chat_id", "session_id", "audit_ref.chat_id"}

// SessionIsChatTypes are the entries whose session_id is a chat. In others it is
// the session of a command line tool or of an agent on an issue.
var SessionIsChatTypes = []EntryType{EntryConversationCompacted, EntryWorkAccepted, EntryWorkClaimed}

// chatDetailFields measure or repeat what was written in the chat.
var chatDetailFields = []string{"human_authority", "chat_origin_id", "trigger_message_id", "source_ref", "length_chars", "audit_ref", "prompt", "cmd", "managed_launch", "error"}

// ChatIDs returns the chats that the fields of an entry of the type name, in the
// order of ChatIDFields.
func ChatIDs(entryType EntryType, fields map[string]any) []string {
	var found []string
	for _, path := range ChatIDFields {
		if path == "session_id" && !slices.Contains(SessionIsChatTypes, entryType) {
			continue
		}
		name, inner, nested := strings.Cut(path, ".")
		value := fields[name]
		if nested {
			switch object := value.(type) {
			case map[string]any:
				value = object[inner]
			case map[string]string:
				value = object[inner]
			default:
				value = nil
			}
		}
		if id, _ := value.(string); id != "" {
			found = append(found, id)
		}
	}
	return found
}

func dropChatIDs(entryType EntryType, fields map[string]any) {
	for _, path := range ChatIDFields {
		if path == "session_id" && !slices.Contains(SessionIsChatTypes, entryType) {
			continue
		}
		name, _, _ := strings.Cut(path, ".")
		delete(fields, name)
	}
}

// WithholdText returns the entry without the part that may repeat a chat: why a
// run failed, what a routine run works with, why an approval is asked for, or the
// title of a notification, and without the chat it names. A command is described
// anew, see commandSummary. The given entry stays as it is.
func WithholdText(e Entry) Entry {
	switch e.Type {
	case EntryExecCommand:
		return commandSummary(e)
	case EntryApprovalRequest:
		e.Summary = "approval requested"
	case EntryAgentError:
		// The summary repeats the reason.
		e.Summary = "agent error"
	}
	e.Payload, e.Refs = maps.Clone(e.Payload), maps.Clone(e.Refs)
	dropChatIDs(e.Type, e.Payload)
	dropChatIDs(e.Type, e.Refs)
	for _, fields := range [][]string{QuotingFields, chatDetailFields} {
		for _, field := range fields {
			delete(e.Payload, field)
		}
	}
	if strings.HasPrefix(string(e.Type), "notification.") {
		delete(e.Payload, "title")
	}
	return e
}

// commandSummary is a new entry about a command: when, which agent, whether it
// started or ended, how long it took and how it went. It takes over named values
// only, so what a writer adds to the entry later stays out.
func commandSummary(e Entry) Entry {
	out := Entry{ID: e.ID, WorkspaceID: e.WorkspaceID, AgentID: e.AgentID, TS: e.TS, Type: e.Type,
		Severity: SeverityInfo, Priority: PriorityNormal, ActorType: ActorAgent, Payload: map[string]any{}}
	switch e.Severity {
	case SeverityWarn, SeverityError:
		out.Severity = e.Severity
	}
	switch e.Payload["phase"] {
	case "start":
		out.Summary, out.Payload["phase"] = "An agent started a command.", "start"
	case "end":
		out.Summary, out.Payload["phase"] = "An agent's command ended.", "end"
	default:
		out.Summary = "An agent ran a command."
	}
	for _, field := range []string{"duration_ms", "exit_code"} {
		switch n := e.Payload[field].(type) {
		case int, int32, int64, float64, json.Number:
			out.Payload[field] = n
		}
	}
	return out
}
