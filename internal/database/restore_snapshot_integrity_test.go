package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// hideFromIndex adds rows to a table that one of its indexes does not have. A
// query that uses the index leaves them out and reports no error.
func hideFromIndex(t *testing.T, dbPath, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	var name, text string
	var page, version int
	require.NoError(t, db.QueryRow(`SELECT name,rootpage,sql FROM sqlite_master WHERE type='index' AND tbl_name=? AND sql IS NOT NULL AND sql NOT LIKE '%WHERE%' ORDER BY name LIMIT 1`, table).Scan(&name, &page, &text), table)
	require.NoError(t, db.QueryRow(`PRAGMA schema_version`).Scan(&version))
	_, err = db.Exec(fmt.Sprintf(`PRAGMA writable_schema=ON; DELETE FROM sqlite_master WHERE name='%s'; PRAGMA schema_version=%d; PRAGMA writable_schema=OFF`, name, version+1))
	require.NoError(t, err)
	require.NoError(t, db.Close())
	fillTables(t, dbPath, []string{table})
	db, err = sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA writable_schema=ON`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('index',?,?,?,?)`, name, table, page, text)
	require.NoError(t, err)
	_, err = db.Exec(fmt.Sprintf(`PRAGMA schema_version=%d; PRAGMA writable_schema=OFF; PRAGMA wal_checkpoint(TRUNCATE)`, version+100))
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

// A row that is missing only in an index raises no error anywhere, so the
// check has to find it before the restore decides by such a table.
func TestRestoreSnapshotStopsAtAnIndexThatHidesRows(t *testing.T) {
	db, snapshot := accessFixture(t)
	whole, err := os.ReadFile(db)
	require.NoError(t, err)
	old, err := os.ReadFile(snapshot)
	require.NoError(t, err)
	for _, tc := range []struct {
		table        string
		snapshot, ok bool
	}{
		{"attachments", false, false}, {"page_grants", false, false}, {"credential_audit", false, false}, {"memory_versions", false, false},
		{"pipeline_run_artifacts", false, false}, {"conversation_messages", false, false}, {"pending_runs", false, false},
		{"attachments", true, false}, {"audit_logs", true, false},
		{"audit_logs", false, true},
	} {
		name := tc.table
		if tc.snapshot {
			name = "snapshot " + name
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			current := filepath.Join(dir, filepath.Base(db))
			before := filepath.Join(dir, filepath.Base(snapshot))
			require.NoError(t, os.WriteFile(current, whole, 0o600))
			require.NoError(t, os.WriteFile(before, old, 0o600))
			damaged := current
			if tc.snapshot {
				damaged = before
			}
			hideFromIndex(t, damaged, tc.table)
			require.Error(t, DatabaseDamage(context.Background(), damaged))
			now, err := os.ReadFile(current)
			require.NoError(t, err)

			access, err := CompareSnapshotAccess(current, before)
			_, restoreErr := RestoreSnapshotReport(current, before)
			if tc.ok {
				require.NoError(t, err)
				require.Equal(t, []string{tc.table}, access.Damaged)
				require.NoError(t, restoreErr)
				require.NoError(t, DatabaseDamage(context.Background(), current))
				return
			}
			for _, err := range []error{err, restoreErr} {
				var damage *DamageError
				require.ErrorAs(t, err, &damage)
				require.Equal(t, tc.snapshot, damage.Snapshot)
			}
			after, err := os.ReadFile(current)
			require.NoError(t, err)
			require.True(t, bytes.Equal(now, after), "the database must stay")
			left, err := filepath.Glob(current + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

// Damage that belongs to no table stops the restore also when a table that
// decides nothing is damaged at the same time.
func TestRestoreSnapshotStopsAtDamageOutsideOfTables(t *testing.T) {
	for _, side := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged record too %v", side), func(t *testing.T) {
			db, snapshot := accessFixture(t)
			live, err := sql.Open("sqlite", db)
			require.NoError(t, err)
			_, err = live.Exec(`CREATE TABLE filler(v BLOB); INSERT INTO filler VALUES(zeroblob(40000)); DROP TABLE filler; PRAGMA wal_checkpoint(TRUNCATE)`)
			require.NoError(t, err)
			require.NoError(t, live.Close())
			if side {
				hideFromIndex(t, db, "audit_logs")
			}
			// The header says that no page is free, so free pages belong to nothing.
			file, err := os.OpenFile(db, os.O_RDWR, 0)
			require.NoError(t, err)
			_, err = file.WriteAt(make([]byte, 8), 32)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			before, err := os.ReadFile(db)
			require.NoError(t, err)

			_, err = CompareSnapshotAccess(db, snapshot)
			var damage *DamageError
			require.ErrorAs(t, err, &damage)
			require.Empty(t, damage.Table)
			require.Contains(t, damage.Problem, "never used")
			require.Error(t, RestoreSnapshot(db, snapshot))
			after, err := os.ReadFile(db)
			require.NoError(t, err)
			require.True(t, bytes.Equal(before, after))
		})
	}
}

// A sound table that this version does not know stops the restore as well.
func TestRestoreSnapshotStopsAtAnUnknownTable(t *testing.T) {
	for _, where := range []string{"current database", "snapshot"} {
		t.Run(where, func(t *testing.T) {
			db, snapshot := accessFixture(t)
			name := db
			if where == "snapshot" {
				name = snapshot
			}
			changed, err := sql.Open("sqlite", name)
			require.NoError(t, err)
			_, err = changed.Exec(`CREATE TABLE door_keys(owner TEXT); PRAGMA wal_checkpoint(TRUNCATE)`)
			require.NoError(t, err)
			require.NoError(t, changed.Close())
			_, err = CompareSnapshotAccess(db, snapshot)
			require.ErrorContains(t, err, where+": there are tables this version does not know: door_keys")
			require.Error(t, RestoreSnapshot(db, snapshot))
		})
	}
}

// What the released version has must not be unknown.
func TestRestoreSnapshotKnowsTheTablesOfTheReleasedVersion(t *testing.T) {
	name := filepath.Join(t.TempDir(), "crewship.db")
	db, err := Open("file:" + name)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, applyMigrationsUpTo(t.Context(), db.DB, rc5Version, slog.New(slog.DiscardHandler)))
	require.NoError(t, knownTables(db.DB))
	// An upgrade can stop after any of its steps, and the way back stays open.
	log := slog.New(slog.DiscardHandler)
	require.NoError(t, captureUpgradeChoices(t.Context(), db.DB))
	steps := upgradeSteps()
	for i := range steps {
		require.NoError(t, knownTables(db.DB), "before %s", steps[i].name)
		_, err := applyRegistryCount(t.Context(), db.DB, steps[:i+1], log)
		require.NoError(t, err)
	}
	require.NoError(t, knownTables(db.DB))
}

