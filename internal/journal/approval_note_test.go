package journal

import (
	"encoding/json"
	"strings"
	"testing"
)

// What was decided and by whom is for the whole workspace. The note of the person
// who decided stays in the approvals list and in the stored entry.
func TestTheNoteOfADecisionIsNotInTheJournal(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	for _, kind := range []EntryType{EntryApprovalGranted, EntryApprovalDenied} {
		summary := "approval decided by boris"
		payload := map[string]any{"approval_id": "a1", "kind": "tool_call", "comment": "zebra"}
		id, err := w.EmitSync(t.Context(), Entry{WorkspaceID: "ws_test", Type: kind, ActorType: ActorUser, ActorID: "boris", Summary: summary, Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Get(t.Context(), db, "ws_test", id)
		if err != nil || got == nil {
			t.Fatal(got, err)
		}
		live, _ := json.Marshal(SerializeEntry(Entry{Type: kind, Summary: summary, Payload: payload}))
		read, _ := json.Marshal(got)
		for where, text := range map[string]string{"read": string(read), "live": string(live)} {
			if strings.Contains(text, "zebra") || !strings.Contains(text, summary) || !strings.Contains(text, "tool_call") {
				t.Errorf("%s, %s: %s", kind, where, text)
			}
		}
		for words, want := range map[string]int{"zebra": 0, "boris": 1} {
			found, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{kind}, FTSQuery: words})
			if err != nil || len(found) != want {
				t.Errorf("%s: search %q finds %d %v, want %d", kind, words, len(found), err, want)
			}
		}
		if payload["comment"] != "zebra" {
			t.Error("the given entry lost its note")
		}
		var kept string
		if err := db.QueryRow(`SELECT json_extract(payload,'$.comment') FROM journal_entries WHERE id=?`, id).Scan(&kept); err != nil || kept != "zebra" {
			t.Errorf("%s: stored note = %q %v", kind, kept, err)
		}
	}
}

// Why somebody called an approval off can repeat a chat like the reason it was
// asked for. The journal says that it was called off and by whom, about earlier
// entries too.
func TestTheReasonOfACancelledApprovalIsNotInTheJournal(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	for _, tc := range []struct{ stored, shown string }{
		{"approval cancelled: zebra", "approval cancelled"},
		{"approval cancelled by operator: zebra", "approval cancelled by operator"},
		{"approval cancelled by operator", "approval cancelled by operator"},
	} {
		payload := map[string]any{"approval_id": "a1", "reason": "zebra", "cancelled_by": "boris"}
		id, err := w.EmitSync(t.Context(), Entry{WorkspaceID: "ws_test", Type: EntryApprovalCancelled, ActorType: ActorUser, ActorID: "boris", Summary: tc.stored, Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Get(t.Context(), db, "ws_test", id)
		if err != nil || got == nil {
			t.Fatal(got, err)
		}
		live, _ := json.Marshal(SerializeEntry(Entry{Type: EntryApprovalCancelled, Summary: tc.stored, Payload: payload}))
		read, _ := json.Marshal(got)
		for where, text := range map[string]string{"read": string(read), "live": string(live)} {
			if strings.Contains(text, "zebra") || !strings.Contains(text, `"`+tc.shown+`"`) || !strings.Contains(text, "boris") {
				t.Errorf("%s: %s", where, text)
			}
		}
		if line := KeeperSummary(string(EntryApprovalCancelled), tc.stored, `{}`, "", "user"); line != tc.shown {
			t.Errorf("recalled as %q, want %q", line, tc.shown)
		}
		var kept string
		if err := db.QueryRow(`SELECT summary||'|'||json_extract(payload,'$.reason') FROM journal_entries WHERE id=?`, id).Scan(&kept); err != nil || kept != tc.stored+"|zebra" {
			t.Errorf("stored entry = %q %v", kept, err)
		}
	}
	// A search matches what the entry shows, so it finds only the summary without the reason.
	for words, want := range map[string]int{"zebra": 0, "operator": 1} {
		found, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{EntryApprovalCancelled}, FTSQuery: words})
		if err != nil || len(found) != want {
			t.Errorf("search %q finds %d %v, want %d", words, len(found), err, want)
		}
	}
}
