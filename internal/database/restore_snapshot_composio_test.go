package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// The server-key cases recur with and without a default connector.
// Keep the complete closed upgrade (including its original snapshot) for
// each. These tests set process environment variables and run serially.
var serverComposioUpgrades = map[bool]string{}

// upgradedComposio is an upgrade from the released version with one agent. The
// workspace has its own key or uses the one of the server.
func upgradedComposio(t *testing.T, server, own string, connected, byDefault bool, before string, second ...string) (r *attemptRig, snapshot string) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("0123456789abcdef", 4))
	env := server
	if server == "ak_removed" { // the server had it once, only the copies are left
		env = ""
	}
	t.Setenv("COMPOSIO_API_KEY", env)
	if server != "ak_server" || own != "" || !connected || before != "" || len(second) != 0 {
		return upgradeComposio(t, server, own, connected, byDefault, before, second...)
	}
	path := serverComposioUpgrades[byDefault]
	if path == "" {
		base, _ := upgradeComposio(t, server, own, connected, byDefault, before)
		require.NoError(t, base.db.Close())
		dir := filepath.Join(templateDir, "composio-server-"+strconv.FormatBool(byDefault))
		require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Dir(base.path))))
		path = filepath.Join(dir, filepath.Base(base.path))
		serverComposioUpgrades[byDefault] = path
	}
	work := t.TempDir()
	require.NoError(t, os.CopyFS(work, os.DirFS(filepath.Dir(path))))
	r = &attemptRig{t: t, path: filepath.Join(work, filepath.Base(path))}
	r.reopen()
	return r, r.snapshots()[0].Path
}

func upgradeComposio(t *testing.T, server, own string, connected, byDefault bool, before string, second ...string) (r *attemptRig, snapshot string) {
	t.Helper()
	r = newAttemptRig(t)
	exec := func(q string, a ...any) { t.Helper(); _, err := r.db.Exec(q, a...); require.NoError(t, err, q) }
	seal := func(k string) string { s, err := encryption.Encrypt(k); require.NoError(t, err); return s }
	exec(`INSERT INTO users(id,email) VALUES('cu','cu@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('cw','CW','cw')`)
	exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('cm','cw','cu','OWNER')`)
	exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('ca','cw','A','ca')`)
	key := server
	if own != "" {
		key = own
		exec(`INSERT INTO composio_settings(workspace_id,encrypted_api_key,label) VALUES('cw',?,'')`, seal(own))
	}
	if byDefault {
		exec(`INSERT INTO composio_settings(workspace_id,encrypted_api_key,default_user_id,default_mcp_server_id) VALUES('cw',?,'person','srv')
			ON CONFLICT(workspace_id) DO UPDATE SET default_user_id='person',default_mcp_server_id='srv'`, seal(key))
	}
	if connected {
		exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,scope,created_by,username) VALUES('cc','cw','composio-managed-key',?,'API_KEY','CUSTOM','WORKSPACE','cu','somebody')`, seal(key))
		exec(`INSERT INTO credential_rotations(id,credential_id,old_value,expires_at) VALUES('cr','cc',?,'2999-01-01T00:00:00Z')`, seal(key))
		exec(`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint,icon,enabled,default_access) VALUES('cs','cw','composio-ca-gmail','Composio: gmail','streamable-http','https://mcp.example.test','composio',1,'bound-only')`)
		exec(`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id,cred_type,cred_header,enabled,credential_approved_by) VALUES('cb','ca','cs','workspace','cc','api_key','x-api-key',1,'cu')`)
	}
	if before != "" {
		exec(before)
	}
	for _, k := range second { // the own key of the workspace that before adds
		exec(`INSERT INTO composio_settings(workspace_id,encrypted_api_key,label) VALUES('own',?,'')`, seal(k))
		exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,scope,created_by) VALUES('oc','own','composio-managed-key',?,'API_KEY','CUSTOM','WORKSPACE','cu')`, seal(k))
		exec(`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id,cred_type,cred_header,enabled,credential_approved_by) VALUES('ob','oa','os','workspace','oc','api_key','x-api-key',1,'cu')`)
	}
	require.NoError(t, r.protect())
	snapshot = r.snapshots()[0].Path
	r.finish()
	return r, snapshot
}

// What the released version asks before it hands out, shows, tests, replaces or
// uses a key: its own queries, without the columns that decide nothing here.
var composioReads = map[string]string{
	"deliver to an agent":  `SELECT count(*) FROM credentials WHERE id='cc' AND workspace_id='cw' AND deleted_at IS NULL AND status='ACTIVE'`,
	"show, test, replace":  `SELECT count(*) FROM credentials WHERE id='cc' AND workspace_id='cw' AND deleted_at IS NULL`,
	"value before":         `SELECT count(*) FROM credential_rotations WHERE credential_id='cc' AND old_value<>''`,
	"any stored value":     `SELECT count(*) FROM credentials WHERE id='cc' AND (encrypted_value<>'' OR username IS NOT NULL)`,
	"connected app":        `SELECT count(*) FROM agent_mcp_bindings WHERE agent_id='ca' AND (enabled=1 OR credential_id IS NOT NULL)`,
	"app server":           `SELECT count(*) FROM workspace_mcp_servers WHERE id='cs' AND enabled=1 AND deleted_at IS NULL`,
	"key of the workspace": `SELECT count(*) FROM composio_settings WHERE workspace_id='cw'`,
	"default connector":    `SELECT count(*) FROM composio_settings WHERE workspace_id='cw' AND (default_user_id IS NOT NULL OR default_mcp_server_id IS NOT NULL)`,
}

