package backup_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A database that ran the preview pilot keeps the pilot's ledger rows, and
// its bundles record them. A server that reached the same schema through the
// adopting migrations restores such a bundle; the restore checks say so too.
// A ledger the restore cannot read refuses the restore instead of skipping
// the schema gate and the scoped replays.
func TestRestore_PilotLedgerBundleIntoAdoptingTarget(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)
	for v, name := range map[int]string{20261027100940: "artifact_project_comments_pilot", 20261027101000: "artifact_project_run_consents_pilot"} {
		if _, err := source.ExecContext(ctx, `INSERT INTO _migrations (version, name) VALUES (?, ?)`, v, name); err != nil {
			t.Fatalf("record pilot v%d: %v", v, err)
		}
	}
	const passphrase = "pilot-ledger-restore-passphrase"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope: backup.ScopeWorkspace, WorkspaceID: workspaceID, OutputDir: t.TempDir(), Actor: actor, Passphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if !slices.Contains(created.Manifest.SchemaMigrationVersions, 20261027100940) {
		t.Fatalf("the manifest does not record the pilot version: %v", created.Manifest.SchemaMigrationVersions)
	}

	target := openMigratedDB(t)
	applied := backup.AppliedMigrationVersions(ctx, target)
	if slices.Contains(applied, 20261027100940) {
		t.Fatal("the target fixture ran the pilot")
	}
	checks := backup.EvaluateRestoreChecks(backup.RestoreCheckInput{Manifest: created.Manifest, Target: backup.TargetNewWorkspace, AsWorkspace: "fresh",
		TargetLedger: func() ([]int, error) { return applied, nil }})
	if !checks.Schema.OK {
		t.Fatalf("restore check refuses the pilot bundle: %+v", checks.Schema)
	}
	if _, err := backup.RestoreConfirmed(ctx, target, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor}); err != nil {
		t.Fatalf("RestoreBackup of a pilot bundle into an adopting target: %v", err)
	}

	broken := openMigratedDB(t)
	if _, err := broken.ExecContext(ctx, `ALTER TABLE _migrations RENAME COLUMN version TO version_unreadable`); err != nil {
		t.Fatal(err)
	}
	_, err = backup.RestoreConfirmed(ctx, broken, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor, DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "migration ledger") {
		t.Fatalf("restore with an unreadable ledger: err = %v, want a refusal naming the ledger", err)
	}
}
