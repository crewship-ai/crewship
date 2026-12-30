package database

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Snapshot describes one pre-migration snapshot on disk (written by
// SnapshotBeforeMigrate as "<db>.pre-migrate-v<from>-to-v<to>-<ts>.bak").
type Snapshot struct {
	Path        string    // absolute path to the .bak file
	Name        string    // base filename
	FromVersion int       // schema version the snapshot was taken AT
	ToVersion   int       // version the pending migration would have moved to
	TakenAt     time.Time // parsed from the filename timestamp (UTC)
	Size        int64     // bytes
}

// snapshotNameRE parses the SnapshotBeforeMigrate filename shape. The
// timestamp is goreleaser-free RFC3339-ish: 20060102T150405Z.
var snapshotNameRE = regexp.MustCompile(`\.pre-migrate-v(\d+)-to-v(\d+)-(\d{8}T\d{6}Z)\.bak$`)

// ListSnapshots returns the pre-migration snapshots that sit next to dbPath,
// newest first (by the timestamp encoded in the name, then mtime). Only files
// matching this DB's "<base>.pre-migrate-…-.bak" shape are returned, so an
// unrelated .bak in the same directory is never offered as a restore target.
func ListSnapshots(dbPath string) ([]Snapshot, error) {
	dir := filepath.Dir(dbPath)
	prefix := filepath.Base(dbPath) + ".pre-migrate-"

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < len(prefix) || name[:len(prefix)] != prefix {
			continue
		}
		m := snapshotNameRE.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		from, _ := strconv.Atoi(m[1])
		to, _ := strconv.Atoi(m[2])
		taken, _ := time.Parse("20060102T150405Z", m[3])
		var size int64
		if fi, err := e.Info(); err == nil {
			size = fi.Size()
		}
		out = append(out, Snapshot{
			Path:        filepath.Join(dir, name),
			Name:        name,
			FromVersion: from,
			ToVersion:   to,
			TakenAt:     taken,
			Size:        size,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TakenAt.After(out[j].TakenAt) })
	return out, nil
}

// RestoreSnapshot replaces the live database at dbPath with a pre-migration
// snapshot — the downgrade recovery path (pair with reinstalling the older
// binary; see the version-skew guard in Migrate). It:
//
//   - refuses any snapshotPath that isn't a pre-migrate snapshot belonging to
//     dbPath (so it can't clobber the DB with an arbitrary file),
//   - refuses, before it writes anything, when the snapshot would bring back
//     access that was removed or changed since, or when that cannot be
//     compared (*SnapshotAccessError, see CompareSnapshotAccess),
//   - copies the CURRENT db aside to "<db>.before-restore-<ts>-<unique>" first, so the
//     restore is itself reversible,
//   - removes the WAL/SHM sidecars so SQLite can't replay stale WAL frames
//     over the restored file,
//   - ends every CLI token of the snapshot that is not still active, unchanged,
//     in the database being replaced (see settleStagedCLITokens),
//   - then copies the snapshot into place.
//
// The caller MUST ensure crewshipd is not running against dbPath (a live
// server holds the DB open and would see a torn file). This function does not
// check that itself and cannot: it is a file operation with no view of who
// else has the database open.
//
// The CLI wrapper does check, by asking the database file for an exclusive
// lock — twice, since its confirmation prompt is unbounded and a supervised
// crewshipd can return while the operator reads it. Any other caller has to
// establish the same thing for itself; an earlier version of this comment
// said the wrapper "checks for a running local server", which described a
// port probe that had no relationship to dbPath at all.
func RestoreSnapshot(dbPath, snapshotPath string) error {
	_, err := RestoreSnapshotTokens(dbPath, snapshotPath)
	return err
}

// RestoreSnapshotTokens is RestoreSnapshot that also says which CLI tokens
// still work afterwards.
func RestoreSnapshotTokens(dbPath, snapshotPath string) (SnapshotCLITokens, error) {
	result, err := RestoreSnapshotReport(dbPath, snapshotPath)
	return result.Tokens, err
}

// RestoreSnapshotReport is RestoreSnapshot that also says what became of CLI
// tokens and of unfinished work.
func RestoreSnapshotReport(dbPath, snapshotPath string) (SnapshotRestore, error) {
	return RestoreSnapshotWithFiles(dbPath, snapshotPath, SnapshotFileOptions{})
}

// RestoreSnapshotWithFiles is RestoreSnapshotReport that also copies aside the
// files that the older server would delete. Without knowing where they are it
// restores only when there are none.
func RestoreSnapshotWithFiles(dbPath, snapshotPath string, options SnapshotFileOptions) (SnapshotRestore, error) {
	if err := checkSnapshotFile(dbPath, snapshotPath); err != nil {
		return SnapshotRestore{}, err
	}
	release, err := CopyCurrent(dbPath)
	if err != nil {
		return SnapshotRestore{}, err
	}
	defer release()
	access, err := CompareSnapshotAccess(dbPath, snapshotPath)
	if err != nil || len(access.Returns) > 0 {
		return SnapshotRestore{}, &SnapshotAccessError{Returns: access.Returns, Err: err}
	}
	work := readCurrentWork(dbPath, time.Now().UTC())
	if work.unread != nil {
		return SnapshotRestore{}, &SnapshotAccessError{Err: work.unread}
	}
	work.damaged, work.repair = len(access.Damaged) > 0, access.repair
	files, err := putFilesAside(dbPath, snapshotPath, options)
	if err != nil {
		return SnapshotRestore{Files: files}, fmt.Errorf("copy files aside before the restore: %w", err)
	}
	if options.BeforeSwap != nil {
		if err := options.BeforeSwap(); err != nil {
			return SnapshotRestore{Files: files}, err
		}
	}
	return swapSnapshotWith(dbPath, snapshotPath, work, files)
}

// checkSnapshotFile accepts only one of THIS db's pre-migrate snapshots.
func checkSnapshotFile(dbPath, snapshotPath string) error {
	valid := false
	if snaps, err := ListSnapshots(dbPath); err == nil {
		abs, _ := filepath.Abs(snapshotPath)
		for _, s := range snaps {
			if sabs, _ := filepath.Abs(s.Path); sabs == abs {
				valid = true
				break
			}
		}
	}
	if !valid {
		return fmt.Errorf("%q is not a pre-migration snapshot of %q (expected a \"%s.pre-migrate-*.bak\" file beside it)",
			snapshotPath, dbPath, filepath.Base(dbPath))
	}
	file, err := os.Open(snapshotPath)
	if err != nil {
		return fmt.Errorf("read snapshot: %w", err)
	}
	defer file.Close()
	// Cheap sanity: a SQLite file begins with "SQLite format 3\000".
	header := make([]byte, 16)
	if _, err := io.ReadFull(file, header); err != nil || string(header[:15]) != "SQLite format 3" {
		return fmt.Errorf("snapshot %q is not a SQLite database", snapshotPath)
	}
	if err := snapshotWhole(snapshotPath); err != nil {
		return fmt.Errorf("snapshot %q cannot be restored: %w", snapshotPath, err)
	}
	return nil
}

// swapSnapshot puts a checked snapshot in the place of the current database.
func swapSnapshot(dbPath, snapshotPath string) (SnapshotRestore, error) {
	return swapSnapshotWith(dbPath, snapshotPath, readCurrentWork(dbPath, time.Now().UTC()), SnapshotFiles{})
}

func swapSnapshotWith(dbPath, snapshotPath string, work currentWork, files SnapshotFiles) (SnapshotRestore, error) {
	result, swapped := SnapshotRestore{Files: files}, false
	keepAside := false
	if err := checkSnapshotFile(dbPath, snapshotPath); err != nil {
		return SnapshotRestore{}, err
	}

	snapData, err := os.ReadFile(snapshotPath)
	if err != nil {
		return SnapshotRestore{}, fmt.Errorf("read snapshot: %w", err)
	}

	// Not being able to read it is no reason to stop,
	// a damaged database is one of the reasons to restore. It only means that no
	// token can be proven.
	now := time.Now().UTC()
	current, unproven := activeCLITokens(currentPath(dbPath), now)
	if unproven != nil {
		current = nil
	}

	// Reversible: stash the current DB before touching anything. A read
	// failure here is FATAL — silently skipping the stash and then
	// overwriting would discard the one safety net exactly when the DB is
	// present. All fallible prep (validation, snapshot read, header check,
	// this stash, and staging the temp file below) happens BEFORE any
	// destructive step, so an error at any point leaves the live DB intact.
	if _, err := os.Stat(dbPath); err == nil {
		pattern := filepath.Base(dbPath) + ".before-restore-" + time.Now().UTC().Format("20060102T150405Z") + "-*"
		if result.Previous, err = putDatabaseAside(dbPath, pattern, work.damaged); err != nil {
			return SnapshotRestore{}, fmt.Errorf("stash current db before restore: %w", err)
		}
		// Without the swap the database is still in its place, and every other
		// attempt would leave one more copy of it.
		previous := result.Previous
		defer func() {
			if !swapped && !keepAside {
				removeDatabaseFiles(previous)
			}
		}()
	}

	// Stage the restored bytes to a temp file in the same dir first, so the
	// final swap is an atomic rename — a failure staging it leaves the live
	// DB untouched.
	tmp, err := writeRestoreTemp(filepath.Dir(dbPath), filepath.Base(dbPath)+".restore-tmp-*", snapData)
	if err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	defer os.Remove(tmp) // no-op after a successful rename
	defer func() {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			_ = os.Remove(tmp + suffix)
		}
	}()
	// The snapshot rewinds document content: give it a new document database
	// identity before it goes live, so the public Docs epoch changes and no
	// browser replays pending edits onto the older content (#5163).
	if !work.repair.empty() {
		if err := work.repair.apply(tmp); err != nil {
			return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
		}
		access, err := compareSnapshotAccess(dbPath, tmp, &work.repair)
		if err != nil || len(access.Returns) > 0 {
			return SnapshotRestore{}, &SnapshotAccessError{Returns: access.Returns, Err: err}
		}
		result.Chats, result.Composio, result.Ended, result.Suspended = access.Chats, access.Composio, access.Ended, access.Suspended
	}
	if err := closeStagedAttempts(tmp); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	if err := removeStagedSignIns(tmp); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	if result.Tokens, err = settleStagedCLITokens(tmp, current, now); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	if result.Work, err = settleStagedWork(tmp, work, now); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	if unproven != nil && result.Tokens.Revoked > 0 {
		result.Tokens.Warning = unprovenCLITokens("current database", unproven)
	}
	if err := rotateStagedDocumentIdentity(tmp); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}
	if err := checkStaged(tmp); err != nil {
		return SnapshotRestore{}, fmt.Errorf("stage restored db: %w", err)
	}

	if result.Record, err = writeRestoreRecord(dbPath, snapshotPath, result, now); err != nil {
		return SnapshotRestore{}, fmt.Errorf("write the restore record: %w", err)
	}
	record := result.Record
	defer func() {
		if !swapped {
			_ = os.Remove(record)
		}
	}()

	// The last step that can fail before the swap. The -wal file is written into
	// the database and not only removed: a crash between that and the swap would
	// leave the old database without its last work, and nobody would see it.
	if _, err := os.Stat(dbPath); err == nil {
		if left, err := UnfinishedFiles(dbPath); err != nil {
			return SnapshotRestore{}, err
		} else if left {
			if err := foldWAL(dbPath); err != nil {
				keepAside = true
				return SnapshotRestore{}, fmt.Errorf("write the -wal file of the current database into it: %w. The database was not replaced. The copy is at %s; keep its -wal file too, if there is one", err, result.Previous)
			}
		}
	}
	// Drop WAL/SHM so a stale WAL isn't replayed over the restored file, then
	// atomically swap the staged copy into place. If the rename fails the
	// original DB file is still present (rename never partially applies).
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !os.IsNotExist(err) {
			return SnapshotRestore{}, fmt.Errorf("remove %s%s: %w", dbPath, suffix, err)
		}
	}
	if restoreStep != nil {
		restoreStep(tmp)
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		return SnapshotRestore{}, fmt.Errorf("swap restored db into place: %w", err)
	}
	swapped = true
	if err := syncResetDirectory(filepath.Dir(dbPath)); err != nil {
		result.Unsynced = err
	}
	return result, nil
}

