package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// An upgrade can be interrupted and started again many times. Its way back is
// the snapshot from before its first migration, and only that one: a snapshot
// taken on a later start holds a half-converted database.
//
// The row of the attempt ties the two together. The snapshot is copied while
// the row says "prepared". The row in the database itself moves to "converting"
// only after the snapshot is published, and to "done" when every migration is
// in the ledger. So a database that says "prepared" was never converted: it is
// either one that crashed before its first migration, or a snapshot that
// somebody copied into its place.
//
// The table is created here like _migrations, not by a numbered migration: it
// has to be there before the first one runs. An older server ignores it.
const (
	upgradeAttemptTable = "_upgrade_attempts"
	attemptPrepared     = "prepared"
	attemptConverting   = "converting"
	attemptDone         = "done"
)

type appliedMigration struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
}

type upgradeAttempt struct {
	ID    string `json:"attempt"`
	State string `json:"-"`
	// Doubt says why the database may have been half-converted already when the
	// attempt began. Empty when the snapshot is proven to be from before.
	Doubt    string             `json:"doubt,omitempty"`
	Snapshot string             `json:"snapshot"` // file name beside the database; empty when none was made
	SHA256   string             `json:"sha256"`   // known only after the copy, so never inside of it
	Source   []appliedMigration `json:"source"`
	Target   []appliedMigration `json:"target"`
}

func manifestPath(snapshot string) string { return snapshot + ".json" }

// KeepSnapshotSuffix names the file that keeps a snapshot from being deleted.
const KeepSnapshotSuffix = ".keep"

func declaredMigrations() []appliedMigration {
	out := make([]appliedMigration, 0, len(migrations))
	for _, m := range migrations {
		out = append(out, appliedMigration{m.version, m.name})
	}
	return out
}

func ledgerOf(ctx context.Context, db *sql.DB) ([]appliedMigration, error) {
	rows, err := ReadLedger(ctx, db)
	if err != nil {
		return nil, err
	}
	out := make([]appliedMigration, 0, len(rows))
	for _, row := range rows {
		out = append(out, appliedMigration{row.Version, row.Name})
	}
	return out, nil
}

// lastAttempt returns nil when the database knows none.
func lastAttempt(ctx context.Context, db *sql.DB) (*upgradeAttempt, error) {
	attempts, err := readAttempts(ctx, db)
	if err != nil || len(attempts) == 0 {
		return nil, err
	}
	return &attempts[len(attempts)-1], nil
}

