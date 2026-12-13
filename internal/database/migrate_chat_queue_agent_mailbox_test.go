package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// The mailbox migration lands on a database that already has queued chat
// messages: existing rows keep their state and content, read as "waits for its
// own run" (agent_id ”) with no sender id, and the new unique index on
// (chat_id, client_message_id) holds for later rows without touching them.
func TestChatQueueAgentMailboxMigrationKeepsExistingRows(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "mailbox-upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const mailbox = 20261210232205
	if err := applyMigrationsUpTo(ctx, db.DB, mailbox-1, logger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('mb-user','mb@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('mb-ws','MB','mb')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('mb-crew','mb-ws','MB','mb')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('mb-agent','mb-ws','mb-crew','MB','mb')`,
		`INSERT INTO chats(id,workspace_id,agent_id) VALUES('mb-chat','mb-ws','mb-agent')`,
		`INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,state,created_at,updated_at,authority)
		 VALUES('q1','mb-chat','mb-user','first',1,'queued','2026-12-10T10:00:00.000Z','2026-12-10T10:00:00.000Z','{}'),
		       ('q2','mb-chat','mb-user','second',2,'paused','2026-12-10T10:00:01.000Z','2026-12-10T10:00:01.000Z',''),
		       ('q3','mb-chat','mb-user','third',3,'starting','2026-12-10T10:00:02.000Z','2026-12-10T10:00:02.000Z','')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed legacy queue: %v\n%s", err, q)
		}
	}

	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatalf("upgrade over existing queue rows: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, content, state, agent_id, client_message_id IS NULL, authority FROM chat_queued_messages ORDER BY position`)
	if err != nil {
		t.Fatal(err)
	}
	type got struct {
		id, content, state, agent string
		noClientID                bool
		authority                 string
	}
	var all []got
	for rows.Next() {
		var g got
		if err := rows.Scan(&g.id, &g.content, &g.state, &g.agent, &g.noClientID, &g.authority); err != nil {
			t.Fatal(err)
		}
		all = append(all, g)
	}
	rows.Close()
	want := []got{
		{"q1", "first", "queued", "", true, "{}"},
		{"q2", "second", "paused", "", true, ""},
		{"q3", "third", "starting", "", true, ""},
	}
	if len(all) != len(want) {
		t.Fatalf("rows after upgrade = %+v", all)
	}
	for i := range want {
		if all[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, all[i], want[i])
		}
	}

	// Several rows without a sender id coexist (NULLs are distinct in the
	// partial unique index); a duplicate id in the same chat is refused, the
	// same id in another chat is not.
	if _, err := db.ExecContext(ctx, `INSERT INTO chats(id,workspace_id,agent_id) VALUES('mb-chat2','mb-ws','mb-agent')`); err != nil {
		t.Fatal(err)
	}
	insert := func(id, chat string, pos int, clientID any) error {
		_, err := db.ExecContext(ctx, `INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,created_at,updated_at,client_message_id)
			VALUES(?,?,'mb-user','x',?,'2026-12-11T00:00:00.000Z','2026-12-11T00:00:00.000Z',?)`, id, chat, pos, clientID)
		return err
	}
	if err := insert("n1", "mb-chat", 4, nil); err != nil {
		t.Fatalf("second NULL client id: %v", err)
	}
	if err := insert("c1", "mb-chat", 5, "cmid"); err != nil {
		t.Fatal(err)
	}
	if err := insert("c2", "mb-chat", 6, "cmid"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("duplicate client id in one chat: %v, want a UNIQUE violation", err)
	}
	if err := insert("c3", "mb-chat2", 1, "cmid"); err != nil {
		t.Fatalf("same client id in another chat: %v", err)
	}
	var newAgent string
	if err := db.QueryRowContext(ctx, `SELECT agent_id FROM chat_queued_messages WHERE id='c1'`).Scan(&newAgent); err != nil || newAgent != "" {
		t.Fatalf("default agent_id for a new row = %q %v", newAgent, err)
	}

	for _, index := range []string{"idx_chat_queued_messages_client_message", "idx_chat_queued_messages_agent_wait"} {
		var partial int
		if err := db.QueryRowContext(ctx, `SELECT partial FROM pragma_index_list('chat_queued_messages') WHERE name=?`, index).Scan(&partial); err != nil || partial != 1 {
			t.Errorf("index %s: partial=%d %v, want a partial index", index, partial, err)
		}
	}

	var queuedItem int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('chat_start_requests') WHERE name='queued_item_id'`).Scan(&queuedItem); err != nil || queuedItem != 1 {
		t.Fatalf("chat_start_requests.queued_item_id missing: %d %v", queuedItem, err)
	}
}
