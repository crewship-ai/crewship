package database

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func upgradeCounts(t *testing.T, db *DB, path string) map[string]int64 {
	t.Helper()
	report := CheckUpgrade(t.Context(), db.DB, path)
	require.True(t, report.Complete, "%+v", report)
	require.False(t, report.Blocked)
	text, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(string(text)), "example.test")
	counts := map[string]int64{}
	for _, f := range report.Findings {
		counts[f.Code] = f.Count
	}
	return counts
}

// The upgrade ends links, closes chats and switches Composio off on purpose. An
// administrator reads before it how much of that there will be, and the numbers
// are the ones of the migrations.
func TestUpgradeCheckCountsWhatTheUpgradeTakesAway(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("0123456789abcdef", 4))
	t.Setenv("COMPOSIO_API_KEY", "")
	db, path := upgradeFixture(t)
	for _, code := range []string{"open_invitations", "account_setup_links", "private_document_chats", "removed_chat_participants",
		"composio_connections", "composio_servers", "composio_defaults", "composio_keys"} {
		require.NotContains(t, upgradeCounts(t, db, path), code, "nothing to announce")
	}

	g := groupChats{t, db.DB}
	g.exec(`INSERT INTO users(id,email) VALUES('u','u@example.test'),('author','author@example.test'),('colleague','colleague@example.test'),('second','second@example.test')`)
	g.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`)
	g.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent','ws','Agent','agent'),('other-agent','ws','Other','other')`)
	g.exec(`INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at,accepted_at) VALUES
	 ('open','ws','b@example.test','MEMBER','u','t1','2099-01-01T00:00:00Z',NULL),('open2','ws','c@example.test','MEMBER','u','t2','2099-01-01T00:00:00Z',NULL),
	 ('joined','ws','d@example.test','MEMBER','u','t3','2099-01-01T00:00:00Z','2026-12-01T00:00:00Z'),('ended','ws','e@example.test','MEMBER','u','revoked:before','2099-01-01T00:00:00Z',NULL)`)
	g.exec(`INSERT INTO verification_tokens(identifier,token,expires,purpose) VALUES
	 ('b@example.test','link','2099-01-01T00:00:00Z','account_setup'),('u@example.test','reset','2099-01-01T00:00:00Z','password_reset')`)
	for _, chat := range []string{"shared", "unclear"} {
		g.chat(chat)
		g.consent(chat)
		g.addPeople(chat)
	}
	g.exec(`UPDATE chats SET agent_id='other-agent' WHERE id='unclear'`)
	g.chat("ordinary")
	g.addPeople("ordinary")

	k := composioKeys{t, db.DB, &bytes.Buffer{}}
	k.workspace("app", composioManagedKey, "copy-of-a-key")
	k.workspace("typed", "My key", "typed-key") // a person entered this one
	k.entered("c-typed")
	k.settings("typed", "own-key", "Ours")
	for _, id := range []string{"typed-untouched", "typed-written-over"} { // of the reserved name, no app uses them
		k.exec(`INSERT INTO workspaces(id,name,slug) VALUES(?1,?1,?1)`, id)
		k.credential(id, id, composioManagedKey, "typed-key")
		k.entered(id)
	}
	k.exec(`UPDATE credentials SET updated_at='2099-01-01T00:00:00Z' WHERE id='typed-written-over'`)
	k.exec(`INSERT INTO workspaces(id,name,slug) VALUES('only-default','D','only-default'),('no-default','N','no-default')`)
	k.settings("only-default", "servers-key", nil)
	k.exec(`UPDATE composio_settings SET default_mcp_server_id=NULL WHERE workspace_id='only-default'`)
	k.exec(`UPDATE composio_settings SET default_user_id=NULL WHERE workspace_id='typed'`)
	k.settings("no-default", "another-key", "Theirs")
	k.exec(`UPDATE composio_settings SET default_user_id=NULL,default_mcp_server_id=NULL WHERE workspace_id='no-default'`)
	k.exec(`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,endpoint,icon) VALUES('mine','app','mine','Mine','https://mcp.example.test/mine','x')`)
	k.exec(`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id) VALUES('mine','a-app','mine','workspace','c-app')`)

	before := upgradeCounts(t, db, path)
	require.NoError(t, Migrate(t.Context(), db.DB, quiet))
	for code, changed := range map[string]string{
		"open_invitations":          `SELECT count(*) FROM workspace_invitations WHERE token LIKE 'revoked:upgrade:%'`,
		"account_setup_links":       `SELECT 2-count(*) FROM verification_tokens`,
		"private_document_chats":    `SELECT repaired_count FROM private_artifact_chat_repair_runs`,
		"removed_chat_participants": `SELECT sum(removed_count) FROM private_artifact_chat_repairs`,
		"composio_connections":      `SELECT count(*) FROM agent_mcp_bindings WHERE enabled=0`,
		"composio_servers":          `SELECT count(*) FROM workspace_mcp_servers WHERE enabled=0`,
		"composio_defaults":         `SELECT 2-count(*) FROM composio_settings WHERE default_user_id IS NOT NULL OR default_mcp_server_id IS NOT NULL`,
		"composio_keys":             `SELECT count(*) FROM credentials WHERE status='REVOKED'`,
	} {
		now := int64(upgradeInt(t, db.DB, changed))
		require.Positive(t, now, code)
		require.Equal(t, now, before[code], code)
	}
	after := upgradeCounts(t, db, path)
	for code := range before {
		if strings.HasPrefix(code, "composio_") || strings.HasPrefix(code, "private_") || strings.Contains(code, "invitations") || strings.Contains(code, "links") {
			require.NotContains(t, after, code, "it has happened")
		}
	}
}

