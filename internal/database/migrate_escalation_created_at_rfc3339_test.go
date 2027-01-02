package database

import (
	"io"
	"log/slog"
	"testing"
)

// escalation_created_at_rfc3339: confidence-gate auto-escalations stored
// created_at in SQLite's space form while every other escalation stores RFC
// 3339, so text comparisons dropped them from the standup window and sorted
// them wrong. The migration rewrites the space form to the same instant in RFC
// 3339, leaves other values alone, and changes nothing when run again.
func TestMigrate_EscalationCreatedAtRFC3339(t *testing.T) {
	const version = 20261211090200
	db := migrationBoundaryDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := ensureMigrationsTable(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var before, rest []migration
	var target *migration
	for i, m := range migrations {
		if m.version < version {
			before = append(before, m)
		} else {
			rest = append(rest, m)
		}
		if m.version == version {
			target = &migrations[i]
		}
	}
	if target == nil || target.name != "escalation_created_at_rfc3339" {
		t.Fatalf("migration %d missing: %+v", version, target)
	}
	if err := applyRegistry(t.Context(), db, before, logger); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO escalations (id, workspace_id, crew_id, chat_id, from_agent_id, reason, created_at) VALUES (?, 'ws', 'c', 'ch', 'a', 'r', ?)`
	for id, at := range map[string]string{
		"space":   "2026-12-10 09:00:00",
		"rfc":     "2026-12-10T08:00:00Z",
		"nanos":   "2026-12-10T08:00:00.123456789Z",
		"strange": "2026-12-10 09:00:00.5",
	} {
		if _, err := db.Exec(insert, id, at); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	if err := applyRegistry(t.Context(), db, rest, logger); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		for id, want := range map[string]string{
			"space":   "2026-12-10T09:00:00Z",
			"rfc":     "2026-12-10T08:00:00Z",
			"nanos":   "2026-12-10T08:00:00.123456789Z",
			"strange": "2026-12-10 09:00:00.5",
		} {
			var got string
			if err := db.QueryRow(`SELECT created_at FROM escalations WHERE id = ?`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("%s: created_at = %q, want %q", id, got, want)
			}
		}
	}
	check()
	// Idempotent: running the statement again changes nothing.
	if _, err := db.Exec(target.sql); err != nil {
		t.Fatal(err)
	}
	check()
	// The standup comparison now includes the converted row.
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM escalations WHERE id = 'space' AND created_at >= '2026-12-10T08:00:00Z'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("converted row in window = %d, %v", n, err)
	}
}