func TestRestoreSnapshotKeepsComposioOff(t *testing.T) {
	for name, tc := range map[string]struct {
		server, own          string
		connected, byDefault bool
		keeps                []string // what the older version has again
		want                 SnapshotComposio
	}{
		"key of the server":      {server: "ak_server", connected: true, want: SnapshotComposio{Before: true, ServerKey: true, Apps: 1, Keys: 1}},
		"default connector":      {server: "ak_server", connected: true, byDefault: true, want: SnapshotComposio{Before: true, ServerKey: true, Apps: 1, Keys: 2}},
		"copy of an earlier key": {server: "ak_removed", connected: true, want: SnapshotComposio{Before: true, Apps: 1, Keys: 1}},
		"own key": {own: "ak_own", connected: true, byDefault: true, keeps: []string{"deliver to an agent", "show, test, replace", "value before", "any stored value", "key of the workspace"},
			want: SnapshotComposio{Before: true, Apps: 1}},
		"own key, no app": {own: "ak_own", keeps: []string{"key of the workspace"}, want: SnapshotComposio{Before: true}},
		"no Composio":     {want: SnapshotComposio{Before: true}},
	} {
		t.Run(name, func(t *testing.T) {
			r, snapshot := upgradedComposio(t, tc.server, tc.own, tc.connected, tc.byDefault, "")
			require.NoError(t, os.Unsetenv("COMPOSIO_API_KEY"))
			digest, err := fileDigest(snapshot)
			require.NoError(t, err)
			require.NoError(t, r.db.Close())

			access, err := CompareSnapshotAccess(r.path, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			require.Equal(t, tc.want, access.Composio)
			restored, err := RestoreSnapshotReport(r.path, snapshot)
			require.NoError(t, err)
			require.Equal(t, tc.want.Apps, restored.Composio.Apps)
			require.Equal(t, tc.want.Keys, restored.Composio.Keys)
			now, err := fileDigest(snapshot)
			require.NoError(t, err)
			require.Equal(t, digest, now, "the snapshot itself never changes")

			r.reopen()
			require.Equal(t, rc5Version, upgradeInt(t, r.db.DB, `SELECT max(version) FROM _migrations`))
			for what, query := range composioReads {
				want := 0
				for _, kept := range tc.keeps {
					if kept == what {
						want = 1
					}
				}
				require.Equal(t, want, upgradeInt(t, r.db.DB, query), what)
			}

			// The next upgrade and the next way back work as well.
			require.NoError(t, r.protect())
			r.finish()
			second, err := DefaultSnapshot(t.Context(), r.path)
			require.NoError(t, err)
			require.NoError(t, r.db.Close())
			_, err = RestoreSnapshotReport(r.path, second)
			require.NoError(t, err)
		})
	}
}

func TestRestoreSnapshotStopsWhenComposioChangedSince(t *testing.T) {
	const on = "were set up again since"
	// Every case starts from the same upgrade, on its own copy of the database
	// and of everything beside it.
	upgraded, _ := upgradedComposio(t, "ak_server", "", true, true, "")
	require.NoError(t, upgraded.db.Close())
	files, err := filepath.Glob(filepath.Join(filepath.Dir(upgraded.path), "*"))
	require.NoError(t, err)
	for name, tc := range map[string]struct{ today, snapshot, want string }{
		"app connected again":      {today: `UPDATE agent_mcp_bindings SET enabled=1 WHERE id='cb'`, want: on},
		"key given to the app":     {today: `UPDATE agent_mcp_bindings SET credential_id='cc' WHERE id='cb'`, want: on},
		"server on again":          {today: `UPDATE workspace_mcp_servers SET enabled=1 WHERE id='cs'`, want: on},
		"key entered again":        {today: `UPDATE credentials SET status='ACTIVE',last_error=NULL WHERE id='cc'`, want: on},
		"new key of the workspace": {today: `UPDATE composio_settings SET label='' WHERE workspace_id='cw'`, want: on},
		"new default connector":    {today: `UPDATE composio_settings SET default_user_id='x' WHERE workspace_id='cw'`, want: on},
		"killed before the end":    {today: `UPDATE _upgrade_attempts SET state='converting'`, want: "let it finish the upgrade"},
		"two records":              {today: `INSERT INTO _upgrade_attempts(id,state,doubt,snapshot,sha256,source,target,started_at,composio_off) SELECT 'other',state,doubt,snapshot,sha256,source,target,started_at,composio_off FROM _upgrade_attempts`, want: "2 upgrades have a record"},
		"no record":                {today: `UPDATE _upgrade_attempts SET composio_off=''`, want: "would bring back access"},
		"one more app before":      {snapshot: `INSERT INTO agents(id,workspace_id,name,slug) VALUES('ca2','cw','B','cb'); INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope) VALUES('cb2','ca2','cs','workspace')`, want: "the snapshot has 2 connected app(s)"},
		"one app fewer before":     {snapshot: `DELETE FROM agent_mcp_bindings WHERE id='cb'`, want: "0 rows changed, not 1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := &attemptRig{t: t, path: filepath.Join(t.TempDir(), filepath.Base(upgraded.path))}
			for _, file := range files {
				copyFile(t, file, filepath.Join(filepath.Dir(r.path), filepath.Base(file)))
			}
			snapshot := r.snapshots()[0].Path
			if tc.today != "" {
				execAt(t, r.path, tc.today)
			}
			if tc.snapshot != "" {
				execAt(t, snapshot, tc.snapshot)
				digest, err := fileDigest(snapshot)
				require.NoError(t, err)
				execAt(t, r.path, `UPDATE _upgrade_attempts SET sha256='`+digest+`'`)
			}
			before, err := fileDigest(r.path)
			require.NoError(t, err)
			_, err = RestoreSnapshotReport(r.path, snapshot)
			require.ErrorContains(t, err, tc.want)
			after, err := fileDigest(r.path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Another snapshot than the one from before the upgrade is not repaired.
func TestRestoreSnapshotOfAnotherUpgradeKeepsComposioStop(t *testing.T) {
	r, snapshot := upgradedComposio(t, "ak_server", "", true, false, "")
	require.NoError(t, r.db.Close())
	execAt(t, snapshot, `UPDATE agents SET name='another' WHERE id='ca'`)
	_, err := RestoreSnapshotReport(r.path, snapshot)
	require.ErrorContains(t, err, "not the one from before the upgrade")
}

// Removing what the upgrade switched off leaves nothing that could come back.
func TestRestoreSnapshotAfterComposioWasCleanedUp(t *testing.T) {
	r, snapshot := upgradedComposio(t, "ak_server", "", true, false, "")
	require.NoError(t, r.db.Close())
	execAt(t, r.path, `DELETE FROM agent_mcp_bindings WHERE id='cb'; DELETE FROM workspace_mcp_servers WHERE id='cs'; UPDATE credentials SET deleted_at='2026-12-27T00:00:00Z' WHERE id='cc'`)
	_, err := RestoreSnapshotReport(r.path, snapshot)
	require.NoError(t, err)
	r.reopen()
	for what, query := range composioReads {
		require.Zero(t, upgradeInt(t, r.db.DB, query), what)
	}
	var version sql.NullInt64
	require.NoError(t, r.db.QueryRow(`SELECT max(version) FROM _migrations`).Scan(&version))
	require.EqualValues(t, rc5Version, version.Int64)
}

// A workspace that saved its own key has it back, with the same value, next to a
// workspace that used the key of the server.
func TestRestoreSnapshotKeepsTheOwnComposioKey(t *testing.T) {
	r, snapshot := upgradedComposio(t, "ak_server", "", true, true, `
		INSERT INTO workspaces(id,name,slug) VALUES('own','Own','own');
		INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('om','own','cu','OWNER');
		INSERT INTO agents(id,workspace_id,name,slug) VALUES('oa','own','A','oa');
		INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint,icon,enabled,default_access) VALUES('os','own','composio-oa-gmail','Composio: gmail','streamable-http','https://mcp.example.test','composio',1,'bound-only')`,
		"ak_own")
	const own = `SELECT s.encrypted_api_key||'|'||s.label||'|'||c.encrypted_value||'|'||c.status||'|'||(c.deleted_at IS NULL)
		FROM composio_settings s JOIN credentials c ON c.workspace_id=s.workspace_id WHERE s.workspace_id='own'`
	read := func(path string) (found string) {
		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		defer db.Close()
		require.NoError(t, db.QueryRow(own).Scan(&found))
		return found
	}
	before := read(snapshot)
	require.NoError(t, r.db.Close())
	_, err := RestoreSnapshotReport(r.path, snapshot)
	require.NoError(t, err)
	require.Equal(t, before, read(r.path))
	require.True(t, strings.HasSuffix(before, "|ACTIVE|1"))
	r.reopen()
	require.Zero(t, upgradeInt(t, r.db.DB, `SELECT count(*) FROM agent_mcp_bindings WHERE id IN ('cb','ob') AND enabled=1`))
	require.Equal(t, 2, upgradeInt(t, r.db.DB, `SELECT count(*) FROM agent_mcp_bindings WHERE id IN ('cb','ob')`))
	require.Zero(t, upgradeInt(t, r.db.DB, `SELECT count(*) FROM composio_settings WHERE workspace_id='cw'`))
	require.Zero(t, upgradeInt(t, r.db.DB, composioReads["show, test, replace"]))
}
