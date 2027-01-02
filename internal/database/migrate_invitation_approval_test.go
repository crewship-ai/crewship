package database

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// A restore from an older bundle withdraws the invitations it brought, not
// those this workspace had sent already.
func TestInvitationApprovalReplayReachesOnlyRestoredRows(t *testing.T) {
	db := openMigratedTestDB(t)
	_, err := db.Exec(`INSERT INTO users(id,email) VALUES('u','u@example.test');
		INSERT INTO workspaces(id,name,slug) VALUES('w','W','w');
		INSERT INTO workspace_invitations(rowid,id,workspace_id,email,role,invited_by,token,expires_at,accepted_at) VALUES
		 (1,'own','w','a@example.test','MEMBER','u','t1','2099-01-01T00:00:00Z',NULL),
		 (2,'restored','w','b@example.test','MEMBER','u','t2','2099-01-01T00:00:00Z',NULL),
		 (3,'joined','w','c@example.test','MEMBER','u','t3','2099-01-01T00:00:00Z','2026-12-01T00:00:00Z')`)
	require.NoError(t, err)
	scope := NewRestoreReplayScope([]string{"w"}, []int{invitationApprovalVersion})
	scope.Inserted["workspace_invitations"] = []int64{2, 3}
	tx, err := db.Begin()
	require.NoError(t, err)
	require.NoError(t, RestoreReplayFor(invitationApprovalVersion)(t.Context(), tx, scope))
	require.NoError(t, tx.Commit())
	for id, want := range map[string]string{"own": "t1", "restored": "revoked:upgrade:restored", "joined": "t3"} {
		var token string
		var expired bool
		require.NoError(t, db.QueryRow(`SELECT token, julianday(expires_at)<=julianday('now') FROM workspace_invitations WHERE id=?`, id).Scan(&token, &expired))
		require.Equal(t, want, token, id)
		require.Equal(t, id == "restored", expired, id)
	}
}

// The upgrade ends every link and code handed out before it. Accepted
// invitations and password resets are not among them.
func TestInvitationApprovalUpgradeEndsUnusedLinks(t *testing.T) {
	db := openBeforeMigration(t, invitationApprovalVersion)
	quiet := slog.New(slog.DiscardHandler)
	_, err := db.Exec(`INSERT INTO users(id,email) VALUES('u','u@example.test');
		INSERT INTO workspaces(id,name,slug) VALUES('w','W','w');
		INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at,accepted_at) VALUES
		 ('open','w','b@example.test','MEMBER','u','t2','2099-01-01T00:00:00Z',NULL),
		 ('joined','w','c@example.test','MEMBER','u','t3','2099-01-01T00:00:00Z','2026-12-01T00:00:00Z'),
		 ('ended','w','d@example.test','MEMBER','u','revoked:before','2099-01-01T00:00:00Z',NULL);
		INSERT INTO verification_tokens(identifier,token,expires,purpose) VALUES
		 ('b@example.test','link','2099-01-01T00:00:00Z','account_setup'),('u@example.test','reset','2099-01-01T00:00:00Z','password_reset')`)
	require.NoError(t, err)
	for range 2 { // the second start changes nothing more
		require.NoError(t, Migrate(t.Context(), db.DB, quiet))
		for id, want := range map[string]string{"open": "revoked:upgrade:open", "joined": "t3", "ended": "revoked:before"} {
			var token string
			var expired bool
			require.NoError(t, db.QueryRow(`SELECT token, julianday(expires_at)<=julianday('now') FROM workspace_invitations WHERE id=?`, id).Scan(&token, &expired))
			require.Equal(t, want, token, id)
			require.Equal(t, id != "joined", expired, id)
		}
		var left string
		require.NoError(t, db.QueryRow(`SELECT group_concat(token) FROM verification_tokens`).Scan(&left))
		require.Equal(t, "reset", left)
	}
}
