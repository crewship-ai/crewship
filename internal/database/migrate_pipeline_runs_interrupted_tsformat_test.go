package database

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"testing"
)

// Migration 20261211090401 rewrites pipeline_runs.ended_at and updated_at
// written in SQLite's datetime('now','subsec') space form into the fixed-width
// tsformat the rest of the table uses. Values already in tsformat, and NULL
// end times, are left alone, and a second run changes nothing.
func TestMigrateRewritesPipelineRunSpaceFormTimestamps(t *testing.T) {
	db := migrateChainSetup(t)
	execMigrationFixture(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws_rt', 'WS', 'ws-rt')`)
	execMigrationFixture(t, db, `INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash)
		VALUES ('pl_rt', 'ws_rt', 'rt', 'rt', '1.0', '{}', 'h')`)
	const fixed = "2026-12-10T07:00:00.000000000Z"
	seed := func(id string, ended sql.NullString, updated string) {
		execMigrationFixture(t, db, `INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, started_at, ended_at, created_at, updated_at)
			VALUES (?, 'ws_rt', 'pl_rt', 'rt', 'interrupted', ?, ?, ?, ?)`, id, fixed, ended, fixed, updated)
	}
	seed("run_subsec", sql.NullString{String: "2026-12-10 08:00:00.123", Valid: true}, "2026-12-10 08:00:00.123")
	seed("run_second", sql.NullString{String: "2026-12-10 08:00:01", Valid: true}, "2026-12-10 08:00:01")
	seed("run_fixed", sql.NullString{String: fixed, Valid: true}, fixed)
	seed("run_open", sql.NullString{}, "2026-12-10 08:00:02.500")

	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	for i := 0; i < 2; i++ {
		if _, err := db.Exec(`DELETE FROM _migrations WHERE version = 20261211090401`); err != nil {
			t.Fatalf("clear migration marker: %v", err)
		}
		if err := Migrate(context.Background(), db.DB, silent); err != nil {
			t.Fatalf("re-Migrate %d: %v", i, err)
		}
	}

	for _, tc := range []struct {
		id, ended, updated string
	}{
		{"run_subsec", "2026-12-10T08:00:00.123000000Z", "2026-12-10T08:00:00.123000000Z"},
		{"run_second", "2026-12-10T08:00:01.000000000Z", "2026-12-10T08:00:01.000000000Z"},
		{"run_fixed", fixed, fixed},
		{"run_open", "", "2026-12-10T08:00:02.500000000Z"},
	} {
		var ended sql.NullString
		var updated string
		if err := db.QueryRow(`SELECT ended_at, updated_at FROM pipeline_runs WHERE id = ?`, tc.id).Scan(&ended, &updated); err != nil {
			t.Fatal(err)
		}
		if ended.String != tc.ended || ended.Valid != (tc.ended != "") || updated != tc.updated {
			t.Errorf("%s: ended_at = %v, updated_at = %q, want %q, %q", tc.id, ended, updated, tc.ended, tc.updated)
		}
	}
}
