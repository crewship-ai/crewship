package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// Keep real SQLite transactions and interrupt just one ordered ledger cursor
// after its first successful Next. Scan and query failures are separate cases.
var errLedgerInterrupted = errors.New("interrupted ledger cursor")

type ledgerConnector struct {
	drv    driver.Driver
	path   string
	failAt int32
	reads  atomic.Int32
}
type ledgerConn struct {
	driver.Conn
	c *ledgerConnector
}
type ledgerRows struct {
	driver.Rows
	first bool
}

func (r *ledgerRows) Next(dst []driver.Value) error {
	if r.first {
		return errLedgerInterrupted
	}
	r.first = true
	return r.Rows.Next(dst)
}

func (c *ledgerConnector) Driver() driver.Driver { return c.drv }

func (c *ledgerConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.path)
	if err != nil {
		return nil, err
	}
	return &ledgerConn{conn, c}, nil
}

func (c *ledgerConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err == nil && strings.HasPrefix(q, "SELECT version FROM _migrations ORDER BY version") && c.c.reads.Add(1) == c.c.failAt {
		return &ledgerRows{Rows: rows}, nil
	}
	return rows, err
}

func interruptLedger(t *testing.T, db *sql.DB, n int32) (*sql.DB, *ledgerConnector) {
	t.Helper()
	c := &ledgerConnector{drv: db.Driver(), failAt: n}
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&c.path); err != nil || c.path == "" {
		t.Fatalf("database path: %v", err)
	}
	wrapped := sql.OpenDB(c)
	t.Cleanup(func() { _ = wrapped.Close() })
	return wrapped, c
}

func TestBackupLedgerReadFailure(t *testing.T) {
	for _, tc := range []struct{ name, setup, want string }{
		{"query", "ALTER TABLE _migrations RENAME COLUMN version TO broken", "read _migrations"},
		{"scan", "DROP TABLE _migrations; CREATE TABLE _migrations(version); INSERT INTO _migrations VALUES(1),('broken')", "scan _migrations"},
		{"iteration", "", "interrupted ledger cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "ledger"+tc.name)
			if tc.setup == "" {
				db, _ = interruptLedger(t, db, 1)
			} else if _, err := db.Exec(tc.setup); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			res, err := CreateBackup(t.Context(), db, CreateOptions{Scope: ScopeWorkspace, WorkspaceID: ws, OutputDir: dir, Actor: covAdminActor(), NoEncrypt: true})
			if err == nil {
				target := openMigratedDBCov(t)
				restored, restoreErr := RestoreConfirmed(t.Context(), target, RestoreOptions{Path: res.Path, Actor: covAdminActor()})
				t.Fatalf("published versions=%v restore success=%t error=%v imported=%d", res.Manifest.SchemaMigrationVersions, restored != nil, restoreErr, countRows(t, target, "SELECT count(*) FROM workspaces WHERE id=?", ws))
			}
			if res != nil || !strings.Contains(err.Error(), tc.want) || (tc.setup == "" && !errors.Is(err, errLedgerInterrupted)) {
				t.Fatalf("unexpected backup result: %v %v", res, err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("output: %v %v", files, err)
			}
		})
	}
}

func TestRestoreLedgerRead(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, source, "ledgerrestore")
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	versions, err := database.ReadAppliedMigrationVersions(t.Context(), source)
	if err != nil || len(versions) < 2 {
		t.Fatalf("source ledger: %v", err)
	}
	last := versions[len(versions)-1]
	if database.RestoreBackfillFor(last) != nil {
		t.Fatal("fixture needs an unused hook")
	}
	defer database.RegisterRestoreBackfill(last, func(ctx context.Context, tx *sql.Tx, _ *slog.Logger) error {
		_, err := tx.ExecContext(ctx, "UPDATE workspaces SET name='backfilled' WHERE id=?", ws)
		return err
	})()
	for _, tc := range []struct {
		name          string
		failAt, reads int32
		versions      []int
		want          string
	}{
		{"preflight", 1, 1, versions, ""},
		{"postcommit", 2, 1, versions[:len(versions)-1], "backfilled"},
		{"legacy", 1, 0, nil, "Cov ledgerrestore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedDBCov(t)
			target, c := interruptLedger(t, db, tc.failAt)
			path := plaintextBundleFromDump(t, dump, tc.versions)
			res, err := RestoreConfirmed(t.Context(), target, RestoreOptions{Path: path, Actor: covAdminActor()})
			var name string
			readErr := db.QueryRow("SELECT name FROM workspaces WHERE id=?", ws).Scan(&name)
			if tc.want == "" {
				if !errors.Is(err, errLedgerInterrupted) || res != nil || !errors.Is(readErr, sql.ErrNoRows) {
					t.Fatalf("preflight error=%v target=%v", err, readErr)
				}
			} else if err != nil || res == nil || readErr != nil || name != tc.want {
				t.Fatalf("restore success=%t error=%v target=%q readErr=%v want=%q ledger queries=%d", res != nil, err, name, readErr, tc.want, c.reads.Load())
			}
			if got := c.reads.Load(); got != tc.reads {
				t.Fatalf("ledger queries=%d want %d", got, tc.reads)
			}
		})
	}
}

func (c *ledgerConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
