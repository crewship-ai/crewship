package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// accessSeed gives two people every kind of access that rc.5 knows.
const accessSeed = `
INSERT INTO workspaces(id,name,slug) VALUES('w1','Team','team');
INSERT INTO users(id,email,full_name,hashed_password,instance_role) VALUES('u1','owner@example.test','O','secret-hash-1','ADMIN'),('u2','member@example.test','M','secret-hash-2',NULL);
INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m1','w1','u1','OWNER'),('m2','w1','u2','MANAGER');
INSERT INTO crews(id,workspace_id,name,slug) VALUES('c1','w1','Crew','crew');
INSERT INTO crew_members(id,crew_id,user_id) VALUES('cm1','c1','u1'),('cm2','c1','u2');
INSERT INTO agents(id,workspace_id,crew_id,name,slug,webhook_secret) VALUES('a1','w1','c1','Agent','agent','secret-agent');
INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p1','w1','routine','Routine','{}','d1');
INSERT INTO access_grants(id,member_id,resource_kind,agent_id,operation,created_by,created_at) VALUES('g1','m2','agent','a1','use','u1','2026-12-01T00:00:00Z');
INSERT INTO crew_file_grants(id,workspace_id,crew_id,user_id,storage_key,level,created_by) VALUES('f1','w1','c1','u2','key','editor','u1');
INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('d1','w1','folder','Folder','c1','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
INSERT INTO page_folder_acl(folder_id,subject_type,subject_id,can_write,set_at) VALUES('d1','user','u2',0,'2026-12-01T00:00:00Z');
INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('pg1','w1','page','Page','u1','{}'),('pg2','w1','private','Private','u1','{}');
UPDATE pages SET private_audience=1 WHERE id='pg2';
INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('pg1','user','u2','read','u1');
INSERT INTO page_panels(id,page_id,panel_id,schema,owner_crew_id,producer_kind,producer_ref,sla_seconds) VALUES('l1','pg1','panel','metric.v1','c1','webhook','x',60);
INSERT INTO page_webhooks(id,panel_id,token_hash,created_by_user_id) VALUES('pw1','l1','secret-page-hook','u1');
INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES('t1','pg1','secret-public','2099-01-01T00:00:00Z','u1'),('t2','pg1','secret-expired','2026-12-02T00:00:00Z','u1');
INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at) VALUES('i1','w1','guest@example.test','MEMBER','u1','secret-invitation','2099-01-01T00:00:00Z');
INSERT INTO verification_tokens(identifier,token,expires,purpose) VALUES('member@example.test','secret-reset','2099-01-01T00:00:00Z','password_reset');
INSERT INTO pipeline_webhooks(id,workspace_id,name,target_pipeline_id,token,signing_secret) VALUES('wh1','w1','Hook','p1','secret-hook','secret-signing');
INSERT INTO port_exposures(id,workspace_id,crew_id,agent_id,token,container_id,container_ip,container_port,expires_at) VALUES('x1','w1','c1','a1','secret-port','c','10.0.0.2',8080,'2099-01-01T00:00:00Z');
INSERT INTO chats(id,workspace_id,agent_id) VALUES('ch1','w1','a1');
INSERT INTO chat_participants(chat_id,user_id) VALUES('ch1','u2');
INSERT INTO workspace_conversations(id,workspace_id,kind,title,created_at,updated_at) VALUES('v1','w1','channel','Room','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z');
INSERT INTO workspace_conversation_members(conversation_id,user_id,joined_at) VALUES('v1','u2','2026-12-01T00:00:00Z');
INSERT INTO credentials(id,workspace_id,name,encrypted_value,scope,created_by) VALUES('k1','w1','Key','secret-value','CREW','u1');
INSERT INTO credentials(id,workspace_id,name,encrypted_value,scope,deleted_at) VALUES('k2','w1','Gone','secret-value','CREW','2026-12-01T00:00:00Z');
INSERT INTO credential_crews(credential_id,crew_id) VALUES('k1','c1'),('k2','c1');
INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('ak1','a1','k1','KEY'),('ak2','a1','k2','GONE');
INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('b1','w1','k1','CREW','c1','KEY'),('b2','w1','k2','CREW','c1','GONE');
INSERT INTO chat_read_shares(id,workspace_id,agent_id,chat_id,issued_by_user_id,token_hash,created_at,expires_at) VALUES('s1','w1','a1','ch1','u1',x'0102','2026-12-01T00:00:00Z','2099-01-01T00:00:00Z');
INSERT INTO waitpoint_trust_grants(id,workspace_id,pipeline_id,step_id,definition_hash,granted_by_user_id,max_uses) VALUES('tg1','w1','p1','step','d1','u1',5),('tg2','w1','p1','free','d1','u1',NULL);
INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES('auto','u1','n','h1','2026-12-01T00:00:00Z');
`

