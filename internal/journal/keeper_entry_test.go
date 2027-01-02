package journal

import (
	"encoding/json"
	"strings"
	"testing"
)

// keeperEntries are entries of the Keeper as 0.1.0-rc.5 and later versions wrote
// them. Every word of an agent, a model or a person holds "zebra".
var keeperEntries = []struct {
	name, want string
	searched   bool // the stored summary is the one that is shown
	entry      Entry
}{
	{"request", "Riley requested credential prod-ssh", true, Entry{Type: EntryKeeperRequest, Summary: "Riley requested credential prod-ssh",
		Payload: map[string]any{"request_id": "kr1", "credential_id": "c1", "credential_name": "prod-ssh", "security_level": 2, "task_id": "zebra", "intent": "zebra"}}},
	{"decision", "keeper DENY credential prod-ssh for Riley (risk 7)", true, Entry{Type: EntryKeeperDecision, Summary: "keeper DENY credential prod-ssh for Riley (risk 7)",
		Payload: map[string]any{"request_id": "kr1", "credential_id": "c1", "credential_name": "prod-ssh", "decision": "DENY", "risk_score": 7, "reason": "zebra"}}},
	{"command", "keeper ALLOW command with credential prod-ssh for Riley (risk 3)", true, Entry{Type: EntryKeeperDecision, Summary: "keeper ALLOW command with credential prod-ssh for Riley (risk 3)",
		Payload: map[string]any{"request_type": "execute", "credential_id": "c1", "credential_name": "prod-ssh", "decision": "ALLOW", "risk_score": 3, "exit_code": 0, "intent": "zebra", "command": "zebra", "reason": "zebra"}}},
	{"resolved with a note", "credential escalation resolved as ALLOW for agent a1", false, Entry{Type: EntryKeeperDecision, AgentID: "a1", Summary: "credential escalation resolved as ALLOW for agent a1: zebra",
		Payload: map[string]any{"decision": "ALLOW", "request_type": "access"}}},
	{"resolved", "credential escalation resolved as DENY for agent a1", true, Entry{Type: EntryKeeperDecision, AgentID: "a1", Summary: "credential escalation resolved as DENY for agent a1",
		Payload: map[string]any{"decision": "DENY", "request_type": "access"}}},
	{"sampled call", "behavior monitor sampled WARN on Bash", true, Entry{Type: EntryKeeperDecision, Summary: "behavior monitor sampled WARN on Bash",
		Payload: map[string]any{"tool": "Bash", "decision": "WARN", "risk_score": 5, "source": "behaviorhook_sampled", "reason": "zebra", "tool_args": "zebra"}}},
	{"sampled call of a named tool", "behavior monitor sampled WARN on a tool", false, Entry{Type: EntryKeeperDecision, Summary: "behavior monitor sampled WARN on mcp__zebra",
		Payload: map[string]any{"tool": "mcp__zebra", "decision": "WARN", "risk_score": 5}}},
	{"refused ask", "keeper denied a credential ask from riley", false, Entry{Type: EntryKeeperDecision, Summary: `keeper denied credential ask "zebra" from riley`,
		Payload: map[string]any{"decision": "deny", "credential_name": "zebra", "security_level": 1, "from_slug": "riley", "reason": "zebra"}}},
	{"replaced model", "governance model degraded to the default local judge", false, Entry{Type: EntryKeeperDecision, Summary: "governance model degraded to the default local judge: zebra",
		Payload: map[string]any{"rule": "gov_model_revoke_safety", "reason": "zebra"}}},
	{"setting", "keeper watchdog governance updated", true, Entry{Type: EntryKeeperDecision, ActorType: ActorUser, Summary: "keeper watchdog governance updated",
		Payload: map[string]any{"enabled": true, "deny_notify_min_risk": 5, "watch_spec": "zebra"}}},
	{"unknown decision", "The Keeper recorded a decision.", false, Entry{Type: EntryKeeperDecision, Summary: "zebra", Payload: map[string]any{"decision": "zebra", "note": "zebra"}}},
	{"unknown request", "An agent requested a credential.", false, Entry{Type: EntryKeeperRequest, Summary: "zebra requested credential prod-ssh, zebra",
		Payload: map[string]any{"credential_id": "c1", "credential_name": "prod-ssh"}}},
	{"no payload", "The Keeper recorded a decision.", false, Entry{Type: EntryKeeperDecision, Summary: "zebra"}},
}

func TestKeeperEntriesAreReadAsFacts(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	for _, tc := range keeperEntries {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.entry
			e.WorkspaceID = "ws_test"
			if e.ActorType == "" {
				e.ActorType = ActorKeeper
			}
			id, err := w.EmitSync(t.Context(), e)
			if err != nil {
				t.Fatal(err)
			}
			stored := func() (row string) {
				if err := db.QueryRow(`SELECT summary||payload||COALESCE(entry_hash,'') FROM journal_entries WHERE id=?`, id).Scan(&row); err != nil {
					t.Fatal(err)
				}
				return row
			}
			before := stored()
			listed, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{e.Type}, Limit: 1})
			if err != nil || len(listed) != 1 {
				t.Fatalf("list: %d %v", len(listed), err)
			}
			one, err := Get(t.Context(), db, "ws_test", id)
			if err != nil || one == nil {
				t.Fatal("get:", err)
			}
			read, err := Read(t.Context(), db, Query{WorkspaceID: "ws_test"}, id)
			if err != nil || read == nil {
				t.Fatal("read:", err)
			}
			live, err := json.Marshal(SerializeEntry(e))
			if err != nil {
				t.Fatal(err)
			}
			for where, got := range map[string]Entry{"list": listed[0], "detail": *one, "read": *read} {
				raw, _ := json.Marshal(got)
				if got.Summary != tc.want || strings.Contains(string(raw), "zebra") {
					t.Errorf("%s: %s", where, raw)
				}
				if d, ok := e.Payload["decision"].(string); ok && d != "zebra" && got.Payload["decision"] != d {
					t.Errorf("%s lost the decision: %v", where, got.Payload)
				}
			}
			if !strings.Contains(string(live), tc.want) || strings.Contains(string(live), "zebra") {
				t.Errorf("live: %s", live)
			}

			search := func(words string) int {
				q := Query{WorkspaceID: "ws_test", Types: []EntryType{e.Type}, FTSQuery: words}
				rows, _, err := List(t.Context(), db, q)
				n, countErr := Count(t.Context(), db, q)
				if err != nil || countErr != nil || int(n) != len(rows) {
					t.Fatalf("search %q: %d/%d %v %v", words, len(rows), n, err, countErr)
				}
				found := 0
				for _, row := range rows {
					if row.ID == id {
						found++
					}
				}
				return found
			}
			if search("zebra") != 0 {
				t.Error("a word that is not shown is found")
			}
			if got := search(tc.want) == 1; got != tc.searched {
				t.Errorf("found by what it shows=%v want %v", got, tc.searched)
			}
			if stored() != before {
				t.Error("reading changed the stored entry")
			}
		})
	}
}
