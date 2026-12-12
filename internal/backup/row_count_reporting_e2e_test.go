package backup_test

// Regression coverage for the #2255 code-review fixes on top of #2009's
// restore-side row-count reporting. All three defects fixed here fire on
// perfectly healthy, ordinary restores while printing text that asserts
// the bundle is corrupt or that rows were dropped by a collision — see
// runner_restore.go and completeness.go for the fixes.
//
// TestRestoreBackup_ForkedRestoreDoesNotFalselyReportRowCountMismatch pins
// defect (1): a --as-workspace fork's own bookkeeping (a re-signed journal
// chain notice, a restoring-admin membership row) must not read as the
// bundle disagreeing with its own manifest.
//
// TestRestoreBackup_DesignedNoOpsNotReportedAsShortfalls pins defect (2):
// a table whose shortfall is the DESIGNED outcome of INSERT OR IGNORE
// (bundled skills reseeded on every boot, a user ReconcileUsersByEmail
// deliberately aligned onto a matching target row) must not be reported
// as a completeness problem.
//
// Both use the real CreateBackup -> RestoreBackup pipeline specifically
// because the gap that let the original defects through was that the
// branch's own tests built manifests with newValidManifest(), which
// carries no TableRowCounts at all — the comparison short-circuits on an
// empty map and never runs. CreateBackup always populates TableRowCounts
// from the real dump, so these tests cannot repeat that gap.

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

// TestRestoreBackup_ForkedRestoreDoesNotFalselyReportRowCountMismatch is
// the reproduction for defect (1). u_admin is seeded as a user (see
// seedWorkspace) but deliberately NOT made a member of the workspace, so
// ensureRestoringUserMembership has a row to append; seedJournalChain
// gives rechainForkedJournal a chain to re-sign. Both mutations run on
// extracted.DBDump AFTER payload extraction but were, before the fix,
// folded into the very count payloadMismatches compared against the
// manifest — so every forked restore of an intact bundle reported
// workspace_members and journal_entries as not matching their own
// manifest.
func TestRestoreBackup_ForkedRestoreDoesNotFalselyReportRowCountMismatch(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)
	seedJournalChain(t, source, workspaceID, 3)

	const passphrase = "row-count-fork-pass-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   t.TempDir(),
		Actor:       actor,
		Passphrase:  passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	// Precondition: the manifest actually recorded a baseline that says
	// what this test needs it to say — u_admin absent from
	// workspace_members going in. If this drifts, the rest of the test
	// proves nothing.
	if n, ok := created.Manifest.Contents.TableRowCounts["workspace_members"]; !ok || n != 0 {
		t.Fatalf("test setup: manifest recorded workspace_members=%d (present=%v), want 0 — "+
			"u_admin must not already be a member of the seeded workspace", n, ok)
	}

	res, err := backup.RestoreBackup(ctx, source, backup.RestoreOptions{
		Path:        created.Path,
		Passphrase:  passphrase,
		Actor:       actor,
		AsWorkspace: "e2e-ws-fork-rowcount",
	})
	if err != nil {
		t.Fatalf("RestoreBackup --as-workspace: %v", err)
	}
	if res.RestoredWorkspaceID == "" || res.RestoredWorkspaceID == workspaceID {
		t.Fatalf("--as-workspace did not fork a new workspace id (got %q)", res.RestoredWorkspaceID)
	}

	if got := memberRows(t, source, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND user_id='u_admin' AND role='ADMIN'`, res.RestoredWorkspaceID); got != 1 {
		t.Fatalf("restoring admin memberships = %d, want 1", got)
	}
	if got := backup.ClassifyRestore(res, nil); got != backup.RestoreResultOK || len(res.RowsInsertedShortfalls) != 0 {
		t.Errorf("healthy fork classified %s, gaps %+v", got, res.RowsInsertedShortfalls)
	}
	if len(res.PayloadRowCountMismatches) != 0 {
		t.Errorf("PayloadRowCountMismatches = %+v, want none — a forked restore's own bookkeeping "+
			"(the restoring-admin membership row, the journal re-sign notice) must not be read back as "+
			"the bundle disagreeing with its own manifest", res.PayloadRowCountMismatches)
	}
}

func TestRestoreBackup_ForkAddedAdminCannotHideLostMembership(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('other','other@example.test')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('original',?,'other','MEMBER')`, ws); err != nil {
		t.Fatal(err)
	}
	created := memberBackup(t, db, ws)
	if n := created.Manifest.Contents.TableRowCounts["workspace_members"]; n != 1 {
		t.Fatalf("source memberships = %d, want 1", n)
	}

	// Lose only the original row. The generated admin still lands.
	if _, err := db.Exec(`CREATE TRIGGER skip_original BEFORE INSERT ON workspace_members
		WHEN NEW.user_id='other' BEGIN SELECT RAISE(IGNORE); END`); err != nil {
		t.Fatal(err)
	}
	res := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, AsWorkspace: "lost-member-fork"})
	if got := memberRows(t, db, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND user_id='u_admin'`, res.RestoredWorkspaceID); got != 1 {
		t.Fatalf("admin memberships = %d", got)
	}
	if got := memberRows(t, db, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND user_id='other'`, res.RestoredWorkspaceID); got != 0 {
		t.Fatalf("lost membership unexpectedly present")
	}
	want := backup.TableRowCountMismatch{Table: "workspace_members", Recorded: 2, Actual: 1}
	gaps := res.RowsInsertedShortfalls
	if got := backup.ClassifyRestore(res, nil); got != backup.RestoreResultPartial || len(gaps) != 1 || gaps[0] != want || len(res.PayloadRowCountMismatches) != 0 {
		t.Fatalf("classification %s, gaps %+v, payload %+v, want partial with %+v only", got, gaps, res.PayloadRowCountMismatches, want)
	}
}

