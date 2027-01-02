//go:build !clionly

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/stretchr/testify/require"
)

const fixtureAttempt = "00112233445566778899aabbccddeeff"

// recordFixtureUpgrade writes what the server writes before it takes the
// snapshot of an upgrade.
func recordFixtureUpgrade(t *testing.T, dbPath, snapshot string) {
	t.Helper()
	changeAccess(t, dbPath, `CREATE TABLE _upgrade_attempts(seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, state TEXT NOT NULL, doubt TEXT NOT NULL,
			snapshot TEXT NOT NULL, sha256 TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT);
		INSERT INTO _upgrade_attempts VALUES(1,'`+fixtureAttempt+`','prepared','','`+snapshot+`','','[{"version":1,"name":"one"}]','[]','2026-01-01',NULL)`)
}

// sealFixtureSnapshot makes the record of a finished upgrade fit its snapshot.
func sealFixtureSnapshot(t *testing.T, snapshot string) {
	t.Helper()
	data, err := os.ReadFile(snapshot)
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	sum := hex.EncodeToString(digest[:])
	require.NoError(t, os.WriteFile(snapshot+".json", fmt.Appendf(nil, `{"attempt":%q,"snapshot":%q,"sha256":%q,"source":[{"version":1,"name":"one"}],"target":[]}`,
		fixtureAttempt, filepath.Base(snapshot), sum), 0o600))
	dbPath, _, _ := strings.Cut(snapshot, ".pre-migrate-")
	changeAccess(t, dbPath, `UPDATE _upgrade_attempts SET state='done', sha256='`+sum+`'`)
}

func TestRestoreSnapshotTakesOnlyAProvenSnapshot(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dbPath, snapshot string)
		named   bool
		unknown bool
		want    []string // error; none means restored
		list    string
	}{
		{"proven", nil, false, false, nil, "used when no name is given"},
		{"newer and empty copies beside it", func(t *testing.T, dbPath, _ string) {
			for i := range 12 {
				name := fmt.Sprintf("%s.pre-migrate-v1-to-v2-202701%02dT000000Z.bak", dbPath, i+1)
				require.NoError(t, os.WriteFile(name, nil, 0o600))
				require.NoError(t, os.WriteFile(name+"-journal", []byte("x"), 0o600))
			}
		}, false, false, nil, "incomplete"},
		{"no record", dropUpgradeRecord, false, false, []string{"no record of an upgrade", "Name the one to restore", ".pre-migrate-v1-to-v2-20260101T000000Z.bak"}, "unknown origin"},
		{"no record, --unknown-origin without a name", dropUpgradeRecord, false, true, []string{"Name the one to restore"}, "unknown origin"},
		{"no record, named", dropUpgradeRecord, true, false, []string{"unknown origin", "--unknown-origin", "older version"}, "unknown origin"},
		{"no record, named and chosen", dropUpgradeRecord, true, true, nil, "unknown origin"},
		{"incomplete, named and chosen", func(t *testing.T, _, snapshot string) {
			require.NoError(t, os.WriteFile(snapshot+"-journal", []byte("x"), 0o600))
		}, true, true, []string{"incomplete"}, "incomplete"},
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
			snapshot := snapshots[0].Path
			if tc.prepare != nil {
				tc.prepare(t, dbPath, snapshot)
			}
			t.Cleanup(func() {
				restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
				_ = restoreSnapshotCmd.Flags().Set("unknown-origin", "false")
			})
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = true, false, false
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			require.NoError(t, err)
			require.Contains(t, out, tc.list)

			restoreSnapshotList, restoreSnapshotYes = false, true
			require.NoError(t, restoreSnapshotCmd.Flags().Set("unknown-origin", fmt.Sprint(tc.unknown)))
			var args []string
			if tc.named {
				args = []string{filepath.Base(snapshot)}
			}
			out = covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, args) })
			if tc.want == nil {
				require.NoError(t, err, out)
				require.Equal(t, "snapshot", readMarker(t, dbPath))
				return
			}
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
			require.Equal(t, "live", readMarker(t, dbPath))
			left, err := filepath.Glob(dbPath + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

func dropUpgradeRecord(t *testing.T, dbPath, snapshot string) {
	changeAccess(t, dbPath, `DROP TABLE _upgrade_attempts`)
	require.NoError(t, os.Remove(snapshot+".json"))
}
