//go:build !clionly

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/provider/docker"
)

// The notice names every place to copy, once, also when the configuration or
// the engine cannot be read.
func TestSnapshotNoticeNamesEveryPlaceToCopy(t *testing.T) {
	guardCLIState(t)
	dbPath := stageRestoreFixture(t)
	changeAccess(t, dbPath, `INSERT INTO crews(id,slug) VALUES('c1','c1'); CREATE TABLE resource_cleanup_scans(id TEXT); INSERT INTO resource_cleanup_scans VALUES('i')`)
	inspect := inspectCrewVolumes
	t.Cleanup(func() { inspectCrewVolumes = inspect })
	inspectCrewVolumes = func(context.Context, []string, []string) (docker.CrewVolumeKeep, error) {
		return docker.CrewVolumeKeep{}, errors.New("no socket")
	}
	storage, pages := filepath.Join(t.TempDir(), "files"), filepath.Join(t.TempDir(), "pages")
	t.Setenv("CREWSHIP_STORAGE_BASE_PATH", storage)
	t.Setenv("CREWSHIP_PAGE_PROJECTS_PATH", pages)
	cmd := &cobra.Command{}
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("data-dir", "", "")
	snapshot := dbPath + ".pre-migrate-v1-to-v2-20260101T000000Z.bak"

	out := lostWorkNotice(cmd, dbPath, snapshot, nil, false)
	for _, place := range []string{filepath.Dir(dbPath), storage, pages} {
		require.Contains(t, out, "  - "+place+"\n")
	}
	require.NotContains(t, out, filepath.Join(filepath.Dir(dbPath), "memory"), "it is inside of a folder that is named")
	require.Contains(t, out, "They could not be listed now")
	require.Contains(t, out, "while the server is stopped")
	require.Contains(t, out, "If the newer version never ran after the upgrade")
	require.NotContains(t, out, "damaged")

	broken := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(broken, []byte("storage: ["), 0o600))
	require.NoError(t, cmd.Flags().Set("config", broken))
	out = lostWorkNotice(cmd, dbPath, snapshot, []string{"journal_entries"}, true)
	require.Contains(t, out, "the configuration could not be read")
	require.Contains(t, out, "can be incomplete")
	require.Contains(t, out, "Some files are missing already")
}

func TestReplacedDatabaseNoticeNamesTheSecondFile(t *testing.T) {
	previous := filepath.Join(t.TempDir(), "crewship.db.before-restore-1")
	require.Empty(t, replacedDatabaseNotice(previous, false))
	require.NotContains(t, replacedDatabaseNotice(previous, true), "-wal")
	require.NoError(t, os.WriteFile(previous+"-wal", []byte("x"), 0o600))
	for _, damaged := range []bool{false, true} {
		require.Contains(t, replacedDatabaseNotice(previous, damaged), previous+"-wal. Keep both files together")
	}
}

func TestKeptChatsNotice(t *testing.T) {
	require.Empty(t, keptChatsNotice(database.SnapshotChats{}))
	require.Empty(t, endedLinksNotice(database.SnapshotEndedLinks{}))
	require.Contains(t, endedLinksNotice(database.SnapshotEndedLinks{Invitations: 2, Links: 1}), "2 invitation(s) and 1 account setup link(s)")
	out := keptChatsNotice(database.SnapshotChats{Chats: []string{"a", "b"}, People: 3})
	require.Contains(t, out, "2 chat(s)")
	require.Contains(t, out, "3 person(s)")
	require.Contains(t, out, "do not add a person")
}
