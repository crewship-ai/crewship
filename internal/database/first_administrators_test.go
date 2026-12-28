package database

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ann owns the oldest workspace and stays. bea owns it too and is suspended.
const firstOwners = `INSERT INTO workspaces(id,name,slug,created_at) VALUES('w1','One','one','2026-11-01T00:00:00Z'),('w2','Two','two','2026-11-02T00:00:00Z');
	INSERT INTO users(id,email,hashed_password) VALUES('ann','ann@example.test','h'),('bea','bea@example.test','h');
	INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES('m1','w1','ann','OWNER','2026-11-03T00:00:00Z'),
	 ('m2','w1','bea','OWNER','2026-11-03T00:00:00Z'),('m3','w2','bea','MEMBER','2026-11-04T00:00:00Z');`

// The preview says the same as the upgrade, before it, and writes nothing.
func TestFirstAdministratorsPreviewMatchesTheUpgrade(t *testing.T) {
	for name, tc := range map[string]struct {
		seed, owner string
		want        AdministratorSignIn
	}{
		"an owner is left":                {``, "", AdministratorSignsIn},
		"every owner is suspended":        {`DELETE FROM users WHERE id='ann';`, "", NoAdministratorNamed},
		"the named one is suspended":      {`UPDATE users SET instance_role='ADMIN' WHERE id='bea';`, "", NoAdministratorSignsIn},
		"chosen before and gone":          {`INSERT INTO app_settings(key,value) VALUES('instance.admin_bootstrapped','x');`, "", NoAdministratorNamed},
		"the configured owner is left":    {`DELETE FROM workspace_members WHERE user_id='ann';`, "ANN@example.test", AdministratorSignsIn},
		"the configured one is suspended": {``, "bea@example.test", NoAdministratorSignsIn},
	} {
		t.Run(name, func(t *testing.T) {
			db := beforeAccountReviews(t, firstOwners+tc.seed)
			t.Setenv("CREWSHIP_OWNER_EMAIL", tc.owner)
			state := func() (all string) {
				require.NoError(t, db.QueryRow(`SELECT (SELECT coalesce(group_concat(key||value),'') FROM app_settings)||(SELECT group_concat(id||coalesce(instance_role,'')||coalesce(suspended_at,'')) FROM users)||(SELECT count(*) FROM instance_audit_logs)`).Scan(&all))
				return all
			}
			before := state()
			accounts, err := SetupLinkAccounts(t.Context(), db)
			require.NoError(t, err)
			preview, err := AdministratorLeft(t.Context(), db, accounts)
			require.NoError(t, err)
			require.Equal(t, tc.want, preview, "preview")
			require.Equal(t, before, state(), "the preview wrote something")

			require.NoError(t, Migrate(t.Context(), db.DB, slog.New(slog.DiscardHandler)))
			after, err := AdministratorLeft(t.Context(), db, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, after, "after the upgrade")
		})
	}
}

