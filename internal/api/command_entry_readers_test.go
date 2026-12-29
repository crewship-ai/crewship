package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Exercise the exact millisecond values that also occur in private lengths.
const (
	commandEntryTime = "2026-12-29T09:58:15.732Z"
	otherEntryTime   = "2026-12-29T09:58:15.731Z"
)

// Check the public timestamp separately. Search every other field, including
// nested timestamps, for values that belong only to the chat.
func entryWithoutTimestamp(t *testing.T, body []byte, want string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if got := string(fields["ts"]); got != `"`+want+`"` {
		t.Fatalf("journal timestamp = %s, want %q", got, want)
	}
	delete(fields, "ts")
	rest, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(rest)
}

// commandPayload is what the host writes about a command of an agent. Every
// value that must stay with the chat carries the mark.
func commandPayload(phase string, extra map[string]any) map[string]any {
	p := map[string]any{
		"cmd": []string{journalMark, "--print"}, "phase": phase, "adapter": journalMark, "model": journalMark, "tool_profile": journalMark,
		"container_id": journalMark, "runtime_image_id": journalMark, "truncated": false,
		"managed_launch": map[string]any{"path": "/opt/" + journalMark, "image_id": journalMark},
		"prompt":         map[string]any{"system_sha256": journalMark, "system_chars": 731, "user_turn_chars": 732, "chat_id": "private"},
	}
	for key, value := range extra {
		p[key] = value
	}
	return p
}

// A person who may not read the chat learns that a command started and how it
// ended. The answer is built anew and holds nothing else.
func TestCommandEntryOutsideItsChatIsANewSummary(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	want := map[string]map[string]any{
		"start":  {"severity": "info", "summary": "An agent started a command.", "payload": map[string]any{"phase": "start"}},
		"end":    {"severity": "info", "summary": "An agent's command ended.", "payload": map[string]any{"phase": "end", "duration_ms": 12.0, "exit_code": 0.0}},
		"failed": {"severity": "error", "summary": "An agent's command ended.", "payload": map[string]any{"phase": "end", "duration_ms": 7.0}},
	}
	payloads := map[string]map[string]any{
		"start":  commandPayload("start", nil),
		"end":    commandPayload("end", map[string]any{"duration_ms": 12, "exit_code": 0, "outcome": journalMark, "inspect_error": journalMark}),
		"failed": commandPayload("end", map[string]any{"duration_ms": 7, "exit_code": journalMark, "error": journalMark, "reason": journalMark, "error_message": journalMark, "refused": true}),
	}
	for id, payload := range payloads {
		m.entry(id, "exec.command", "run-private", "jr-agent runs "+journalMark, payload, map[string]any{"chat_id": "private", "exec_id": journalMark, "container_id": journalMark})
		m.exec(`UPDATE journal_entries SET ts=?,agent_id='jr-agent',crew_id='jr-crew',actor_id='jr-agent',mission_id='jr-run-issue',span_id=?,severity=? WHERE id=?`, commandEntryTime, journalMark, want[id]["severity"], id)
	}
	ids := []string{"end", "failed", "start"}
	for _, user := range []string{"member", "viewer", "participant"} {
		for _, id := range ids {
			rr := reader.get(user, id)
			var got map[string]any
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
				t.Fatalf("%s %s: %d %s", user, id, rr.Code, rr.Body)
			}
			if got["agent_id"] != "jr-agent" || got["ts"] == nil {
				t.Errorf("%s %s lost the agent or the time: %s", user, id, rr.Body)
			}
			for field, value := range want[id] {
				a, _ := json.Marshal(got[field])
				b, _ := json.Marshal(value)
				if string(a) != string(b) {
					t.Errorf("%s %s: %s is %s, want %s", user, id, field, a, b)
				}
			}
			for field, value := range got {
				switch field {
				case "id", "workspace_id", "ts", "entry_type", "actor_type", "priority", "agent_id", "severity", "summary", "payload":
					continue
				}
				if raw, _ := json.Marshal(value); !slices.Contains([]string{`""`, "null", "{}"}, string(raw)) {
					t.Errorf("%s %s: unexpected %s: %s", user, id, field, raw)
				}
			}
			body := entryWithoutTimestamp(t, rr.Body.Bytes(), commandEntryTime)
			for _, secret := range []string{journalMark, "private", "jr-run-issue", "731", "732"} {
				if strings.Contains(body, secret) {
					t.Errorf("%s %s contains %s: %s", user, id, secret, rr.Body)
				}
			}
		}
		list, body := reader.list(user, "/api/v1/journal?entry_type=exec.command")
		if len(list) != len(ids) || strings.Contains(body, journalMark) || strings.Contains(body, "run-private") || strings.Contains(body, "jr-run-issue") {
			t.Errorf("%s lists %v: %s", user, list, body)
		}
		// A filter on what is left out must not tell it either.
		for _, filter := range []string{"trace_id=run-private", "run_id=run-private", "mission_id=jr-run-issue", "q=" + journalMark} {
			if got, _ := reader.list(user, "/api/v1/journal?entry_type=exec.command&"+filter); len(got) != 0 {
				t.Errorf("%s finds %v by %s", user, got, filter)
			}
		}
	}
	for _, user := range []string{"author", "manager", "admin", "test-user-id"} {
		if got, body := reader.list(user, "/api/v1/journal?entry_type=exec.command&run_id=run-private"); len(got) != len(ids) || !strings.Contains(body, journalMark) {
			t.Errorf("%s reads %v", user, got)
		}
	}
}