// accessFixture is a populated database and a snapshot of it.
func accessFixture(t *testing.T) (dbPath, snapshot string) {
	t.Helper()
	dbPath = filepath.Join(t.TempDir(), "crewship.db")
	snapshot = dbPath + tokenSnapshotSuffix
	db := openMigratedTestDBAt(t, dbPath)
	_, err := db.Exec(accessSeed)
	require.NoError(t, err)
	require.NoError(t, snapshotDatabase(context.Background(), db.DB, snapshot))
	require.NoError(t, db.Close())
	return dbPath, snapshot
}

// Seed both closed files once. Each case changes only its own pair.
func seededAccessCopies(t *testing.T, seed string) func(*testing.T) (string, string) {
	t.Helper()
	dbPath, snapshot := accessFixture(t)
	execAt(t, dbPath, seed)
	execAt(t, snapshot, seed)
	return func(t *testing.T) (string, string) {
		t.Helper()
		return copyFixture(t, dbPath, snapshot)
	}
}

func execAt(t *testing.T, path, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(query)
	require.NoError(t, err)
}

// A password changed since the snapshot stops the restore whatever the state of
// its account is: deleted, suspended now, or suspended on both sides.
func TestRestoreSnapshotNeverBringsAnOldPasswordBack(t *testing.T) {
	const (
		suspend = `UPDATE users SET suspended_at='2026-12-20T00:00:00Z' WHERE id='u2';`
		change  = `UPDATE users SET hashed_password='secret-new' WHERE id='u2';`
		back    = `account "member@example.test" changes back: password`
	)
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct{ name, now, then, want string }{
		{"account deleted", `PRAGMA foreign_keys=OFF; DELETE FROM users WHERE id='u2'`, "", `account "member@example.test" comes back`},
		{"suspended now", change + suspend, "", back + `, state (now "suspended", snapshot "active")`},
		{"suspended on both sides", change + suspend, suspend, back},
		{"suspended only in the snapshot", change, suspend, back},
		{"password removed", `UPDATE users SET hashed_password=NULL WHERE id='u2'`, "", back},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.now)
			if tc.then != "" {
				execAt(t, snapshot, tc.then)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Contains(t, strings.Join(access.Returns, "\n"), tc.want)
		})
	}
}