func readAttempts(ctx context.Context, db *sql.DB) ([]upgradeAttempt, error) {
	if present, err := haveTables(db, upgradeAttemptTable); err != nil || !present {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id,state,doubt,snapshot,sha256,source,target FROM _upgrade_attempts ORDER BY seq`)
	if err != nil {
		return nil, fmt.Errorf("read upgrade attempts: %w", err)
	}
	defer rows.Close()
	var out []upgradeAttempt
	for rows.Next() {
		var a upgradeAttempt
		var source, target string
		if err := rows.Scan(&a.ID, &a.State, &a.Doubt, &a.Snapshot, &a.SHA256, &source, &target); err != nil {
			return nil, fmt.Errorf("read upgrade attempts: %w", err)
		}
		if err := errors.Join(json.Unmarshal([]byte(source), &a.Source), json.Unmarshal([]byte(target), &a.Target)); err != nil {
			return nil, fmt.Errorf("read upgrade attempt %s: %w", a.ID, err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func jsonText(v any) string {
	data, _ := json.Marshal(v) // plain strings and numbers cannot fail
	return string(data)
}

// putAttempt replaces attempts that never converted anything.
func putAttempt(ctx context.Context, db *sql.DB, a upgradeAttempt) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the upgrade: %w", err)
	}
	defer tx.Rollback()
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`CREATE TABLE IF NOT EXISTS _upgrade_attempts(seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, state TEXT NOT NULL, doubt TEXT NOT NULL,
			snapshot TEXT NOT NULL, sha256 TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT)`, nil},
		{`DELETE FROM _upgrade_attempts WHERE state=?`, []any{attemptPrepared}},
		{`INSERT INTO _upgrade_attempts(id,state,doubt,snapshot,sha256,source,target,started_at) VALUES(?,?,?,?,?,?,?,?)`,
			[]any{a.ID, a.State, a.Doubt, a.Snapshot, a.SHA256, jsonText(a.Source), jsonText(a.Target), time.Now().UTC().Format(time.RFC3339)}},
	} {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return fmt.Errorf("record the upgrade: %w", err)
		}
	}
	return tx.Commit()
}

func updateAttempt(ctx context.Context, db *sql.DB, a upgradeAttempt) error {
	_, err := db.ExecContext(ctx, `UPDATE _upgrade_attempts SET state=?,doubt=?,snapshot=?,sha256=?,target=? WHERE id=?`,
		a.State, a.Doubt, a.Snapshot, a.SHA256, jsonText(a.Target), a.ID)
	if err != nil {
		return fmt.Errorf("record the upgrade: %w", err)
	}
	return nil
}

// protectUpgrade makes sure that the way back from the pending migrations
// exists, and makes it when this is the first start of the upgrade.
func protectUpgrade(ctx context.Context, db *sql.DB, path string, skip bool, logger *slog.Logger) error {
	last, err := lastAttempt(ctx, db)
	if err != nil {
		return err
	}
	source, err := ledgerOf(ctx, db)
	if err != nil {
		return err
	}
	target := declaredMigrations()

	if last != nil && last.State == attemptConverting {
		// The same upgrade goes on, also when a newer version finishes it.
		if skip {
			return nil
		}
		if last.Snapshot != "" && last.SHA256 != "" {
			if err := checkAttemptSnapshot(ctx, filepath.Dir(path), *last); err != nil {
				return fmt.Errorf("an upgrade of this database was interrupted, and its snapshot %s cannot be used: %w. "+
					"Put the snapshot and its .json file back beside the database. To finish the upgrade without a way back, start once with CREWSHIP_SKIP_MIGRATION_BACKUP=1",
					filepath.Join(filepath.Dir(path), last.Snapshot), err)
			}
			// Development builds took this copy without the whole check.
			if err := restorableCopy(ctx, filepath.Join(filepath.Dir(path), last.Snapshot), true, logger); err != nil {
				return err
			}
			last.Target = target
			logger.Info("continuing an interrupted upgrade; its snapshot is kept", "snapshot", last.Snapshot)
			return updateAttempt(ctx, db, *last)
		}
		// Started without a snapshot. One from the middle is better than none,
		// but it is never the proven one. Its name is recorded before the copy,
		// so a crash does not leave one more copy on every start.
		last.Doubt = "the upgrade was started without a snapshot"
		last.Target = target
		if last.Snapshot != "" {
			if checkAttemptSnapshot(ctx, filepath.Dir(path), *last) == nil {
				if err := restorableCopy(ctx, filepath.Join(filepath.Dir(path), last.Snapshot), true, logger); err != nil {
					return err
				}
				manifest, err := readManifest(filepath.Join(filepath.Dir(path), last.Snapshot))
				if err != nil {
					return err
				}
				last.SHA256 = manifest.SHA256
				return updateAttempt(ctx, db, *last)
			}
			if err := dropUnpublished(filepath.Dir(path), *last); err != nil {
				return err
			}
		}
		if last.Snapshot, err = freeSnapshotName(path, source, target); err != nil {
			return err
		}
		if err := updateAttempt(ctx, db, *last); err != nil {
			return err
		}
		return takeAttemptSnapshot(ctx, db, path, *last, true, logger)
	}

	doubt, err := conversionDoubt(ctx, db, path, source)
	if err != nil {
		return err
	}
	if skip {
		// Remembered, so that a later start does not take a half-converted
		// database for the one from before the upgrade.
		return putAttempt(ctx, db, upgradeAttempt{ID: newAttemptID(), State: attemptConverting, Doubt: doubt, Source: source, Target: target})
	}

	if last != nil && last.State == attemptPrepared && checkAttemptSnapshot(ctx, filepath.Dir(path), *last) == nil {
		same, digest, err := sameAsSnapshot(ctx, db, path, *last)
		if err != nil {
			return err
		}
		if same {
			if err := restorableCopy(ctx, filepath.Join(filepath.Dir(path), last.Snapshot), false, logger); err != nil {
				return err
			}
			last.State, last.SHA256, last.Target = attemptConverting, digest, target
			return updateAttempt(ctx, db, *last)
		}
		// Somebody worked in a copied snapshot. The old one stays, and what
		// is there now needs its own.
	}
	if last != nil && last.State == attemptPrepared {
		if err := dropUnpublished(filepath.Dir(path), *last); err != nil {
			return err
		}
	}
	name, err := freeSnapshotName(path, source, target)
	if err != nil {
		return err
	}
	attempt := upgradeAttempt{ID: newAttemptID(), State: attemptPrepared, Doubt: doubt, Snapshot: name, Source: source, Target: target}
	if err := putAttempt(ctx, db, attempt); err != nil {
		return err
	}
	return takeAttemptSnapshot(ctx, db, path, attempt, false, logger)
}

// dropUnpublished removes the manifest of a copy that never got its name.
func dropUnpublished(dir string, a upgradeAttempt) error {
	path := filepath.Join(dir, filepath.Base(a.Snapshot))
	if _, err := os.Lstat(path); a.Snapshot == "" || !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if manifest, err := readManifest(path); err != nil || manifest.ID != a.ID {
		return nil
	}
	return os.Remove(manifestPath(path))
}

// continuesUpgrade stops a version that does not know every migration of an
// interrupted upgrade. It would find nothing to do, and the half-converted
// database would later pass for a whole one.
func continuesUpgrade(ctx context.Context, db *sql.DB) error {
	last, err := lastAttempt(ctx, db)
	if err != nil || last == nil || last.State != attemptConverting {
		return err
	}
	if m, whole := missingFrom(last.Target, declaredMigrations()); !whole {
		return fmt.Errorf("an upgrade of this database to a newer version was interrupted, and this version does not know its migration %d (%s). "+
			"Start the newer version to finish the upgrade, or go back with: crewship db restore-snapshot --local", m.Version, m.Name)
	}
	return nil
}

// missingFrom returns the first migration of want that is not in have under the
// same version and name.
func missingFrom(want, have []appliedMigration) (appliedMigration, bool) {
	names := make(map[int]string, len(have))
	for _, m := range have {
		names[m.Version] = m.Name
	}
	for _, m := range want {
		if name, ok := names[m.Version]; !ok || name != m.Name {
			return m, false
		}
	}
	return appliedMigration{}, true
}

func newAttemptID() string {
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails
	return hex.EncodeToString(id)
}

// conversionDoubt looks for an upgrade that an older version began and maybe
// did not finish. Such a version left no attempt behind, and an interrupted
// backfill does not show in the ledger. So only a complete ledger passes: a
// migration missing below the newest one, or a snapshot made for a version that
// is not reached, leaves a doubt.
func conversionDoubt(ctx context.Context, db *sql.DB, path string, ledger []appliedMigration) (string, error) {
	owed, err := analyzeOwed(ctx, db)
	if err != nil {
		return "", err
	}
	if owed {
		return "an earlier upgrade of this database did not finish", nil
	}
	applied, newest := map[int]bool{}, 0
	for _, m := range ledger {
		applied[m.Version], newest = true, max(newest, m.Version)
	}
	below := slices.DeleteFunc(declaredMigrations(), func(m appliedMigration) bool { return m.Version > newest })
	if m, whole := missingFrom(below, ledger); !whole {
		return fmt.Sprintf("migration %d is missing, so an earlier upgrade of this database maybe did not finish", m.Version), nil
	}
	snapshots, err := ListSnapshots(path)
	if err != nil {
		return "", err
	}
	for _, s := range snapshots {
		if applied[s.ToVersion] {
			continue
		}
		if _, err := os.Lstat(manifestPath(s.Path)); errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("an older version began an upgrade to v%d and maybe did not finish it", s.ToVersion), nil
		} else if err != nil {
			return "", err
		}
	}
	return "", nil
}

func openSnapshotFile(path string) (*sql.DB, error) {
	return sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}).String())
}

func ledgerOfFile(ctx context.Context, path string) ([]appliedMigration, error) {
	db, err := openSnapshotFile(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return ledgerOf(ctx, db)
}

func freeSnapshotName(path string, source, target []appliedMigration) (string, error) {
	from, to := 0, 0
	for _, m := range source {
		from = max(from, m.Version)
	}
	for _, m := range target {
		to = max(to, m.Version)
	}
	for at := time.Now().UTC(); ; at = at.Add(time.Second) {
		name := fmt.Sprintf("%s.pre-migrate-v%d-to-v%d-%s.bak", filepath.Base(path), from, to, at.Format("20060102T150405Z"))
		taken := false
		for _, file := range []string{name, manifestPath(name)} {
			_, err := os.Lstat(filepath.Join(filepath.Dir(path), file))
			if err == nil {
				taken = true
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", err
			}
		}
		if !taken {
			return name, nil
		}
	}
}

// partialSnapshot is not named like a snapshot, so nothing offers it. Every
// start uses the same name: crashes do not fill the disk.
func partialSnapshot(path string) string { return path + ".snapshot-partial" }

func copyPartial(ctx context.Context, db *sql.DB, path string) (string, error) {
	partial := partialSnapshot(path)
	removeSnapshotArtifacts(partial)
	if err := snapshotFits(ctx, db, path); err != nil {
		return "", err
	}
	if err := snapshotDatabase(ctx, db, partial); err != nil {
		return "", fmt.Errorf("snapshot database: %w", err)
	}
	if err := os.Chmod(partial, 0o600); err != nil {
		removeSnapshotArtifacts(partial)
		return "", fmt.Errorf("protect the snapshot: %w", err)
	}
	return partial, nil
}

// snapshotRoom is the size of the database and the free space that the copy of
// it needs.
func snapshotRoom(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (database, need int64, err error) {
	var pages, size int64
	err = errors.Join(q.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages), q.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size))
	return pages * size, pages*size + 16<<20, err
}

func snapshotFits(ctx context.Context, db *sql.DB, path string) error {
	_, need, err := snapshotRoom(ctx, db)
	if err != nil {
		return fmt.Errorf("read the size of the database: %w", err)
	}
	dir := filepath.Dir(path)
	free, err := freeBytes(dir)
	if err != nil {
		return fmt.Errorf("read the free space for the snapshot: %w", err)
	}
	if free < need {
		return fmt.Errorf("not enough free space in %s for the snapshot before the upgrade: %s needed, %s free. No migration was run", dir, megabytes(need), megabytes(free))
	}
	return nil
}

func sameAsSnapshot(ctx context.Context, db *sql.DB, path string, a upgradeAttempt) (bool, string, error) {
	partial, err := copyPartial(ctx, db, path)
	if err != nil {
		return false, "", err
	}
	defer removeSnapshotArtifacts(partial)
	now, err := fileDigest(partial)
	if err != nil {
		return false, "", err
	}
	published, err := fileDigest(filepath.Join(filepath.Dir(path), a.Snapshot))
	return now == published, published, err
}

// restorableCopy stops the upgrade unless restore-snapshot would take the copy.
// Damage of a table that no migration reads would otherwise show only on the
// way back. The copy has every page of the database, so the damage is there too.
func restorableCopy(ctx context.Context, copied string, late bool, logger *slog.Logger) error {
	logger.Info("checking the whole pre-migration snapshot; a large database takes a while")
	err := wholeCopy(ctx, copied)
	if err == nil {
		return nil
	}
	found, done := "the database is damaged, and a snapshot of it could not be restored", "No migration was run"
	if late {
		found, done = "there is no way back from the interrupted upgrade", "It did not go on"
	}
	var damage *DamageError
	if errors.As(err, &damage) {
		return fmt.Errorf("%s: %w. %s. "+
			"Keep the whole data folder as it is and see \"Recover after damage\" in the backup guide", found, err, done)
	}
	return fmt.Errorf("the snapshot could not be checked: %w. %s", err, done)
}

// takeAttemptSnapshot publishes the copy under its name only when it is whole,
// checked and on the disk. late is a copy of a database already converting.
func takeAttemptSnapshot(ctx context.Context, db *sql.DB, path string, a upgradeAttempt, late bool, logger *slog.Logger) error {
	dir := filepath.Dir(path)
	final := filepath.Join(dir, a.Snapshot)
	logger.Info("creating pre-migration snapshot", "backup", final, "pending", len(a.Target)-len(a.Source))
	partial, err := copyPartial(ctx, db, path)
	if err != nil {
		return err
	}
	defer removeSnapshotArtifacts(partial)
	if !late {
		if err := attemptInside(ctx, partial, a); err != nil {
			return fmt.Errorf("check the snapshot: %w", err)
		}
	} else if _, err := ledgerOfFile(ctx, partial); err != nil {
		return fmt.Errorf("check the snapshot: %w", err)
	}
	if err := restorableCopy(ctx, partial, late, logger); err != nil {
		return err
	}
	if a.SHA256, err = syncedDigest(partial); err != nil {
		return fmt.Errorf("write the snapshot: %w", err)
	}
	if err := writeSynced(manifestPath(final), []byte(jsonText(a)+"\n")); err != nil {
		return fmt.Errorf("write the snapshot: %w", err)
	}
	if err := publishFile(partial, final); err != nil {
		return fmt.Errorf("publish the snapshot: %w", err)
	}
	if err := syncResetDirectory(dir); err != nil {
		return fmt.Errorf("publish the snapshot: %w", err)
	}
	a.State = attemptConverting
	return updateAttempt(ctx, db, a)
}

// publishFile never replaces an existing file.
func publishFile(from, to string) error {
	err := os.Link(from, to)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return err
	}
	// A file system without hard links.
	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(fs.ErrExist, err)
	}
	return os.Rename(from, to)
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func syncedDigest(path string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	err = file.Sync()
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	return fileDigest(path)
}

func readManifest(snapshot string) (upgradeAttempt, error) {
	var a upgradeAttempt
	data, err := os.ReadFile(manifestPath(snapshot))
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return a, fmt.Errorf("read %s: %w", filepath.Base(manifestPath(snapshot)), err)
	}
	return a, nil
}

// attemptInside checks that a copy holds the database from before the attempt.
func attemptInside(ctx context.Context, path string, a upgradeAttempt) error {
	db, err := openSnapshotFile(path)
	if err != nil {
		return err
	}
	defer db.Close()
	inside, err := lastAttempt(ctx, db)
	if err != nil {
		return err
	}
	if inside == nil || inside.ID != a.ID || inside.State != attemptPrepared {
		return errors.New("it does not belong to this upgrade")
	}
	ledger, err := ledgerOf(ctx, db)
	if err != nil {
		return err
	}
	if !slices.Equal(ledger, a.Source) {
		return errors.New("its migrations are not the ones from before the upgrade")
	}
	return nil
}

// checkAttemptSnapshot checks the file and its manifest against the row of the
// attempt. Only for an attempt without a doubt does it also look for the
// attempt inside of the copy: one from the middle of an upgrade cannot have it.
func checkAttemptSnapshot(ctx context.Context, dir string, a upgradeAttempt) error {
	if a.Snapshot == "" || filepath.Base(a.Snapshot) != a.Snapshot {
		return errors.New("the upgrade was made without a snapshot")
	}
	path := filepath.Join(dir, a.Snapshot)
	manifest, err := readManifest(path)
	if err != nil {
		return err
	}
	if manifest.ID != a.ID || manifest.Snapshot != a.Snapshot || a.SHA256 != "" && manifest.SHA256 != a.SHA256 || !slices.Equal(manifest.Source, a.Source) {
		return errors.New("its .json file belongs to another upgrade")
	}
	if err := snapshotWhole(path); err != nil {
		return err
	}
	digest, err := fileDigest(path)
	if err != nil {
		return err
	}
	if digest != manifest.SHA256 {
		return errors.New("its content changed since it was made")
	}
	if a.Doubt != "" {
		return nil // taken in the middle; nothing more is claimed about it
	}
	return attemptInside(ctx, path, a)
}

// FinishUpgrade records that the upgrade is complete, when it is. It reads the
// ledger again, because a cancelled run of migrations also returns no error.
// Only then may older snapshots go.
func FinishUpgrade(ctx context.Context, db *DB, logger *slog.Logger) error {
	path := databaseFile(db)
	if path == "" {
		return nil
	}
	last, err := lastAttempt(ctx, db.DB)
	if err != nil || last == nil || last.State != attemptConverting {
		return err
	}
	ledger, err := ledgerOf(ctx, db.DB)
	if err != nil {
		return err
	}
	// What the upgrade set out to do counts too, not only what this version
	// knows.
	for _, want := range [][]appliedMigration{last.Target, declaredMigrations()} {
		if _, whole := missingFrom(want, ledger); !whole {
			return nil
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE _upgrade_attempts SET state=?,target=?,finished_at=? WHERE id=?`,
		attemptDone, jsonText(declaredMigrations()), time.Now().UTC().Format(time.RFC3339), last.ID); err != nil {
		return fmt.Errorf("record the finished upgrade: %w", err)
	}
	if last.Doubt != "" || checkAttemptSnapshot(ctx, filepath.Dir(path), *last) != nil {
		// No proven way back, so nobody can say which snapshot is needed.
		logger.Warn("older snapshots are kept, because the last upgrade has no proven snapshot from before it")
		return nil
	}
	attempts, err := readAttempts(ctx, db.DB)
	if err != nil {
		return err
	}
	pruneOldSnapshots(ctx, path, attempts, MigrationBackupRetention, snapshotBytesKept, logger)
	return nil
}