func TestRestoreBackup_ForkRemovedAdminStaysOut(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	created := memberBackup(t, db, ws)
	removeMember(t, db, ws, "u_admin", created.Manifest.CreatedAt.Add(time.Second))
	res := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, AsWorkspace: "removed-admin-fork"})
	if passesWorkspaceGate(t, db, res.RestoredWorkspaceID, "u_admin") || res.RevokedRowsKept["workspace_members"] != 1 {
		t.Fatalf("expected the removal fence to suppress the admin membership, kept %+v", res.RevokedRowsKept)
	}
	if len(res.RowsInsertedShortfalls) != 0 {
		t.Fatalf("unexpected gaps %+v", res.RowsInsertedShortfalls)
	}
}

func TestRestoreBackup_ForkReconciledMemberCountsOnce(t *testing.T) {
	source := openMigratedDB(t)
	ws := seedWorkspace(t, source)
	if _, err := source.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('original',?,'u_admin','MEMBER')`, ws); err != nil {
		t.Fatal(err)
	}
	created := memberBackup(t, source, ws)
	target := openMigratedDB(t)
	if _, err := target.Exec(`INSERT INTO users(id,email) VALUES('target','admin@e2e.test')`); err != nil {
		t.Fatal(err)
	}
	actor := memberRemovalActor
	actor.UserID = "target"
	res, err := backup.RestoreBackup(t.Context(), target, backup.RestoreOptions{
		Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: actor, AsWorkspace: "aligned-member-fork",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := memberRows(t, target, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND user_id='target' AND role='MEMBER'`, res.RestoredWorkspaceID); got != 1 {
		t.Fatalf("original memberships preserved = %d, want 1", got)
	}
	if got := backup.ClassifyRestore(res, nil); got != backup.RestoreResultOK || len(res.RowsInsertedShortfalls) != 0 {
		t.Fatalf("aligned fork classified %s, gaps %+v", got, res.RowsInsertedShortfalls)
	}
}

