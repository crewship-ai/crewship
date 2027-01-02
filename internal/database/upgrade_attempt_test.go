package database

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var quiet = slog.New(slog.DiscardHandler)

type attemptRig struct {
	t    *testing.T
	db   *DB
	path string
}

func newAttemptRig(t *testing.T) *attemptRig {
	db, path := upgradeFixture(t)
	mustExec(t, db.DB, accessSeed)
	return &attemptRig{t, db, path}
}

func (r *attemptRig) reopen() {
	r.t.Helper()
	if r.db != nil {
		_ = r.db.Close()
	}
	db, err := Open("file:" + r.path)
	require.NoError(r.t, err)
	r.t.Cleanup(func() { db.Close() })
	r.db = db
}

func (r *attemptRig) protect() error { return SnapshotBeforeMigrate(r.t.Context(), r.db, quiet) }

// step runs the first n migrations of the upgrade, as a server that is killed
// in the middle of them does.
func (r *attemptRig) step(n int) {
	r.t.Helper()
	_, err := applyRegistryCount(r.t.Context(), r.db.DB, upgradeSteps()[:n], quiet)
	require.NoError(r.t, err)
}

func (r *attemptRig) finish() {
	r.t.Helper()
	require.NoError(r.t, Migrate(r.t.Context(), r.db.DB, quiet))
	require.NoError(r.t, RunPostDeployMigrations(r.t.Context(), r.db.DB, quiet))
	require.NoError(r.t, FinishUpgrade(r.t.Context(), r.db, quiet))
}

func (r *attemptRig) snapshots() []Snapshot {
	r.t.Helper()
	found, err := ListSnapshots(r.path)
	require.NoError(r.t, err)
	return found
}

func (r *attemptRig) state() string {
	r.t.Helper()
	last, err := lastAttempt(r.t.Context(), r.db.DB)
	require.NoError(r.t, err)
	if last == nil {
		return ""
	}
	return last.State
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, data, 0o600))
}

// However often an upgrade is killed, the way back is the one snapshot from
// before it.
func TestInterruptedUpgradeKeepsOneSnapshotFromBefore(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	first := r.snapshots()[0].Path
	digest, err := fileDigest(first)
	require.NoError(t, err)
	for i := range 12 {
		r.step(i + 1)
		r.reopen()
		require.NoError(t, r.protect())
		require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
		require.Equal(t, attemptConverting, r.state())
	}
	r.finish()
	require.Equal(t, attemptDone, r.state())
	require.Len(t, r.snapshots(), 1)
	now, err := fileDigest(first)
	require.NoError(t, err)
	require.Equal(t, digest, now)
	usual, err := DefaultSnapshot(t.Context(), r.path)
	require.NoError(t, err)
	require.Equal(t, first, usual)

	require.NoError(t, r.db.Close())
	_, err = RestoreSnapshotReport(r.path, usual)
	require.NoError(t, err)
	r.reopen()
	require.Equal(t, rc5Version, upgradeInt(t, r.db.DB, `SELECT max(version) FROM _migrations`))
	require.Zero(t, upgradeInt(t, r.db.DB, `SELECT count(*) FROM sqlite_master WHERE name='_upgrade_attempts'`), "the older server gets the schema it left")
}

// A crash while the copy is made leaves nothing that is offered, and the next
// start does not add to it.
func TestCrashBeforeTheFirstMigration(t *testing.T) {
	r := newAttemptRig(t)
	for range 12 {
		// The copy is not published yet.
		source, err := ledgerOf(t.Context(), r.db.DB)
		require.NoError(t, err)
		name, err := freeSnapshotName(r.path, source, declaredMigrations())
		require.NoError(t, err)
		require.NoError(t, putAttempt(t.Context(), r.db.DB, upgradeAttempt{ID: newAttemptID(), State: attemptPrepared, Snapshot: name, Source: source, Target: declaredMigrations()}))
		require.NoError(t, os.WriteFile(partialSnapshot(r.path), []byte("half"), 0o600))
		require.NoError(t, os.WriteFile(partialSnapshot(r.path)+"-journal", []byte("half"), 0o600))
		require.Empty(t, r.snapshots())
		r.reopen()
	}
	// It is published, but the write that says so never happens. Nothing else
	// may be written here: a crash does not touch the database either.
	mustExec(t, r.db.DB, `CREATE TRIGGER killed BEFORE UPDATE ON _upgrade_attempts BEGIN SELECT RAISE(ABORT,'killed'); END`)
	for range 12 {
		require.ErrorContains(t, r.protect(), "killed")
		require.Len(t, r.snapshots(), 1)
		require.Equal(t, attemptPrepared, r.state())
		r.reopen()
	}
	left, err := filepath.Glob(r.path + ".snapshot-partial*")
	require.NoError(t, err)
	require.Empty(t, left)

	// The start after such a crash continues with the same snapshot. The
	// snapshot is the database of that moment, page by page.
	r = newAttemptRig(t)
	require.NoError(t, r.protect())
	first := r.snapshots()[0].Path
	for range 3 {
		require.NoError(t, r.db.Close())
		copyFile(t, first, r.path)
		r.reopen()
		require.Equal(t, attemptPrepared, r.state())
		require.NoError(t, r.protect())
		require.Equal(t, attemptConverting, r.state())
		require.Len(t, r.snapshots(), 1)
	}
	r.finish()
	usual, err := DefaultSnapshot(t.Context(), r.path)
	require.NoError(t, err)
	require.Equal(t, first, usual)
}

