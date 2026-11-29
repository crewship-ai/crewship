package conversation

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/logging"
)

func TestArtifactTurnCancellationAndRetryAfterReopen(t *testing.T) {
	root := t.TempDir()
	open := func() *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+filepath.Join(root, "transcript.db")+"?_pragma=foreign_keys(1)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open()
	if _, err := db.Exec(`
		CREATE TABLE chats(id TEXT PRIMARY KEY);
		INSERT INTO chats VALUES('chat');
		CREATE TABLE conversation_messages(id TEXT PRIMARY KEY,session_id TEXT,agent_id TEXT,role TEXT,content TEXT,tool_summary TEXT,ts TEXT,author_user_id TEXT,run_id TEXT,native_craft_instruction INTEGER);
		CREATE TABLE test_consent(message_id TEXT PRIMARY KEY REFERENCES conversation_messages(id));`); err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../database/migrations/20261129004830_conversation_artifact_turns.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(migration)); err != nil {
		t.Fatal(err)
	}
	newStore := func(db *sql.DB) *Store {
		store := NewStore(root, logging.New("error", "json", nil), WithDB(db))
		t.Cleanup(store.Close)
		return store
	}
	store := newStore(db)
	const chat = "chat"
	ctx := t.Context()
	now := time.Now().UTC()
	msg := Message{ID: "msg_word_retry", Role: RoleUser, Content: "Append", Timestamp: now}
	fingerprint := strings.Repeat("a", 64)
	record := func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO test_consent VALUES(?)", msg.ID)
		return err
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	err = store.AppendWithArtifactRefs(canceled, chat, msg, fingerprint, func(ctx context.Context, tx *sql.Tx) error {
		if err := record(ctx, tx); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if err == nil || canceled.Err() == nil {
		t.Fatalf("cancel at the commit boundary failed: %v", err)
	}
	store.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	store = newStore(db)
	if got, err := store.ReadTranscript(ctx, chat); err != nil || len(got) != 0 {
		t.Fatalf("interrupted submission visible after reopening: %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "conversations", chat+".jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted submission created a transcript file: %v", err)
	}
	if err := store.AppendWithArtifactRefs(ctx, chat, msg, fingerprint, record); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, chat, Message{ID: "reply", Role: RoleAssistant, Timestamp: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	store = newStore(db)
	doNotRecord := func(context.Context, *sql.Tx) error {
		t.Fatal("accepted message rerecorded its consent")
		return nil
	}
	if err := store.AppendWithArtifactRefs(ctx, chat, msg, fingerprint, doNotRecord); !errors.Is(err, ErrArtifactTurnAccepted) {
		t.Fatalf("retry did not recover the previously accepted identity: %v", err)
	}
	if err := store.AppendWithArtifactRefs(ctx, chat, msg, strings.Repeat("b", 64), doNotRecord); !errors.Is(err, ErrArtifactTurnConflict) {
		t.Fatalf("changed input reused the accepted identity: %v", err)
	}
	if got, err := store.ReadTranscript(ctx, chat); err != nil || len(got) != 2 || got[0].ID != msg.ID || got[1].ID != "reply" {
		t.Fatalf("stored transcript: %+v, %v", got, err)
	}
	if got, err := store.Read(ctx, chat, 0, 1); err != nil || len(got) != 1 || got[0].ID != msg.ID {
		t.Fatalf("transcript head: %+v, %v", got, err)
	}
	if got, err := store.ReadTail(ctx, chat, 1); err != nil || len(got) != 1 || got[0].ID != "reply" {
		t.Fatalf("transcript tail: %+v, %v", got, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM test_consent WHERE message_id=?", msg.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("persisted consent count: %d, %v", count, err)
	}
}
