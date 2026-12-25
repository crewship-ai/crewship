package testutil

import (
	"database/sql"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// BeforeGuestAdministratorInvariant returns a private in-memory database
// without the Guest/administrator triggers. Each caller seeds its own legacy
// rows and runs the real upgrade. Only the empty pre-upgrade image is shared.
func BeforeGuestAdministratorInvariant(t *testing.T) *sql.DB {
	t.Helper()
	const skip = "guest_administrator_invariant"
	migrate := func(db *sql.DB) error {
		return database.MigrateSkipping(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil)), skip)
	}
	if os.Getenv("CREWSHIP_TEST_SHARED_TEMPLATE") == "0" {
		db := NewMemDB(t)
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	root, err := fixtureRoot()
	if err != nil {
		t.Fatal(err)
	}
	key, err := fixtureTemplateKey()
	if err != nil {
		t.Fatal(err)
	}
	path, err := sharedTemplate(root, "without-"+skip+"-"+key, func(path string) error {
		db := NewMemDB(t)
		defer db.Close()
		if err := migrate(db); err != nil {
			return err
		}
		return database.SnapshotTo(t.Context(), db, path)
	})
	if err != nil {
		t.Fatal(err)
	}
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
