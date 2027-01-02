package backup_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func TestInstanceLedgerCreate(t *testing.T) {
	for _, tc := range []struct{ name, stmt, want string }{
		{"missing", "DROP TABLE _migrations", "empty or missing"},
		{"empty", "DELETE FROM _migrations", "empty or missing"},
		{"query", "ALTER TABLE _migrations RENAME COLUMN version TO broken", "read _migrations"},
		{"scan", "DROP TABLE _migrations; CREATE TABLE _migrations(version,name,applied_at); INSERT INTO _migrations VALUES(1,'first',''),('broken','second','')", "scan _migrations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstanceFixture(t)
			if _, err := f.db.Exec(tc.stmt); err != nil {
				t.Fatal(err)
			}
			res, err := backup.CreateInstanceBackup(t.Context(), f.db, backup.InstanceOptions{OutputDir: f.outputDir, Actor: backup.Actor{UserID: "u_admin", Role: "instance_admin"}, Recipients: []age.Recipient{f.identity.Recipient()}, Paths: f.paths, RecoveryKit: true})
			if err == nil {
				for _, force := range []bool{false, true} {
					target := t.TempDir()
					rep, recoverErr := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: res.Path, Identities: []age.Identity{f.identity}, DataDir: target, Force: force})
					t.Logf("force=%t result=%s applied=%d err=%v marker=%v", force, rep.Result, rep.MigrationsApplied, recoverErr, backup.CheckRecoveryIncomplete(target))
				}
				t.Fatalf("published invalid ledger %v", res.Manifest.SchemaMigrationVersions)
			}
			if res != nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unexpected result %v err=%v", res, err)
			}
			if files, err := os.ReadDir(f.outputDir); err != nil || len(files) != 0 {
				t.Fatalf("output %v err=%v", files, err)
			}
		})
	}
}

func TestInstanceLedgerRecover(t *testing.T) {
	f := newInstanceFixture(t)
	bundle := f.create(t, true)
	for _, tc := range []struct{ name, stmt, want string }{
		{"missing", "DROP TABLE _migrations", "empty or missing"},
		{"empty", "DELETE FROM _migrations", "empty or missing"},
		{"query", "ALTER TABLE _migrations RENAME COLUMN version TO broken", "read _migrations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			defer backup.SetAfterRecoveryHeldForTest(func() error {
				db, err := sql.Open("sqlite", filepath.Join(target, "crewship.db"))
				if err != nil {
					return err
				}
				defer db.Close()
				_, err = db.Exec(tc.stmt)
				return err
			})()
			rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: bundle.Path, Identities: []age.Identity{f.identity}, DataDir: target})
			if err == nil || !strings.Contains(err.Error(), tc.want) || rep.Result != backup.RestoreResultFailed {
				t.Fatalf("result=%s applied=%d err=%v", rep.Result, rep.MigrationsApplied, err)
			}
			if err := backup.CheckRecoveryIncomplete(target); !errors.Is(err, backup.ErrRecoveryIncomplete) {
				t.Fatalf("missing recovery marker: %v", err)
			}
		})
	}
	t.Run("legacy manifest with intact database", func(t *testing.T) {
		rewriteBundleManifest(t, bundle.Path, func(m *backup.Manifest) { m.SchemaMigrationVersions = nil })
		target := t.TempDir()
		rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: bundle.Path, Identities: []age.Identity{f.identity}, DataDir: target})
		if err != nil || rep.Result != backup.RestoreResultOK || rep.MigrationsApplied != 0 {
			t.Fatalf("result=%s applied=%d err=%v", rep.Result, rep.MigrationsApplied, err)
		}
		db, err := sql.Open("sqlite", filepath.Join(target, "crewship.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM workspaces WHERE id IN ('ws_e2e_1','ws_lab')").Scan(&n); err != nil || n != 2 {
			t.Fatalf("restored workspaces=%d err=%v", n, err)
		}
	})
}

// Recovery must commit a real schema change. Undo just this migration on
// a private, unseeded copy, including the triggers attached to other tables.
// The original upgrade-chain tests still use historical databases.
func pendingMemberRemovalDB(t *testing.T) *sql.DB {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	if _, err := db.Exec(`DROP TRIGGER workspace_member_removal_cleared;
 DROP TRIGGER workspace_member_removal_user_deleted;
 DROP TABLE workspace_member_removals;`); err != nil {
		t.Fatal(err)
	}
	requirePendingMigration(t, db, 20261213064500, "workspace_member_removals")
	return db
}

func requirePendingMigration(t *testing.T, db *sql.DB, version int64, name string) {
	t.Helper()
	var removed int64
	if err := db.QueryRow("DELETE FROM _migrations WHERE version=? AND name=? RETURNING version", version, name).Scan(&removed); err != nil || removed != version {
		t.Fatalf("make %s pending: version=%d err=%v", name, removed, err)
	}
}

// The ledger is readable until the real migration writes its record.
// A failed final scan must not turn a completed migration into a reported zero.
func TestInstanceLedgerAfterMigration(t *testing.T) {
	db := pendingMemberRemovalDB(t)
	if _, err := db.Exec(`ALTER TABLE _migrations RENAME TO original_ledger;
 CREATE TABLE _migrations(version INTEGER UNIQUE,name TEXT,applied_at TEXT);
 INSERT INTO _migrations SELECT version,name,applied_at FROM original_ledger;
 DROP TABLE original_ledger;
 CREATE TRIGGER break_final_read AFTER INSERT ON _migrations WHEN NEW.version=20261213064500
 BEGIN UPDATE _migrations SET version='broken' WHERE version=NEW.version; END;`); err != nil {
		t.Fatal(err)
	}
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := backup.CreateInstanceBackup(t.Context(), db, backup.InstanceOptions{OutputDir: t.TempDir(), Actor: backup.Actor{UserID: "u_admin", Role: "instance_admin"}, Recipients: []age.Recipient{id.Recipient()}})
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: bundle.Path, Identities: []age.Identity{id}, DataDir: target})
	landed, openErr := sql.Open("sqlite", filepath.Join(target, "crewship.db"))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer landed.Close()
	var n int
	if e := landed.QueryRow("SELECT count(*) FROM _migrations WHERE version='broken' AND name='workspace_member_removals'").Scan(&n); e != nil || n != 1 {
		t.Fatalf("fault not reached: %d %v recovery=%v", n, e, err)
	}
	if err == nil || !strings.Contains(err.Error(), "scan _migrations") || rep.Result != backup.RestoreResultFailed {
		t.Fatalf("result=%s applied=%d err=%v", rep.Result, rep.MigrationsApplied, err)
	}
	if err := backup.CheckRecoveryIncomplete(target); !errors.Is(err, backup.ErrRecoveryIncomplete) {
		t.Fatalf("missing recovery marker: %v", err)
	}
}
