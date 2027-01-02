package journal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Entries of 0.1.0-rc.5 repeat what was searched for and what the behavior monitor
// said. Neither says whose words they are, so every reader gets the facts. A
// message of a hook the workspace set up itself is shown as before.
func TestEntriesThatQuoteSomebodyAreReadWithoutTheWords(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	for name, tc := range map[string]struct {
		entry Entry
		kept  []string
		words bool
	}{
		"search": {Entry{Type: EntryMemorySearched, Summary: "memory search returned 3 hit(s)", Payload: map[string]any{"query": "zebra", "scope": "crew", "hit_count": 3, "hit_chunk_ids": []string{"c1"}}},
			[]string{"scope", "hit_count", "hit_chunk_ids"}, false},
		"search now": {Entry{Type: EntryMemorySearched, Summary: "memory search returned 2 hit(s)", Payload: map[string]any{"query_key": "k1", "scope": "crew", "hit_count": 2}},
			[]string{"query_key", "scope", "hit_count"}, false},
		"monitor": {Entry{Type: EntryHookBlocked, Summary: "behavior monitor blocked next tool call (sampled)", Payload: map[string]any{"tool": "Bash", "message": "zebra", "source": "behaviorhook_sampled", "hook_id": "h1"}},
			[]string{"tool", "source", "hook_id"}, false},
		"monitor named as a shell hook": {Entry{Type: EntryHookBlocked, Summary: "behavior monitor blocked next tool call (sampled)", Payload: map[string]any{"message": "zebra", "source": "behaviorhook_sampled", "handler_kind": "shell"}},
			[]string{"source"}, false},
		"hook of an agent": {Entry{Type: EntryHookBlocked, Summary: "hook h2 blocked pre_tool_call", Payload: map[string]any{"handler_kind": "subagent", "message": "zebra", "hook_id": "h2"}},
			[]string{"handler_kind", "hook_id"}, false},
		"hook of an unknown kind": {Entry{Type: EntryHookBlocked, Summary: "hook h3 blocked pre_tool_call", Payload: map[string]any{"message": "zebra", "hook_id": "h3"}},
			[]string{"hook_id"}, false},
		"own script": {Entry{Type: EntryHookBlocked, Summary: "hook h4 blocked pre_tool_call", Payload: map[string]any{"handler_kind": "shell", "message": "zebra", "hook_id": "h4"}},
			[]string{"handler_kind", "message", "hook_id"}, true},
		"own address": {Entry{Type: EntryHookBlocked, Summary: "hook h5 blocked pre_tool_call", Payload: map[string]any{"handler_kind": "http", "message": "zebra", "hook_id": "h5"}},
			[]string{"handler_kind", "message", "hook_id"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := tc.entry
			e.WorkspaceID, e.ActorType = "ws_test", ActorSystem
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
			live, err := json.Marshal(SerializeEntry(e))
			if err != nil {
				t.Fatal(err)
			}
			for where, got := range map[string]Entry{"list": listed[0], "detail": *one} {
				raw, _ := json.Marshal(got)
				if got.Summary != e.Summary || strings.Contains(string(raw), "zebra") != tc.words {
					t.Errorf("%s: %s", where, raw)
				}
				for _, field := range tc.kept {
					if got.Payload[field] == nil {
						t.Errorf("%s lost %s: %s", where, field, raw)
					}
				}
			}
			if strings.Contains(string(live), "zebra") != tc.words || !strings.Contains(string(live), e.Summary) {
				t.Errorf("live: %s", live)
			}
			for words, want := range map[string]bool{"zebra": tc.words, e.Summary: true} {
				rows, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{e.Type}, FTSQuery: words})
				found := false
				for _, row := range rows {
					found = found || row.ID == id
				}
				if err != nil || found != want {
					t.Errorf("search %q finds it=%v %v, want %v", words, found, err, want)
				}
			}
			if stored() != before {
				t.Error("reading changed the stored entry")
			}
		})
	}
}

// Entries of earlier versions quote the setup command, its output and the end of
// the build log. No reader gets them and no search finds them.
func TestSetupEntriesAreReadWithoutTheCommandAndItsOutput(t *testing.T) {
	db := openTestDBWithFTS(t)
	defer db.Close()
	w := NewWriter(db, quietLogger(), WriterOptions{})
	defer w.Close()
	const raw = `postCreateCommand "setup --key zebra" exited with code 1: zebra`
	for kind, summary := range map[EntryType][2]string{
		EntryProvisioningFailed:      {"provisioning failed for crew c1: " + raw, "provisioning failed for crew c1"},
		EntryProvisioningBuildFailed: {"provision build_failed (failed)", "provision build_failed (failed)"},
		EntryProvisioningStep:        {"provision failed (failed)", "provision failed (failed)"},
	} {
		payload := map[string]any{"error": raw, "crew_id": "c1", "step": 4}
		if kind != EntryProvisioningStep {
			payload["detail"] = "#8 zebra"
		}
		id, err := w.EmitSync(t.Context(), Entry{WorkspaceID: "ws_test", CrewID: "c1", Type: kind, ActorType: ActorOrchestrator, Summary: summary[0], Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		all, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{kind}})
		if err != nil || len(all) != 1 {
			t.Fatalf("%s: %v %v", kind, all, err)
		}
		if again := ReadableEntry(all[0]); again.Summary != all[0].Summary || again.Payload["error"] != all[0].Payload["error"] {
			t.Errorf("%s: read twice it differs: %+v", kind, again)
		}
		shown, _ := json.Marshal(all[0])
		if strings.Contains(string(shown), "zebra") || all[0].Summary != summary[1] || all[0].Payload["error"] != setupfail.Text(raw) || all[0].Payload["crew_id"] != "c1" {
			t.Errorf("%s: %s", kind, shown)
		}
		found, _, err := List(t.Context(), db, Query{WorkspaceID: "ws_test", Types: []EntryType{kind}, FTSQuery: "zebra"})
		if err != nil || len(found) != 0 {
			t.Errorf("%s: a search finds the text: %v %v", kind, found, err)
		}
		var stored string
		if err := db.QueryRow(`SELECT payload FROM journal_entries WHERE id=?`, id).Scan(&stored); err != nil || !strings.Contains(stored, "zebra") {
			t.Errorf("%s: the stored entry changed: %s %v", kind, stored, err)
		}
	}
}
