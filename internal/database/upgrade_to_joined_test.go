package database

import (
	"database/sql"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// mainVersion is the newest migration of a server that follows main today.
const mainVersion = 20261224145858

func joinedSchema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT type||' '||name, COALESCE(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, text string
		require.NoError(t, rows.Scan(&name, &text))
		out[name] = text
	}
	require.NoError(t, rows.Err())
	return out
}

// The migrations of several branches came together. A database of the release
// and one of main end with the schema of a new server and with their rows,
// also when one of the joined migrations had already run there by itself.
func TestUpgradeOfTheReleaseAndOfMain(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("0123456789abcdef", 4))
	t.Setenv("COMPOSIO_API_KEY", "")
	seal := func(key string) string {
		sealed, err := encryption.Encrypt(key)
		require.NoError(t, err)
		return sealed
	}
	joined := []int{composioOwnKeysVersion, credentialApprovalOriginsVersion, setupLinkAccountsVersion}
	fresh := joinedSchema(t, openMigratedTestDB(t).DB)
	kept := []string{"users", "workspace_members", "crews", "crew_members", "agents", "pipelines", "pipeline_webhooks", "credentials", "agent_credentials", "credential_bindings", "chats", "chat_participants", "pages", "page_grants", "access_grants", "workspace_invitations"}

	for name, from := range map[string]int{"rc.5": rc5Version, "main": mainVersion} {
		orders := []int{0}
		if name == "main" { // only such a server can have run one of them alone
			orders = append(orders, joined...)
		}
		for _, first := range orders {
			t.Run(name+"/"+map[int]string{0: "in order", composioOwnKeysVersion: "composio first", credentialApprovalOriginsVersion: "approvals first", setupLinkAccountsVersion: "accounts first"}[first], func(t *testing.T) {
				db, _ := upgradeFixture(t)
				if name == "main" {
					require.NoError(t, MigrateBefore(t.Context(), db.DB, log, "routine_version_approvals"))
				}
				require.Equal(t, from, upgradeInt(t, db.DB, `SELECT max(version) FROM _migrations`))
				mustExec(t, db.DB, accessSeed)
				// w1 has its own Composio key and the copy made from it. In w2 a
				// person entered a credential that only has the same name.
				mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('w2','Second','second')`)
				for ws, key := range map[string]string{"w1": "test-key-one", "w2": "test-key-two"} {
					_, err := db.Exec(`INSERT INTO composio_settings(workspace_id,encrypted_api_key,label) VALUES(?,?,'Own')`, ws, seal(key))
					require.NoError(t, err)
				}
				for ws, key := range map[string]string{"w1": "test-key-one", "w2": "test-key-other"} {
					_, err := db.Exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,scope,created_by) VALUES('composio-'||?1,?1,'composio-managed-key',?2,'API_KEY','CUSTOM','WORKSPACE','u1')`, ws, seal(key))
					require.NoError(t, err)
				}
				mustExec(t, db.DB, `INSERT INTO credential_audit(id,credential_id,event_type) VALUES('entered','composio-w2','CREATED')`)
				if name == "main" {
					mustExec(t, db.DB, `UPDATE agents SET schedule_set_by_user_id='u2' WHERE id='a1'`)
				}
				before := map[string]int{}
				for _, table := range kept {
					before[table] = upgradeInt(t, db.DB, `SELECT count(*) FROM `+table)
				}
				var missing []int
				for _, m := range migrations {
					if m.postDeploy || upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations WHERE version=`+itoa(m.version)) == 1 {
						continue
					}
					missing = append(missing, m.version)
					require.Greater(t, m.version, from, "%s would run behind the newest one", m.name)
					if m.version == first {
						_, err := applyRegistryCount(t.Context(), db.DB, []migration{m}, log)
						require.NoError(t, err)
					}
				}
				// Both starting points must apply the same ordered set after main.
				afterMain := missing
				for len(afterMain) > 0 && afterMain[0] <= mainVersion {
					afterMain = afterMain[1:]
				}
				require.Equal(t, []int{
					20261225021448, 20261225102642, 20261227040000, 20261227124119, 20261227183937,
					20261227193000, 20261227200000, 20261227210000, 20261228094048, 20261228222625,
					20270101223707, 20270101225500, 20270102095400, 20270102102300, 20270102113000,
					20270102120000, 20270102125500, 20270102130800, 20270102140000,
				}, afterMain)

				require.NoError(t, Migrate(t.Context(), db.DB, log))
				for _, version := range missing {
					require.Equal(t, 1, upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations WHERE version=`+itoa(version)))
				}
				require.Equal(t, fresh, joinedSchema(t, db.DB))
				require.Equal(t, 1, upgradeInt(t, db.DB, `SELECT memory_revision FROM agents WHERE id='a1'`))
				if name == "rc.5" {
					// The seed links a deleted credential twice. An upgrade that is
					// already on main removes just those (deleted_credential_bindings).
					before["agent_credentials"]--
					before["credential_bindings"]--
					require.Zero(t, upgradeInt(t, db.DB, `SELECT (SELECT count(*) FROM agent_credentials WHERE id='ak2')+(SELECT count(*) FROM credential_bindings WHERE id='b2')`))
				}
				for _, table := range kept {
					require.Equal(t, before[table], upgradeInt(t, db.DB, `SELECT count(*) FROM `+table), table)
				}
				require.Equal(t, 1, upgradeInt(t, db.DB, `SELECT count(*) FROM composio_settings WHERE workspace_id='w1' AND managed_credential_id='composio-w1'`), "the copy is linked")
				require.Equal(t, 1, upgradeInt(t, db.DB, `SELECT count(*) FROM composio_settings WHERE workspace_id='w2' AND managed_credential_id IS NULL`), "a name alone links nothing")
				require.Zero(t, upgradeInt(t, db.DB, `SELECT count(*) FROM pragma_foreign_key_check`))
				require.Zero(t, upgradeInt(t, db.DB, `SELECT count(*) FROM users WHERE suspended_at IS NOT NULL`))
				if name == "main" {
					require.Equal(t, 1, upgradeInt(t, db.DB, `SELECT count(*) FROM trigger_authors WHERE kind='agent_schedule' AND trigger_id='a1' AND founder_user_id='u2'`))
				}
				// Revocation must survive a second start, including for agents created before the upgrade.
				mustExec(t, db.DB, `UPDATE agents SET memory_enabled=1 WHERE id='a1'`)
				mustExec(t, db.DB, `UPDATE agents SET memory_enabled=0 WHERE id='a1'`)
				require.Equal(t, 2, upgradeInt(t, db.DB, `SELECT memory_revision FROM agents WHERE id='a1'`))
				// A second start has nothing to do.
				ledger := upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations`)
				require.NoError(t, Migrate(t.Context(), db.DB, log))
				require.Equal(t, ledger, upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations`))
				require.Equal(t, 2, upgradeInt(t, db.DB, `SELECT memory_revision FROM agents WHERE id='a1'`))
			})
		}
	}
}

