package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// The safe-retry migration lands on a database that already queued messages
// under client ids: existing rows stay, the queue's client id index becomes
// unique per chat AND sender (another person may use the same id), and the
// new acceptance record is unique per chat, sender and id and goes with its
// chat.
func TestChatSendAcceptancesMigration(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "acceptances-upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const acceptances = 20261211121942
	if err := applyMigrationsUpTo(ctx, db.DB, acceptances-1, logger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('sa-alice','a@example.test'),('sa-bob','b@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('sa-ws','SA','sa')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('sa-crew','sa-ws','SA','sa')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('sa-agent','sa-ws','sa-crew','SA','sa')`,
		`INSERT INTO chats(id,workspace_id,agent_id) VALUES('sa-chat','sa-ws','sa-agent'),('sa-chat2','sa-ws','sa-agent')`,
		`INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,created_at,updated_at,client_message_id)
		 VALUES('q1','sa-chat','sa-alice','first',1,'2026-12-11T10:00:00.000Z','2026-12-11T10:00:00.000Z','cm-1')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}

	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	var kept string
	if err := db.QueryRowContext(ctx, `SELECT client_message_id FROM chat_queued_messages WHERE id='q1'`).Scan(&kept); err != nil || kept != "cm-1" {
		t.Fatalf("existing queued row: %q %v", kept, err)
	}
	queue := func(id, user string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,created_at,updated_at,client_message_id)
			VALUES(?,'sa-chat',?,'x',9,'2026-12-11T10:00:01.000Z','2026-12-11T10:00:01.000Z','cm-1')`, id, user)
		return err
	}
	if err := queue("q2", "sa-bob"); err != nil {
		t.Fatalf("another sender's same id in the chat: %v", err)
	}
	if err := queue("q3", "sa-alice"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("the same sender's id twice in one chat: %v, want a UNIQUE violation", err)
	}

	accept := func(chat, user, id string) error {
		_, err := db.ExecContext(ctx, `INSERT INTO chat_send_acceptances(chat_id,user_id,client_message_id,state,message_id,created_at,updated_at)
			VALUES(?,?,?,'accepted','m','2026-12-11T10:00:00.000Z','2026-12-11T10:00:00.000Z')`, chat, user, id)
		return err
	}
	if err := accept("sa-chat", "sa-alice", "cm-1"); err != nil {
		t.Fatal(err)
	}
	if err := accept("sa-chat", "sa-alice", "cm-1"); err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("a second acceptance of one id: %v, want a UNIQUE violation", err)
	}
	for _, other := range [][2]string{{"sa-chat", "sa-bob"}, {"sa-chat2", "sa-alice"}} {
		if err := accept(other[0], other[1], "cm-1"); err != nil {
			t.Fatalf("same id for %v: %v", other, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chat_send_acceptances(chat_id,user_id,client_message_id,state,created_at,updated_at)
		VALUES('sa-chat','sa-alice','cm-bad','done','t','t')`); err == nil {
		t.Fatal("an unknown state was accepted")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM chats WHERE id='sa-chat2'`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_send_acceptances WHERE chat_id='sa-chat2'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("acceptances of a deleted chat: %d %v", n, err)
	}
}
