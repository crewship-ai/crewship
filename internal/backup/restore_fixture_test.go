package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// RestoreFixture captures a consistent database (including WAL writes) and,
// when present, its matching bundle. Only the closed snapshot is copied.
type RestoreFixture struct {
	dir, bundle string
}

func NewRestoreFixture(t *testing.T, db *sql.DB, bundle string) RestoreFixture {
	t.Helper()
	f := RestoreFixture{dir: t.TempDir(), bundle: bundle}
	if err := database.SnapshotTo(t.Context(), db, filepath.Join(f.dir, "test.db")); err != nil {
		t.Fatal(err)
	}
	return f
}

// Copy gives each restore its own writable files and connection pool.
// Callers with several targets in one test can release each copy immediately.
func (f RestoreFixture) Copy(t *testing.T) (*sql.DB, string, func()) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(f.dir)); err != nil {
		t.Fatal(err)
	}
	var path string
	if f.bundle != "" {
		path = filepath.Join(dir, filepath.Base(f.bundle))
		data, err := os.ReadFile(f.bundle)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := database.Open("file:"+filepath.Join(dir, "test.db"), database.WithSynchronous(database.SynchronousNormal))
	if err != nil {
		t.Fatal(err)
	}
	closeCopy := sync.OnceFunc(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeCopy)
	return db.DB, path, closeCopy
}

// covRestoreFixture captures a workspace with a plaintext legacy bundle.
func covRestoreFixture(t *testing.T, suffix string, statements ...string) RestoreFixture {
	t.Helper()
	db := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, db, suffix)
	for _, query := range statements {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	dump, err := DumpWorkspace(t.Context(), db, ws)
	if err != nil {
		t.Fatal(err)
	}
	path := plaintextBundleFromDump(t, dump, AppliedMigrationVersions(t.Context(), db))
	return NewRestoreFixture(t, db, path)
}