func TestRestoreSnapshotStopsForAccessThatWouldReturn(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct{ name, change, want string }{
		{"member removed", `DELETE FROM workspace_members WHERE id='m2'`, `workspace member "member@example.test in team" comes back`},
		{"role lowered", `UPDATE workspace_members SET role='VIEWER' WHERE id='m2'`, `workspace member "member@example.test in team" changes back: role (now "VIEWER", snapshot "MANAGER")`},
		{"capability taken", `UPDATE workspace_members SET capabilities='[]' WHERE id='m2'`, `changes back: capabilities`},
		{"account restricted", `UPDATE workspace_members SET role='MEMBER',access_mode='restricted' WHERE id='m2'`, `access mode (now "restricted", snapshot "trusted")`},
		{"password changed", `UPDATE users SET hashed_password='secret-new' WHERE id='u2'`, `account "member@example.test" changes back: password`},
		{"email changed", `UPDATE users SET email='new@example.test' WHERE id='u2'`, `email (now "new@example.test", snapshot "member@example.test")`},
		{"account suspended", `UPDATE users SET suspended_at='2026-12-20T00:00:00Z' WHERE id='u2'`, `state (now "suspended", snapshot "active")`},
		{"instance role taken", `UPDATE users SET instance_role=NULL WHERE id='u1'; INSERT INTO app_settings(key,value) VALUES('instance.admin_bootstrapped','already named')`, `instance administrator "owner@example.test" comes back`},
		{"crew member removed", `DELETE FROM crew_members WHERE id='cm2'`, `crew member "member@example.test in crew crew" comes back`},
		{"crew role set", `UPDATE crew_members SET role='VIEWER' WHERE id='cm2'`, `role (now "VIEWER", snapshot "workspace role")`},
		{"direct grant removed", `DELETE FROM access_grants`, `direct grant "member@example.test in team: use on agent" comes back`},
		{"file grant lowered", `UPDATE crew_file_grants SET level='viewer'`, `level (now "viewer", snapshot "editor")`},
		{"page grant removed", `DELETE FROM page_grants`, `page grant "member@example.test: read on page" comes back`},
		{"folder access removed", `DELETE FROM page_folder_acl`, `folder access "member@example.test on folder folder" comes back`},
		{"page made private", `UPDATE pages SET private_audience=1 WHERE id='pg1'`, `page visible to others "page" comes back`},
		{"page has another owner", `UPDATE pages SET owner_user_id='u2' WHERE id='pg2'`, `page owner "private" changes back: owner`},
		{"invitation withdrawn", `DELETE FROM workspace_invitations`, `invitation "guest@example.test to team" comes back`},
		{"invitation accepted", `UPDATE workspace_invitations SET accepted_at='2026-12-20T00:00:00Z'`, `invitation "guest@example.test to team" comes back`},
		{"reset link used", `DELETE FROM verification_tokens`, `account link "member@example.test (password_reset)" comes back`},
		{"webhook deleted", `UPDATE pipeline_webhooks SET deleted_at='2026-12-20T00:00:00Z'`, `routine webhook "Hook in team" comes back`},
		{"webhook secret rotated", `UPDATE pipeline_webhooks SET signing_secret='secret-new'`, `routine webhook "Hook in team" changes back: signing secret`},
		{"agent webhook off", `UPDATE agents SET webhook_secret=NULL`, `agent webhook "agent in team" comes back`},
		{"page webhook revoked", `UPDATE page_webhooks SET revoked_at='2026-12-20T00:00:00Z'`, `page webhook "unnamed on page" comes back`},
		{"public link revoked", `UPDATE page_public_tokens SET revoked_at='2026-12-20T00:00:00Z'`, `public page link "page" comes back`},
		{"public link password", `UPDATE page_public_tokens SET password_hash='secret-new'`, `public page link "page" changes back: password`},
		{"chat link revoked", `UPDATE chat_read_shares SET revoked_at='2026-12-20T00:00:00Z'`, `shared chat link "chat shared by owner@example.test" comes back`},
		{"chat participant removed", `DELETE FROM chat_participants`, `chat participant "member@example.test in chat ch1" comes back`},
		{"member left the conversation", `UPDATE workspace_conversation_members SET is_member=0`, `conversation member "member@example.test in Room" comes back`},
		{"conversation made private", `UPDATE workspace_conversations SET visibility='private'`, `conversation open to everybody "Room" comes back`},
		{"credential taken from a crew", `DELETE FROM credential_crews`, `credential "Key in team" changes back: assigned crews`},
		{"credential deleted", `UPDATE credentials SET deleted_at='2026-12-20T00:00:00Z'`, `credential "Key in team" comes back`},
		{"credential restricted", `UPDATE credentials SET sensitivity='SEALED'`, `sensitivity (now "SEALED", snapshot "STANDARD")`},
		{"credential binding removed", `DELETE FROM credential_bindings`, `credential binding "Key as KEY for crew" comes back`},
		{"credential taken from an agent", `DELETE FROM agent_credentials`, `credential of an agent "Key for agent" comes back`},
		{"chat limited to one person", `UPDATE chats SET private_artifact_author_user_id='u1'`, `chat "ch1" changes back: limited to one person`},
		{"chat has another author", `UPDATE chats SET created_by='u1'`, `chat "ch1" changes back: author`},
		{"credential expired", `UPDATE credentials SET status='EXPIRED' WHERE id='k1'`, `credential "Key in team" comes back`},
		{"secret replaced by hand", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='k1'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','k1','ROTATE'),('e2','k1','ROTATE')`, `secret of credential "Key" was replaced by hand`},
		{"field of a credential changed", `INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','k1','FIELD_CHANGED')`, `was replaced by hand, and the old one comes back`},
		{"credential of another account", `UPDATE credentials SET account_email='other@example.test' WHERE id='k1'`, `credential "Key in team" changes back: account`},
		{"credential with other scopes", `UPDATE credentials SET oauth_scopes='read' WHERE id='k1'`, `changes back: OAuth client or scopes`},
		{"agent moved to another crew", `INSERT INTO crews(id,workspace_id,name,slug) VALUES('c2','w1','Other','other'); UPDATE agents SET crew_id='c2'`, `agent "agent in team" changes back: crew`},
		{"agent limited to Bedrock", `UPDATE agents SET llm_provider='AWS_BEDROCK'`, `credentials for Bedrock only (now "yes", snapshot "no")`},
		{"approval used", `UPDATE waitpoint_trust_grants SET uses=2`, `uses left (now "3", snapshot "5")`},
		{"approval limited", `UPDATE waitpoint_trust_grants SET max_uses=9 WHERE id='tg2'`, `uses left (now "9", snapshot "unlimited")`},
		{"credential revoked", `UPDATE credentials SET status='REVOKED' WHERE id='k1'`, `credential "Key in team" comes back`},
		{"agent keeps an expired credential", `UPDATE agent_credentials SET expires_at='2026-12-20T00:00:00Z' WHERE id='ak1'`, `credential of an agent "Key for agent" comes back`},
		{"person responsible for approvals set", `INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_at) VALUES('ao1','w1','a1','u2','2026-12-20T00:00:00Z')`, `person responsible for approvals "member@example.test for agent agent" goes away, and this person could approve what the agent asks for`},
		{"port closed", `UPDATE port_exposures SET status='REVOKED',revoked_at='2026-12-20T00:00:00Z'`, `open port "port 8080 of crew crew" comes back`},
		{"approval revoked", `UPDATE waitpoint_trust_grants SET revoked_at='2026-12-20T00:00:00Z'`, `standing approval "step step in team" comes back`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.change)
			before, err := os.ReadFile(dbPath)
			require.NoError(t, err)

			_, err = RestoreSnapshotTokens(dbPath, snapshot)

			var stop *SnapshotAccessError
			require.ErrorAs(t, err, &stop)
			require.NoError(t, stop.Err)
			found := false
			for _, item := range stop.Returns {
				require.NotContains(t, item, "secret-")
				found = found || strings.Contains(item, tc.want)
			}
			require.True(t, found, "%q is not in %q", tc.want, stop.Returns)
			after, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			require.Equal(t, before, after)
			copies, err := filepath.Glob(dbPath + ".*restore-*")
			require.NoError(t, err)
			require.Empty(t, copies)
		})
	}
}

