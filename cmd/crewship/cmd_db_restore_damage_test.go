//go:build !clionly

package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/stretchr/testify/require"
)

// damageTable overwrites the first page of one table. The rest of the file
// stays readable, so the server can still open it.
func damageTable(t *testing.T, dbPath, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	var page, size int64
	require.NoError(t, db.QueryRow(`SELECT rootpage FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&page))
	require.NoError(t, db.QueryRow(`PRAGMA page_size`).Scan(&size))
	_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	file, err := os.OpenFile(dbPath, os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = file.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (page-1)*size)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

// Damage in anything that decides about the restore stops it, and so does
// damage in a table that this version does not know. When only a record of what
// happened is damaged, everybody's access was compared in full, so the snapshot
// goes in and the damaged database is kept as it was.
func TestRestoreSnapshotStopsAtOneDamagedTable(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name, table           string
		noRecord, named, know bool
		restores              bool
	}{
		{"access, no name", "users", false, false, false, false},
		{"access, named", "users", false, true, false, false},
		{"access, unknown origin", "users", true, true, false, false},
		{"access, unknown origin accepted", "users", true, true, true, false},
		{"upgrade record, no name", "_upgrade_attempts", false, false, false, false},
		{"upgrade record, named", "_upgrade_attempts", false, true, false, false},
		{"unknown table, no name", "door_keys", false, false, false, false},
		{"unknown table, named", "door_keys", false, true, false, false},
		{"record, no upgrade record, no name", "journal_entries", true, false, false, false},
		{"record, no upgrade record, named", "journal_entries", true, true, false, false},
		{"record that SQLite cannot read on, named", "journal_entries", false, true, false, false},
		{"record, no name", "journal_entries", false, false, false, true},
		{"record, named", "journal_entries", false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)
			snapshots, err := database.ListSnapshots(dbPath)
			require.NoError(t, err)
			if tc.noRecord {
				dropUpgradeRecord(t, dbPath, snapshots[0].Path)
			}
			live, err := sql.Open("sqlite", dbPath)
			require.NoError(t, err)
			if tc.table == "door_keys" {
				_, err = live.Exec(`CREATE TABLE door_keys(owner TEXT); INSERT INTO door_keys VALUES('u1')`)
				require.NoError(t, err)
			}
			_, err = live.Exec(`CREATE TABLE journal_entries(v TEXT CHECK(v<>'bad')); INSERT INTO journal_entries VALUES('what happened')`)
			require.NoError(t, err)
			require.NoError(t, live.Close())
			if tc.restores {
				live, err = sql.Open("sqlite", dbPath)
				require.NoError(t, err)
				_, err = live.Exec(`PRAGMA ignore_check_constraints=ON; INSERT INTO journal_entries VALUES('bad')`)
				require.NoError(t, err)
				require.NoError(t, live.Close())
			} else {
				damageTable(t, dbPath, tc.table)
			}
			before, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			t.Cleanup(func() {
				restoreSnapshotYes, restoreSnapshotForce = false, false
				_ = restoreSnapshotCmd.Flags().Set("unknown-origin", "false")
			})
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, true, true
			require.NoError(t, restoreSnapshotCmd.Flags().Set("unknown-origin", map[bool]string{true: "true", false: "false"}[tc.know]))
			var args []string
			if tc.named {
				args = []string{snapshots[0].Name}
			}
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, args) })
			if tc.restores {
				require.NoError(t, err, out)
				require.Equal(t, "snapshot", readMarker(t, dbPath))
				kept, err := filepath.Glob(dbPath + ".before-restore-*")
				require.NoError(t, err)
				require.Len(t, kept, 1)
				aside, err := os.ReadFile(kept[0])
				require.NoError(t, err)
				require.True(t, bytes.Equal(before, aside), "the damaged database was not kept as it was")
				require.Contains(t, out, "the current database is damaged in: journal_entries")
				require.Contains(t, out, "may be lost for good")
				require.Contains(t, out, "does not merge the replaced database")
				require.Contains(t, out, "crewship admin instance backups run --scope instance")
				require.Contains(t, out, "can be incomplete")
				require.Contains(t, out, kept[0])
				require.Less(t, strings.Index(out, "is damaged in"), strings.Index(out, "Restored "))
				return
			}
			require.Error(t, err, out)
			for _, want := range []string{"is damaged", "Delete nothing", "crewship recover --bundle", "work again", "no instance backup"} {
				require.ErrorContains(t, err, want)
			}
			require.NotContains(t, err.Error(), "--unknown-origin")
			after, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			require.True(t, bytes.Equal(before, after), "the damaged database changed")
			require.FileExists(t, snapshots[0].Path)
			left, err := filepath.Glob(dbPath + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

// A lock or a missing right is neither damage nor an unknown origin.
func TestRestoreSnapshotSaysWhenTheDatabaseCannotBeOpened(t *testing.T) {
	require.NotZero(t, os.Geteuid(), "run this test as an ordinary user: root can read every file")
	dbPath := stageRestoreFixture(t)
	snapshots, err := database.ListSnapshots(dbPath)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dbPath, 0))
	t.Cleanup(func() { _ = os.Chmod(dbPath, 0o600) })
	err = checkSnapshotOrigin(restoreSnapshotCmd, dbPath, snapshots[0].Path)
	require.ErrorContains(t, err, "could not be read")
	require.ErrorContains(t, err, "no sign of damage")
	require.NotContains(t, err.Error(), "--unknown-origin")
	require.NotContains(t, err.Error(), "crewship recover")
}
