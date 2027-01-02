package database

import (
	"io"
	"log/slog"
	"testing"
)

// A restart with nothing to migrate must not run the full ANALYZE: it reads
// every index under the writer lock before the server serves, and
// sqlite_stat1 from the last migrating boot is still in place.
func TestMigrate_NoPendingMigrationsSkipsAnalyze(t *testing.T) {
	db := openMigratedTestDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws-analyze','Work','work-analyze')`); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	if _, err := db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM sqlite_stat1`); err != nil {
		t.Fatalf("clear stats: %v", err)
	}

	if err := Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_stat1`).Scan(&rows); err != nil {
		t.Fatalf("count stats: %v", err)
	}
	if rows != 0 {
		t.Fatalf("Migrate with no pending migrations rewrote sqlite_stat1 (%d rows): ANALYZE ran on a no-op boot", rows)
	}
}

// A boot that applied migrations but died (or failed) before ANALYZE
// finished leaves the analyze mark set. The next boot has nothing left to
// migrate, yet it must still run the owed ANALYZE and then clear the mark,
// or a new index stays without sqlite_stat1 rows indefinitely.
func TestMigrate_RetriesOwedAnalyzeWithNoPendingMigrations(t *testing.T) {
	db := openMigratedTestDB(t)
	var mark int64
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&mark); err != nil {
		t.Fatalf("read mark: %v", err)
	}
	if mark != 0 {
		t.Fatalf("analyze mark still set after a completed migrate: %d", mark)
	}
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws-analyze-owed','Work','work-analyze-owed')`); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM sqlite_stat1`); err != nil {
		t.Fatalf("clear stats: %v", err)
	}
	// The state an interrupted migrating boot leaves behind.
	if _, err := db.Exec(`PRAGMA user_version = 1095650394`); err != nil {
		t.Fatalf("set mark: %v", err)
	}

	if err := Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_stat1`).Scan(&rows); err != nil {
		t.Fatalf("count stats: %v", err)
	}
	if rows == 0 {
		t.Fatal("Migrate did not run the owed ANALYZE: sqlite_stat1 is still empty")
	}
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&mark); err != nil {
		t.Fatalf("read mark: %v", err)
	}
	if mark != 0 {
		t.Fatalf("analyze mark not cleared after a successful ANALYZE: %d", mark)
	}
}
