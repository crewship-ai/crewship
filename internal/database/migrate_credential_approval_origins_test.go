package database

import (
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The upgrade takes over the people it finds on record and guesses nobody: the
// last editor of an older schedule is unknown, and a request that was waiting
// has no origin.
func TestCredentialApprovalOriginsUpgrade(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "up.db")+"?_pragma=foreign_keys(ON)")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, applyMigrationsUpTo(t.Context(), db, credentialApprovalOriginsVersion-1, logger))
	exec := func(q string) {
		t.Helper()
		_, err := db.Exec(q)
		require.NoError(t, err)
	}
	exec(`INSERT INTO users(id,email) VALUES('u','u@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','W','w')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('c','w','C','c')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug,schedule_set_by_user_id) VALUES('a','w','c','A','a','u'),('b','w','c','B','b',NULL)`)
	exec(`INSERT INTO automations(id,workspace_id,name,event_type,action_kind,created_by,created_at,updated_at) VALUES('m','w','M','issue.created','issue','u','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),('gone','w','G','issue.created','issue','deleted-user','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,status,created_at) VALUES('e','w','c','x','a','key','CREDENTIAL','PENDING','2026-01-01T00:00:00Z')`)

	require.NoError(t, Migrate(t.Context(), db, logger))

	rows, err := db.Query(`SELECT kind||' '||trigger_id||' '||COALESCE(founder_user_id,'-')||' '||COALESCE(editor_user_id,'-') FROM trigger_authors ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		got = append(got, s)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"agent_schedule a u -", "automation m u -"}, got)
	var origins, owners int
	var creator sql.NullString
	require.NoError(t, db.QueryRow(`SELECT (SELECT COUNT(*) FROM credential_request_origins),(SELECT COUNT(*) FROM agent_approval_owners),(SELECT created_by_user_id FROM agents WHERE id='a')`).Scan(&origins, &owners, &creator))
	require.Zero(t, origins)
	require.Zero(t, owners)
	require.False(t, creator.Valid, "the upgrade must not name a creator: that gives a Manager the right to edit")
}
