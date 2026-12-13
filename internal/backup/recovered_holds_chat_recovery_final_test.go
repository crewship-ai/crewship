package backup

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The queue hold a restored instance boots with counts chat messages queued
// behind a run and messages kept until a model credential appears: both
// stay put until the hold is resumed.
func TestRecoveredHolds_CountsQueuedChatMessages(t *testing.T) {
	ctx := context.Background()
	db := testutil.MigratedSQLDB(t)
	const ts = "2026-12-01T00:00:00Z"
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES ('u1','u1@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('c1','ws','Crew','crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('a1','ws','c1','Agent','agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('ch1','ws','a1','u1','CHAT','UI')`,
		`INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,state,created_at,updated_at) VALUES ('q1','ch1','u1','next','1','paused','` + ts + `','` + ts + `')`,
		`INSERT INTO chat_credential_waits(chat_id,message_id,user_id,agent_id,state,created_at,updated_at) VALUES ('ch1','m1','u1','a1','waiting','` + ts + `','` + ts + `')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	var found bool
	for _, h := range recoveredHolds(ctx, db) {
		if h.Key != quiesce.HoldQueue {
			continue
		}
		found = true
		if h.Count != 2 || !strings.Contains(h.Detail, "2 queued chat message(s)") {
			t.Errorf("queue hold does not count the chat messages: %+v", h)
		}
	}
	if !found {
		t.Fatal("no queue hold")
	}
}