// Renewing access does not bring an administrator back when nobody was one, so
// the text gives the command that does, also once every account is settled.
func TestUpgradeWithoutAnAdministratorSaysHowToNameOne(t *testing.T) {
	require.Equal(t, "crewship admin instance add-admin <email> --local", NameAdministratorCommand)
	db := beforeAccountReviews(t, firstOwners+`DELETE FROM users WHERE id='ann';`)
	var log strings.Builder
	require.NoError(t, Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	for what, lines := range map[string]func() []string{
		"log": func() []string { return []string{log.String()} },
		"start": func() []string {
			lines, err := OpenAccountReviews(t.Context(), db.DB)
			require.NoError(t, err)
			return lines
		},
		"every account settled": func() []string {
			_, err := db.Exec(`UPDATE users SET suspended_at=NULL,suspended_reason=NULL; UPDATE account_access_reviews SET resolved_at='now',resolution='renewed'`)
			require.NoError(t, err)
			lines, err := OpenAccountReviews(t.Context(), db.DB)
			require.NoError(t, err)
			return lines
		},
	} {
		got := lines()
		require.NotEmpty(t, got, what)
		require.Contains(t, got[0], "NO INSTANCE ADMINISTRATOR IS LEFT", what)
		require.Contains(t, got[0], NameAdministratorCommand, what)
		require.Contains(t, got[0], RestoreAccountCommand, what)
	}
	_, err := db.Exec(`UPDATE users SET instance_role='ADMIN' WHERE id='bea'`)
	require.NoError(t, err)
	lines, err := OpenAccountReviews(t.Context(), db.DB)
	require.NoError(t, err)
	require.Empty(t, lines)
}

// Going back to the older version: it chooses among the active owners, so the
// restored copy closes the choice when the accounts it keeps suspended were the
// ones who count. A list from an older copy never lets more people in.
func TestRestoreSnapshotDoesNotReopenTheFirstChoice(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	const (
		open   = `UPDATE users SET instance_role=NULL; DELETE FROM app_settings WHERE key LIKE 'instance.admin%';`
		names  = `UPDATE users SET instance_role='ADMIN' WHERE id='u2';`
		owns   = `UPDATE workspace_members SET role='OWNER' WHERE user_id='u2';`
		byHand = `UPDATE users SET suspended_at='2026-12-01T00:00:00Z',suspended_reason='left the company' WHERE id='u2';`
		alone  = `UPDATE workspace_members SET role='ADMIN' WHERE user_id='u1';`
	)
	marked := func(how string) string {
		return fmt.Sprintf(`INSERT INTO app_settings(key,value) VALUES('%s','%s');`, FirstAdministratorsChosen, how)
	}
	type restore struct {
		snapshot, current string
		closed            int
	}
	cases := map[string]restore{}
	for name, tc := range map[string]restore{
		"the named one stays suspended": {open + names, open + names + marked("already named"), 1},
		"every owner stays suspended":   {open + alone + owns, open + alone + owns + marked("nobody left"), 1},
		"an owner is left":              {open + owns, open + owns + `UPDATE users SET instance_role='ADMIN' WHERE id='u1';` + marked("oldest workspace owners"), 0},
	} {
		tc.current += upgradeSuspend
		cases[name] = tc
	}
	// The upgrade suspended nobody, so the restore changes no account.
	cases["named, suspended by hand, another active owner"] = restore{open + names + byHand, open + names + byHand + marked("already named"), 1}
	cases["named, suspended by hand, no active owner"] = restore{open + names + byHand + alone, open + names + byHand + alone + marked("already named"), 1}
	cases["the only owner suspended by hand"] = restore{open + alone + owns + byHand, open + alone + owns + byHand + marked("nobody left"), 1}
	// The older version would close it by itself. The role stays as it was.
	cases["named and active"] = restore{open + names, open + names + marked("already named"), 1}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CREWSHIP_OWNER_EMAIL", "")
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, snapshot, beforeReviews+tc.snapshot)
			execAt(t, dbPath, tc.current)
			passwords := countAt(t, snapshot, `SELECT count(*) FROM users WHERE hashed_password<>'!'`)
			before, err := os.ReadFile(snapshot)
			require.NoError(t, err)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			result, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
			require.NoError(t, err)
			require.Equal(t, passwords-result.Suspended, countAt(t, dbPath, `SELECT count(*) FROM users WHERE hashed_password<>'!'`), "other accounts changed")
			const administrators = `SELECT count(*) FROM users WHERE instance_role='ADMIN' AND id='u2'`
			require.Equal(t, countAt(t, snapshot, administrators), countAt(t, dbPath, administrators), "the role changed")
			after, err := os.ReadFile(snapshot)
			require.NoError(t, err)
			require.True(t, bytes.Equal(before, after), "the snapshot itself changed")
			require.Equal(t, tc.closed, countAt(t, dbPath, `SELECT count(*) FROM app_settings WHERE key='instance.admin_bootstrapped'`))
		})
	}

	t.Run("a list in the snapshot", func(t *testing.T) {
		t.Setenv("CREWSHIP_OWNER_EMAIL", "")
		dbPath, snapshot := copyFixture(t, original, originalSnapshot)
		execAt(t, snapshot, open+owns+`INSERT INTO app_settings(key,value) SELECT '`+FirstAdministratorsLimit+`',json_object('workspace_id',workspace_id,'user_ids',json_array('u2')) FROM workspace_members WHERE user_id='u2'`)
		execAt(t, dbPath, open+owns+marked("nobody left"))
		access, err := CompareSnapshotAccess(dbPath, snapshot)
		require.NoError(t, err)
		returns := strings.Join(access.Returns, "\n")
		require.Contains(t, returns, `instance administrator "member@example.test" comes back`)
		require.NotContains(t, returns, "owner@example.test")
	})
}

func TestConfiguredOwnerUsesOneExactAccount(t *testing.T) {
	const seed = firstOwners + `DROP INDEX idx_users_email_nocase;
		UPDATE users SET email='Bea@example.test' WHERE id='bea';
		UPDATE users SET email='bea@example.test' WHERE id='ann';`
	for _, tc := range []struct {
		address, id string
		want        AdministratorSignIn
	}{
		{" Bea@example.test ", "bea", NoAdministratorSignsIn},
		{"bea@example.test", "ann", AdministratorSignsIn},
		{"BEA@example.test", "", NoAdministratorSignsIn},
	} {
		t.Run(tc.address, func(t *testing.T) {
			db := beforeAccountReviews(t, seed)
			t.Setenv("CREWSHIP_OWNER_EMAIL", tc.address)
			accounts, err := SetupLinkAccounts(t.Context(), db)
			require.NoError(t, err)
			require.Len(t, accounts, 2)
			for _, a := range accounts {
				require.Equal(t, a.UserID == tc.id, a.Administrator, a.UserID)
			}
			left, err := AdministratorLeft(t.Context(), db, accounts)
			require.NoError(t, err)
			require.Equal(t, tc.want, left)
		})
	}
}
