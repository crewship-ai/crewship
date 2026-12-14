//go:build !clionly

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A data directory an unfinished `crewship recover` left behind is refused
// before startup writes anything into it.
func TestStartRefusesIncompleteRecovery(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, backup.RecoveryIncompleteMarker), []byte("recovering"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWSHIP_HOME", "")
	t.Setenv("CREWSHIP_DATA_DIR", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("CREWSHIP_SKIP_SIDECAR", "1")
	for _, name := range []string{"CREWSHIP_STORAGE_BASE_PATH", "CREWSHIP_LOG_PATH", "CREWSHIP_STORAGE_MEMORY_ROOT", "CREWSHIP_BOLT_PATH", "CREWSHIP_SOCKET_PATH"} {
		t.Setenv(name, "")
	}
	cmd := &cobra.Command{}
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("db", "", "")
	cmd.Flags().String("data-dir", root, "")
	cmd.Flags().Bool("no-docker", true, "")
	err := startCmd.RunE(cmd, nil)
	if !errors.Is(err, backup.ErrRecoveryIncomplete) {
		t.Fatalf("start over an unfinished recovery: %v", err)
	}
	for _, name := range []string{"secrets.env", "crewship.db", "output"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("start wrote %s before refusing: %v", name, err)
		}
	}
}
