package api

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

// The upgrade suspends accounts whose first sign-in link may have reached
// somebody else, and it may suspend the last instance administrator. That must
// not make the server choose administrators again among the owners.

// upgradedWith is a server that ran the release before, where nobody had asked
// yet who administers it, and was then upgraded. In the oldest workspace ann is
// an owner with nothing to check. bea is an owner and boss an admin whom the
// upgrade suspends: both are in a second workspace too, with no record of how.
func upgradedWith(t *testing.T, seed string) *sql.DB {
	t.Helper()
	db, err := database.Open("file:" + filepath.Join(t.TempDir(), "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	quiet := slog.New(slog.DiscardHandler)
	if err := database.MigrateBefore(t.Context(), db.DB, quiet, "setup_link_accounts"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug,created_at) VALUES('old','Old','old','2026-11-01T00:00:00Z'),('new','New','new','2026-11-02T00:00:00Z')`)
	mustExec(t, db.DB, `INSERT INTO users(id,email,hashed_password) VALUES('ann','ann@ex.com','h'),('bea','bea@ex.com','h'),('boss','boss@ex.com','h'),('late','late@ex.com','h')`)
	mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES
		('m1','old','ann','OWNER','2026-11-03T00:00:00Z'),
		('m2','old','bea','OWNER','2026-11-03T00:00:00Z'),('m3','new','bea','MEMBER','2026-11-04T00:00:00Z'),
		('m4','old','boss','ADMIN','2026-11-03T00:00:00Z'),('m5','new','boss','MEMBER','2026-11-04T00:00:00Z')`)
	if seed != "" {
		mustExec(t, db.DB, seed)
	}
	if err := database.Migrate(t.Context(), db.DB, quiet); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"bea", "boss"} {
		if !accountSuspended(t.Context(), db.DB, id) {
			t.Fatalf("the upgrade did not suspend %s, so this shows nothing", id)
		}
	}
	return db.DB
}

// administrators asks for everybody, twice and over a second start.
func administrators(t *testing.T, db *sql.DB) string {
	t.Helper()
	ask := func() string {
		var got []string
		for _, id := range []string{"late", "bea", "ann", "boss"} {
			ok, _, err := instanceAdminStatus(context.Background(), db, id)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				got = append(got, id)
			}
		}
		return strings.Join(got, " ")
	}
	first := ask()
	if err := database.Migrate(t.Context(), db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if again := ask(); again != first {
		t.Fatalf("administrators changed from %q to %q", first, again)
	}
	return first
}

const (
	joinsLater   = `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m6','old','late','OWNER')`
	renewsAccess = `UPDATE users SET suspended_at=NULL,suspended_reason=NULL`
	markerRow    = `INSERT INTO app_settings(key,value,updated_at) VALUES('instance.admin_bootstrapped','already named','2026-12-01T00:00:00Z');`
	namesBoss    = `UPDATE users SET instance_role='ADMIN' WHERE id='boss';`
	withoutAnn   = `DELETE FROM workspace_members WHERE user_id='ann';`
)

func TestUpgradeThatSuspendsTheLastAdministratorNamesNobodyElse(t *testing.T) {
	for name, seed := range map[string]string{
		"nobody had asked yet":  namesBoss,
		"the choice was closed": namesBoss + markerRow,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(backup.InstanceOwnerEmailEnv, "")
			db := upgradedWith(t, seed)
			mustExec(t, db, joinsLater)
			if got := administrators(t, db); got != "" {
				t.Fatalf("administrators after the upgrade = %q, want nobody: the named one is only suspended", got)
			}
			mustExec(t, db, renewsAccess)
			if got := administrators(t, db); got != "boss" {
				t.Fatalf("administrators after renewing access = %q, want the named one again", got)
			}
		})
	}
}

func TestUpgradeKeepsTheFirstChoiceToTheOwnersOfThatTime(t *testing.T) {
	for name, tc := range map[string]struct{ seed, want string }{
		"one owner is suspended":   {"", "ann"},
		"every owner is suspended": {withoutAnn, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(backup.InstanceOwnerEmailEnv, "")
			db := upgradedWith(t, tc.seed)
			mustExec(t, db, joinsLater)
			if got := administrators(t, db); got != tc.want {
				t.Fatalf("administrators after the upgrade = %q, want %q", got, tc.want)
			}
			// Renewing access gives back the account, not a role it never had.
			mustExec(t, db, renewsAccess)
			if got := administrators(t, db); got != tc.want {
				t.Fatalf("administrators after renewing access = %q, want %q", got, tc.want)
			}
			var audit sql.NullString
			if err := db.QueryRow(`SELECT group_concat(metadata) FROM instance_audit_logs WHERE action='instance.admin_bootstrapped'`).Scan(&audit); err != nil {
				t.Fatal(err)
			}
			if want := map[string]string{"ann": `{"user_ids":["ann"]}`}[tc.want]; audit.String != want {
				t.Fatalf("audit = %q, want %q", audit.String, want)
			}
		})
	}
}

