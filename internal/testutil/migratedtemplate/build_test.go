package migratedtemplate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBuildRefusesExistingDatabaseAndSidecarsWithoutChangingThem(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("existing"+suffix, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fixture.db")
			marker := []byte("preserve existing bytes")
			if err := os.WriteFile(path+suffix, marker, 0600); err != nil {
				t.Fatal(err)
			}
			if Build(t.Context(), path) == nil {
				t.Fatal("existing database/sidecar accepted")
			}
			raw, err := os.ReadFile(path + suffix)
			if err != nil || string(raw) != string(marker) {
				t.Fatal("existing data changed")
			}
		})
	}
}

func TestBuildCanceledMigrationLeavesNoPartialFixture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.db")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if Build(ctx, path) == nil {
		t.Fatal("canceled migration acknowledged")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("partial fixture remains %s: %v", suffix, err)
		}
	}
}

func TestBuildVariantWritesAPrivateFile(t *testing.T) {
	for name, variant := range map[string]Variant{
		"file":   {Before: "add_app_settings"},
		"memory": {Before: "add_app_settings", Memory: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fixture.db")
			if err := BuildVariant(t.Context(), path, variant); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Size() == 0 || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatalf("fixture = %v, %v, want a private file with content", info, err)
			}
			if Build(t.Context(), path) == nil {
				t.Fatal("a finished fixture was replaced")
			}
		})
	}
	if BuildVariant(t.Context(), filepath.Join(t.TempDir(), "both.db"), Variant{Before: "a", Without: "b"}) == nil {
		t.Fatal("a fixture that both stops and skips was built")
	}
}
