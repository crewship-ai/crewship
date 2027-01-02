package backup_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

const memberRemovalPassphrase = "synthetic-member-removal-passphrase"

var memberRemovalActor = backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}

// seedRemovableMember adds the owner and a restricted VIEWER "u_gone" to the
// seeded workspace, with a crew membership and a grant hanging off the
// member row.
func seedRemovableMember(t *testing.T, db *sql.DB) string {
	t.Helper()
	ws := seedWorkspace(t, db)
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('u_gone','gone@test.invalid')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('wm_owner','ws_e2e_1','u_admin','OWNER','trusted'),('wm_gone','ws_e2e_1','u_gone','VIEWER','restricted')`,
		`INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm_gone','c_alpha','u_gone')`,
		`INSERT INTO access_grants(id,member_id,resource_kind,crew_id,operation,created_by,created_at) VALUES('ag_gone','wm_gone','crew','c_alpha','view','u_admin','original')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return ws
}

// removeMember does what the API's removal does to the rows: the member row
// (its grants cascade), the crew rows in the workspace, and the ledger entry.
func removeMember(t *testing.T, db *sql.DB, ws, user string, at time.Time) {
	t.Helper()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?`, []any{ws, user}},
		{`DELETE FROM crew_members WHERE user_id=? AND crew_id IN (SELECT id FROM crews WHERE workspace_id=?)`, []any{user, ws}},
		{`INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by) VALUES(?,?,?,'u_admin')
		  ON CONFLICT(workspace_id,user_id) DO UPDATE SET removed_at=excluded.removed_at`, []any{ws, user, at.UTC().Format("2006-01-02T15:04:05.000000000Z")}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func memberBackup(t *testing.T, db *sql.DB, ws string) *backup.CreateResult {
	t.Helper()
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: memberRemovalActor, Passphrase: memberRemovalPassphrase})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

// restoreMembers runs a restore; a plain restore into the instance that made
// the bundle may land nothing at all, which is not a failure here.
func restoreMembers(t *testing.T, db *sql.DB, opts backup.RestoreOptions) *backup.RestoreResult {
	t.Helper()
	opts.Passphrase = memberRemovalPassphrase
	opts.Actor = memberRemovalActor
	result, err := backup.RestoreConfirmed(t.Context(), db, opts)
	if err != nil && !errors.Is(err, backup.ErrNoOpRestore) {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("restore returned no result")
	}
	return result
}

