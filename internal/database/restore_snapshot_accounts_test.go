package database

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	beforeReviews  = `DROP TABLE account_access_reviews;`
	upgradeSuspend = `INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('u2','suspended','workspace_link','2026-12-27T00:00:00Z');
		UPDATE users SET suspended_at='2026-12-27T00:00:00Z',suspended_reason='` + AccountReviewReason + `' WHERE id='u2';
		UPDATE cli_tokens SET revoked_at='2026-12-27T00:00:00Z' WHERE user_id='u2';`
	memberAccount = `INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('o1','u2','oauth','google','g1');`
)

// Whether or not somebody let the person in again since the upgrade, going
// back works, and the older version gets neither their old sign-in nor access.
func TestSnapshotAccountsSuspendedByTheUpgradeStaySuspended(t *testing.T) {
	for name, since := range map[string]string{
		"still suspended": ``,
		"renewed since": `UPDATE users SET suspended_at=NULL,suspended_reason=NULL,hashed_password='new-hash' WHERE id='u2'; DELETE FROM accounts;
			UPDATE account_access_reviews SET resolved_at='2026-12-28T00:00:00Z',resolution='renewed';`,
	} {
		t.Run(name, func(t *testing.T) {
			dbPath, snapshot := accessFixture(t)
			execAt(t, snapshot, beforeReviews+memberAccount)
			execAt(t, dbPath, memberAccount+upgradeSuspend+since)

			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			require.Equal(t, 1, access.Suspended)

			result, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
			require.NoError(t, err)
			require.Equal(t, 1, result.Suspended)
			require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NOT NULL AND hashed_password='!'`))
			require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u1' AND suspended_at IS NULL AND hashed_password='secret-hash-1'`))
			require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*) FROM accounts`))
			require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*) FROM verification_tokens WHERE identifier='member@example.test'`))
			require.Equal(t, 1, countAt(t, snapshot, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NULL`), "the snapshot itself changed")
		})
	}
}

// Whoever checks the people in the older version sees that this one was
// suspended for another reason as well.
func TestSnapshotAccountsKeepTheReasonOfASuspension(t *testing.T) {
	const theirs = `UPDATE users SET suspended_at='2026-12-28T00:00:00Z',suspended_reason='left the company' WHERE id='u2';`
	for name, tc := range map[string]struct{ snapshot, since, want string }{
		"only the upgrade":   {``, ``, AccountReviewReason},
		"since the upgrade":  {``, theirs, "left the company"},
		"before the upgrade": {theirs, theirs, "left the company"},
	} {
		t.Run(name, func(t *testing.T) {
			dbPath, snapshot := accessFixture(t)
			execAt(t, snapshot, beforeReviews+tc.snapshot)
			execAt(t, dbPath, upgradeSuspend+tc.since)
			_, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
			require.NoError(t, err)
			require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NOT NULL AND suspended_reason='`+tc.want+`'`))
		})
	}
}

// A person who came after the snapshot does not stand in the way, and going
// back a second time works like the first.
func TestSnapshotAccountsReturnTwiceAndWithLaterPeople(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeReviews)
	execAt(t, dbPath, upgradeSuspend+`INSERT INTO users(id,email,suspended_at) VALUES('u9','later@example.test','2026-12-27T00:00:00Z');
		INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('u9','suspended','workspace_link','2026-12-27T00:00:00Z')`)
	for range 2 {
		_, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NOT NULL AND hashed_password='!'`))
		require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u9'`))
		execAt(t, dbPath, createAccountReviews+`;`+`INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('u2','suspended','workspace_link','2026-12-28T00:00:00Z')`)
	}
}

// Everybody else is compared as before.
func TestSnapshotAccountsListedOnlyAreCompared(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeReviews)
	execAt(t, dbPath, `INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('u2','listed','unrecorded','2026-12-27T00:00:00Z');
		UPDATE users SET hashed_password='new-hash' WHERE id='u2'`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Zero(t, access.Suspended)
	require.Equal(t, []string{`account "member@example.test" changes back: password`}, access.Returns)
}

// A damaged review could hide who is suspended, so going back stops before it
// changes anything, whatever became of the account since.
func TestSnapshotAccountsStopAtDamagedReviews(t *testing.T) {
	for name, since := range map[string]string{
		"still suspended": ``,
		"renewed since":   `UPDATE users SET suspended_at=NULL,suspended_reason=NULL WHERE id='u2';`,
	} {
		t.Run(name, func(t *testing.T) {
			dbPath, snapshot := accessFixture(t)
			execAt(t, snapshot, beforeReviews)
			execAt(t, dbPath, upgradeSuspend+since+`PRAGMA ignore_check_constraints=ON; UPDATE account_access_reviews SET result='suspendeD';`)
			before := readRows(t, dbPath)

			_, compareErr := CompareSnapshotAccess(dbPath, snapshot)
			_, restoreErr := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
			t.Logf("compare: %v; restore: %v; usable old sign-in: %d", compareErr, restoreErr,
				countAt(t, dbPath, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NULL AND hashed_password<>'!'`))
			for _, err := range []error{compareErr, restoreErr} {
				var damage *DamageError
				require.ErrorAs(t, err, &damage)
				require.False(t, damage.Snapshot)
				require.Equal(t, "account_access_reviews", damage.Table)
			}
			require.Equal(t, before, readRows(t, dbPath), "the database must stay")
			left, err := filepath.Glob(dbPath + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

func readRows(t *testing.T, path string) (rows [2]int) {
	t.Helper()
	rows[0] = countAt(t, path, `SELECT count(*) FROM users WHERE id='u2' AND suspended_at IS NOT NULL`)
	rows[1] = countAt(t, path, `SELECT count(*) FROM account_access_reviews WHERE user_id='u2'`)
	return rows
}