func databaseFile(db *DB) string {
	path := db.Path()
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file::memory:") {
		return ""
	}
	path, _, _ = strings.Cut(path, "?")
	return path
}

// snapshotWhole returns an error for a copy that a crash or a full disk left
// unfinished. SQLite writes the copy in one transaction, so an unfinished one
// is too short or still has its journal.
func snapshotWhole(path string) error {
	for _, suffix := range []string{"-journal", "-wal"} {
		if info, err := os.Lstat(path + suffix); err == nil && info.Size() > 0 {
			return errors.New("the copy was not finished")
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("it is not an ordinary file")
	}
	if info.Size() == 0 {
		return errors.New("the file is empty")
	}
	db, err := openSnapshotFile(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var pages, size, tables int64
	if err := errors.Join(db.QueryRow(`PRAGMA page_count`).Scan(&pages), db.QueryRow(`PRAGMA page_size`).Scan(&size),
		db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&tables)); err != nil {
		return fmt.Errorf("it cannot be read: %w", err)
	}
	if pages*size > info.Size() || tables == 0 {
		return errors.New("the copy was not finished")
	}
	return nil
}

// SnapshotWhole says why a snapshot cannot be restored at all.
func SnapshotWhole(path string) error { return snapshotWhole(path) }

// DefaultSnapshot returns the snapshot from before the last upgrade. The error
// says why there is none that is proven.
func DefaultSnapshot(ctx context.Context, dbPath string) (string, error) {
	attempts, err := attemptsOf(ctx, dbPath)
	if err != nil {
		return "", fmt.Errorf("the current database could not be read: %w", err)
	}
	if len(attempts) == 0 {
		return "", errors.New("this database has no record of an upgrade")
	}
	last := attempts[len(attempts)-1]
	if last.State == attemptPrepared {
		return "", errors.New("the last upgrade has not changed this database")
	}
	path := filepath.Join(filepath.Dir(dbPath), last.Snapshot)
	return path, attemptDoubt(ctx, dbPath, last)
}

// SnapshotDoubt says why it is not certain that a snapshot is from before an
// upgrade of this database. It returns nil when that is proven.
func SnapshotDoubt(ctx context.Context, dbPath, snapshot string) error {
	attempts, err := attemptsOf(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("the current database could not be read: %w", err)
	}
	for _, a := range attempts {
		if a.Snapshot == filepath.Base(snapshot) && a.State != attemptPrepared {
			return attemptDoubt(ctx, dbPath, a)
		}
	}
	if _, err := os.Lstat(manifestPath(snapshot)); errors.Is(err, fs.ErrNotExist) {
		return errors.New("an older version made it and left no record. It can be from the middle of an upgrade")
	}
	return errors.New("the current database has no record of the upgrade it was made for")
}

// UpgradeNeverServed reports whether it is certain that no newer version ever
// worked with this database since the snapshot: it is from the last upgrade, and
// a step is missing that the first server of that upgrade needed before it could
// start. The row says what the last start wanted, so only the record beside the
// snapshot still knows what the first one did.
func UpgradeNeverServed(ctx context.Context, dbPath, snapshot string) bool {
	db, err := sql.Open("sqlite", readCurrent(dbPath))
	if err != nil {
		return false
	}
	defer db.Close()
	attempts, err := readAttempts(ctx, db)
	if err != nil || len(attempts) == 0 {
		return false
	}
	last := attempts[len(attempts)-1]
	if last.State != attemptConverting || last.Snapshot != filepath.Base(snapshot) || attemptDoubt(ctx, dbPath, last) != nil {
		return false
	}
	manifest, err := readManifest(snapshot)
	if err != nil || manifest.ID != last.ID {
		return false
	}
	done, err := ledgerOf(ctx, db)
	if err != nil {
		return false
	}
	for _, m := range migrations {
		step := appliedMigration{m.version, m.name}
		if !m.postDeploy && slices.Contains(manifest.Target, step) && !slices.Contains(done, step) {
			return true
		}
	}
	return false
}

func attemptDoubt(ctx context.Context, dbPath string, a upgradeAttempt) error {
	if err := checkAttemptSnapshot(ctx, filepath.Dir(dbPath), a); err != nil {
		return err
	}
	if a.Doubt != "" {
		return errors.New(a.Doubt + ", so it can be from the middle of an upgrade")
	}
	return nil
}

func attemptsOf(ctx context.Context, dbPath string) ([]upgradeAttempt, error) {
	db, err := sql.Open("sqlite", readCurrent(dbPath))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return readAttempts(ctx, db)
}

// closeStagedAttempts ends the attempt that a restored copy brings with it. The
// next upgrade is a new one with a new snapshot. Without finished upgrades the
// table goes too, and the copy has the schema that the older server left.
func closeStagedAttempts(path string) error {
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	if present, err := haveTables(staged, upgradeAttemptTable); err != nil || !present {
		return err
	}
	if _, err := staged.Exec(`DELETE FROM _upgrade_attempts WHERE state<>?`, attemptDone); err != nil {
		return fmt.Errorf("close the upgrade of the snapshot: %w", err)
	}
	var left int
	if err := staged.QueryRow(`SELECT count(*) FROM _upgrade_attempts`).Scan(&left); err != nil {
		return fmt.Errorf("close the upgrade of the snapshot: %w", err)
	}
	if left == 0 {
		if _, err := staged.Exec(`DROP TABLE _upgrade_attempts`); err != nil {
			return fmt.Errorf("close the upgrade of the snapshot: %w", err)
		}
	}
	if _, err := staged.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("checkpoint staged db: %w", err)
	}
	return staged.Close()
}
