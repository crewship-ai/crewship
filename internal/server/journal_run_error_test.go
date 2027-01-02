package server

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Everybody in the workspace hears that a run failed. Why goes along only when
// the run provably is not from a person's chat.
func TestJournalBridgeLeavesOutTheErrorOfAPrivateRun(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`,
		`INSERT INTO users(id,email) VALUES('u','u@example.com')`,
		`INSERT INTO agents(id,workspace_id,name,slug) VALUES('a','w','A','a')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES('person','w','a','u','private','UI'),('nightly','w','a',NULL,'private','CRON')`,
		`INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,payload,trace_id) VALUES
		 ('s1','w','a','run.started','sidecar','run','{"chat_id":"person"}','private-run'),
		 ('s2','w','a','run.started','sidecar','run','{"chat_id":"nightly"}','nightly-run'),
		 ('s3','w','a','run.started','sidecar','run','{}','chatless-run')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	broadcaster := newFakeBroadcaster()
	bridge := newJournalWSBridgeProjected(broadcaster, nil, func(e journal.Entry) (journal.Entry, bool) { return broadcastEntry(t.Context(), db.DB, e) })
	want := map[string]bool{"private-run": false, "nightly-run": true, "chatless-run": false, "unknown-run": false}
	var entries []journal.Entry
	for run := range want {
		entries = append(entries, journal.Entry{ID: run, WorkspaceID: "w", AgentID: "a", Type: journal.EntryRunFailed, TraceID: run, Payload: map[string]any{"exit_code": 1, "error_message": "why"}})
	}
	bridge.observe(entries)
	broadcaster.waitForCalls(t, len(want))
	for _, call := range broadcaster.snapshot() {
		frame := call.payload.(map[string]any)
		payload := frame["payload"].(map[string]any)
		run := frame["id"].(string)
		if _, told := payload["error_message"]; told != want[run] || payload["exit_code"] != 1 {
			t.Errorf("%s: %v", run, payload)
		}
	}
	for _, e := range entries {
		if e.Payload["error_message"] != "why" {
			t.Error("the committed entry was changed")
		}
	}
}
