//go:build !clionly

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/stretchr/testify/require"
)

// The command copies the files from the storage of the server, which need not be
// beside the database, and says so before the question and after the restore.
func TestRestoreSnapshotCommandCopiesFilesFromTheConfiguredStorage(t *testing.T) {
	guardCLIState(t)
	digest := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, storage string // where the configuration points; the file is in "right"
		skip, accept  bool
		want          string // error
	}{
		{"copied", "right", false, true, ""},
		{"refused by the person", "right", false, false, "aborted"},
		{"wrong path", "wrong", false, true, "--skip-missing-files"},
		{"wrong path, checked", "wrong", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			t.Setenv("CREWSHIP_STORAGE_BASE_PATH", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)
			snapshots, err := filepath.Glob(dbPath + ".pre-migrate-*.bak")
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			for _, path := range []string{dbPath, snapshots[0]} {
				changeAccess(t, path, `CREATE TABLE attachments(id TEXT PRIMARY KEY,workspace_id TEXT,owner_type TEXT,chat_id TEXT,sha256 TEXT,storage_key TEXT)`)
			}
			changeAccess(t, dbPath, `INSERT INTO attachments VALUES('at','w1','issue',NULL,'`+digest+`','')`)
			other := t.TempDir()
			file := filepath.Join(other, "right", "attachments", "w1", "ab", digest)
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
			require.NoError(t, os.WriteFile(file, []byte("content"), 0o644))
			config := filepath.Join(other, "server.yaml")
			require.NoError(t, os.WriteFile(config, []byte("storage:\n  base_path: "+filepath.Join(other, tc.storage)+"\n"), 0o600))

			confirm := dbConfirm
			t.Cleanup(func() {
				dbConfirm = confirm
				restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
				for name, value := range map[string]string{"config": "", "skip-missing-files": "false"} {
					_ = restoreSnapshotCmd.Flags().Set(name, value)
				}
			})
			dbConfirm = func(string) bool { return tc.accept }
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
			require.NoError(t, restoreSnapshotCmd.Flags().Set("config", config))
			if tc.skip {
				require.NoError(t, restoreSnapshotCmd.Flags().Set("skip-missing-files", "true"))
			}
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			sets, globErr := filepath.Glob(dbPath + ".files-before-restore-*")
			require.NoError(t, globErr)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Equal(t, "live", readMarker(t, dbPath))
				require.Empty(t, sets)
				return
			}
			require.NoError(t, err, out)
			require.NotEqual(t, "live", readMarker(t, dbPath))
			if tc.skip {
				require.Contains(t, out, "already gone")
				require.Empty(t, sets)
				return
			}
			require.Contains(t, out, "will be copied beside the database first")
			require.Len(t, sets, 1)
			require.Contains(t, out, sets[0])
			data, err := os.ReadFile(filepath.Join(sets[0], "storage", "attachments", "w1", "ab", digest))
			require.NoError(t, err)
			require.Equal(t, "content", string(data))
		})
	}
}

func TestSnapshotFilesReportNamesWhatIsNotCopied(t *testing.T) {
	files := database.SnapshotFiles{Files: 2, Bytes: 3 << 20, Dir: "/copy", NoFile: 4, Items: []database.SnapshotFileItems{{Kind: "attachments", Count: 5}}}
	for i := 0; i < 23; i++ {
		files.Missing = append(files.Missing, "storage/x")
	}
	before, after := snapshotFilesReport(files, false), snapshotFilesReport(files, true)
	require.NotContains(t, before, "/copy", "the copy does not exist yet")
	require.Contains(t, after, "/copy")
	for _, text := range []string{before, after} {
		require.Contains(t, text, "attachments: 5")
		require.Contains(t, text, "and 3 more")
		require.Contains(t, text, "4 attachment(s) of the snapshot have no file")
	}
	require.Contains(t, before, "Pictures of people and logos stay")
}
