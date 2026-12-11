package database

import "testing"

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
