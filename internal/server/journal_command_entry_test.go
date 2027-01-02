package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The live channel goes to the whole workspace, so a command and the chat it
// belongs to go there only as the summary the journal gives everybody.
func TestJournalBridgeSendsACommandAsASummary(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`,
		`INSERT INTO users(id,email) VALUES('u','u@example.com')`,
		`INSERT INTO agents(id,workspace_id,name,slug) VALUES('a','w','A','a')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin) VALUES('person','w','a','u','private','UI'),('nightly','w','a',NULL,'private','CRON')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	send := func(kind journal.EntryType, chat string, payload map[string]any) (string, bool) {
		e, open := broadcastEntry(t.Context(), db.DB, journal.Entry{ID: "e", WorkspaceID: "w", AgentID: "a", ActorID: "MARK", MissionID: "MARK", TraceID: "MARK", Type: kind,
			Severity: journal.SeverityError, Summary: "MARK", Payload: payload, Refs: map[string]any{"chat_id": chat}})
		raw, err := json.Marshal(journal.SerializeEntry(e))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), open
	}
	for _, phase := range []string{"start", "end"} {
		payload := map[string]any{"phase": phase, "cmd": []string{"MARK"}, "error": "MARK", "duration_ms": int64(3), "prompt": map[string]any{"chat_id": "person"}}
		if got, open := send(journal.EntryExecCommand, "person", payload); !open || strings.Contains(got, "MARK") || strings.Contains(got, "person") || !strings.Contains(got, `"duration_ms":3`) {
			t.Errorf("%s: %v %s", phase, open, got)
		}
		if got, open := send(journal.EntryExecCommand, "nightly", payload); !open || !strings.Contains(got, "MARK") {
			t.Errorf("%s of a shared chat: %v %s", phase, open, got)
		}
	}
	if _, open := send(journal.EntryExecCommand, "person", map[string]any{"kind": "script", "command": "MARK"}); open {
		t.Error("a script went to everybody")
	}
	if got, open := send("chat.user_message", "person", map[string]any{"chat_id": "person", "length_chars": 731}); !open || strings.Contains(got, "person") || strings.Contains(got, "731") {
		t.Errorf("message: %v %s", open, got)
	}
}
