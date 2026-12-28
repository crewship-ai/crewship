package testutil

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/url"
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

// BeforePrivateArtifactContext returns a private, single-connection database
// for testing portable restore from or into a schema without privacy markers.
func BeforePrivateArtifactContext(t *testing.T) *sql.DB {
	t.Helper()
	const migration = "private_artifact_conversation_context"
	// Later migrations read what this one adds, so the image stops at it.
	return legacyMemory(t, "before-"+migration, migration, database.MigrateBefore)
}

func memoryWithoutMigration(t *testing.T, skip string) *sql.DB {
	t.Helper()
	return legacyMemory(t, "without-"+skip, skip, database.MigrateSkipping)
}

func legacyMemory(t *testing.T, variant, migration string, run func(context.Context, *sql.DB, *slog.Logger, string) error) *sql.DB {
	t.Helper()
	migrate := func(db *sql.DB) error {
		return run(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil)), migration)
	}
	if os.Getenv("CREWSHIP_TEST_SHARED_TEMPLATE") == "0" {
		db := NewMemDB(t)
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	path := legacyTemplate(t, variant, func(path string) error {
		db := NewMemDB(t)
		defer db.Close()
		if err := migrate(db); err != nil {
			return err
		}
		return database.SnapshotTo(t.Context(), db, path)
	})
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	src, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	copyDB, err := database.SnapshotToMemory(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = copyDB.Close() })
	// The backup copies pages, not connection-local foreign key enforcement.
	if _, err := copyDB.DB.ExecContext(t.Context(), "PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	return copyDB.DB
}
