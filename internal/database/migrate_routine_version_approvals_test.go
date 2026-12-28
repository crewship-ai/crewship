package database

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

const migrationVersionRoutineVersionApprovals = 20261225021448

const routineVersionApprovalRows = `SELECT COALESCE(group_concat(pipeline_id||' '||version||' '||definition_hash||' '||author_crew_id||' '||decision||' '||COALESCE(approved_by,'nobody'), ', '), '')
	FROM (SELECT * FROM routine_version_approvals ORDER BY pipeline_id)`

// Only the version that is live at the upgrade gets a row, and it names no
// person. Older versions, proposals and deleted routines get none.
func TestMigrate_RoutineVersionApprovals_KeepsOnlyTheLiveVersion(t *testing.T) {
	t.Parallel()
	db, err := Open("file:" + filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	if err := applyMigrationsUpTo(ctx, db.DB, migrationVersionRoutineVersionApprovals-1, logger); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`PRAGMA foreign_keys = OFF`)
	for _, p := range [][]any{{"p_live", "active", nil}, {"p_gone", "active", "2026-01-01T00:00:00Z"}, {"p_off", "disabled", nil}, {"p_wait", "proposed", nil}} {
		exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, head_version, status, deleted_at, authored_via, author_crew_id)
			VALUES (?1, 'ws', ?1, ?1, '1', '{}', 'h2', 2, ?2, ?3, 'user_api', 'crew')`, p...)
	}
	// From before a repeated content moved head_version: the live content is
	// version 1, or none of the versions kept.
	for _, p := range []string{"p_repeated", "p_unkept"} {
		live := map[string]string{"p_repeated": "h1", "p_unkept": "h9"}[p]
		exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, head_version, status, authored_via, author_crew_id)
			VALUES (?1, 'ws', ?1, ?1, '1', '{}', ?2, 2, 'active', 'user_api', 'crew')`, p, live)
		for v, hash := range map[int]string{1: "h1", 2: "h2"} {
			exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id) VALUES (?1||?2, ?1, ?2, '{}', ?3, 'user', 'u')`, p, v, hash)
		}
	}
	// The live content is kept under two authorities.
	for p, live := range map[string]string{"p_twice_a": "legacy-trusted:v1", "p_twice_b": strings.Repeat("b", 64)} {
		exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, head_version, status, authored_via, author_crew_id, publication_authority_fingerprint)
			VALUES (?1, 'ws', ?1, ?1, '1', '{}', 'h1', 2, 'active', 'user_api', 'crew', ?2)`, p, live)
		for v, authority := range map[int]string{1: "legacy-trusted:v1", 2: strings.Repeat("b", 64)} {
			exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id, authority_fingerprint) VALUES (?1||?2, ?1, ?2, '{}', 'h1', 'user', 'u', ?3)`, p, v, authority)
		}
	}
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	var got string
	if err := db.QueryRow(routineVersionApprovalRows).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "p_live 2 h2 crew before_approvals nobody, p_repeated 1 h1 crew before_approvals nobody, p_twice_a 1 h1 crew before_approvals nobody, p_twice_b 2 h1 crew before_approvals nobody, p_unkept 2 h9 crew before_approvals nobody"; got != want {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

// A bundle from before the table gets the same row for each routine it
// inserted, in the restored workspace only, and a second run adds nothing.
func TestRestoreReplay_RoutineVersionApprovals(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, "s"+ws[3:])
		f.exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, head_version, status, authored_via)
			VALUES (?1, ?2, 'r', 'r', '1', '{}', 'h', 3, 'active', 'user_api')`, "p_"+ws, ws)
	}
	for range 2 {
		f.replay(migrationVersionRoutineVersionApprovals, "ws_a")
		if n := f.count(`SELECT COUNT(*) FROM routine_version_approvals WHERE pipeline_id='p_ws_a' AND version=3 AND decision='before_approvals'`); n != 1 {
			t.Errorf("restored: %d rows", n)
		}
		if n := f.count(`SELECT COUNT(*) FROM routine_version_approvals`); n != 1 {
			t.Errorf("all: %d rows", n)
		}
	}
}
