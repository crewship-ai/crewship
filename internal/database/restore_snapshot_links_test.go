package database

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const beforeLinksEnded = `ALTER TABLE workspace_invitations DROP COLUMN approved_at; ALTER TABLE workspace_invitations DROP COLUMN approved_by;
INSERT INTO verification_tokens(identifier,token,expires,purpose) VALUES('new@example.test','secret-setup','2099-01-01T00:00:00Z','account_setup');`

// upgradeEndsLinks is what the upgrade leaves of an invitation and a setup link.
const upgradeEndsLinks = `UPDATE workspace_invitations SET token='revoked:upgrade:'||id; DELETE FROM verification_tokens WHERE purpose='account_setup';`

// Links that the upgrade ended do not stop the way back, and do not come back.
func TestSnapshotLinksEndedByTheUpgradeStayEnded(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeLinksEnded)
	execAt(t, dbPath, upgradeEndsLinks)

	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Equal(t, SnapshotEndedLinks{Invitations: 1, Links: 1}, access.Ended)

	result, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
	require.NoError(t, err)
	require.Equal(t, SnapshotEndedLinks{Invitations: 1, Links: 1}, result.Ended)
	require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*) FROM workspace_invitations WHERE accepted_at IS NULL AND token NOT LIKE 'revoked:%'`))
	require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*)`+unusedSetupLinks))
	require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM workspace_invitations WHERE id='i1' AND julianday(expires_at)<julianday('now')`))
	require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM verification_tokens WHERE purpose='password_reset'`))
	require.Equal(t, 1, countAt(t, snapshot, `SELECT count(*) FROM workspace_invitations WHERE accepted_at IS NULL AND token NOT LIKE 'revoked:%'`), "the snapshot itself changed")
}

// A used reset link in the same snapshot still stops it.
func TestSnapshotLinksOnlyThoseOfTheUpgradeAreLeftOut(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeLinksEnded)
	execAt(t, dbPath, upgradeEndsLinks+`DELETE FROM verification_tokens;`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, []string{`account link "member@example.test (password_reset)" comes back`}, access.Returns)
}

// A snapshot from after the upgrade keeps its invitations, and an approval
// that was taken back since stops the return.
func TestSnapshotLinksOfANewerSnapshotAreCompared(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, `UPDATE workspace_invitations SET approved_at='2026-12-28T00:00:00Z'`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Len(t, access.Returns, 1)
	require.Contains(t, access.Returns[0], `invitation "guest@example.test to team" changes back: approval`)
	require.Zero(t, access.Ended)
}

// An invitation sent again after the upgrade has a new code. The one of the
// snapshot stays ended, so going back only loses the new one.
func TestSnapshotLinksSentAgainSinceDoNotStopIt(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeLinksEnded)
	execAt(t, dbPath, upgradeEndsLinks+`UPDATE workspace_invitations SET token='sha256:v1:new',approved_at='2026-12-28T00:00:00Z';`)
	result, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, result.Ended.Invitations)
	require.Equal(t, 1, countAt(t, dbPath, `SELECT count(*) FROM workspace_invitations WHERE token='revoked:upgrade:i1'`))
}

// Going back twice from the same snapshot gives the same result.
func TestSnapshotLinksStayEndedWhenGoingBackAgain(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeLinksEnded)
	upgraded, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, os.WriteFile(dbPath, upgraded, 0o600))
		execAt(t, dbPath, upgradeEndsLinks)
		_, err := RestoreSnapshotWithFiles(dbPath, snapshot, SnapshotFileOptions{})
		require.NoError(t, err)
		require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*) FROM workspace_invitations WHERE accepted_at IS NULL AND token NOT LIKE 'revoked:%'`))
		require.Equal(t, 0, countAt(t, dbPath, `SELECT count(*)`+unusedSetupLinks))
	}
}

func TestSnapshotInvitationExpiryUsesInspectionTime(t *testing.T) {
	current, snapshot := accessFixture(t)
	execAt(t, snapshot, beforeLinksEnded+`UPDATE workspace_invitations SET token='revoked:old',expires_at='2001-01-01T00:00:00Z'`)
	live, err := sql.Open("sqlite", current)
	require.NoError(t, err)
	defer live.Close()
	old, err := sql.Open("sqlite", snapshot)
	require.NoError(t, err)
	defer old.Close()
	repair, err := readEndedLinks(live, old, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NotNil(t, repair)
	require.Equal(t, 1, repair.Invitations)
	require.NoError(t, old.Close())
	require.NoError(t, repair.endIn(snapshot))
	require.Equal(t, 1, countAt(t, snapshot, `SELECT count(*) FROM workspace_invitations WHERE token='revoked:old' AND expires_at='1970-01-01T00:00:00Z'`))
}
