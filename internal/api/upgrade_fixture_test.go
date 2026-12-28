package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// The first migration after rc.5 is chat_start_queued_item. Cache the
// empty database as an immutable string, so even the first test has to
// open its own file. No shared path survives the build.
var rc5Image = sync.OnceValues(func() (string, error) {
	return upgradeImageBefore("", "chat_start_queued_item")
})

// The upgrade fixtures all advance an empty rc.5 database through the same
// schema changes before any case inserts data. Stop before the earliest
// migration under test. Each caller still advances to its own seed point.
var upgradeImage = sync.OnceValues(func() (string, error) {
	base, err := rc5Image()
	if err != nil {
		return "", err
	}
	return upgradeImageBefore(base, "composio_own_keys")
})

func upgradeImageBefore(base, name string) (string, error) {
	dir, err := os.MkdirTemp("", "crewship-rc5-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "rc5.db")
	if base != "" {
		if err := writeUpgradeCopy(path, base); err != nil {
			return "", err
		}
	}
	db, err := database.Open("file:" + path)
	if err != nil {
		return "", err
	}
	err = database.MigrateBefore(context.Background(), db.DB, slog.New(slog.DiscardHandler), name)
	if closeErr := db.Close(); closeErr != nil {
		return "", closeErr
	}
	if err != nil {
		return "", err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			return "", fmt.Errorf("rc.5 database still has a %s sidecar or could not be checked: %v", suffix, err)
		}
	}
	data, err := os.ReadFile(path)
	return string(data), err
}

func writeUpgradeCopy(path, image string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, image)
	if closeErr := f.Close(); closeErr != nil {
		return closeErr
	}
	return err
}

func openUpgradeCopy(t *testing.T, source func() (string, error)) *database.DB {
	t.Helper()
	image, err := source()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rc5.db")
	if err := writeUpgradeCopy(path, image); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestUpgradeCopiesAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		image   func() (string, error)
		version int64
	}{
		{"rc5", rc5Image, 20261210161005},
		{"before Composio", upgradeImage, 20261227124119},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				db := openUpgradeCopy(t, tc.image)
				var version int64
				if err := db.QueryRow("SELECT max(version) FROM _migrations").Scan(&version); err != nil || version != tc.version {
					t.Fatalf("migration version = %d, want %d, error %v", version, tc.version, err)
				}
				// This succeeds twice only if the first write stayed private.
				mustExec(t, db.DB, "CREATE TABLE private_to_copy(id INTEGER)")
			}
		})
	}
}
