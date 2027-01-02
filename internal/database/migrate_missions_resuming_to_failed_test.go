package database

import (
	"io"
	"log/slog"
	"testing"
)

// missions_resuming_to_failed: Resume used to leave a mission in RESUMING
// when the server stopped between its two commits, and no route accepts that
// status. The migration puts such missions back to FAILED and leaves every
// other status alone.
func TestMigrate_MissionsResumingToFailed(t *testing.T) {
	db := migrationBoundaryDB(t, `PRAGMA foreign_keys=ON`)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := ensureMigrationsTable(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var before, rest []migration
	for _, m := range migrations {
		if m.version < 20261211090100 {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
	}
	if len(rest) == 0 || rest[0].name != "missions_resuming_to_failed" {
		t.Fatalf("missions_resuming_to_failed is not the next migration after the boundary: %+v", rest)
	}
	if err := applyRegistry(t.Context(), db, before, logger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws', 'WS', 'ws')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c', 'ws', 'C', 'c')`,
		`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES ('a', 'c', 'ws', 'A', 'a')`,
		`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status) VALUES ('stuck', 'ws', 'c', 'a', 't1', 'Stuck', 'RESUMING')`,
		`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status) VALUES ('running', 'ws', 'c', 'a', 't2', 'Running', 'IN_PROGRESS')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := applyRegistry(t.Context(), db, rest, logger); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"stuck": "FAILED", "running": "IN_PROGRESS"} {
		var got string
		if err := db.QueryRow(`SELECT status FROM missions WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("mission %s status = %q, want %q", id, got, want)
		}
	}
}