// TestRestoreBackup_DesignedNoOpsNotReportedAsShortfalls is the
// reproduction for defect (2): restore into a separate, already-
// bootstrapped instance that shares the bundle admin's email — the
// canonical disaster-recovery scenario. Two tables land short of what
// the manifest recorded, both by design:
//
//   - skills: skill_coding_01 / skill_research_01 are bundled skills the
//     target already seeded (same stable IDs) before the restore ever
//     ran; INSERT OR IGNORE correctly no-ops against them.
//   - users: the target already has an account under admin@e2e.test
//     (a different id) — ReconcileUsersByEmail aligns the bundle's user
//     row onto it before the insert pass, so that insert no-ops too.
func TestRestoreBackup_DesignedNoOpsNotReportedAsShortfalls(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)

	const passphrase = "designed-noop-pass-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   t.TempDir(),
		Actor:       actor,
		Passphrase:  passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	// Precondition: the bundle actually carries both designed-no-op
	// shapes this test exists to check — 2 bundled skills + 1 custom
	// skill, and exactly the one seeded user.
	if n := created.Manifest.Contents.TableRowCounts["skills"]; n != 3 {
		t.Fatalf("test setup: expected 3 skills in the bundle (2 bundled + 1 custom), got %d", n)
	}
	if n := created.Manifest.Contents.TableRowCounts["users"]; n != 1 {
		t.Fatalf("test setup: expected exactly 1 user (u_admin) in the bundle, got %d", n)
	}

	// A separate, freshly-bootstrapped instance: bundled skills already
	// seeded (same stable IDs as the source, via openMigratedDB), and an
	// admin account that happens to share the bundle admin's email under
	// a DIFFERENT id.
	target := openMigratedDB(t)
	if _, err := target.ExecContext(ctx,
		`INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`,
		"u_target_admin", "admin@e2e.test", "Target Admin"); err != nil {
		t.Fatalf("seed target admin: %v", err)
	}

	res, err := backup.RestoreBackup(ctx, target, backup.RestoreOptions{
		Path:       created.Path,
		Passphrase: passphrase,
		Actor:      actor,
	})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}

	for _, m := range res.RowsInsertedShortfalls {
		switch m.Table {
		case "skills":
			t.Errorf("RowsInsertedShortfalls flags %q (recorded %d, actual %d) — bundled skills are "+
				"reseeded with stable IDs on every instance boot; INSERT OR IGNORE no-opping against "+
				"them is the expected outcome of every restore, not a completeness problem",
				m.Table, m.Recorded, m.Actual)
		case "users":
			t.Errorf("RowsInsertedShortfalls flags %q (recorded %d, actual %d) — ReconcileUsersByEmail "+
				"deliberately aligned this bundle user onto the target's matching-email row before the "+
				"insert pass; the no-op is the intended outcome of that alignment, not a shortfall",
				m.Table, m.Recorded, m.Actual)
		}
	}

	// The fix must not silence a genuine reason to look — only the two
	// designed-no-op shapes above. The custom skill and the crew_members
	// row that now points at the reconciled user id must still land.
	var customSkillCount int
	if err := target.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM skills WHERE id = 'sk_custom_e2e'`).Scan(&customSkillCount); err != nil {
		t.Fatalf("count custom skill: %v", err)
	}
	if customSkillCount != 1 {
		t.Errorf("custom skill did not land, got count=%d", customSkillCount)
	}
	var crewMemberCount int
	if err := target.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM crew_members WHERE crew_id = 'c_alpha' AND user_id = 'u_target_admin'`).Scan(&crewMemberCount); err != nil {
		t.Fatalf("count crew_members: %v", err)
	}
	if crewMemberCount != 1 {
		t.Errorf("crew_members row did not land with the reconciled user id, got count=%d", crewMemberCount)
	}
}