// Work done in the older version after a return is not lost by the next one,
// whether the return was made by the command or by hand.
func TestNextUpgradeAfterAReturnMakesANewSnapshot(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		t.Run(fmt.Sprintf("by hand %t", byHand), func(t *testing.T) {
			r := newAttemptRig(t)
			require.NoError(t, r.protect())
			r.finish()
			old := r.snapshots()[0].Path
			require.NoError(t, r.db.Close())
			if byHand {
				copyFile(t, old, r.path)
				for _, suffix := range []string{"-wal", "-shm"} {
					_ = os.Remove(r.path + suffix)
				}
			} else {
				_, err := RestoreSnapshotReport(r.path, old)
				require.NoError(t, err)
			}
			r.reopen()
			mustExec(t, r.db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('week','A week of work','week')`)
			require.NoError(t, r.protect())
			require.Len(t, r.snapshots(), 2)
			r.finish()
			usual, err := DefaultSnapshot(t.Context(), r.path)
			require.NoError(t, err)
			require.NotEqual(t, old, usual)
			require.NoError(t, r.db.Close())
			_, err = RestoreSnapshotReport(r.path, usual)
			require.NoError(t, err)
			r.reopen()
			require.Equal(t, 1, upgradeInt(t, r.db.DB, `SELECT count(*) FROM workspaces WHERE id='week'`))
			require.Error(t, SnapshotDoubt(t.Context(), r.path, old), "nothing in this database vouches for it")
		})
	}
}

// A crash between the last migration and the record of it, with nothing left to
// migrate on the next start.
func TestUpgradeIsRecordedAsDoneOnTheNextStart(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	require.NoError(t, Migrate(t.Context(), r.db.DB, quiet))
	require.NoError(t, RunPostDeployMigrations(t.Context(), r.db.DB, quiet))
	require.Equal(t, attemptConverting, r.state())
	r.reopen()
	require.NoError(t, r.protect())
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptDone, r.state())
	require.Len(t, r.snapshots(), 1)
}

// The upgrade is not done while a migration that runs after the start is left.
func TestUpgradeIsNotDoneBeforeTheBackfill(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	require.NoError(t, Migrate(t.Context(), r.db.DB, quiet))
	was := migrations
	t.Cleanup(func() { migrations = was })
	backfill := migration{version: was[len(was)-1].version + 1, name: "backfill", postDeploy: true, sql: `UPDATE users SET full_name=full_name`}
	migrations = append(append([]migration{}, was...), backfill)
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptConverting, r.state())
	r.reopen()
	require.NoError(t, r.protect(), "a newer version finishes the same upgrade")
	require.Len(t, r.snapshots(), 1)

	// A gap below the newest migration, and one under another name.
	mustExec(t, r.db.DB, fmt.Sprintf(`INSERT INTO _migrations(version,name) VALUES(%d,'other')`, backfill.version))
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptConverting, r.state())
	mustExec(t, r.db.DB, fmt.Sprintf(`UPDATE _migrations SET name='backfill' WHERE version=%d`, backfill.version))
	gap := was[len(was)-3]
	mustExec(t, r.db.DB, fmt.Sprintf(`DELETE FROM _migrations WHERE version=%d`, gap.version))
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptConverting, r.state())
	mustExec(t, r.db.DB, fmt.Sprintf(`INSERT INTO _migrations(version,name) VALUES(%d,'%s')`, gap.version, gap.name))
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptDone, r.state())
}

// A start in the middle of an upgrade stops when its snapshot is not there or
// is not the one it made.
func TestInterruptedUpgradeStopsWithoutItsSnapshot(t *testing.T) {
	for name, breakIt := range map[string]func(t *testing.T, snapshot string){
		"missing":       func(t *testing.T, s string) { require.NoError(t, os.Remove(s)) },
		"no manifest":   func(t *testing.T, s string) { require.NoError(t, os.Remove(manifestPath(s))) },
		"empty":         func(t *testing.T, s string) { require.NoError(t, os.WriteFile(s, nil, 0o600)) },
		"cut short":     func(t *testing.T, s string) { require.NoError(t, os.Truncate(s, 8192)) },
		"unfinished":    func(t *testing.T, s string) { require.NoError(t, os.WriteFile(s+"-journal", []byte("x"), 0o600)) },
		"other content": func(t *testing.T, s string) { execAt(t, s, `DELETE FROM workspace_members`) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newAttemptRig(t)
			require.NoError(t, r.protect())
			r.step(3)
			breakIt(t, r.snapshots()[0].Path)
			r.reopen()
			require.ErrorContains(t, r.protect(), "cannot be used")
			_, err := DefaultSnapshot(t.Context(), r.path)
			require.Error(t, err)
			t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "1")
			require.NoError(t, r.protect())
			r.finish()
			_, err = DefaultSnapshot(t.Context(), r.path)
			require.Error(t, err)
		})
	}
}

// Moved as a whole the database keeps its way back. Moved alone it has none.
func TestSnapshotMovesWithTheDatabase(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	r.finish()
	snapshot := r.snapshots()[0].Path
	require.NoError(t, r.db.Close())
	whole, alone := t.TempDir(), t.TempDir()
	for _, file := range []string{r.path, snapshot, manifestPath(snapshot)} {
		copyFile(t, file, filepath.Join(whole, filepath.Base(file)))
	}
	copyFile(t, r.path, filepath.Join(alone, filepath.Base(r.path)))
	usual, err := DefaultSnapshot(t.Context(), filepath.Join(whole, filepath.Base(r.path)))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(whole, filepath.Base(snapshot)), usual)
	_, err = DefaultSnapshot(t.Context(), filepath.Join(alone, filepath.Base(r.path)))
	require.Error(t, err)
}

// An upgrade without a snapshot is remembered as one.
func TestUpgradeWithoutASnapshotHasNoWayBack(t *testing.T) {
	r := newAttemptRig(t)
	t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "1")
	require.NoError(t, r.protect())
	r.step(3)
	t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "")
	r.reopen()
	for range 3 {
		require.NoError(t, r.protect())
	}
	r.finish()
	require.Len(t, r.snapshots(), 1)
	_, err := DefaultSnapshot(t.Context(), r.path)
	require.ErrorContains(t, err, "without a snapshot")
	require.ErrorContains(t, SnapshotDoubt(t.Context(), r.path, r.snapshots()[0].Path), "middle of an upgrade")
}

// An older version that was killed in the middle left no record. The snapshot
// that this version then makes is not taken for the one from before.
func TestUpgradeBegunByAnOlderVersionIsNotProven(t *testing.T) {
	for _, mark := range []bool{true, false} {
		t.Run(fmt.Sprintf("unfinished mark %t", mark), func(t *testing.T) {
			r := newAttemptRig(t)
			old := fmt.Sprintf("%s.pre-migrate-v%d-to-v%d-20261220T100000Z.bak", r.path, rc5Version, maxKnownMigrationVersion())
			require.NoError(t, snapshotDatabase(t.Context(), r.db.DB, old))
			r.step(5)
			require.NoError(t, setAnalyzeOwed(t.Context(), r.db.DB, mark))
			if mark {
				require.NoError(t, os.Remove(old))
			}
			require.NoError(t, r.protect())
			r.finish()
			_, err := DefaultSnapshot(t.Context(), r.path)
			require.ErrorContains(t, err, "middle of an upgrade")
			if !mark {
				require.ErrorContains(t, SnapshotDoubt(t.Context(), r.path, old), "older version")
				require.FileExists(t, old)
			}
		})
	}
}

// From before rc.5: a whole ledger is proven, one with a gap is not.
func TestUpgradeFromAnOlderDatabase(t *testing.T) {
	for _, gap := range []bool{false, true} {
		t.Run(fmt.Sprintf("gap %t", gap), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "old.db")
			db, err := Open("file:" + path)
			require.NoError(t, err)
			r := &attemptRig{t, db, path}
			t.Cleanup(func() { r.db.Close() })
			require.NoError(t, applyMigrationsUpTo(t.Context(), db.DB, 150, quiet))
			if gap {
				mustExec(t, db.DB, `DELETE FROM _migrations WHERE version=149`)
			}
			require.NoError(t, r.protect())
			_, err = DefaultSnapshot(t.Context(), r.path)
			if gap {
				require.ErrorContains(t, err, "migration 149 is missing")
				return
			}
			require.NoError(t, err)
		})
	}
}

// An older version was killed in a migration that runs after the start. It
// changed rows and left the ledger as it was.
func TestInterruptedOldBackfillIsNotProven(t *testing.T) {
	for name, version := range map[string]func(last int) int{
		"the newest of its version": func(last int) int { return last + 1 },
		"below the newest":          func(last int) int { return last - 1 },
	} {
		t.Run(name, func(t *testing.T) {
			r := newAttemptRig(t)
			backfill := migration{version: version(rc5Version), name: "backfill", postDeploy: true, sql: `UPDATE users SET full_name=full_name`}
			was := migrations
			t.Cleanup(func() { migrations = was })
			migrations = slices.Clone(was)
			at := slices.IndexFunc(migrations, func(m migration) bool { return m.version > backfill.version })
			migrations = slices.Insert(migrations, at, backfill)
			old := fmt.Sprintf("%s.pre-migrate-v%d-to-v%d-20261220T100000Z.bak", r.path, rc5Version, max(rc5Version, backfill.version))
			require.NoError(t, snapshotDatabase(t.Context(), r.db.DB, old))
			mustExec(t, r.db.DB, `UPDATE users SET full_name='changed by the backfill' WHERE id='u1'`)

			require.NoError(t, r.protect())
			_, err := DefaultSnapshot(t.Context(), r.path)
			require.ErrorContains(t, err, "maybe did not finish")
			for _, s := range r.snapshots() {
				require.Error(t, SnapshotDoubt(t.Context(), r.path, s.Path))
			}
		})
	}
}

// A version in between has all of its own migrations, but not those of the
// upgrade that was interrupted.
func TestVersionInBetweenDoesNotFinishTheUpgrade(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	r.step(5)
	first := r.snapshots()[0].Path
	was := migrations
	t.Cleanup(func() { migrations = was })
	between := upgradeSteps()[4].version
	migrations = slices.DeleteFunc(slices.Clone(was), func(m migration) bool { return m.version > between })
	r.reopen()
	require.ErrorContains(t, r.protect(), "Start the newer version")
	require.NoError(t, FinishUpgrade(t.Context(), r.db, quiet))
	require.Equal(t, attemptConverting, r.state())
	last, err := lastAttempt(t.Context(), r.db.DB)
	require.NoError(t, err)
	require.Len(t, last.Target, len(was), "the smaller set must not replace the one of the upgrade")

	// The same version numbers under another name are not the same upgrade.
	migrations = slices.Clone(was)
	migrations[len(migrations)-1].name = "other"
	require.ErrorContains(t, r.protect(), "does not know its migration")

	migrations = was
	require.NoError(t, r.protect())
	r.finish()
	usual, err := DefaultSnapshot(t.Context(), r.path)
	require.NoError(t, err)
	require.Equal(t, first, usual)
	require.Len(t, r.snapshots(), 1)
}

// The late copy of an upgrade that began without one is made once, however
// often the server is killed around it.
func TestLateSnapshotIsNotMadeAgain(t *testing.T) {
	r := newAttemptRig(t)
	t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "1")
	require.NoError(t, r.protect())
	r.step(3)
	t.Setenv("CREWSHIP_SKIP_MIGRATION_BACKUP", "")
	for range 12 {
		r.reopen()
		require.NoError(t, r.protect())
		require.Len(t, r.snapshots(), 1)
		// Killed after the copy got its name, before the database says so.
		mustExec(t, r.db.DB, `UPDATE _upgrade_attempts SET sha256=''`)
	}
	for range 3 {
		// Killed between the manifest and the name.
		require.NoError(t, os.Remove(r.snapshots()[0].Path))
		r.reopen()
		require.NoError(t, r.protect())
		mustExec(t, r.db.DB, `UPDATE _upgrade_attempts SET sha256=''`)
		left, err := filepath.Glob(r.path + ".pre-migrate-*")
		require.NoError(t, err)
		require.Len(t, left, 2, "one snapshot and its manifest")
	}
	require.NoError(t, r.protect())
	r.finish()
	_, err := DefaultSnapshot(t.Context(), r.path)
	require.ErrorContains(t, err, "without a snapshot")
}

func TestSnapshotStopsWhenTheDiskIsFull(t *testing.T) {
	r := newAttemptRig(t)
	free := freeBytes
	t.Cleanup(func() { freeBytes = free })
	freeBytes = func(string) (int64, error) { return 1 << 20, nil }
	err := r.protect()
	require.ErrorContains(t, err, "not enough free space in "+filepath.Dir(r.path))
	require.ErrorContains(t, err, "1.0 MB free")
	require.Empty(t, r.snapshots())
	freeBytes = free
	require.NoError(t, r.protect())
	require.Len(t, r.snapshots(), 1)
}

// Only the very files of recorded upgrades are deleted, and never the way back.
func TestPruneKeepsTheWayBackAndForeignFiles(t *testing.T) {
	r := newAttemptRig(t)
	source, err := ledgerOf(t.Context(), r.db.DB)
	require.NoError(t, err)
	var attempts []upgradeAttempt
	var names []string
	for i := range 14 {
		a := upgradeAttempt{ID: newAttemptID(), State: attemptPrepared, Source: source,
			Snapshot: fmt.Sprintf("%s.pre-migrate-v1-to-v2-%s.bak", filepath.Base(r.path), time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC).Format("20060102T150405Z"))}
		require.NoError(t, putAttempt(t.Context(), r.db.DB, a))
		path := filepath.Join(filepath.Dir(r.path), a.Snapshot)
		require.NoError(t, snapshotDatabase(t.Context(), r.db.DB, path))
		a.SHA256, err = fileDigest(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(manifestPath(path), []byte(jsonText(a)), 0o600))
		a.State = attemptDone
		attempts, names = append(attempts, a), append(names, path)
	}
	foreign := r.path + ".pre-migrate-v1-to-v2-20250101T000000Z.bak"
	require.NoError(t, os.WriteFile(foreign, nil, 0o600))
	require.NoError(t, os.WriteFile(names[0]+KeepSnapshotSuffix, nil, 0o600))
	require.NoError(t, os.Truncate(names[12], 0)) // not whole: neither counted nor deleted
	execAt(t, names[11], `DELETE FROM users`)     // somebody put another database there and left the manifest
	copyFile(t, names[13], names[10])             // a whole snapshot of another upgrade

	gone := func(want ...int) {
		t.Helper()
		var got []int
		for i, name := range names {
			if _, err := os.Stat(name); os.IsNotExist(err) {
				got = append(got, i)
			}
		}
		require.Equal(t, want, got)
	}
	pruneOldSnapshots(t.Context(), r.path, attempts, 8, 1<<40, quiet)
	gone(1, 2)
	pruneOldSnapshots(t.Context(), r.path, attempts, 8, 1, quiet)
	gone(1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.FileExists(t, foreign)
}

// Only an upgrade that stopped before its first server could start has no work
// to lose, and only against its own snapshot.
func TestUpgradeNeverServed(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, r.protect())
	snapshot := r.snapshots()[0].Path
	never := func(name string) bool { return UpgradeNeverServed(t.Context(), r.path, name) }
	require.True(t, never(snapshot))
	r.step(len(upgradeSteps()) / 2)
	require.True(t, never(snapshot))
	require.False(t, never(snapshot+".other"))
	require.NoError(t, Migrate(t.Context(), r.db.DB, quiet))
	require.False(t, never(snapshot), "a server can run while the backfill is left")

	// It ran, and then a newer version was stopped in its own first step.
	was := migrations
	t.Cleanup(func() { migrations = was })
	migrations = append(append([]migration{}, was...), migration{version: was[len(was)-1].version + 1, name: "newer", sql: `SELECT 1`})
	mustExec(t, r.db.DB, `UPDATE _upgrade_attempts SET state='converting'`)
	r.reopen()
	require.NoError(t, r.protect())
	require.False(t, never(snapshot))
	migrations = was

	r.finish()
	require.False(t, never(snapshot))
	require.NoError(t, os.Remove(manifestPath(snapshot)))
	require.False(t, never(snapshot))
}
