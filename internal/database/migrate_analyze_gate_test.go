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
