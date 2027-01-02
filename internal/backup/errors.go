package backup

import "errors"

// Typed errors for the backup package. Callers should use errors.Is /
// errors.As to match; error strings are informational and may change.
var (
	// ErrFormatTooOld is returned when a bundle's FormatVersion is below
	// MinSupportedFormatVersion — older than this reader reads directly.
	// It is not a dead end: `crewship backup convert` writes a readable
	// copy. Restore, verify and inspect wrap it in a ConvertRequiredError
	// that names the exact command for the bundle at hand.
	ErrFormatTooOld = errors.New("backup: bundle format is older than this reader reads directly; convert it with `crewship backup convert --bundle <file> --out <new-file>`")

	// ErrFormatTooNew is returned when a bundle's FormatVersion is above
	// FormatVersion. The caller should advise the user to upgrade Crewship.
	// Readers return it as a *FormatTooNewError, which names the written
	// and the supported versions; errors.Is(err, ErrFormatTooNew) holds.
	ErrFormatTooNew = errors.New("backup: bundle format version too new for this reader")

	// ErrInvalidManifest is returned when MANIFEST.json is missing a
	// required field or contains invalid values.
	ErrInvalidManifest = errors.New("backup: invalid manifest")

	// ErrInvalidChecksum is returned when the payload SHA-256 recorded
	// in the manifest does not match the actual bytes on disk.
	ErrInvalidChecksum = errors.New("backup: payload checksum mismatch")

	// ErrLockHeld is returned by AcquireWorkspaceLock when another
	// backup is already in progress for the same workspace.
	ErrLockHeld = errors.New("backup: another backup is already in progress for this workspace")

	// ErrLockExpired is returned when a held lock's TTL has passed and
	// it was reclaimed by another caller.
	ErrLockExpired = errors.New("backup: lock expired before release")

	// ErrDecryption is returned when AGE decryption fails (wrong
	// passphrase or corrupted payload).
	ErrDecryption = errors.New("backup: decryption failed; wrong passphrase or corrupted bundle")

	// ErrInvalidScope is returned when the scope string is neither
	// "crew", "workspace", nor "instance".
	ErrInvalidScope = errors.New("backup: invalid scope")

	// ErrRestoreNameTaken is returned when a restore under a new name
	// (--as-workspace, --as-crew) names a workspace slug this server
	// already holds, live or deleted: workspaces.slug stays UNIQUE after a
	// soft delete.
	ErrRestoreNameTaken = errors.New("backup: restore name taken")

	// ErrIncompatibleTarget is returned on restore when the bundle's
	// compatible_targets list disallows the current target (e.g. a
	// crew bundle being restored into a different Crewship instance).
	ErrIncompatibleTarget = errors.New("backup: bundle not compatible with this target instance")

	// ErrAdminRequired is returned by RequireAdmin when the caller's
	// workspace role is not OWNER or ADMIN. Callers (CLI, HTTP
	// handlers) check via errors.Is so status-code mapping does not
	// depend on error-message substrings.
	ErrAdminRequired = errors.New("backup: admin role required")

	// ErrAgentRunning is returned by the agent-idle guard when a crew
	// in the target scope has an agent with status=running or busy.
	// The caller typically maps to HTTP 409.
	ErrAgentRunning = errors.New("backup: agent is running")

	// ErrSchemaTooOld is returned on restore when the target database
	// has not applied every migration the bundle was produced with.
	// Maps to HTTP 400 — the operator must upgrade Crewship.
	ErrSchemaTooOld = errors.New("backup: target schema is older than the bundle")

	// ErrNoOpRestore is returned when RestoreBackup completes with
	// rowsInserted == 0 despite a non-empty bundle — every primary
	// key collided with an existing row and INSERT OR IGNORE dropped
	// the lot. Callers map to a non-fatal warning so the admin can
	// re-run with --as-workspace.
	ErrNoOpRestore = errors.New("backup: restore inserted zero rows despite non-empty bundle")

	// ErrRestoredFilesMissing is returned when attachment files a restore
	// wrote, or found already in place, are gone before it finishes. The
	// database part is rolled back. Maps to HTTP 500.
	ErrRestoredFilesMissing = errors.New("backup: restored attachment files are not on disk")

	// ErrRestoreBackfillFailed is returned when a per-migration
	// restoreBackfill hook returned an error. At the point this fires
	// the main restore transaction has already committed, so rolling
	// back is not automatic — the admin must inspect the target DB,
	// re-run the backfill manually, or restore onto a clean instance.
	// Maps to HTTP 500.
	ErrRestoreBackfillFailed = errors.New("backup: restore backfill hook failed")

	// ErrDiscoveryDrift is returned by CategoriseScopedTables when the
	// runtime FK walk surfaces a workspace-scoped table that has no
	// entry in BackupTableIntent. The drift means a recent migration
	// added a table that references workspaces (directly or
	// transitively) without an explicit "include in bundles" /
	// "exclude as operational" decision. Surfacing this loudly during
	// test runs is the safety net that keeps bundles from silently
	// missing rows from a future migration.
	ErrDiscoveryDrift = errors.New("backup: discovery found workspace-scoped tables not in BackupTableIntent")

	// ErrTargetConflict is returned by RestoreBackup when the target
	// database already holds rows that would collide with the bundle.
	// Specifically: a workspace row exists with the same slug as the
	// bundle's workspace but a different id, OR with the same id but
	// inconsistent state. The caller must re-run with --replace
	// (wipe-and-restore) or --as-workspace <new-slug> (fork beside).
	ErrTargetConflict = errors.New("backup: restore target already holds a conflicting workspace")

	// ErrIncompleteBundle is returned by Verify when the payload's actual
	// per-table row counts do not match manifest.Contents.TableRowCounts
	// (#2009) — the bundle is not what its own manifest says it is. Unlike
	// ErrInvalidChecksum this is not necessarily corruption: it is at
	// minimum a divergence between how the manifest and the payload were
	// built, and it means the bundle cannot be trusted to restore what an
	// operator expects.
	ErrIncompleteBundle = errors.New("backup: payload row counts do not match the manifest")

	// ErrBundleShortOfSource is returned by Verify when the manifest's
	// create-time scope reconciliation (#2009) recorded workspace rows the
	// source held that the dump did not export — a scope-filter bug of
	// #1973's shape. The bundle is intact but not everything.
	ErrBundleShortOfSource = errors.New("backup: bundle is missing workspace rows its source held")
)
