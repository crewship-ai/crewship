//go:build !clionly

package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// Exercise the actual startup ordering: legacy content is detected before
// generating secrets, creating the selected storage, or opening the DB.
func TestStartLegacyGuardPrecedesBootstrapWrites(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "output")
	if err := os.Mkdir(output, 0700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(output, "existing-agent-file")
	if err := os.WriteFile(artifact, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "new-store")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("CREWSHIP_SKIP_SIDECAR", "1")
	t.Setenv("CREWSHIP_STORAGE_BASE_PATH", target)
	t.Setenv("CREWSHIP_LOG_PATH", "")
	t.Setenv("CREWSHIP_STORAGE_MEMORY_ROOT", "")
	t.Setenv("CREWSHIP_BOLT_PATH", "")
	t.Setenv("CREWSHIP_SOCKET_PATH", "")
	cmd := &cobra.Command{}
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("db", "", "")
	cmd.Flags().String("data-dir", root, "")
	cmd.Flags().Bool("no-docker", true, "")
	err := startCmd.RunE(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing to abandon") {
		t.Fatalf("got %v", err)
	}
	for _, path := range []string{target, filepath.Join(root, "secrets.env"), filepath.Join(root, "crewship.db"), filepath.Join(root, "state.db"), filepath.Join(root, "logs")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("startup wrote %s before rejecting layout: %v", path, err)
		}
	}
	data, err := os.ReadFile(artifact)
	if err != nil || string(data) != "retained" {
		t.Fatalf("legacy artifact changed: %q, %v", data, err)
	}
}

func TestStartDataDirFlagRestoresPublishedEnvironmentOnFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "selected")
	t.Setenv("CREWSHIP_HOME", "")
	t.Setenv("CREWSHIP_DATA_DIR", "")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("CREWSHIP_SKIP_SIDECAR", "1")
	t.Setenv("ENCRYPTION_KEY", "invalid-bootstrap-key")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, "")
	}
	for _, name := range []string{"CREWSHIP_STORAGE_BASE_PATH", "CREWSHIP_LOG_PATH", "CREWSHIP_STORAGE_MEMORY_ROOT", "CREWSHIP_BOLT_PATH", "CREWSHIP_SOCKET_PATH"} {
		t.Setenv(name, "")
	}
	cmd := &cobra.Command{}
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("db", "", "")
	cmd.Flags().String("data-dir", root, "")
	cmd.Flags().Bool("no-docker", true, "")
	err := startCmd.RunE(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "bootstrap secrets") {
		t.Fatalf("got %v", err)
	}
	if os.Getenv("CREWSHIP_HOME") != "" || os.Getenv("CREWSHIP_DATA_DIR") != "" {
		t.Fatal("installation root leaked into caller environment")
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		if os.Getenv(name) != "" {
			t.Fatalf("%s leaked into caller environment", name)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "output")); err != nil {
		t.Fatal("selected root not provisioned", err)
	}
	if _, err := os.Stat(filepath.Join(root, "crewship.db")); !os.IsNotExist(err) {
		t.Fatal("database created before secret validation", err)
	}
}

// A start removes the engine files earlier servers left, and nothing else; one
// refused because another server runs on the same data removes nothing.
func TestStartRemovesLeftEngineFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "selected")
	tmp := filepath.Join(root, "run", "tmp")
	stale, foreign := filepath.Join(tmp, "crewship-craft-engine-123"), filepath.Join(tmp, "someone-else")
	for _, dir := range []string{stale, foreign} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "engine.wasm"), []byte("module"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"CREWSHIP_HOME", "CREWSHIP_DATA_DIR", "DATABASE_URL", "TMPDIR", "TMP", "TEMP",
		"CREWSHIP_STORAGE_BASE_PATH", "CREWSHIP_LOG_PATH", "CREWSHIP_STORAGE_MEMORY_ROOT", "CREWSHIP_BOLT_PATH", "CREWSHIP_SOCKET_PATH"} {
		t.Setenv(name, "")
	}
	t.Setenv("CREWSHIP_SKIP_SIDECAR", "1")
	t.Setenv("ENCRYPTION_KEY", "invalid-bootstrap-key") // the start stops right after the cleanup
	start := func() error {
		cmd := &cobra.Command{}
		cmd.Flags().String("config", "", "")
		cmd.Flags().String("db", "", "")
		cmd.Flags().String("data-dir", root, "")
		cmd.Flags().Bool("no-docker", true, "")
		return startCmd.RunE(cmd, nil)
	}
	running, err := database.AcquireInstallationOperation(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "installation is running") {
		t.Fatalf("second server: %v", err)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("a refused start removed the running server's engine: %v", err)
	}
	if err := running.Close(); err != nil {
		t.Fatal(err)
	}
	// This start fails at once and may stop the removal before it began; then
	// the next one does it.
	for deadline := time.Now().Add(20 * time.Second); ; {
		if err := start(); err == nil || !strings.Contains(err.Error(), "bootstrap secrets") {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Stat(stale); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("left behind after repeated starts")
		}
	}
	if _, err := os.Stat(filepath.Join(foreign, "engine.wasm")); err != nil {
		t.Fatalf("removed another file: %v", err)
	}
}

func TestRelativeDatabaseURL(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"file:./crewship.db", true}, {"file:crewship.db?_pragma=journal_mode(WAL)", true},
		{"file:/var/lib/crewship/crewship.db", false}, {"file::memory:?cache=shared", false},
		{"file:fixture?mode=memory", false}, {":memory:", false}, {"", false},
	} {
		if got := relativeDatabaseURL(tc.value); got != tc.want {
			t.Errorf("relativeDatabaseURL(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// Neither the start nor the stop waits for a long removal, and the next start
// finishes what was interrupted.
func TestSweepEngineLeftoversRunsNextToTheStart(t *testing.T) {
	dir := t.TempDir()
	const many = 400
	for i := range many {
		left := filepath.Join(dir, "crewship-craft-engine-"+strconv.Itoa(i+1))
		if err := os.Mkdir(left, 0o700); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			continue // a removal that was cut off after the file
		}
		if err := os.WriteFile(filepath.Join(left, "engine.wasm"), make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	left := func() int {
		list, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	logger := slog.New(slog.DiscardHandler)
	stop := sweepEngineLeftovers(dir, logger)
	if left() == 0 {
		t.Fatal("the start waited for the removal")
	}
	stop()
	rest := left()
	if rest == 0 {
		t.Fatal("the stop waited for the whole removal")
	}
	time.Sleep(50 * time.Millisecond)
	if left() != rest {
		t.Fatal("the removal went on after the stop")
	}
	stop = sweepEngineLeftovers(dir, logger)
	defer stop()
	for deadline := time.Now().Add(20 * time.Second); left() > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d directories left by the second start", left())
		}
	}
}