func copyFixture(t *testing.T, dbPath, snapshot string) (string, string) {
	t.Helper()
	to := filepath.Join(t.TempDir(), "crewship.db")
	for from, target := range map[string]string{dbPath: to, snapshot: to + tokenSnapshotSuffix} {
		raw, err := os.ReadFile(from)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(target, raw, 0o600))
	}
	return to, to + tokenSnapshotSuffix
}

// The same access restores without a question, and automations go on. What was
// only used or renamed since is not a change of access.
func TestRestoreSnapshotPassesWithTheSameAccess(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct {
		name, change string
		lost         []string
	}{
		{"nothing changed", ``, nil},
		{"used", `UPDATE users SET full_name='Renamed',failed_login_count=2,updated_at='2026-12-20T00:00:00Z'; UPDATE pipeline_webhooks SET fire_count=9; UPDATE pages SET name='Renamed'; UPDATE cli_tokens SET last_used_at='2026-12-20T00:00:00Z'; UPDATE credentials SET last_used_at='2026-12-20T00:00:00Z'; UPDATE workspace_conversation_members SET muted=1`, nil},
		{"expired link revoked", `UPDATE page_public_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='t2'`, nil},
		{"unlimited approval used", `UPDATE waitpoint_trust_grants SET uses=40 WHERE id='tg2'`, nil},
		{"approval extended", `UPDATE waitpoint_trust_grants SET max_uses=8 WHERE id='tg1'`, []string{`uses left of standing approval "step step in team"`}},
		{"new credential, replaced later", `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('k9','w1','New','secret-value','u1'); INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','k9','ROTATE')`, []string{`credential "New in team"`}},
		{"agent on another model", `UPDATE agents SET llm_provider='OPENAI',llm_model='other'`, nil},
		{"only new access", `INSERT INTO users(id,email,full_name) VALUES('u3','late@example.test','L'); INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m3','w1','u3','MEMBER')`,
			[]string{`account "late@example.test"`, `workspace member "late@example.test in team"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			if tc.change != "" {
				execAt(t, dbPath, tc.change)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			require.Equal(t, tc.lost, access.Lost)
			require.Contains(t, strings.Join(access.Notes, " "), "values from the snapshot")
			tokens, err := RestoreSnapshotTokens(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, 1, tokens.Kept)
		})
	}
}

// A snapshot from before addresses were hashed still has them in the clear.
func TestCompareSnapshotAccessKnowsAnAddressStoredInTheClear(t *testing.T) {
	require.Equal(t, "sh1:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", accessDigest("\x01sh1:\x01abc"))
	require.Equal(t, "sha256:v1:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", accessDigest("\x01sha256:v1:\x01abc"))
	require.Equal(t, "sh1:x", accessDigest("sh1:x"))
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, `UPDATE port_exposures SET token='abc'; UPDATE pipeline_webhooks SET token='abc'; UPDATE workspace_invitations SET token='abc'`)
	execAt(t, dbPath, `UPDATE port_exposures SET token='redacted:x1',token_hash='sh1:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad';
		UPDATE pipeline_webhooks SET token='redacted:wh1',token_hash='sh1:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad';
		UPDATE workspace_invitations SET token='sha256:v1:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad'`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
}

// Losing a crew role is not a plain loss: it can be lower than the workspace one.
func TestRestoreSnapshotStopsWhenARestrictionWouldBeLost(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, `DELETE FROM crew_members WHERE id='cm2'`)
	}
	execAt(t, dbPath, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('cm3','c1','u2','VIEWER')`)
	require.ErrorContains(t, RestoreSnapshot(dbPath, snapshot), "1 in total")
}

// A narrower assignment hides a wider one. Without it the wider one is back, so
// losing it stops the restore even though the snapshot has less.
func TestRestoreSnapshotStopsWhenAWiderCredentialWouldReturn(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	const wide = `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('k3','w1','Wide','secret-value','u1'),('k4','w1','Narrow','secret-value','u1');
		INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,slot) VALUES('b3','w1','k3','WORKSPACE','TOKEN');`
	for _, tc := range []struct {
		name, now string
		stops     string
	}{
		{"crew binding over the workspace one", `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('b4','w1','k4','CREW','c1','TOKEN')`, `credential binding "Narrow as TOKEN for crew"`},
		{"agent binding over the workspace one", `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot) VALUES('b4','w1','k4','AGENT','a1','TOKEN')`, `credential binding "Narrow as TOKEN for agent"`},
		{"agent credential under the same name", `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('ak4','a1','k4','TOKEN')`, `credential of an agent "Narrow for agent"`},
		{"expired agent credential", `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name,expires_at) VALUES('ak4','a1','k3','OTHER','2026-12-20T00:00:00Z')`, `credential of an agent "Wide for agent"`},
		{"expired agent credential in both", ``, ""},
		{"binding with nothing behind it", `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('b4','w1','k4','CREW','c1','FREE')`, ""},
		{"agent credential with nothing behind it", `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('ak4','a1','k4','FREE')`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, wide)
			execAt(t, snapshot, wide)
			if tc.now == "" {
				for _, path := range []string{dbPath, snapshot} {
					execAt(t, path, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name,expires_at) VALUES('ak4','a1','k3','OTHER','2026-12-20T00:00:00Z')`)
				}
			} else {
				execAt(t, dbPath, tc.now)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			if tc.now == "" {
				require.Empty(t, access.Returns)
				require.Empty(t, access.Lost)
				return
			}
			if tc.stops == "" {
				require.Empty(t, access.Returns)
				require.Len(t, access.Lost, 1)
				return
			}
			require.Equal(t, []string{tc.stops + " goes away, and it also restricts access"}, access.Returns)
		})
	}
}

// Adding people to a private chat makes it a group chat. Going back only takes
// them out again.
func TestRestoreSnapshotPassesWhenAPrivateChatGotParticipants(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, `UPDATE chats SET visibility='private'; DELETE FROM chat_participants`)
	execAt(t, dbPath, `UPDATE chats SET visibility='group'`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Equal(t, []string{`chat participant "member@example.test in chat ch1"`, `visibility of chat "ch1"`}, access.Lost)
	execAt(t, snapshot, `UPDATE chats SET visibility='group'`)
	execAt(t, dbPath, `UPDATE chats SET visibility='private'`)
	require.ErrorContains(t, RestoreSnapshot(dbPath, snapshot), "would bring back access")
}

func TestRestoreSnapshotStopsWhenAccessCannotBeCompared(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dbPath, snapshot string)
		want   string
	}{
		{"unknown column now", func(t *testing.T, dbPath, _ string) {
			execAt(t, dbPath, `ALTER TABLE workspace_members ADD COLUMN limited_to TEXT`)
		}, "current database: workspace_members has a column this version does not know: limited_to"},
		{"unknown column in the snapshot", func(t *testing.T, _, snapshot string) {
			execAt(t, snapshot, `ALTER TABLE page_public_tokens ADD COLUMN limited_to TEXT`)
		}, "snapshot: page_public_tokens has a column this version does not know: limited_to"},
		{"no accounts", func(t *testing.T, _, snapshot string) {
			execAt(t, snapshot, `PRAGMA foreign_keys=OFF; DROP TABLE users`)
		}, "snapshot: there is no table users"},
		{"accounts under another name", func(t *testing.T, _, snapshot string) {
			execAt(t, snapshot, `PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON; ALTER TABLE users RENAME TO people`)
		}, "snapshot: there are tables this version does not know: people"},
		{"not a database", func(t *testing.T, dbPath, _ string) {
			require.NoError(t, os.WriteFile(dbPath, []byte("this file is damaged beyond reading"), 0o600))
		}, "not a database"},
		{"missing", func(t *testing.T, dbPath, _ string) { require.NoError(t, os.Remove(dbPath)) }, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			tc.damage(t, dbPath, snapshot)
			before, readErr := os.ReadFile(dbPath)
			err := RestoreSnapshot(dbPath, snapshot)
			var stop *SnapshotAccessError
			require.ErrorAs(t, err, &stop)
			require.Error(t, stop.Err)
			require.ErrorContains(t, err, tc.want)
			after, err := os.ReadFile(dbPath)
			require.Equal(t, readErr == nil, err == nil)
			require.Equal(t, before, after)
		})
	}
}

// A removal that a killed server confirmed only in its WAL counts.
func TestRestoreSnapshotReadsRemovedAccessFromTheWAL(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`DELETE FROM workspace_members WHERE id='m2'`)
	require.NoError(t, err)
	killed, killedSnapshot := copyFixture(t, dbPath, snapshot)
	access, err := CompareSnapshotAccess(killed, killedSnapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns, "the removal is already in the file, so this proves nothing")
	raw, err := os.ReadFile(dbPath + "-wal")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(killed+"-wal", raw, 0o600))
	require.ErrorContains(t, RestoreSnapshot(killed, killedSnapshot), "would bring back access")
}

// Every table of the comparison exists in the current schema, with no column
// left out. A migration that adds one has to say here whether it decides access.
func TestSnapshotAccessCoversTheCurrentSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crewship.db")
	db := openMigratedTestDBAt(t, path)
	for _, kind := range accessKinds() {
		columns, err := columnSet(db.DB, kind.table)
		require.NoError(t, err)
		require.NotEmpty(t, columns, kind.table)
		for name := range kind.missing {
			require.True(t, columns[name], "%s.%s", kind.table, name)
		}
	}
	access, err := CompareSnapshotAccess(path, path)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
}

func TestSnapshotApprovalOwnerHistory(t *testing.T) {
	const first = `INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_at)
 VALUES('first','w1','a1','u1','2026-12-01T00:00:00Z');`
	const change = `UPDATE agent_approval_owners SET ended_at='2026-12-02T00:00:00Z' WHERE ended_at IS NULL;
 INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_at)
 VALUES('second','w1','a1','u2','2026-12-02T00:00:00Z');`
	const remove = `UPDATE agent_approval_owners SET ended_at='2026-12-03T00:00:00Z' WHERE ended_at IS NULL;`
	const back = change + remove + `INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_at)
 VALUES('third','w1','a1','u1','2026-12-03T00:00:00Z');`
	pair := seededAccessCopies(t, first)
	t.Run("two current owners remain ambiguous", func(t *testing.T) {
		dbPath, snapshot := pair(t)
		execAt(t, dbPath, `DROP INDEX idx_agent_approval_owners_current;
   INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_at)
   VALUES('other','w1','a1','u2','2026-12-02T00:00:00Z')`)
		_, err := CompareSnapshotAccess(dbPath, snapshot)
		require.ErrorContains(t, err, "agent_approval_owners has rows that cannot be told apart")
	})
	for _, tc := range []struct{ name, live, snapshot, want string }{
		{"same history", back, back, ""},
		{"original person again", back, "", ""},
		{"older history only", "", back, ""},
		{"only ended appointments", change + remove, remove, ""},
		{"different current person", change, back, `changes back: person (now "member@example.test", snapshot "owner@example.test")`},
		{"removed since snapshot", change + remove, change, `"member@example.test for agent agent" comes back`},
		{"only current restriction", change, remove, `"member@example.test for agent agent" goes away`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := pair(t)
			if tc.live != "" {
				execAt(t, dbPath, tc.live)
			}
			if tc.snapshot != "" {
				execAt(t, snapshot, tc.snapshot)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Lost)
			if tc.want == "" {
				require.Empty(t, access.Returns)
				_, err = RestoreSnapshotTokens(dbPath, snapshot)
				require.NoError(t, err)
				return
			}
			require.Len(t, access.Returns, 1)
			require.Contains(t, access.Returns[0], tc.want)
			_, err = RestoreSnapshotTokens(dbPath, snapshot)
			var stop *SnapshotAccessError
			require.ErrorAs(t, err, &stop)
			require.NoError(t, stop.Err)
			require.Equal(t, access.Returns, stop.Returns)
		})
	}
}
