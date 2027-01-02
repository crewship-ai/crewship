package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// debugReadBuildInfo is a tiny indirection so tests can substitute a
// deterministic version string. The real path consults runtime/debug.
func debugReadBuildInfo() (string, bool) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	return bi.Main.Version, true
}

// Scope-qualified filename helpers.

// DefaultBackupsDir is the on-disk location the runner defaults to
// when --output is not specified. Callers can override it via
// CreateOptions.OutputDir. Uses the package-level default StorageOps
// (LocalStorageOps unless swapped by tests via SetDefaultStorage).
// CreateBackup uses defaultBackupsDirFor so the per-call storage
// override (CreateOptions.Storage) derives its default path from the
// same backend that will write the bundle.
func DefaultBackupsDir() (string, error) {
	return defaultBackupsDirFor(getDefaultStorage())
}

// defaultBackupsDirFor resolves the same way database.defaultDataDirRoot
// does: CREWSHIP_DATA_DIR, made absolute, wins when set — every other
// piece of per-instance state (DATABASE_URL, CREWSHIP_BOLT_PATH,
// CREWSHIP_SOCKET_PATH, storage) already honours it, and bundles are the
// one place cross-contamination is least reversible (a restore that
// picks up another instance's bundle by name lands foreign data into a
// live database, #2262). The Home()-based ~/.crewship/backups default
// is kept as the fallback for the single, un-isolated instance case
// where CREWSHIP_DATA_DIR was never set.
func defaultBackupsDirFor(st StorageOps) (string, error) {
	if dataDir := strings.TrimSpace(os.Getenv("CREWSHIP_DATA_DIR")); dataDir != "" {
		abs, err := filepath.Abs(dataDir)
		if err != nil {
			return "", fmt.Errorf("backup: resolve CREWSHIP_DATA_DIR: %w", err)
		}
		return filepath.Join(abs, "backups"), nil
	}
	home, err := st.Home()
	if err != nil {
		return "", fmt.Errorf("backup: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".crewship", "backups"), nil
}

// BundleFileName returns the canonical filename for a new bundle:
//
//	crewship-<scope>-<slug>-<ISO-timestamp>.tar.zst
func BundleFileName(scope Scope, slug string, ts time.Time) string {
	stamp := ts.UTC().Format("20060102T150405Z")
	return fmt.Sprintf("crewship-%s-%s-%s.tar.zst", scope, slug, stamp)
}

// CreateOptions / CreateResult / CreateBackup live in runner_create.go.
// RestoreOptions / RestoreResult / RestoreBackup live in runner_restore.go.

// ListBackups returns metadata for every bundle currently in dir. The
// result is stable-ordered by CreatedAt descending so the newest
// bundle is first (matches what most users want in the CLI output).
func ListBackups(ctx context.Context, dir string) ([]ListEntry, error) {
	// Capture the backend once so every entry in this list is
	// inspected against the SAME storage. Without the capture a
	// concurrent SetDefaultStorage swap could have ReadDir return
	// paths from one backend and Inspect read manifests from another,
	// silently returning stale or unrelated data.
	st := getDefaultStorage()
	entries, err := st.ReadDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("backup: list %s: %w", dir, err)
	}
	var out []ListEntry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if filepath.Ext(name) != ".zst" {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := e.Info()
		if err != nil {
			continue
		}
		m, inspectErr := inspectWithStorage(ctx, st, path)
		le := ListEntry{
			Path: path,
			Size: info.Size(),
			// Fall back to the filesystem mtime so sort has a
			// reasonable ordering even when Inspect cannot read the
			// manifest (corrupted bundle, permission issue).
			CreatedAt: info.ModTime(),
		}
		if inspectErr == nil && m != nil {
			le.Scope = m.Scope
			le.ScopeLevel = m.ScopeLevel
			if le.ScopeLevel == "" {
				le.ScopeLevel = DefaultScopeLevel
			}
			le.Encrypted = m.Encryption.Enabled
			le.CreatedAt = m.CreatedAt
			le.FormatVersion = m.FormatVersion
			if m.Contents.Workspace != nil {
				le.WorkspaceID = m.Contents.Workspace.ID
			}
			if m.Scope == ScopeCrew && len(m.Contents.Crews) > 0 {
				le.CrewID = m.Contents.Crews[0].ID
			}
		}
		out = append(out, le)
	}
	// Newest-first ordering is part of the ListBackups contract
	// (StorageOps.ReadDir leaves ordering undefined), so a remote
	// backend would otherwise return entries in arbitrary order.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// ListEntry is the row format emitted by ListBackups and surfaced by
// the CLI `crewship backup list` output.
//
// WorkspaceID is populated from the manifest when the bundle is a
// workspace-scope backup, so callers (Rotate, the /admin/backups
// handler's per-workspace filter) can cheaply route bundles without
// re-parsing the manifest a second time.
type ListEntry struct {
	Path          string
	Size          int64
	Scope         Scope
	ScopeLevel    ScopeLevel
	Encrypted     bool
	CreatedAt     time.Time
	FormatVersion int
	WorkspaceID   string
	// CrewID is set for crew-scope bundles so retention can keep one
	// crew's bundles from crowding out another's.
	CrewID string
}

// Inspect opens a bundle and returns its manifest without decrypting
// the payload. Used by `crewship backup inspect` and ListBackups.
func Inspect(ctx context.Context, path string) (*Manifest, error) {
	return inspectWithStorage(ctx, getDefaultStorage(), path)
}

// inspectWithStorage is the shared body behind Inspect. Having a
// storage-parameterised variant lets ListBackups / Delete keep a
// single StorageOps for the whole operation — otherwise a concurrent
// SetDefaultStorage swap could make iteration and per-entry inspect
// talk to different backends.
func inspectWithStorage(ctx context.Context, st StorageOps, path string) (*Manifest, error) {
	ctx, release, limitErr := BeginRestoreRead(ctx)
	if limitErr != nil {
		return nil, limitErr
	}
	defer release()

	f, err := st.Open(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("backup: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	metadataCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	metadataBudget := &restoreBudget{limits: readBudget(ctx).limits, parent: readBudget(ctx)}
	metadataBudget.limits.DecodedBytes = 16 << 20
	metadataBudget.limits.Entries = 1024
	metadataCtx = context.WithValue(metadataCtx, restoreBudgetKey{}, metadataBudget)
	m, _, closeBundle, err := ReadBundleStream(f, metadataCtx)
	if closeBundle != nil {
		_ = closeBundle()
	}
	if err != nil {
		return m, WithConvertHint(path, m, err)
	}
	return m, nil
}

// VerifyResult is returned by Verify and reports whether the bundle at the
// given path is structurally valid and passes its recorded SHA-256
// checksum. Mismatch or decryption failure produces a non-nil Err with the
// specific reason; Valid summarises.
//
// Valid is integrity AND completeness combined: it is false on a checksum
// mismatch (as always), and — since #2009 — also false when completeness
// WAS checked and the payload's row counts disagree with what the manifest
// recorded. It stays true when completeness could not be checked at all;
// see CompletenessChecked before reading a true Valid as "this bundle is
// everything the manifest claims".
type VerifyResult struct {
	Manifest *Manifest
	Valid    bool
	Size     int64
	Err      error

	// CompletenessChecked reports whether Verify was able to compare the
	// payload's actual per-table row counts against
	// Manifest.Contents.TableRowCounts (#2009). false means "not
	// evaluated" — see CompletenessSkipReason — never "confirmed
	// complete" and never "confirmed incomplete".
	CompletenessChecked bool
	// CompletenessSkipReason explains why the check did not run, when
	// CompletenessChecked is false. Empty when CompletenessChecked is
	// true. Reasons: the bundle is encrypted (Verify does not decrypt —
	// that property is deliberate, see the doc comment below); the
	// payload carries no db/dump.json section; or the bundle predates
	// row-count recording.
	CompletenessSkipReason string
	// TableRowCountMismatches lists every table whose recorded count does
	// not match what the payload actually carries. Non-empty implies
	// CompletenessChecked is true and Valid is false.
	TableRowCountMismatches []TableRowCountMismatch
	// ScopeShortfalls repeats Manifest.Contents.ScopeReconciliation's
	// shortfalls: workspace rows the source held at create time that the
	// bundle does not carry. Non-empty implies Valid is false.
	ScopeShortfalls []ScopeShortfall
}

// Verify opens a bundle, reads the manifest, and streams the sealed
// payload through HashingReader to confirm the SHA-256 recorded in the
// manifest still matches — integrity. Unlike Inspect it does NOT stop at
// the manifest — it walks the whole payload.
//
// It never decrypts an ENCRYPTED bundle (the checksum covers the sealed
// bytes, so no key is needed for that check) — this is deliberate and
// stays true: it is what lets `crewship backup verify` run unattended
// against a directory of passphrase-protected nightly bundles without ever
// holding the passphrase. For an UNENCRYPTED bundle, nothing stops Verify
// from also comparing the payload's actual per-table row counts against
// Manifest.Contents.TableRowCounts (#2009), so it does — see
// CompletenessChecked / CompletenessSkipReason on the result. An encrypted
// bundle's completeness can still be checked, just not by this function:
// `crewship backup restore --dry-run` already decrypts and parses the
// payload, and performs the same comparison there.
//
// Used by `crewship backup verify <file>` so admins can confirm a stored
// bundle is still restorable without actually committing to a restore
// against a test instance.
func Verify(ctx context.Context, path string) (*VerifyResult, error) {
	ctx, release, limitErr := BeginRestoreRead(ctx)
	if limitErr != nil {
		return nil, limitErr
	}
	defer release()

	st := getDefaultStorage()
	info, err := st.Stat(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("backup: stat %s: %w", path, err)
	}
	f, err := st.Open(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("backup: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	manifest, sealed, closeBundle, err := ReadBundleStream(f, ctx)
	if err != nil {
		return &VerifyResult{Manifest: manifest, Valid: false, Size: info.Size(), Err: WithConvertHint(path, manifest, err)}, nil
	}
	defer func() {
		if closeBundle != nil {
			_ = closeBundle()
		}
	}()

	// hashed sits directly on the sealed tar entry, which delivers exactly
	// hdr.Size bytes regardless of what reads it — so scanning through it
	// for db/dump.json below, then explicitly draining whatever the scan
	// did not consume, hashes precisely the same bytes a single
	// io.Copy(io.Discard, hashed) would have, in the same order. That is
	// what makes it safe to route the completeness scan through the same
	// reader the checksum is computed from, rather than reading the
	// payload twice.
	hashed := NewHashingReader(sealed)

	// A scan failure (payload isn't a parseable zstd/tar stream — an
	// oddly-shaped test fixture, or a corrupted bundle) degrades to
	// "completeness unverifiable" rather than failing Verify outright.
	// Genuine corruption is still caught: the SAME bytes get hashed either
	// way (scanned or drained-unread), so a tampered payload still fails
	// the checksum comparison below regardless of what happened here.
	var dump *DBDump
	if !manifest.Encryption.Enabled {
		var scanErr error
		dump, scanErr = scanDumpFromTarEntry(hashed, ctx)
		if resourceFailure(scanErr) {
			return &VerifyResult{Manifest: manifest, Valid: false, Size: info.Size(), Err: scanErr}, nil
		}
	}
	// Drain whatever scanDumpFromTarEntry did not read (it stops as soon
	// as it finds db/dump.json, hits real EOF, or gives up on a parse
	// error) — or, for an encrypted bundle, the entire payload, exactly as
	// before #2009. A genuine I/O failure (as opposed to "not shaped like
	// a tar") surfaces HERE, as an ordinary Verify failure, same as always.
	if _, err := io.Copy(io.Discard, hashed); err != nil {
		return &VerifyResult{Manifest: manifest, Valid: false, Size: info.Size(), Err: err}, nil
	}
	if err := VerifyChecksum(manifest.Checksums.PayloadSHA256, hashed.Sum()); err != nil {
		return &VerifyResult{Manifest: manifest, Valid: false, Size: info.Size(), Err: err}, nil
	}

	// The create-time scope reconciliation lives in the manifest, so it is
	// checked for encrypted bundles too: a bundle that was short of its
	// source when it was written is not restorable as "everything".
	if sr := manifest.Contents.ScopeReconciliation; sr != nil && len(sr.Shortfalls) > 0 {
		return &VerifyResult{
			Manifest:        manifest,
			Valid:           false,
			Size:            info.Size(),
			Err:             fmt.Errorf("%w: %d table(s)", ErrBundleShortOfSource, len(sr.Shortfalls)),
			ScopeShortfalls: sr.Shortfalls,
		}, nil
	}

	hasCounts := len(manifest.Contents.TableRowCounts) > 0
	if manifest.Encryption.Enabled || dump == nil || !hasCounts {
		return &VerifyResult{
			Manifest:                manifest,
			Valid:                   true,
			Size:                    info.Size(),
			CompletenessChecked:     false,
			CompletenessSkipReason:  completenessSkipReason(manifest.Encryption.Enabled, dump != nil, hasCounts),
			TableRowCountMismatches: nil,
		}, nil
	}

	mismatches := compareRowCounts(manifest.Contents.TableRowCounts, tableRowCounts(dump))
	if len(mismatches) > 0 {
		return &VerifyResult{
			Manifest:                manifest,
			Valid:                   false,
			Size:                    info.Size(),
			Err:                     fmt.Errorf("%w: %d table(s)", ErrIncompleteBundle, len(mismatches)),
			CompletenessChecked:     true,
			TableRowCountMismatches: mismatches,
		}, nil
	}
	return &VerifyResult{
		Manifest:            manifest,
		Valid:               true,
		Size:                info.Size(),
		CompletenessChecked: true,
	}, nil
}

// ForceReleaseLock deletes the backup_lock row for the given
// workspace regardless of owner or TTL. Emergency escape hatch for
// a crashed backup whose defer release did not fire. Callers must
// gate this behind an explicit operator action (CLI `backup unlock
// --force`, admin UI confirmation) and emit an audit log row — the
// function itself enforces no policy.
func ForceReleaseLock(ctx context.Context, db *sql.DB, workspaceID string) error {
	if db == nil || workspaceID == "" {
		return fmt.Errorf("backup: ForceReleaseLock: db and workspaceID required")
	}
	_, err := db.ExecContext(ctx, `DELETE FROM backup_locks WHERE workspace_id = ?`, workspaceID)
	if err != nil {
		return fmt.Errorf("backup: force release lock: %w", err)
	}
	return nil
}

// Rotate enumerates bundles in dir (via ListBackups), filters them
// by workspace (bundle.Manifest.Contents.Workspace.ID == workspaceID
// — so an admin of workspace A does not accidentally rotate workspace
// B's backups), and deletes what the legacy policy drops: the newest
// keepLast bundles are always kept (at least one, however old), and
// beyond them a bundle is kept only while it is newer than keepDays
// (keepDays ≤ 0: everything beyond the floor goes). dryRun returns the
// list of paths that WOULD be deleted without touching disk.
func Rotate(ctx context.Context, dir, workspaceID string, keepLast int, keepDays int, dryRun bool) ([]string, error) {
	// keepLast is the floor age never touches (and never below 1); keepDays
	// applies only beyond it. The original rule dropped a bundle beyond
	// keepLast OR older than keepDays, which deleted every copy of a
	// workspace whose backups had stopped for longer than keepDays. See
	// retention.go. No catalog here, so nothing counts as pinned — the API
	// calls RotateWithPolicy with the DB so pins hold.
	return RotateWithPolicy(ctx, nil, dir, workspaceID, LegacyRetentionPolicy(keepLast, keepDays), dryRun)
}

// Delete removes a bundle. Before touching disk it verifies the file
// is actually a Crewship backup — the name ends with .tar.zst AND the
// outer tar yields a valid MANIFEST.json. This guard prevents a
// mis-click from using the delete endpoint as a generic rm primitive
// for anything that passed API-level path validation.
//
// Callers emit an audit log row after a successful delete.
func Delete(ctx context.Context, path string) error {
	if !strings.HasSuffix(path, ".tar.zst") {
		return fmt.Errorf("backup: refuse to delete %q: not a .tar.zst bundle", path)
	}
	st := getDefaultStorage()
	if _, err := inspectWithStorage(ctx, st, path); err != nil {
		return fmt.Errorf("backup: refuse to delete %q: failed inspect (%v)", path, err)
	}
	if err := st.Remove(ctx, path); err != nil {
		return fmt.Errorf("backup: delete %s: %w", path, err)
	}
	return nil
}

// ensureAgentsIdle refuses the backup if any agent in the scope is working
// (see WorkingAgents). The check runs in a single query; absent column / absent table = treat as OK so the
// guard never blocks a freshly-seeded install.
func ensureAgentsIdle(ctx context.Context, db *sql.DB, target *WorkspaceTarget) error {
	var exists int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='agents'`,
	).Scan(&exists)
	if err != nil || exists == 0 {
		return nil
	}
	if hasStatus, _ := columnExists(ctx, db, "agents", "status"); !hasStatus {
		return nil
	}
	crewIDs := make([]string, 0, len(target.CrewTargets))
	for _, c := range target.CrewTargets {
		crewIDs = append(crewIDs, c.ID)
	}
	if len(crewIDs) == 0 {
		return nil
	}
	// Build a placeholder set of ? for the crew IDs. Variadic to []any
	// conversion happens only at the DB boundary so the rest of the
	// function keeps its string typing.
	placeholders := "?"
	for i := 1; i < len(crewIDs); i++ {
		placeholders += ",?"
	}
	working, _, err := WorkingAgents(ctx, db)
	if err != nil {
		return fmt.Errorf("backup: agent-idle guard: %w", err)
	}
	query := fmt.Sprintf(
		`SELECT COALESCE(a.slug, a.id) FROM agents a WHERE a.crew_id IN (%s) AND %s LIMIT 1`,
		placeholders, working,
	)
	args := make([]any, len(crewIDs))
	for i, id := range crewIDs {
		args[i] = id
	}
	var running string
	err = db.QueryRowContext(ctx, query, args...).Scan(&running)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("backup: agent-idle guard query: %w", err)
	}
	return fmt.Errorf("%w: agent %q; abort the run or wait for it to finish", ErrAgentRunning, running)
}

// validSQLIdent matches a SQLite-safe identifier (letters, digits,
// underscore; must start with a letter or underscore). Used to gate
// table/column names that MUST be inlined into SQL (PRAGMA arguments
// cannot be parameterized in SQLite). Anything outside this character
// class would either be a typo or an injection attempt.
var validSQLIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// columnExists reports whether table.column is present in the current
// DB. Used only by the agent-idle guard to cope with older schemas.
//
// SQLite PRAGMA arguments are not parameterizable, so `table` must be
// concatenated into the query string. Defence: reject anything that is
// not a bare identifier before it ever reaches SQL. All current callers
// pass compile-time string literals; the validation is here to ensure
// any future caller cannot escape the identifier shape.
func columnExists(ctx context.Context, db *sql.DB, table, col string) (bool, error) {
	if !validSQLIdent.MatchString(table) {
		return false, fmt.Errorf("backup: columnExists: invalid table identifier %q", table)
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`) // nosemgrep: gosql-sqli — table validated above
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// cleanupStalePartials removes *.partial files older than maxAge in
// dir, OPTIONALLY narrowed to a single workspace/crew slug. A crashed
// or cancelled CreateBackup leaves one behind; without this sweep they
// accumulate forever. Errors are swallowed — the only consequence of a
// failed cleanup is a file that will be retried on the next backup,
// not a correctness issue.
//
// Bundle filenames follow `crewship-<scope>-<slug>-<ts>.tar.zst[.partial]`
// (see BundleFileName). When ownerSlug is non-empty, the slug segment
// is EXTRACTED from the filename and compared exactly — a simple
// `Contains("-"+slug+"-")` would also match the scope token (e.g.
// slug="workspace" would falsely match every workspace-scope bundle
// because "-workspace-" lives between "crewship-" and any tenant's
// slug). When ownerSlug is empty, every stale `.partial` qualifies
// (the old global behaviour, kept for admin-side sweepers that don't
// know which tenant is theirs).
//
// The scoped form prevents the multi-tenant footgun: workspace A
// starts a large backup whose `.partial` is alive for >1h; meanwhile
// workspace B fires its own CreateBackup, the unconditional sweep
// removes A's still-active `.partial`, and A's restore mid-write hits
// a "file removed under us" error after acquiring the lock.
func cleanupStalePartials(ctx context.Context, st StorageOps, dir, ownerSlug string, maxAge time.Duration) {
	if st == nil {
		st = getDefaultStorage()
	}
	entries, err := st.ReadDir(ctx, dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".partial") {
			continue
		}
		if ownerSlug != "" {
			gotSlug, ok := slugFromPartialName(name)
			if !ok || gotSlug != ownerSlug {
				continue
			}
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = st.Remove(ctx, filepath.Join(dir, e.Name()))
		}
	}
}

// SweepStalePartials removes the .partial bundle files in dir that belong to
// ownerSlug (every one when it is empty) and are older than maxAge. The
// backup scheduler calls it for a run the process died in, with maxAge 0:
// nothing can still be writing that run's file.
func SweepStalePartials(ctx context.Context, dir, ownerSlug string, maxAge time.Duration) {
	cleanupStalePartials(ctx, nil, dir, ownerSlug, maxAge)
}

// slugFromPartialName extracts the slug segment from a bundle filename
// produced by BundleFileName plus the ".partial" suffix. Returns
// (slug, true) when the filename matches the expected shape, or
// ("", false) when it doesn't — callers should treat the latter as
// "skip; this isn't a bundle the runner produced" rather than crash.
//
// The format is `crewship-<scope>-<slug>-<YYYYMMDDTHHMMSSZ>.tar.zst.partial`
// where <slug> is allowed to contain its own dashes. Parsing strategy:
// strip the known prefix (`crewship-<scope>-`) and the known suffix
// (`-<16-char-timestamp>.tar.zst.partial`); whatever remains is the
// slug. The scope set matches the Scope type's valid values.
func slugFromPartialName(name string) (string, bool) {
	const (
		prefix       = "crewship-"
		suffixTarPar = ".tar.zst.partial"
		// 16 = len("YYYYMMDDTHHMMSSZ") — the format BundleFileName stamps.
		tsLen = 16
	)
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffixTarPar) {
		return "", false
	}
	mid := name[len(prefix) : len(name)-len(suffixTarPar)]
	// Strip the scope token (workspace|crew|instance) plus its dash.
	for _, scope := range []string{"workspace-", "crew-", "instance-"} {
		if strings.HasPrefix(mid, scope) {
			mid = mid[len(scope):]
			// Strip "-<timestamp>" trailer.
			if len(mid) > tsLen+1 && mid[len(mid)-tsLen-1] == '-' {
				return mid[:len(mid)-tsLen-1], true
			}
			return "", false
		}
	}
	return "", false
}

// currentInstance collects hostname / platform details for the manifest.
func currentInstance() Instance {
	host, _ := os.Hostname()
	return Instance{
		Hostname: host,
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// AppliedMigrationVersions returns the list of migration versions
// recorded in the _migrations table, sorted ascending. A missing
// table or a read error returns an empty slice so the caller can
// always populate manifest.SchemaMigrationVersions without nil
// handling — the manifest treats [] as "unknown", not broken.
func AppliedMigrationVersions(ctx context.Context, db *sql.DB) []int {
	if db == nil {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM _migrations ORDER BY version`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return out
		}
		out = append(out, v)
	}
	return out
}

// DetectCrewshipVersion returns a best-effort version string for the
// running binary. The build system typically injects it via
// -ldflags "-X main.Version=…"; we fall back to the module's
// ReadBuildInfo version (often "(devel)" in local dev) so the
// manifest always records something non-empty.
func DetectCrewshipVersion(override string) string {
	if override != "" {
		return override
	}
	if env := os.Getenv("CREWSHIP_VERSION"); env != "" {
		return env
	}
	if bi, ok := debugReadBuildInfo(); ok && bi != "" {
		return bi
	}
	return "dev"
}
