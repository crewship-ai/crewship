package journal

import (
	"encoding/json"
	"strings"
	"testing"
)

// That an approval ran out is a fact for the whole workspace. Why it was asked for
// is not, and earlier entries repeat it in their summary.
func TestAnExpiredApprovalIsReadWithoutItsReason(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	for stored, tc := range map[string]struct {
		payload map[string]any
		shown   string
	}{
		"approval timed out: zebra":             {map[string]any{"kind": "tool_call", "approval_id": "a1"}, "approval timed out: tool_call"},
		"approval timed out (sync gate): zebra": {map[string]any{"kind": "tool_call", "approval_id": "a2"}, "approval timed out: tool_call"},
		"approval timed out: zebra two":         {map[string]any{"approval_id": "a3"}, "approval timed out"},
		"approval timed out: tool_call":         {map[string]any{"kind": "tool_call", "approval_id": "a4"}, "approval timed out: tool_call"},
	} {
		id, err := w.EmitSync(t.Context(), Entry{WorkspaceID: "ws_test", Type: EntryApprovalTimeout, ActorType: ActorSystem, Summary: stored, Payload: tc.payload})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Get(t.Context(), db, "ws_test", id)
		if err != nil || got == nil || got.Summary != tc.shown || got.Payload["approval_id"] != tc.payload["approval_id"] {
			t.Errorf("%q is read as %+v %v", stored, got, err)
		}
		live, _ := json.Marshal(SerializeEntry(Entry{Type: EntryApprovalTimeout, Summary: stored, Payload: tc.payload}))
		if strings.Contains(string(live), "zebra") || !strings.Contains(string(live), tc.shown) {
			t.Errorf("%q goes out live as %s", stored, live)
		}
		raw, _ := json.Marshal(tc.payload)
		if line := KeeperSummary(string(EntryApprovalTimeout), stored, string(raw), "", "system"); line != tc.shown {
			t.Errorf("%q is logged as %q", stored, line)
		}
		var kept string
		if err := db.QueryRow(`SELECT summary FROM journal_entries WHERE id=?`, id).Scan(&kept); err != nil || kept != stored {
			t.Errorf("stored summary = %q %v", kept, err)
		}
	}
	for words, want := range map[string]int{"zebra": 0, "tool_call": 1} {
		found, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{EntryApprovalTimeout}, FTSQuery: words})
		if err != nil || len(found) != want {
			t.Errorf("search %q finds %d %v, want %d", words, len(found), err, want)
		}
	}
}