// A database that a killed server left is read from a copy: a restore that
// stops changes neither it nor its -wal and -shm files.
func TestRestoreSnapshotThatStopsLeavesEveryFile(t *testing.T) {
	db, snapshot := accessFixture(t)
	killed := killedDatabase(t, db, snapshot, `CREATE TABLE door_keys(owner TEXT)`)
	contents := func() map[string]string {
		files := map[string]string{}
		names, err := filepath.Glob(killed + "*")
		require.NoError(t, err)
		for _, name := range names {
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			files[filepath.Base(name)] = string(data)
		}
		return files
	}
	before := contents()
	require.Len(t, before, 4) // the database, -wal, -shm and the snapshot
	release, err := CopyCurrent(killed)
	require.NoError(t, err)
	_, err = CompareSnapshotAccess(killed, filepath.Join(filepath.Dir(killed), filepath.Base(snapshot)))
	require.ErrorContains(t, err, "door_keys") // it is only in the -wal file
	require.NoError(t, DatabaseDamage(context.Background(), killed))
	_, _, err = LostCrews(killed, snapshot)
	require.NoError(t, err)
	_, err = UsedContainers(killed)
	require.NoError(t, err)
	_, _ = DefaultSnapshot(context.Background(), killed)
	_, err = PlanSnapshotFiles(killed, snapshot, SnapshotFileOptions{})
	require.NoError(t, err)
	release()
	require.Error(t, RestoreSnapshot(killed, filepath.Join(filepath.Dir(killed), filepath.Base(snapshot))))
	require.Equal(t, before, contents())
	require.Equal(t, killed, currentPath(killed))
}

