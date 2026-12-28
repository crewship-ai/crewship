package database

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// peopleBeforeReviews is everybody the rule tells apart, one person per case.
// Two workspaces, except where the case is about having only one.
const peopleBeforeReviews = `
INSERT INTO workspaces(id,name,slug,created_at) VALUES('w1','One','one','2026-11-01T00:00:00Z'),('w2','Two','two','2026-11-01T00:00:00Z'),('w3','Gone','gone','2026-11-01T00:00:00Z');
UPDATE workspaces SET deleted_at='2026-11-20T00:00:00Z' WHERE id='w3';
INSERT INTO users(id,email,hashed_password) VALUES
 ('founder','founder@example.test','h'),('linked','linked@example.test','h'),('left','left@example.test','h'),('invited-too','invited-too@example.test','h'),
 ('alone','alone@example.test','h'),('silent','silent@example.test','h'),('silent-alone','silent-alone@example.test','h'),('clean','clean@example.test','h'),
 ('by-admin','by-admin@example.test','h'),('unused','unused@example.test',NULL),('session','session@example.test',NULL),('no-flag','no-flag@example.test','h');
INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES
 ('m1','w1','founder','OWNER','2026-11-01T00:00:00Z'),('m2','w2','founder','OWNER','2026-11-01T00:00:00Z'),
 ('m3','w1','linked','MEMBER','2026-11-05T00:00:00Z'),('m4','w2','linked','MEMBER','2026-11-06T00:00:00Z'),
 ('m5','w1','left','MEMBER','2026-11-05T00:00:00Z'),
 ('m6','w1','invited-too','MEMBER','2026-11-05T00:00:00Z'),('m7','w2','invited-too','MEMBER','2026-11-06T00:00:00Z'),
 ('m8','w1','alone','MEMBER','2026-11-05T00:00:00Z'),
 ('m9','w1','silent','MEMBER','2026-11-05T00:00:00Z'),('m10','w2','silent','MEMBER','2026-11-06T00:00:00Z'),
 ('m11','w1','silent-alone','MEMBER','2026-11-05T00:00:00Z'),
 ('m12','w1','clean','MEMBER','2026-11-05T00:00:00Z'),('m13','w2','clean','MEMBER','2026-11-06T00:00:00Z'),
 ('m14','w1','by-admin','MEMBER','2026-11-05T00:00:00Z'),('m15','w2','by-admin','MEMBER','2026-11-06T00:00:00Z'),
 ('m16','w1','unused','MEMBER','2026-11-05T00:00:00Z'),('m17','w2','unused','MEMBER','2026-11-06T00:00:00Z'),
 ('m18','w1','session','MEMBER','2026-11-05T00:00:00Z'),('m19','w2','session','MEMBER','2026-11-06T00:00:00Z'),
 ('m20','w1','no-flag','MEMBER','2026-11-05T00:00:00Z'),('m21','w2','no-flag','MEMBER','2026-11-06T00:00:00Z');
INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,payload) VALUES
 ('j1','w1','member.added','user','s','{"subject_user_id":"linked","created_user":true,"setup_link_issued":true}'),
 ('j2','w2','member.added','user','s','{"subject_user_id":"linked","created_user":false,"setup_link_issued":false}'),
 ('j3','w1','member.added','user','s','{"subject_user_id":"left","created_user":true,"setup_link_issued":true}'),
 ('j4','w3','member.removed','user','s','{"subject_user_id":"left"}'),
 ('j5','w1','member.added','user','s','{"subject_user_id":"invited-too","created_user":true,"setup_link_issued":true}'),
 ('j6','w1','member.added','user','s','{"subject_user_id":"alone","created_user":true,"setup_link_issued":true}'),
 ('j7','w1','member.added','user','s','{"subject_user_id":"clean","created_user":false,"setup_link_issued":false}'),
 ('j8','w1','member.added','user','s','{"subject_user_id":"unused","created_user":true,"setup_link_issued":true}'),
 ('j9','w1','member.added','user','s','{"subject_user_id":"session","created_user":true,"setup_link_issued":true}'),
 ('j10','w1','member.added','user','s','{"subject_user_id":"no-flag"}'),('j11','w2','member.added','user','s','{"subject_user_id":"no-flag"}'),
 ('j12','w1','member.added','user','s','not json');
INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at,accepted_at) VALUES
 ('i1','w2','Invited-Too@example.test','MEMBER','founder','t1','2099-01-01T00:00:00Z','2026-11-06T00:00:00Z'),
 ('i2','w2','clean@example.test','MEMBER','founder','t2','2099-01-01T00:00:00Z','2026-11-06T00:00:00Z');
INSERT INTO instance_audit_logs(id,action,entity_type,entity_id,target_workspace_id,created_at) VALUES
 ('a1','instance.member_added','workspace_member','by-admin','w1','2026-11-05T00:00:00Z'),('a2','instance.member_added','workspace_member','by-admin','w2','2026-11-06T00:00:00Z'),
 ('a3','instance.setup_link_issued','user','by-admin',NULL,'2026-11-05T00:00:00Z');
INSERT INTO user_sessions(id,user_id,expires_at) VALUES('s1','session','2099-01-01T00:00:00Z'),('s2','linked','2099-01-01T00:00:00Z');
INSERT INTO cli_tokens(id,user_id,name,token_hash) VALUES('c1','linked','n','h1');
`

