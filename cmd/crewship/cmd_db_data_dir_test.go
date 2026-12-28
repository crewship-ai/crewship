//go:build !clionly

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// --data-dir names the database too. When the environment names another one,
// both commands stop, say which two, and touch neither.
func TestRestoreSnapshotDataDirNamesTheDatabase(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct {
		name string
		env  func(other, wanted string) map[string]string // folders
		stop string
	}{
		{"nothing else named", func(_, _ string) map[string]string { return nil }, ""},
		{"the same folder", func(_, wanted string) map[string]string {
			return map[string]string{"CREWSHIP_DATA_DIR": wanted + "/", "CREWSHIP_HOME": wanted}
		}, ""},
		{"the same database", func(_, wanted string) map[string]string {
			return map[string]string{"DATABASE_URL": "file:" + filepath.Join(wanted, "crewship.db") + "?_pragma=busy_timeout(5000)"}
		}, ""},
		{"another folder", func(other, _ string) map[string]string { return map[string]string{"CREWSHIP_DATA_DIR": other} }, "CREWSHIP_DATA_DIR"},
		{"another home", func(other, _ string) map[string]string { return map[string]string{"CREWSHIP_HOME": other} }, "CREWSHIP_HOME"},
		{"another database", func(other, _ string) map[string]string {
			return map[string]string{"DATABASE_URL": "file:" + filepath.Join(other, "crewship.db")}
		}, "DATABASE_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			other := stageRestoreFixture(t)
			otherDir := os.Getenv("CREWSHIP_DATA_DIR")
			wanted := stageRestoreFixture(t)
			wantedDir := os.Getenv("CREWSHIP_DATA_DIR")
			require.NotEqual(t, other, wanted)
			pinDeadPort(t)
			t.Setenv("HOME", t.TempDir())
			for _, name := range []string{"CREWSHIP_HOME", "CREWSHIP_DATA_DIR", "DATABASE_URL"} {
				t.Setenv(name, tc.env(otherDir, wantedDir)[name])
			}
			t.Cleanup(func() {
				restoreSnapshotYes = false
				_ = restoreSnapshotCmd.Flags().Set("data-dir", "")
			})
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, true, false
			for _, step := range []struct {
				cmd  *cobra.Command
				want string // the marker of the named installation
			}{{restoreSnapshotCmd, "snapshot"}} {
				require.NoError(t, step.cmd.Flags().Set("data-dir", wantedDir))
				var err error
				out := covCaptureAll(t, func() { err = step.cmd.RunE(step.cmd, nil) })
				require.Equal(t, tc.env(otherDir, wantedDir)["CREWSHIP_DATA_DIR"], os.Getenv("CREWSHIP_DATA_DIR"))
				require.Equal(t, "live", readMarker(t, other))
				if tc.stop != "" {
					require.ErrorContains(t, err, "nothing was changed")
					require.ErrorContains(t, err, tc.stop+": "+otherDir)
					require.ErrorContains(t, err, "--data-dir: "+wantedDir)
					require.Equal(t, "live", readMarker(t, wanted))
					continue
				}
				require.NoError(t, err, out)
				require.Equal(t, step.want, readMarker(t, wanted))
			}
			left, err := filepath.Glob(other + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}