// The people left are checked again when the server chooses, and the list of
// them does not outlive that.
func TestUpgradeChecksThePeopleLeftAgain(t *testing.T) {
	for name, tc := range map[string]struct{ since, want string }{
		"nothing changed":        {``, "ann"},
		"suspended since":        {`UPDATE users SET suspended_at='2026-12-28T00:00:00Z' WHERE id='ann'`, ""},
		"no longer an owner":     {`UPDATE workspace_members SET role='ADMIN' WHERE user_id='ann'`, ""},
		"no longer a member":     {`DELETE FROM workspace_members WHERE user_id='ann'`, ""},
		"the person was deleted": {`DELETE FROM users WHERE id='ann'`, ""},
		// ann owns the next workspace too, but was not chosen for that one.
		"the workspace was deleted": {`UPDATE workspaces SET deleted_at='2026-12-28T00:00:00Z' WHERE id='old'; INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m8','new','ann','OWNER')`, ""},
		"an older workspace came":   {`INSERT INTO workspaces(id,name,slug,created_at) VALUES('older','Older','older','2025-01-01T00:00:00Z'); INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m9','older','late','OWNER')`, "ann"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(backup.InstanceOwnerEmailEnv, "")
			db := upgradedWith(t, "")
			var limit string
			if err := db.QueryRow(`SELECT value FROM app_settings WHERE key=?`, database.FirstAdministratorsLimit).Scan(&limit); err != nil || limit != `{"workspace_id":"old","user_ids":["ann"]}` {
				t.Fatalf("limit = %q, %v, want ids only", limit, err)
			}
			if bootstrapped(t, db) {
				t.Fatal("the upgrade closed the choice although somebody is left")
			}
			if tc.since != "" {
				mustExec(t, db, tc.since)
			}
			if name != "an older workspace came" {
				mustExec(t, db, joinsLater)
			}
			if got := administrators(t, db); got != tc.want {
				t.Fatalf("administrators = %q, want %q", got, tc.want)
			}
			var left int
			if err := db.QueryRow(`SELECT count(*) FROM app_settings WHERE key=?`, database.FirstAdministratorsLimit).Scan(&left); err != nil || left != 0 || !bootstrapped(t, db) {
				t.Fatalf("limit rows = %d (%v), closed = %v, want the list gone and the choice closed", left, err, bootstrapped(t, db))
			}
		})
	}
}

// Closed by the upgrade itself, not by the first question.
func TestUpgradeClosesTheChoiceAtOnce(t *testing.T) {
	for name, seed := range map[string]string{"somebody is named": namesBoss, "every owner is suspended": withoutAnn} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(backup.InstanceOwnerEmailEnv, "")
			if !bootstrapped(t, upgradedWith(t, seed)) {
				t.Fatal("the choice stayed open")
			}
		})
	}
}

func TestUpgradeLeavesTheConfiguredOwner(t *testing.T) {
	for name, seed := range map[string]string{"nobody named": "", "the named one is suspended": namesBoss} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(backup.InstanceOwnerEmailEnv, "late@ex.com")
			db := upgradedWith(t, seed)
			if got := administrators(t, db); got != "late" {
				t.Fatalf("administrators = %q, want only the configured owner", got)
			}
		})
	}
}

func TestUpgradeWithoutAWorkspaceStillWaitsForTheFirstOne(t *testing.T) {
	t.Setenv(backup.InstanceOwnerEmailEnv, "")
	db := upgradedWith(t, `UPDATE workspaces SET deleted_at='2026-11-20T00:00:00Z';`)
	if got := administrators(t, db); got != "" {
		t.Fatalf("administrators = %q without a workspace", got)
	}
	mustExec(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('first','First','first')`)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m7','first','late','OWNER')`)
	if got := administrators(t, db); got != "late" {
		t.Fatalf("administrators = %q, want the owner of the first workspace", got)
	}
}

// The same without an upgrade: somebody suspended the named administrator
// before the server first asked.
func TestBootstrapSeesASuspendedAdministrator(t *testing.T) {
	t.Setenv(backup.InstanceOwnerEmailEnv, "")
	db := setupTestDB(t)
	seedInstanceWorkspace(t, db, "old", "2026-01-01 00:00:00")
	seedInstanceUser(t, db, "first", "first@ex.com", "old", "OWNER")
	seedInstanceUser(t, db, "boss", "boss@ex.com", "", "")
	mustExec(t, db, `UPDATE users SET instance_role='ADMIN',suspended_at='2026-09-30',suspended_reason='left' WHERE id='boss'`)
	if ok, _, err := instanceAdminStatus(context.Background(), db, "first"); ok || err != nil {
		t.Fatalf("an owner became an instance administrator while the named one is suspended (%v)", err)
	}
	if !bootstrapped(t, db) {
		t.Fatal("the choice stayed open")
	}
}