// The check and the upgrade count the space in the same way.
func TestUpgradeCheckCountsTheSpaceOfTheSnapshot(t *testing.T) {
	r := newAttemptRig(t)
	require.NoError(t, putAttempt(t.Context(), r.db.DB, upgradeAttempt{ID: newAttemptID(), State: attemptPrepared})) // the size stays from here on
	size, need, err := snapshotRoom(t.Context(), r.db.DB)
	require.NoError(t, err)
	require.Equal(t, size+16<<20, need)
	real := freeBytes
	t.Cleanup(func() { freeBytes = real })
	for _, tc := range []struct {
		free int64
		code string
		fits bool
	}{
		{size + 8<<20, "snapshot_space", false},
		{need - 1, "snapshot_space", false},
		{need, "snapshot_space_restart", true},
		{need + size - 1, "snapshot_space_restart", true},
		{need + size, "", true},
	} {
		freeBytes = func(dir string) (int64, error) {
			require.Equal(t, filepath.Dir(r.path), dir)
			return tc.free, nil
		}
		report := CheckUpgrade(t.Context(), r.db.DB, r.path)
		require.EqualValues(t, need, report.RequiredBytes)
		var found string
		for _, f := range report.Findings {
			if strings.HasPrefix(f.Code, "snapshot_space") {
				found += f.Code
			}
		}
		require.Equal(t, tc.code, found, "%d free", tc.free)
		require.Equal(t, tc.fits, snapshotFits(t.Context(), r.db.DB, r.path) == nil)
	}

	// Room for one copy only: it is made, the start is killed, and the next
	// one has no room to compare.
	mustExec(t, r.db.DB, `CREATE TRIGGER killed BEFORE UPDATE ON _upgrade_attempts BEGIN SELECT RAISE(ABORT,'killed'); END`)
	size, need, err = snapshotRoom(t.Context(), r.db.DB)
	require.NoError(t, err)
	freeBytes = func(string) (int64, error) { return need + 1<<20, nil } // the record of the upgrade adds some pages
	require.ErrorContains(t, r.protect(), "killed")
	require.Len(t, r.snapshots(), 1)
	freeBytes = func(string) (int64, error) { return need + 1<<20 - size, nil }
	require.ErrorContains(t, r.protect(), "not enough free space")
}