// A chat carries its author into the workspace bundle. Forking on the same
// server reuses the author without changing its ID or inserting another user.
func TestRestoreBackup_ForkExistingChatAuthor(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users(id,email,full_name) VALUES('u','author@example.test','Author');
		INSERT INTO workspaces(id,name,slug) VALUES('w','Original','original');
		INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','w','u','OWNER');
		INSERT INTO crews(id,workspace_id,name,slug) VALUES('c','w','Fixture','fixture');
		INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a','c','w','Reader','reader','IDLE');
		INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch','a','w','u','Chat','ACTIVE');
	`); err != nil {
		t.Fatal(err)
	}
	actor := backup.Actor{UserID: "u", Email: "author@example.test", Role: "ADMIN"}
	const pass = "synthetic-restore-chat"
	bundle, err := backup.CreateBackup(ctx, db, backup.CreateOptions{
		Actor: actor, Scope: backup.ScopeWorkspace, WorkspaceID: "w", OutputDir: t.TempDir(), Passphrase: pass,
	})
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Manifest.Contents.TableRowCounts["users"] != 1 {
		t.Fatal("expected one author in the bundle")
	}
	res, err := backup.RestoreBackup(ctx, db, backup.RestoreOptions{
		Actor: actor, Path: bundle.Path, Passphrase: pass, AsWorkspace: "chat-fork",
	})
	if err != nil {
		t.Fatal(err)
	}
	if backup.ClassifyRestore(res, nil) != backup.RestoreResultOK {
		t.Fatalf("unexpected partial restore: shortfalls=%v gaps=%d", res.RowsInsertedShortfalls, len(res.Incomplete))
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chats JOIN users ON users.id=chats.created_by
		WHERE chats.workspace_id=? AND chats.id!='ch' AND users.id='u' AND users.email='author@example.test'`, res.RestoredWorkspaceID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("restored author count=%d err=%v", n, err)
	}

	// An ID collision without an email match is still an unexplained loss.
	if _, err := db.ExecContext(ctx, `UPDATE users SET email='other@example.test' WHERE id='u'`); err != nil {
		t.Fatal(err)
	}
	res, err = backup.RestoreBackup(ctx, db, backup.RestoreOptions{
		Actor: actor, Path: bundle.Path, Passphrase: pass, AsWorkspace: "chat-conflict",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := backup.TableRowCountMismatch{Table: "users", Recorded: 1, Actual: 0}
	if backup.ClassifyRestore(res, nil) != backup.RestoreResultPartial || len(res.RowsInsertedShortfalls) != 1 || res.RowsInsertedShortfalls[0] != want {
		t.Fatalf("expected a users shortfall, got %v", res.RowsInsertedShortfalls)
	}
}

// The source viewer and the restoring admin get the same target ID after
// email reconciliation. The local removal must suppress both membership
// rows without hiding a missing owner or reporting a spurious shortfall.
func TestRestoreBackup_ForkReconciledRemovedMemberStaysOut(t *testing.T) {
	source := openMigratedDB(t)
	ws := seedRemovableMember(t, source)
	created := memberBackup(t, source, ws)
	if n := created.Manifest.Contents.TableRowCounts["workspace_members"]; n != 2 {
		t.Fatalf("source memberships = %d, want owner and viewer", n)
	}
	target := openMigratedDB(t)
	if _, err := target.Exec(`INSERT INTO users(id,email) VALUES('target','gone@test.invalid')`); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,'Local','local')`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('local',?,'target','VIEWER')`, ws); err != nil {
		t.Fatal(err)
	}
	removeMember(t, target, ws, "target", created.Manifest.CreatedAt.Add(time.Second))
	res, err := backup.RestoreBackup(t.Context(), target, backup.RestoreOptions{
		Path: created.Path, Passphrase: memberRemovalPassphrase, AsWorkspace: "removed-remapped-fork",
		Actor: backup.Actor{UserID: "target", Email: "gone@test.invalid", Role: "ADMIN"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fork := res.RestoredWorkspaceID
	if fork == "" || fork == ws {
		t.Fatal("expected a new workspace")
	}
	if memberRows(t, target, `SELECT count(*) FROM users WHERE id='u_gone'`) != 0 ||
		memberRows(t, target, `SELECT count(*) FROM workspace_member_removals WHERE workspace_id=? AND user_id='target'`, ws) != 1 {
		t.Fatal("expected the existing target identity and its removal record")
	}
	if passesWorkspaceGate(t, target, ws, "target") || passesWorkspaceGate(t, target, fork, "target") ||
		memberRows(t, target, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND user_id='u_admin' AND role='OWNER'`, fork) != 1 ||
		memberRows(t, target, `SELECT count(*) FROM workspace_members WHERE workspace_id=?`, fork) != 1 {
		t.Fatal("only the original owner should have access to the fork")
	}
	if memberRows(t, target, `SELECT count(*) FROM crew_members WHERE user_id IN ('u_gone','target')`) != 0 ||
		memberRows(t, target, `SELECT count(*) FROM access_grants`) != 0 {
		t.Fatal("removed crew membership or grant restored")
	}
	for table, want := range map[string]int{"workspace_members": 2, "crew_members": 1, "access_grants": 1} {
		if got := res.RevokedRowsKept[table]; got != want {
			t.Fatalf("kept %s = %d, want %d", table, got, want)
		}
	}
	if got := backup.ClassifyRestore(res, nil); got != backup.RestoreResultOK || len(res.RowsInsertedShortfalls) != 0 || len(res.PayloadRowCountMismatches) != 0 {
		t.Fatalf("classification %s, gaps %+v, payload %+v", got, res.RowsInsertedShortfalls, res.PayloadRowCountMismatches)
	}
}
