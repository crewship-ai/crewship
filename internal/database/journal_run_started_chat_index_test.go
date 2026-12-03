package database

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

const insertRunStarted = `INSERT INTO journal_entries (id,workspace_id,trace_id,entry_type,actor_type,summary,payload)
	VALUES (?, 'ws',?,'run.started','sidecar','start', ?)`

// A run.started entry whose payload is not JSON must still be written. The
// first text of idx_journal_run_started_chat indexed json_extract(payload)
// for every run.started row, which turned such an insert into "malformed
// JSON". A database that applied that text is repaired by the follow-up
// migration, and the chat lookup still reads the index.
func TestJournalRunStartedChatIndex_MalformedPayloadIsWritten(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "run-started-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := MigrateBefore(ctx, db.DB, logger, "journal_run_started_chat_index_json_valid"); err != nil {
		t.Fatal(err)
	}

	// The earlier, unguarded index, as a database that applied it has it.
	for _, stmt := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`DROP INDEX IF EXISTS idx_journal_run_started_chat`,
		`CREATE INDEX idx_journal_run_started_chat ON journal_entries(json_extract(payload, '$.chat_id'), ts) WHERE entry_type = 'run.started'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(insertRunStarted, "bad-before", "bad-before", `{broken`); err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("the unguarded index should refuse a malformed payload with malformed JSON, got %v", err)
	}

	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatal(err)
	}
	for i, payload := range []string{`{broken`, `not json`, ``} {
		id := "bad-" + string(rune('a'+i))
		if _, err := db.Exec(insertRunStarted, id, id, payload); err != nil {
			t.Fatalf("insert with payload %q: %v", payload, err)
		}
	}
	if _, err := db.Exec(insertRunStarted, "good", "good", `{"chat_id":"chat-1"}`); err != nil {
		t.Fatal(err)
	}

	const lookup = `SELECT trace_id FROM journal_entries
		WHERE entry_type = 'run.started' AND json_valid(payload) AND json_extract(payload, '$.chat_id') = ? AND ts >= ?
		  AND trace_id IS NOT NULL
		ORDER BY ts DESC LIMIT 1`
	var got string
	if err := db.QueryRow(lookup, "chat-1", "2000-01-01T00:00:00.000Z").Scan(&got); err != nil || got != "good" {
		t.Fatalf("lookup = %q, %v", got, err)
	}
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+lookup, "chat-1", "2000-01-01T00:00:00.000Z")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, " | "), "idx_journal_run_started_chat") {
		t.Fatalf("lookup does not use the chat index: %v", plan)
	}
}

// An upgrade builds idx_journal_run_started_chat once: the first migration is
// a no-op and the second creates the guarded index.
func TestJournalRunStartedChatIndex_BuiltOnce(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "run-started-once.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := MigrateBefore(ctx, db.DB, logger, "journal_run_started_chat_index_json_valid"); err != nil {
		t.Fatal(err)
	}
	indexSQL := func() string {
		var sql string
		_ = db.QueryRow(`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND name = 'idx_journal_run_started_chat'`).Scan(&sql)
		return sql
	}
	if got := indexSQL(); got != "" {
		t.Fatalf("the first migration built the index: %s", got)
	}
	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatal(err)
	}
	if got := indexSQL(); !strings.Contains(got, "json_valid(payload)") || !strings.Contains(got, "json_extract(payload, '$.chat_id')") {
		t.Fatalf("final index = %q", got)
	}
}
