package chataudience

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// The host notes every command of an agent without a kind. The fact is open, what
// was run and in which chat follows the chat. The entry of a script holds its
// filled-in inputs and follows the run as a whole, and so does one that cannot be
// told from a script.
func TestCommandEntryIsAFactAndAScriptEntryIsNot(t *testing.T) {
	db := testutil.MigratedDB(t)
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA foreign_keys=OFF`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('private','w','a','author','private')`,
		`INSERT INTO chats(id,workspace_id,agent_id,visibility,origin) VALUES('nightly','w','a','private','CRON')`,
		`INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,payload,refs) VALUES
			('command','w','exec.command','agent','a runs cli','{"cmd":["cli"],"phase":"start"}','{"chat_id":"private"}'),
			('sourceless','w','exec.command','agent','a runs cli','{"cmd":["cli"],"phase":"end"}','{}'),
			('nightly','w','exec.command','agent','a runs cli','{"cmd":["cli"],"phase":"start"}','{"chat_id":"nightly"}'),
			('broken','w','exec.command','agent','a runs cli','{"cmd":','{"chat_id":"private"}'),
			('script','w','exec.command','system','script step','{"kind":"script","run_id":"gone","command":"run it"}','{}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	for id, want := range map[string][2]bool{ // seen at all, without its text
		"command": {true, true}, "sourceless": {true, true}, "nightly": {true, false}, "broken": {false, true}, "script": {false, true},
	} {
		var got [2]bool
		if err := db.QueryRow(`SELECT COALESCE(`+JournalTextReadSQL+`,0),COALESCE(`+JournalTextWithheldSQL+`,1) FROM journal_entries WHERE id=?`,
			append(append(JournalTextReadArgs("outsider"), JournalTextWithheldArgs("outsider")...), id)...).Scan(&got[0], &got[1]); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: seen and withheld %v, want %v", id, got, want)
		}
	}
	entry, text, err := JournalText{WorkspaceID: "w", EntryType: "exec.command", Payload: map[string]any{"phase": "start"}, Refs: map[string]any{"chat_id": "private"}}.IsOpen(t.Context(), db)
	if err != nil || !entry || text {
		t.Errorf("live command entry: open %v, text %v, %v", entry, text, err)
	}
}
