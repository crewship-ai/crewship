//go:build !clionly

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/cli"
)

// A server that was killed leaves its last work in the -wal file. A command
// that stops leaves every file as it was, and one that goes on keeps that work
// in the copy of the replaced database.
func TestRestoreSnapshotAfterAKilledServer(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name, change, want string
		confirm, clean     bool // clean: the server was stopped, so there are no such files
	}{
		{"stops at old access", `UPDATE users SET hashed_password='changed'`, "restore stopped", true, false},
		{"stops, the server was not killed", `UPDATE users SET hashed_password='changed'`, "restore stopped", true, true},
		{"stops at an unknown table", `CREATE TABLE door_keys(owner TEXT)`, "door_keys", true, false},
		{"is not agreed to", `UPDATE labels SET v='last work'`, "aborted", false, false},
		{"goes on", `UPDATE labels SET v='last work'`, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)

			live, err := sql.Open("sqlite", dbPath)
			require.NoError(t, err)
			live.SetMaxOpenConns(1)
			_, err = live.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; ` + tc.change)
			require.NoError(t, err)
			left := map[string][]byte{}
			for _, name := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
				left[name], err = os.ReadFile(name)
				require.NoError(t, err)
				require.NotEmpty(t, left[name])
			}
			require.NoError(t, live.Close())
			if tc.clean {
				left = map[string][]byte{}
				left[dbPath], err = os.ReadFile(dbPath)
				require.NoError(t, err)
			}
			for name, data := range left {
				require.NoError(t, os.WriteFile(name, data, 0o600))
			}

			confirm := dbConfirm
			t.Cleanup(func() {
				dbConfirm = confirm
				restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
			})
			dbConfirm = func(string) bool { return tc.confirm }
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			reading, globErr := filepath.Glob(dbPath + ".reading-*")
			require.NoError(t, globErr)
			require.Empty(t, reading)
			kept, globErr := filepath.Glob(dbPath + ".before-restore-*")
			require.NoError(t, globErr)
			if tc.want == "" {
				require.NoError(t, err, out)
				require.Len(t, kept, 1)
				require.Equal(t, "last work", readMarker(t, kept[0]))
				require.Equal(t, "snapshot", readMarker(t, dbPath))
				require.Less(t, strings.Index(out, "no command that brings the work"), strings.Index(out, "Restored "))
				return
			}
			require.ErrorContains(t, err, tc.want, out)
			require.Empty(t, kept)
			beside, globErr := filepath.Glob(dbPath + "-*")
			require.NoError(t, globErr)
			require.Len(t, beside, len(left)-1)
			for name, data := range left {
				now, err := os.ReadFile(name)
				require.NoError(t, err)
				require.True(t, string(data) == string(now), "%s changed", filepath.Base(name))
			}
		})
	}
}
