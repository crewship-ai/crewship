package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A copy that restore-snapshot refuses is no way back. The upgrade stops before
// its first migration, on every start, and offers no such copy.
func TestUpgradeStopsAtACopyThatCannotBeRestored(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.db.Close())
	hideFromIndex(t, r.path, "audit_logs")
	r.reopen()
	require.NoError(t, r.db.QueryRow(`SELECT count(*) FROM audit_logs`).Scan(new(int)), "the database can be read")
	for range 3 {
		err := r.protect()
		require.ErrorContains(t, err, "idx_audit")
		require.ErrorContains(t, err, "No migration was run")
		var damage *DamageError
		require.ErrorAs(t, err, &damage)
		require.Empty(t, r.snapshots())
		require.Equal(t, attemptPrepared, r.state())
		r.reopen()
	}
	left, err := filepath.Glob(r.path + ".*")
	require.NoError(t, err)
	require.Empty(t, left)
	require.Equal(t, rc5Version, upgradeInt(t, r.db.DB, `SELECT max(version) FROM _migrations`))
}

// An index with as many entries as its table, but an old value in one of them,
// passes quick_check. Only the full check compares the values.
func TestUpgradeStopsAtAnIndexWithAnOldValue(t *testing.T) {
	r := newAttemptRig(t)
	mustExec(t, r.db.DB, `INSERT INTO audit_logs(id,workspace_id,action,entity_type) VALUES('one','w1','before','x')`)
	var page, version int
	var text string
	require.NoError(t, r.db.QueryRow(`SELECT rootpage,sql FROM sqlite_master WHERE name='idx_audit_action'`).Scan(&page, &text))
	require.NoError(t, r.db.QueryRow(`PRAGMA schema_version`).Scan(&version))
	require.NoError(t, r.db.Close())
	execAt(t, r.path, fmt.Sprintf(`PRAGMA writable_schema=ON; DELETE FROM sqlite_master WHERE name='idx_audit_action'; PRAGMA schema_version=%d`, version+1))
	execAt(t, r.path, `UPDATE audit_logs SET action='after' WHERE id='one'`)
	execAt(t, r.path, fmt.Sprintf(`PRAGMA writable_schema=ON; INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('index','idx_audit_action','audit_logs',%d,'%s'); PRAGMA schema_version=%d`, page, text, version+2))
	r.reopen()
	var quick string
	require.NoError(t, r.db.QueryRow(`PRAGMA quick_check(1)`).Scan(&quick))
	require.Equal(t, "ok", quick)
	require.ErrorContains(t, r.protect(), "idx_audit_action")
	require.Empty(t, r.snapshots())
	require.Equal(t, attemptPrepared, r.state())
}

// A crash after the copy was published leaves it to the next start, also one
// made by a version that did not check it.
func TestUpgradeChecksThePublishedCopyBeforeItGoesOn(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.db.Close())
	hideFromIndex(t, r.path, "audit_logs")
	r.reopen()
	source, err := ledgerOf(t.Context(), r.db.DB)
	require.NoError(t, err)
	name, err := freeSnapshotName(r.path, source, declaredMigrations())
	require.NoError(t, err)
	a := upgradeAttempt{ID: newAttemptID(), State: attemptPrepared, Snapshot: name, Source: source, Target: declaredMigrations()}
	require.NoError(t, putAttempt(t.Context(), r.db.DB, a))
	first := filepath.Join(filepath.Dir(r.path), name)
	require.NoError(t, snapshotDatabase(t.Context(), r.db.DB, first))
	a.SHA256, err = fileDigest(first)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath(first), []byte(jsonText(a)), 0o600))

	require.ErrorContains(t, r.protect(), "idx_audit")
	last, err := lastAttempt(t.Context(), r.db.DB)
	require.NoError(t, err)
	require.Equal(t, a.ID, last.ID, "it stopped at this copy and did not begin another one")
	require.Equal(t, attemptPrepared, last.State)
	require.Len(t, r.snapshots(), 1, "the copy stays for whoever looks into the damage")
}

// The same holds for an upgrade that was interrupted later.
func TestInterruptedUpgradeChecksItsCopyBeforeItGoesOn(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	r.step(1)
	require.NoError(t, r.db.Close())
	first := r.snapshots()[0].Path
	hideFromIndex(t, first, "audit_logs")
	manifest, err := readManifest(first)
	require.NoError(t, err)
	manifest.SHA256, err = fileDigest(first)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath(first), []byte(jsonText(manifest)), 0o600))
	r.reopen()
	mustExec(t, r.db.DB, `UPDATE _upgrade_attempts SET sha256='`+manifest.SHA256+`'`)

	err = r.protect()
	require.ErrorContains(t, err, "idx_audit")
	require.NotContains(t, err.Error(), "No migration was run")
	require.NotContains(t, err.Error(), "SKIP_MIGRATION_BACKUP")
	require.Equal(t, attemptConverting, r.state())
}

// A check that was cut short proves nothing.
func TestUpgradeStopsWhenTheCopyCannotBeChecked(t *testing.T) {
	r := newAttemptRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	partial := filepath.Join(t.TempDir(), "copy.db")
	require.NoError(t, snapshotDatabase(t.Context(), r.db.DB, partial))
	require.NoError(t, wholeCopy(t.Context(), partial))
	require.ErrorIs(t, wholeCopy(ctx, partial), context.Canceled)
}