// rc6Version is the newest migration of v0.1.0-rc.6.
const rc6Version = 20261228222625

// A database of rc.6 that is in use goes straight to this version: it ends with
// the schema of a new server, keeps its rows, and nobody is signed out or loses
// an access by the upgrade itself.
func TestUpgradeFromRC6(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	fresh := joinedSchema(t, openMigratedTestDB(t).DB)
	db, _ := upgradeFixture(t)
	require.NoError(t, MigrateBefore(t.Context(), db.DB, log, "assignment_request_key"))
	require.Equal(t, rc6Version, upgradeInt(t, db.DB, `SELECT max(version) FROM _migrations`))
	mustExec(t, db.DB, accessSeed)
	mustExec(t, db.DB, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,timeout_seconds) VALUES('half','w1','c1','Half','half',1800),('hour','w1','c1','Hour','hour',3600),('short','w1','c1','Short','short',1799);
INSERT INTO access_grants(id,member_id,resource_kind,crew_id,operation,created_by,created_at) VALUES('g2','m2','crew','c1','manage','u1','2026-12-01T00:00:00Z');
INSERT INTO chats(id,workspace_id,agent_id) VALUES('ch2','w1','half');
INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task) VALUES('as1','w1','ch2','a1','half','Old work'),('as2','w1','ch2','a1','half','Old work');
INSERT INTO user_sessions(id,user_id,expires_at) VALUES('us1','u2','2099-01-01T00:00:00Z');
INSERT INTO mooring_authority_generations(workspace_id,scope_kind,scope_id,revision) VALUES('w1','user','u2',3),('w1','agent','a1',2)`)

	tables := []string{}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'_migrations' ORDER BY name`)
	require.NoError(t, err)
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	before := map[string]int{}
	for _, table := range tables {
		before[table] = upgradeInt(t, db.DB, `SELECT count(*) FROM "`+table+`"`)
	}
	authority := func() (out []int) {
		for _, query := range []string{
			`SELECT authority_revision FROM users WHERE id='u1'`, `SELECT authority_revision FROM users WHERE id='u2'`,
			`SELECT access_revision FROM workspace_members WHERE id='m1'`, `SELECT access_revision FROM workspace_members WHERE id='m2'`,
			`SELECT count(*) FROM live_access_grants`, `SELECT count(*) FROM user_sessions WHERE revoked_at IS NULL`,
			`SELECT COALESCE(sum(revision),0) FROM mooring_authority_generations`,
		} {
			out = append(out, upgradeInt(t, db.DB, query))
		}
		return out
	}
	rights := authority()

	require.NoError(t, Migrate(t.Context(), db.DB, log))

	rows, err = db.Query(`SELECT version FROM _migrations WHERE version>? ORDER BY version`, rc6Version)
	require.NoError(t, err)
	var applied []int
	for rows.Next() {
		var version int
		require.NoError(t, rows.Scan(&version))
		applied = append(applied, version)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, []int{
		20270101223707, 20270101225500, 20270102095400, 20270102102300, 20270102113000,
		20270102120000, 20270102125500, 20270102130800, 20270102140000,
	}, applied)
	require.Equal(t, fresh, joinedSchema(t, db.DB))
	for _, table := range tables {
		require.Equal(t, before[table], upgradeInt(t, db.DB, `SELECT count(*) FROM "`+table+`"`), table)
	}
	require.Equal(t, rights, authority(), "the upgrade itself ends nobody's work")
	for agent, limit := range map[string]int{"half": 0, "hour": 3600, "short": 1799} {
		require.Equal(t, limit, upgradeInt(t, db.DB, `SELECT timeout_seconds FROM agents WHERE id='`+agent+`'`), agent)
	}
	require.Zero(t, upgradeInt(t, db.DB, `SELECT count(*) FROM pragma_foreign_key_check`))

	// A limit of half an hour that somebody chooses later survives the next start.
	mustExec(t, db.DB, `UPDATE agents SET timeout_seconds=1800 WHERE id='half'`)
	ledger := upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations`)
	require.NoError(t, Migrate(t.Context(), db.DB, log))
	require.Equal(t, ledger, upgradeInt(t, db.DB, `SELECT count(*) FROM _migrations`))
	require.Equal(t, 1800, upgradeInt(t, db.DB, `SELECT timeout_seconds FROM agents WHERE id='half'`))
}