func TestCopyCurrentCountsTheRoom(t *testing.T) {
	db, snapshot := accessFixture(t)
	killed := killedDatabase(t, db, snapshot, `CREATE TABLE x(v TEXT)`)
	free := freeBytes
	t.Cleanup(func() { freeBytes = free })
	freeBytes = func(string) (int64, error) { return 1 << 20, nil }
	_, err := CopyCurrent(killed)
	require.ErrorContains(t, err, "not enough free space")
	left, err := filepath.Glob(killed + ".reading-*")
	require.NoError(t, err)
	require.Empty(t, left)
}

// killedDatabase copies the files as a killed server leaves them, with the
// change only in the -wal file.
func killedDatabase(t *testing.T, db, snapshot, change string) string {
	t.Helper()
	live, err := sql.Open("sqlite", db)
	require.NoError(t, err)
	defer live.Close()
	live.SetMaxOpenConns(1)
	_, err = live.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; ` + change)
	require.NoError(t, err)
	dir := t.TempDir()
	for _, name := range []string{db, db + "-wal", db + "-shm", snapshot} {
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		require.NotEmpty(t, data)
		require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.Base(name)), data, 0o600))
	}
	return filepath.Join(dir, filepath.Base(db))
}

// The copy that is put aside has what was only in the -wal file.
func TestRestoreSnapshotKeepsWhatIsOnlyInTheWAL(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged %v", damaged), func(t *testing.T) {
			db, snapshot := accessFixture(t)
			if damaged {
				hideFromIndex(t, db, "audit_logs")
			}
			killed := killedDatabase(t, db, snapshot, `INSERT INTO labels(id,workspace_id,name) SELECT 'last-work',id,'kept' FROM workspaces LIMIT 1`)
			old := filepath.Join(filepath.Dir(killed), filepath.Base(snapshot))
			wal, err := os.ReadFile(killed + "-wal")
			require.NoError(t, err)

			// A crash just before the swap leaves a whole database, and the
			// copy of it.
			restoreStep = func(string) { panic("crash") }
			t.Cleanup(func() { restoreStep = nil })
			require.PanicsWithValue(t, "crash", func() { _, _ = RestoreSnapshotReport(killed, old) })
			restoreStep = nil
			require.Equal(t, 1, countAt(t, killed, `SELECT count(*) FROM labels WHERE id='last-work'`))

			killed = killedDatabase(t, db, snapshot, `UPDATE labels SET name='kept twice' WHERE id='last-work'`)
			old = filepath.Join(filepath.Dir(killed), filepath.Base(snapshot))
			restored, err := RestoreSnapshotReport(killed, old)
			require.NoError(t, err)
			aside, err := os.ReadFile(restored.Previous + "-wal")
			if damaged {
				require.NoError(t, err)
				require.NotEmpty(t, aside)
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			require.NotEmpty(t, wal)
			require.Equal(t, 1, countAt(t, restored.Previous, `SELECT count(*) FROM labels WHERE name='kept twice'`))
			require.Zero(t, countAt(t, killed, `SELECT count(*) FROM labels WHERE id='last-work'`))
			require.NoFileExists(t, killed+"-wal")
		})
	}
}

// The last work stays readable under the name of the database when the restore
// fails at its very end: SQLite cannot write the -wal file into it, somebody
// has it open, or the swap itself fails.
func TestRestoreSnapshotThatFailsAtTheEndKeepsTheLastWork(t *testing.T) {
	write := foldWAL
	t.Cleanup(func() { foldWAL, restoreStep = write, nil })
	const lastWork = `SELECT count(*) FROM labels WHERE id='last-work'`
	for _, tc := range []struct {
		name string
		fold error
	}{{"it cannot be written", errors.New("disk I/O error")}, {"it is in use", errWALInUse}, {"the swap fails", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			db, snapshot := accessFixture(t)
			killed := killedDatabase(t, db, snapshot, `INSERT INTO labels(id,workspace_id,name) SELECT 'last-work',id,'kept' FROM workspaces LIMIT 1`)
			before := map[string][]byte{}
			for _, suffix := range []string{"", "-wal"} {
				data, err := os.ReadFile(killed + suffix)
				require.NoError(t, err)
				before[suffix] = data
			}
			if tc.fold != nil {
				foldWAL = func(path string) error {
					if path == killed {
						return tc.fold
					}
					return write(path)
				}
			} else {
				restoreStep = func(staged string) { require.NoError(t, os.Remove(staged)) }
			}
			_, err := RestoreSnapshotReport(killed, filepath.Join(filepath.Dir(killed), filepath.Base(snapshot)))
			foldWAL, restoreStep = write, nil
			require.Error(t, err)
			aside, globErr := filepath.Glob(killed + ".before-restore-*")
			require.NoError(t, globErr)
			if tc.fold == nil {
				require.ErrorContains(t, err, "swap restored db into place")
				require.Empty(t, aside)
			} else {
				require.ErrorIs(t, err, tc.fold)
				require.Len(t, aside, 1)
				require.ErrorContains(t, err, aside[0])
				require.Equal(t, 1, countAt(t, aside[0], lastWork))
				for suffix, data := range before {
					now, err := os.ReadFile(killed + suffix)
					require.NoError(t, err)
					require.True(t, bytes.Equal(data, now), "the file %q changed", suffix)
				}
			}
			require.Equal(t, 1, countAt(t, killed, lastWork))
		})
	}
}

// Only the copy cannot be written into: it stays with its -wal file, and the
// restore goes on.
func TestRestoreSnapshotKeepsACopyThatCannotBeWritten(t *testing.T) {
	write := foldWAL
	t.Cleanup(func() { foldWAL = write })
	db, snapshot := accessFixture(t)
	killed := killedDatabase(t, db, snapshot, `INSERT INTO labels(id,workspace_id,name) SELECT 'last-work',id,'kept' FROM workspaces LIMIT 1`)
	wal, err := os.ReadFile(killed + "-wal")
	require.NoError(t, err)
	foldWAL = func(path string) error {
		if path == killed {
			return write(path)
		}
		return errors.New("disk I/O error")
	}
	restored, err := RestoreSnapshotReport(killed, filepath.Join(filepath.Dir(killed), filepath.Base(snapshot)))
	require.NoError(t, err)
	aside, err := os.ReadFile(restored.Previous + "-wal")
	require.NoError(t, err)
	require.True(t, bytes.Equal(wal, aside))
	require.Equal(t, 1, countAt(t, restored.Previous, `SELECT count(*) FROM labels WHERE id='last-work'`))
	require.Zero(t, countAt(t, killed, `SELECT count(*) FROM labels WHERE id='last-work'`))
}

func countAt(t *testing.T, path, query string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var n int
	require.NoError(t, db.QueryRow(query).Scan(&n))
	return n
}

// A table that the restore reads must not count as one that decides nothing.
func TestDecidingTablesNamesEveryTableTheRestoreReads(t *testing.T) {
	files, err := filepath.Glob("restore_snapshot*.go")
	require.NoError(t, err)
	comment := regexp.MustCompile(`(?m)^\s*//.*$|\s//\s.*$`)
	text := regexp.MustCompile("`[^`]*`|\"(?:[^\"\\\\\n]|\\\\.)*\"")
	word := regexp.MustCompile(`[a-z_0-9]+`)
	classes, deciding := snapshotTables(), strings.Fields(decidingTables)
	for _, name := range append(files, "upgrade_attempt.go") {
		if strings.HasSuffix(name, "_test.go") || name == "restore_snapshot_tables.go" {
			continue
		}
		source, err := os.ReadFile(name)
		require.NoError(t, err)
		for _, literal := range text.FindAllString(comment.ReplaceAllString(string(source), ""), -1) {
			for _, table := range word.FindAllString(literal, -1) {
				class := classes[table].class
				if (class == tableNoAccess || class == tableLimit) && !slices.Contains(strings.Fields(sqliteTables), table) {
					require.True(t, slices.Contains(deciding, table), "%s reads %s: add it to decidingTables", name, table)
				}
			}
		}
	}
	for _, table := range deciding {
		require.Contains(t, classes, table)
	}
}