// beforeAccountReviews is a database just before the upgrade step.
func beforeAccountReviews(t *testing.T, seed string) *DB {
	t.Helper()
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	db, err := Open("file:" + t.TempDir() + "/crewship.db")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	require.NoError(t, applyMigrationsUpTo(t.Context(), db.DB, setupLinkAccountsVersion-1, slog.New(slog.DiscardHandler)))
	_, err = db.Exec(seed)
	require.NoError(t, err)
	return db
}

func reviewed(accounts []SetupLinkAccount) map[string]string {
	got := map[string]string{}
	for _, a := range accounts {
		got[a.UserID] = a.Evidence
		if a.Suspend {
			got[a.UserID] += " suspended"
		}
	}
	return got
}

func TestSetupLinkAccountsTellsPeopleApart(t *testing.T) {
	want := map[string]string{
		"linked": "workspace_link suspended", "left": "workspace_link suspended", "invited-too": "workspace_link suspended",
		"session": "workspace_link suspended", "silent": "unrecorded suspended", "no-flag": "unrecorded suspended",
		"alone": "workspace_link", "silent-alone": "unrecorded", "by-admin": "administrator_link",
	}
	db := beforeAccountReviews(t, peopleBeforeReviews)
	before, err := SetupLinkAccounts(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, want, reviewed(before), "preview")

	require.NoError(t, Migrate(context.Background(), db.DB, slog.New(slog.DiscardHandler)))
	one := func(query string) (n int) {
		require.NoError(t, db.QueryRow(query).Scan(&n))
		return n
	}
	require.Equal(t, 6, one(`SELECT count(*) FROM users WHERE suspended_at IS NOT NULL AND access_revoked_at IS NOT NULL`))
	require.Equal(t, 6, one(`SELECT count(*) FROM account_access_reviews r JOIN users u ON u.id=r.user_id WHERE r.result='suspended' AND u.suspended_at IS NOT NULL AND r.resolved_at IS NULL`))
	require.Equal(t, 3, one(`SELECT count(*) FROM account_access_reviews r JOIN users u ON u.id=r.user_id WHERE r.result='listed' AND u.suspended_at IS NULL`))
	require.Zero(t, one(`SELECT count(*) FROM user_sessions WHERE revoked_at IS NULL`))
	require.Zero(t, one(`SELECT count(*) FROM cli_tokens WHERE revoked_at IS NULL`))
	require.Zero(t, one(`SELECT count(*) FROM users WHERE id='linked' AND hashed_password IS NOT 'h'`), "the upgrade itself erases nothing")

	// The second start changes nothing more.
	require.NoError(t, Migrate(context.Background(), db.DB, slog.New(slog.DiscardHandler)))
	require.Equal(t, 9, one(`SELECT count(*) FROM account_access_reviews`))
}