// passesWorkspaceGate is the membership lookup RequireWorkspace makes.
func passesWorkspaceGate(t *testing.T, db *sql.DB, ws, user string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM workspace_members wm JOIN workspaces w ON w.id=wm.workspace_id WHERE wm.user_id=? AND w.id=? AND w.deleted_at IS NULL)`, user, ws).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func memberRows(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertMemberKeptOut checks the removed member stayed out. landed says every
// other bundle row was expected to land (a replace or a fork), so the kept
// rows must not read as a shortfall either; a plain restore into the
// instance that made the bundle collides on everything else.
func assertMemberKeptOut(t *testing.T, db *sql.DB, ws string, result *backup.RestoreResult, landed bool) {
	t.Helper()
	if passesWorkspaceGate(t, db, ws, "u_gone") {
		t.Fatal("a member removed after the backup is a member again")
	}
	if n := memberRows(t, db, `SELECT count(*) FROM crew_members cm JOIN crews c ON c.id=cm.crew_id WHERE c.workspace_id=? AND cm.user_id='u_gone'`, ws); n != 0 {
		t.Fatalf("removed member is back in %d crew(s)", n)
	}
	if n := memberRows(t, db, `SELECT count(*) FROM access_grants g JOIN workspace_members m ON m.id=g.member_id WHERE m.workspace_id=?`, ws); n != 0 {
		t.Fatalf("%d grant(s) of the removed member came back", n)
	}
	for _, table := range []string{"workspace_members", "crew_members", "access_grants"} {
		if result.RevokedRowsKept[table] != 1 {
			t.Fatalf("RevokedRowsKept[%s] = %d, want 1 (%v)", table, result.RevokedRowsKept[table], result.RevokedRowsKept)
		}
	}
	for _, s := range result.RowsInsertedShortfalls {
		if landed && (s.Table == "workspace_members" || s.Table == "crew_members" || s.Table == "access_grants") {
			t.Fatalf("a kept removal reads as a shortfall: %+v", s)
		}
	}
	if !passesWorkspaceGate(t, db, ws, "u_admin") {
		t.Fatal("the owner lost the workspace")
	}
}

func TestMemberRemovedAfterBackup_PlainRestoreKeepsThemOut(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedRemovableMember(t, db)
	created := memberBackup(t, db, ws)
	removeMember(t, db, ws, "u_gone", created.Manifest.CreatedAt.Add(time.Second))

	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	assertMemberKeptOut(t, db, ws, result, false)
}

func TestMemberRemovedAfterBackup_ReplaceKeepsThemOutAndTheLedger(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedRemovableMember(t, db)
	created := memberBackup(t, db, ws)
	removeMember(t, db, ws, "u_gone", created.Manifest.CreatedAt.Add(time.Second))

	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, Replace: true})
	assertMemberKeptOut(t, db, ws, result, true)
	if n := memberRows(t, db, `SELECT count(*) FROM workspace_member_removals WHERE workspace_id=? AND user_id='u_gone'`, ws); n != 1 {
		t.Fatalf("--replace wiped the removal ledger (%d rows)", n)
	}
	// A second replace still meets it.
	again := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, Replace: true})
	assertMemberKeptOut(t, db, ws, again, true)
}

func TestMemberRemovedAfterBackup_ForkKeepsThemOut(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedRemovableMember(t, db)
	created := memberBackup(t, db, ws)
	removeMember(t, db, ws, "u_gone", created.Manifest.CreatedAt.Add(time.Second))

	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, AsWorkspace: "members-fork"})
	if result.RestoredWorkspaceID == "" || result.RestoredWorkspaceID == ws {
		t.Fatalf("workspace was not forked: %q", result.RestoredWorkspaceID)
	}
	assertMemberKeptOut(t, db, result.RestoredWorkspaceID, result, true)
	if passesWorkspaceGate(t, db, ws, "u_gone") {
		t.Fatal("the fork put the removed member back into the source")
	}
}

func TestMemberReaddedAfterRemoval_LedgerClearedAndCurrentRowKept(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedRemovableMember(t, db)
	// Without the grant: a merge restore of a grant whose member row was
	// replaced under a new id is a separate, older gap (its member row is
	// ignored on the user's unique key and the grant has no parent).
	if _, err := db.Exec(`DELETE FROM access_grants WHERE id='ag_gone'`); err != nil {
		t.Fatal(err)
	}
	created := memberBackup(t, db, ws)
	removeMember(t, db, ws, "u_gone", created.Manifest.CreatedAt.Add(time.Second))
	if _, err := db.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm_back',?,'u_gone','MEMBER')`, ws); err != nil {
		t.Fatal(err)
	}
	if n := memberRows(t, db, `SELECT count(*) FROM workspace_member_removals WHERE workspace_id=? AND user_id='u_gone'`, ws); n != 0 {
		t.Fatal("joining again did not clear the removal")
	}

	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	if result.RevokedRowsKept["workspace_members"] != 0 {
		t.Fatalf("a re-added member was counted as removed: %v", result.RevokedRowsKept)
	}
	var id, role string
	if err := db.QueryRow(`SELECT id, role FROM workspace_members WHERE workspace_id=? AND user_id='u_gone'`, ws).Scan(&id, &role); err != nil {
		t.Fatal(err)
	}
	if id != "wm_back" || role != "MEMBER" {
		t.Fatalf("restore changed the current membership: %s/%s", id, role)
	}
}