// restoreStep is set by tests, to stop between the removal of the -wal file and
// the swap. It gets the staged file.
var restoreStep func(staged string)

// checkStaged reads the whole prepared copy once more before it goes live.
func checkStaged(path string) error {
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	problem, err := integrityProblem(context.Background(), staged)
	if err != nil {
		return err
	}
	if problem != "" {
		return fmt.Errorf("the prepared copy is damaged: %s", problem)
	}
	return staged.Close()
}

// removeStagedSignIns drops the browser sessions stored in the staged copy and
// the numbers of the browsers that opened them. They are as old as the
// snapshot, so everybody signs in again. A snapshot from before either table
// has none.
func removeStagedSignIns(path string) error {
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	if _, err := staged.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		return fmt.Errorf("remove stored sign-ins: %w", err)
	}
	for _, table := range strings.Fields(clearedSignIns) {
		var present bool
		if err := staged.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`, table).Scan(&present); err != nil {
			return fmt.Errorf("find stored sign-ins: %w", err)
		}
		if !present {
			continue
		}
		if _, err := staged.Exec(`DELETE FROM ` + table); err != nil { // nosemgrep: gosql-sqli — table names are constants
			return fmt.Errorf("remove stored sign-ins: %w", err)
		}
	}
	if _, err := staged.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("checkpoint staged db: %w", err)
	}
	return staged.Close()
}

// rotateStagedDocumentIdentity writes a fresh document database identity into
// the staged copy, also when the snapshot was taken before the identity's first
// use. A snapshot from before the table needs nothing: its migration creates
// the table empty and first use creates a fresh identity.
func rotateStagedDocumentIdentity(path string) error {
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	if _, err = staged.Exec(`INSERT INTO document_database_identity(id,value) VALUES(1,lower(hex(randomblob(16)))) ON CONFLICT(id) DO UPDATE SET value=excluded.value`); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return fmt.Errorf("rotate document database identity: %w", err)
	}
	if _, err = staged.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("checkpoint staged db: %w", err)
	}
	return staged.Close()
}

// Allocate each restore file exclusively: a predictable name can already be
// a symlink or a rollback copy from another restore in the same second.
func writeRestoreTemp(dir, pattern string, data []byte) (path string, err error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	path = file.Name()
	defer func() {
		_ = file.Close()
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if _, err = file.Write(data); err != nil {
		return path, err
	}
	if err = file.Sync(); err != nil {
		return path, err
	}
	if err = file.Close(); err != nil {
		return path, err
	}
	return path, nil
}