// A return to the older version takes the sign-in of a reviewed account away
// and keeps it suspended. The next upgrade puts it on the list again.
func TestSetupLinkAccountsListsAReturnedAccountAgain(t *testing.T) {
	db := beforeAccountReviews(t, peopleBeforeReviews+`UPDATE users SET hashed_password='!',suspended_at='2026-12-28T00:00:00Z',suspended_reason='`+AccountReviewReason+`' WHERE id='linked';
		DELETE FROM user_sessions; DELETE FROM cli_tokens;`)
	require.NoError(t, Migrate(context.Background(), db.DB, slog.New(slog.DiscardHandler)))
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM account_access_reviews r JOIN users u ON u.id=r.user_id
		WHERE u.id='linked' AND r.result='suspended' AND r.resolved_at IS NULL AND u.suspended_at IS NOT NULL`).Scan(&n))
	require.Equal(t, 1, n)
}

// The role of today decides nothing, and nobody is locked out without the
// command that lets them in again.
func TestSetupLinkAccountsSaysFirstWhenNoAdministratorIsLeft(t *testing.T) {
	db := beforeAccountReviews(t, peopleBeforeReviews+`UPDATE users SET instance_role='ADMIN' WHERE id IN ('linked','unused');`)
	accounts, err := SetupLinkAccounts(t.Context(), db)
	require.NoError(t, err)
	left := func() AdministratorSignIn {
		left, err := AdministratorLeft(t.Context(), db, accounts)
		require.NoError(t, err)
		return left
	}
	// A linked sign-in may or may not work, a password does.
	_, err = db.Exec(`INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('oauth','unused','oauth','google','g')`)
	require.NoError(t, err)
	require.Equal(t, AdministratorUnconfirmed, left())
	require.Contains(t, accountReviewLines(left(), 1)[0], RestoreAccountCommand)
	_, err = db.Exec(`UPDATE users SET hashed_password='h' WHERE id='unused'`)
	require.NoError(t, err)
	require.Equal(t, AdministratorSignsIn, left())
	require.Len(t, accountReviewLines(left(), 1), 1)
	_, err = db.Exec(`UPDATE users SET hashed_password='!' WHERE id='unused'; DELETE FROM accounts WHERE id='oauth'`)
	require.NoError(t, err)
	require.Equal(t, NoAdministratorSignsIn, left())
	_, err = db.Exec(`UPDATE users SET hashed_password=NULL WHERE id='unused'`)
	require.NoError(t, err)
	require.Equal(t, NoAdministratorSignsIn, left())

	var log strings.Builder
	require.NoError(t, Migrate(context.Background(), db.DB, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn}))))
	first, _, _ := strings.Cut(log.String()[strings.Index(log.String(), "NO INSTANCE ADMINISTRATOR"):], "\n")
	require.Contains(t, first, RestoreAccountCommand)
	require.Less(t, strings.Index(log.String(), "NO INSTANCE ADMINISTRATOR"), strings.Index(log.String(), "6 account(s) are suspended"))

	lines, err := OpenAccountReviews(t.Context(), db.DB)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	_, err = db.Exec(`UPDATE users SET suspended_at=NULL WHERE id='linked'; UPDATE account_access_reviews SET resolved_at='now' WHERE result='suspended'`)
	require.NoError(t, err)
	lines, err = OpenAccountReviews(t.Context(), db.DB)
	require.NoError(t, err)
	require.Empty(t, lines)
}

// Joining in the second a workspace was made does not make anybody its founder.
func TestSetupLinkAccountsKnowsWhoFoundedAWorkspace(t *testing.T) {
	const second = "2026-11-01T00:00:00Z"
	for name, tc := range map[string]struct {
		seed string
		want map[string]string
	}{
		"the only owner of that moment": {``, map[string]string{}},
		"somebody else joined in it too": {
			`INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES('m3','w1','other','MEMBER','` + second + `'),('m4','w2','other','MEMBER','2026-11-05T00:00:00Z')`,
			map[string]string{"founder": "unrecorded suspended", "other": "unrecorded suspended"},
		},
		"that is on record": {
			`INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES('m3','w1','other','MEMBER','` + second + `'),('m4','w2','other','MEMBER','2026-11-05T00:00:00Z');
			INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,payload) VALUES('j','w1','member.owner_created','user','s','{"subject_user_id":"founder"}')`,
			map[string]string{"other": "unrecorded suspended"},
		},
		"not the owner": {
			`UPDATE workspace_members SET role='ADMIN' WHERE id='m1'`,
			map[string]string{"founder": "unrecorded suspended"},
		},
		"a second later": {
			`UPDATE workspace_members SET created_at='2026-11-01T00:00:01Z' WHERE id='m1'`,
			map[string]string{"founder": "unrecorded suspended"},
		},
		"the owner was added by somebody": {
			`INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,payload) VALUES('j','w1','member.added','user','s','{"subject_user_id":"founder"}')`,
			map[string]string{"founder": "unrecorded suspended"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := beforeAccountReviews(t, `INSERT INTO workspaces(id,name,slug,created_at) VALUES('w1','One','one','`+second+`'),('w2','Two','two','`+second+`');
				INSERT INTO users(id,email,hashed_password) VALUES('founder','founder@example.test','h'),('other','other@example.test','h');
				INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES('m1','w1','founder','OWNER','`+second+`'),('m2','w2','founder','OWNER','`+second+`');`+tc.seed)
			accounts, err := SetupLinkAccounts(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, tc.want, reviewed(accounts))
		})
	}
}

func TestSetupLinkAccountsLeavesANewInstallationAlone(t *testing.T) {
	db := beforeAccountReviews(t, `INSERT INTO workspaces(id,name,slug,created_at) VALUES('w','W','w','2026-12-01T00:00:00Z');
		INSERT INTO users(id,email,hashed_password,instance_role) VALUES('u','u@example.test','h','ADMIN');
		INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at) VALUES('m','w','u','OWNER','2026-12-01T00:00:00Z')`)
	accounts, err := SetupLinkAccounts(t.Context(), db)
	require.NoError(t, err)
	require.Empty(t, accounts)
}

// The text is stored with the accounts and tells this suspension from one that
// somebody decided. Changing it would leave the stored ones unrecognised.
func TestAccountReviewReasonStaysAsStored(t *testing.T) {
	require.Equal(t, "Suspended by the upgrade: a workspace may have received the first sign-in link of this account. Check the person, then renew their access.", AccountReviewReason)
}