func TestMemberRemovedBeforeBackup_BundleHasNoRow(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedRemovableMember(t, db)
	removeMember(t, db, ws, "u_gone", time.Now().Add(-time.Hour))
	created := memberBackup(t, db, ws)

	dump, err := backup.DumpWorkspace(t.Context(), db, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range dump.Tables["workspace_members"] {
		if row["user_id"] == "u_gone" {
			t.Fatal("a bundle made after the removal carries the member")
		}
	}
	if _, carried := dump.Tables["workspace_member_removals"]; carried {
		t.Fatal("a bundle carries the target's removal ledger")
	}

	for _, opts := range []backup.RestoreOptions{{Path: created.Path}, {Path: created.Path, Replace: true}} {
		result := restoreMembers(t, db, opts)
		if passesWorkspaceGate(t, db, ws, "u_gone") {
			t.Fatal("the removed member came back")
		}
		if result.RevokedRowsKept["workspace_members"] != 0 {
			t.Fatalf("nothing to keep out, yet counted: %v", result.RevokedRowsKept)
		}
	}
	if n := memberRows(t, db, `SELECT count(*) FROM workspace_member_removals WHERE workspace_id=? AND user_id='u_gone'`, ws); n != 1 {
		t.Fatalf("the removal ledger did not survive (%d rows)", n)
	}
}

// Another installation never saw the removal. It lets nobody in by itself
// either: the bundle's people wait for an approval there.
func TestMemberRemoval_OtherInstallationLetsNobodyIn(t *testing.T) {
	source := openMigratedDB(t)
	ws := seedRemovableMember(t, source)
	created := memberBackup(t, source, ws)
	removeMember(t, source, ws, "u_gone", created.Manifest.CreatedAt.Add(time.Second))

	target := openMigratedDB(t)
	result := restoreMembers(t, target, backup.RestoreOptions{Path: created.Path})
	if passesWorkspaceGate(t, target, ws, "u_gone") || !passesWorkspaceGate(t, target, ws, "u_admin") {
		t.Fatal("want only whoever restored it in the workspace")
	}
	if len(result.RevokedRowsKept) != 0 || result.RightsNotRestored["workspace_members"] != 2 {
		t.Fatalf("removed here %v, not restored %v", result.RevokedRowsKept, result.RightsNotRestored)
	}
}

// The bundle's created_at comes from the clock of the machine that made it.
// When that clock runs ahead, a removal made after the backup is recorded
// with an earlier time than the manifest claims. The local removal record
// still decides, in every restore mode, and it survives the restore.
func TestMemberRemovedAfterBackup_SourceClockAheadStillKeepsThemOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(path string) backup.RestoreOptions
	}{
		{"plain", func(p string) backup.RestoreOptions { return backup.RestoreOptions{Path: p} }},
		{"replace", func(p string) backup.RestoreOptions { return backup.RestoreOptions{Path: p, Replace: true} }},
		{"fork", func(p string) backup.RestoreOptions {
			return backup.RestoreOptions{Path: p, AsWorkspace: "members-skew-fork"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedDB(t)
			ws := seedRemovableMember(t, db)
			created := memberBackup(t, db, ws)
			// Ten minutes before the manifest's time: the source clock ran ahead.
			removeMember(t, db, ws, "u_gone", created.Manifest.CreatedAt.Add(-10*time.Minute))

			result := restoreMembers(t, db, tc.opts(created.Path))
			target := ws
			if tc.name == "fork" {
				target = result.RestoredWorkspaceID
				if target == "" || target == ws {
					t.Fatalf("workspace was not forked: %q", target)
				}
				if passesWorkspaceGate(t, db, ws, "u_gone") {
					t.Fatal("the fork put the removed member back into the source")
				}
			}
			assertMemberKeptOut(t, db, target, result, tc.name != "plain")
			if n := memberRows(t, db, `SELECT count(*) FROM workspace_member_removals WHERE workspace_id=? AND user_id='u_gone'`, ws); n != 1 {
				t.Fatalf("the removal record did not survive the restore (%d rows)", n)
			}
		})
	}
}
