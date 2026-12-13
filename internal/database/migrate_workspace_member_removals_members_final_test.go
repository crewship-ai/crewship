package database

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

// The removal ledger ends when the person joins again by any path, forgets an
// erased user, and outlives a removing user without naming them.
func TestWorkspaceMemberRemovalsLedgerTriggers(t *testing.T) {
	db := openMigratedTestSQL(t)
	mustExec(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('rm-ws','R','rm-ws'),('rm-else','E','rm-else')`)
	for _, u := range []string{"back", "stays", "erased", "admin"} {
		mustExec(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, "rm-"+u, u+"@example.test")
	}
	mustExec(t, db, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES
	 ('rm-ws','rm-back','2026-12-01T00:00:00.000000000Z','rm-admin'),
	 ('rm-else','rm-back','2026-12-01T00:00:00.000000000Z','rm-admin'),
	 ('rm-ws','rm-stays','2026-12-01T00:00:00.000000000Z','rm-admin'),
	 ('rm-ws','rm-erased','2026-12-01T00:00:00.000000000Z','rm-admin')`)

	count := func(where string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM workspace_member_removals WHERE `+where, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('rm-m1','rm-ws','rm-back','MEMBER')`)
	if count(`workspace_id='rm-ws' AND user_id='rm-back'`) != 0 {
		t.Fatal("joining again did not clear the removal")
	}
	if count(`workspace_id='rm-else' AND user_id='rm-back'`) != 1 {
		t.Fatal("joining one workspace cleared a removal from another")
	}
	if count(`user_id='rm-stays'`) != 1 {
		t.Fatal("someone else's removal was cleared")
	}

	mustExec(t, db, `DELETE FROM users WHERE id='rm-erased'`)
	if count(`user_id='rm-erased'`) != 0 {
		t.Fatal("a deleted user's removals were kept")
	}
	mustExec(t, db, `DELETE FROM users WHERE id='rm-admin'`)
	if count(`user_id='rm-stays'`) != 1 {
		t.Fatal("deleting the remover ended the removal")
	}
	if count(`removed_by IS NOT NULL`) != 0 {
		t.Fatal("a deleted remover is still named")
	}
}

// Development databases ran this migration under its earlier number
// 20261211000117. Taking it again under the new number must neither fail nor
// lose the rows already recorded.
func TestWorkspaceMemberRemovalsMigrationRunsTwice(t *testing.T) {
	db := openMigratedTestSQL(t)
	mustExec(t, db, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES('ws','u','2026-12-01T00:00:00.000000000Z',NULL)`)
	body, err := migrationFS.ReadFile(migrationDir + "/20261213064500_workspace_member_removals.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, string(body))
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM workspace_member_removals`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after the second run = %d (err %v), want 1", n, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'workspace_member_removal%' OR name = 'idx_workspace_member_removals_user'`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("schema objects after the second run = %d (err %v), want table, index and two triggers", n, err)
	}
}

// A development database that recorded this migration as 20261211000117 must
// still start: the real Migrate accepts the superseded version, takes the
// migration again under its new number, and keeps the recorded removals.
func TestWorkspaceMemberRemovalsOldNumberMigratesForward(t *testing.T) {
	ctx := context.Background()
	db := openMigratedTestSQL(t)
	mustExec(t, db, `DELETE FROM _migrations WHERE version = 20261213064500`)
	mustExec(t, db, `INSERT INTO _migrations(version, name) VALUES(20261211000117, 'workspace_member_removals')`)
	mustExec(t, db, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES('ws','u','2026-12-01T00:00:00.000000000Z',NULL)`)
	if err := Migrate(ctx, db, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("Migrate with the old number in the ledger: %v", err)
	}
	var rows, applied int
	if err := db.QueryRow(`SELECT count(*) FROM workspace_member_removals`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("removals after migrate = %d (err %v), want 1", rows, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM _migrations WHERE version IN (20261211000117, 20261213064500)`).Scan(&applied); err != nil || applied != 2 {
		t.Fatalf("ledger rows for old and new number = %d (err %v), want 2", applied, err)
	}
	if gap := CompareBundleSchema([]int{20261211000117}, KnownMigrationVersions()); len(gap.Unknown) != 0 {
		t.Fatalf("a bundle carrying the old number reads as from a newer build: %+v", gap)
	}
}
