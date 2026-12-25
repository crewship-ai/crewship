package testutil

import (
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// legacyTemplate keeps historical schemas separate from the current schema
// and from one another. Callers must copy the returned read-only file.
func legacyTemplate(t *testing.T, variant string, build func(string) error) string {
	t.Helper()
	if os.Getenv("CREWSHIP_TEST_SHARED_TEMPLATE") == "0" {
		path := filepath.Join(t.TempDir(), "template.db")
		if err := build(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root, err := fixtureRoot()
	if err != nil {
		t.Fatal(err)
	}
	key, err := fixtureTemplateKey()
	if err != nil {
		t.Fatal(err)
	}
	path, err := sharedTemplate(root, variant+"-"+key, build)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// BeforeWaitpointIdentities opens a private legacy file for recovery tests.
// Preserve the original SQLite defaults and keep keyless preparation separate
// from preparation with the synthetic recovery kit key.
func BeforeWaitpointIdentities(t *testing.T) *sql.DB {
	t.Helper()
	const migration = "convert_waitpoint_identities"
	variant := "before-" + migration
	if os.Getenv("ENCRYPTION_KEY") == "" {
		variant += "-keyless"
	}
	src := legacyTemplate(t, variant, func(path string) error {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return err
		}
		err = database.MigrateBefore(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil)), migration)
		closeErr := db.Close()
		if err != nil {
			return err
		}
		return closeErr
	})
	path := filepath.Join(t.TempDir(), "old.db")
	if err := copyFileForTest(src, path); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