// Other entries about the same run name the chat, measure what was written there
// or repeat an error. They stay, without it.
func TestOtherEntriesDoNotNameAClosedChat(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	inRefs := map[string]any{"chat_id": "private"}
	for kind, e := range map[string][2]map[string]any{
		"chat.user_message":      {{"chat_id": "private", "length_chars": 731}, inRefs},
		"run.started":            {{"chat_id": "private", "assigned_by_chat": "private", "trigger_type": "ASSIGNMENT"}, {}},
		"run.session_init":       {{"model": "m"}, inRefs},
		"run.mcp_environment":    {{"reason": journalMark}, inRefs},
		"agent.status_change":    {{"current_chat_id": "private"}, {}},
		"pipeline.run.queued":    {{"routine_chat_id": "private"}, {}},
		"conversation.compacted": {{"session_id": "private", "overflow_messages": 3}, {}},
		"work.accepted":          {{"session_id": "private"}, {}},
		"llm.call":               {{"audit_ref": map[string]any{"chat_id": "private", "run_id": "r"}}, {}},
		"agent.error":            {{"chat_id": "private", "error": journalMark, "reason": journalMark}, {}},
	} {
		summary := "fact"
		if journal.EntryType(kind) == journal.EntryAgentError {
			summary = "could not start: " + journalMark
		}
		m.entry(kind, kind, "", summary, e[0], e[1])
		m.exec(`UPDATE journal_entries SET ts=? WHERE id=?`, otherEntryTime, kind)
		for user, reads := range map[string]bool{"member": false, "viewer": false, "participant": false, "author": true, "manager": true} {
			rr := reader.get(user, kind)
			if rr.Code != http.StatusOK {
				t.Errorf("%s lost %s: %d", user, kind, rr.Code)
				continue
			}
			body := entryWithoutTimestamp(t, rr.Body.Bytes(), otherEntryTime)
			told := strings.Contains(body, `"private"`) || strings.Contains(body, journalMark) || strings.Contains(body, "731")
			// The chat of a presence change is not a source, so only those who
			// read everything get it.
			if len(e[1]) == 0 && e[0]["chat_id"] == nil && e[0]["routine_chat_id"] == nil && user == "author" {
				reads = false
			}
			if kind == "chat.user_message" {
				var entry struct {
					Payload map[string]json.RawMessage `json:"payload"`
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &entry); err != nil {
					t.Fatal(err)
				}
				length, present := entry.Payload["length_chars"]
				if present != reads || (reads && string(length) != "731") {
					t.Errorf("%s %s: length_chars=%s, want visible=%t", user, kind, length, reads)
				}
			}
			if told != reads {
				t.Errorf("%s %s: names the chat %t, want %t: %s", user, kind, told, reads, body)
			}
		}
	}
}
