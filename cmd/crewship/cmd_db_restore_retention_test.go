//go:build !clionly

package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
)

func TestRestoreSnapshotSaysHowLongDataIsKept(t *testing.T) {
	before := snapshotWorkBefore(database.SnapshotWork{Retention: []database.SnapshotRetention{
		{Workspace: "team", Data: "Chats", Today: 30, Snapshot: 0, Restored: 0},
		{Workspace: "team", Data: "Approvals", Today: 30, Snapshot: 90, Restored: 90},
		{Workspace: "team", Data: "Audit log", Today: 0, Snapshot: 9, Restored: 0},
	}})
	for _, want := range []string{
		"kept FOREVER after the restore, although it is deleted by age today:\n  - team: Chats: 30 days today, forever after the restore\n",
		"kept longer after the restore than today:\n  - team: Approvals: 30 days today, 90 days after the restore\n",
		"longer time of today stays:\n  - team: Audit log: forever today, forever after the restore (9 days in the snapshot)\n",
		"do not promise that nothing is deleted", "a hold does not stop that", "after 30 days", "retention set",
	} {
		require.Contains(t, before, want)
	}
}

// The times are shown before the question. A refusal changes nothing, going on
// accepts them, and --yes shows them too.
func TestRestoreSnapshotAsksAboutLongerRetention(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name            string
		yes, accept     bool
		approvals, page string
	}{
		{"refused", false, false, "30", "3"},
		{"accepted", false, true, "0", "14"},
		{"yes", true, false, "0", "14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)
			snapshots, err := filepath.Glob(dbPath + ".pre-migrate-*.bak")
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			for path, days := range map[string]string{dbPath: "30,page_retention_days=3", snapshots[0]: "0,page_retention_days=14"} {
				changeAccess(t, path, `ALTER TABLE workspaces ADD COLUMN approvals_retention_days INTEGER; ALTER TABLE workspaces ADD COLUMN page_retention_days INTEGER;
					UPDATE workspaces SET approvals_retention_days=`+days+` WHERE id='w1'`)
			}
			origConfirm := dbConfirm
			t.Cleanup(func() {
				dbConfirm = origConfirm
				restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
			})
			asked := false
			dbConfirm = func(string) bool {
				asked = true
				return tc.accept
			}
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, tc.yes, false
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			require.Equal(t, !tc.yes, asked)
			require.Contains(t, out, "Approvals: 30 days today, forever after the restore")
			require.Contains(t, out, "Page data: 3 days today, 14 days after the restore")
			if tc.yes || tc.accept {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "aborted")
			}
			conn, err := database.Open("file:" + dbPath)
			require.NoError(t, err)
			defer conn.Close()
			var approvals, page string
			require.NoError(t, conn.QueryRow(`SELECT approvals_retention_days,page_retention_days FROM workspaces WHERE id='w1'`).Scan(&approvals, &page))
			require.Equal(t, tc.approvals+" "+tc.page, approvals+" "+page)
		})
	}
}
