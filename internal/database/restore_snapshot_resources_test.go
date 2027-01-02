package database

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// resourceSeed adds what crews, agents, integrations and routines may reach.
const resourceSeed = `
INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('o1','u2','oauth','google','subject-1');
INSERT INTO composio_settings(workspace_id,encrypted_api_key,default_user_id) VALUES('w1','secret-composio','person');
INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,endpoint) VALUES('ms1','w1','tracker','Tracker','https://tracker.example.test');
INSERT INTO crew_mcp_servers(id,crew_id,name,display_name,command) VALUES('ms2','c1','local','Local','run');
INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id,credential_approved_by) VALUES('mb1','a1','ms1','workspace','k1','u1');
INSERT INTO mcp_tool_bindings(id,mcp_server_id,mcp_server_scope,tool_name) VALUES('mt1','ms1','workspace','delete');
INSERT INTO crews(id,workspace_id,name,slug,network_mode,allowed_domains) VALUES('c9','w1','Second','second','free','["a.example.test"]');
INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id,direction) VALUES('cc1','w1','c1','c9','bidirectional');
INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('nr1','c1','api.example.test',443,'active','2026-12-01','2026-12-01');
INSERT INTO hooks_config(id,workspace_id,event,handler_kind,handler_config,host_authorization) VALUES('hk1','w1','run.done','shell','{"command":"secret-command"}','secret-permission');
INSERT INTO notification_channels(id,workspace_id,type,secret_enc) VALUES('nc1','w1','webhook','secret-channel');
INSERT INTO notification_channel_agents(id,workspace_id,channel_id,agent_id) VALUES('na1','w1','nc1','a1');
INSERT INTO credential_folders(id,workspace_id,name,reveal_policy,created_at,updated_at) VALUES('fo1','w1','Shelf','inherit','2026-12-01','2026-12-01');
INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('k1','pin',1,'secret-field');
INSERT INTO credential_rotations(id,credential_id,old_value,expires_at) VALUES('cr1','k1','secret-previous','2099-01-01T00:00:00Z');
INSERT INTO provider_login_pools(id,workspace_id,name,provider,mode) VALUES('po1','w1','Pool','OPENAI','subscription');
INSERT INTO provider_login_pool_members(pool_id,credential_id) VALUES('po1','k1');
INSERT INTO keeper_requests(id,credential_id,intent,decision,resolved_by_user_id,decided_at) VALUES('kr1','k1','use','ALLOW','u1','2099-01-01T00:00:00Z');
INSERT INTO keeper_governance_settings(workspace_id,enabled) VALUES('w1',0);
INSERT INTO routine_version_approvals(pipeline_id,workspace_id,version,definition_hash,decision,approved_at) VALUES('p1','w1',1,'d1','approved','2026-12-01');
INSERT INTO routine_http_credential_approvals(pipeline_id,workspace_id,credential_type,url_template,approved_by,approved_at) VALUES('p1','w1','API_KEY','https://api.example.test','u1','2026-12-01');
INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,timeout_at,callback_token_hash) VALUES('wp1','w1','r1','wait','event','2099-01-01T00:00:00Z','secret-callback');
INSERT INTO projects(id,workspace_id,name,slug) VALUES('pr1','w1','Project','project');
INSERT INTO project_guest_issue_intake(project_id,workspace_id,crew_id,updated_at) VALUES('pr1','w1','c1','2026-12-01');
INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,guest_visible) VALUES('mc1','mi1','user','u1','text',1);
INSERT INTO page_project_live(page_id,version) VALUES('pg1',1);
INSERT INTO artifact_library_publications(workspace_id,page_id,version,published_by,published_at) VALUES('w1','pg1',1,'u1','2026-12-01');
INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES('ac1','w1','pg1','a1','u1','2026-12-01','["posts"]');
INSERT INTO artifact_data_collections(workspace_id,page_id,name) VALUES('w1','pg1','posts');
INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES('w1','pg1','posts','e1',1,'{}','u1','2026-12-01');
INSERT INTO agent_files(agent_id,page_id,workspace_id,added_at) VALUES('a1','pg1','w1','2026-12-01');
INSERT INTO craft_agent_created_documents(page_id,workspace_id,run_id,request_id,params_sha256,application,state,created_at) VALUES('pg1','w1','r1','q1','0000000000000000000000000000000000000000000000000000000000000000','wordcraft','ready','2026-12-01');
INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application) VALUES('pg1','w1','c1','0000000000000000000000000000000000000000000000000000000000000000','wordcraft');
INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,source_sha256,application,shared_at) VALUES('pg1','w1','ch1','0000000000000000000000000000000000000000000000000000000000000000','wordcraft','2026-12-01');
INSERT INTO workspace_conversation_agents(conversation_id,agent_id,joined_at) VALUES('v1','a1','2026-12-01');
INSERT INTO workspace_artifact_creation_policy(workspace_id,version,enabled,updated_at) VALUES('w1',1,1,'2026-12-01');
INSERT INTO workspace_artifact_creation_crews(workspace_id,crew_id) VALUES('w1','c1');
INSERT INTO backup_recipients(id,name,public_key) VALUES('br1','Safe','age1old');
INSERT INTO backup_offsite_destinations(id,name,endpoint,bucket,access_key_id,secret_enc) VALUES('bo1','Offsite','https://s3.example.test','bucket','id','secret-offsite');
INSERT INTO backup_destinations(id,workspace_id,name,kind,local_path) VALUES('bd1','w1','Disk','local','/backup');
INSERT INTO app_settings(key,value) VALUES('oauth.google.client_secret','secret-client'),('notify.provider.slack.enabled','false');
INSERT INTO page_rule_authors(page_id,panel_id,kind,fingerprint,set_by_user_id,set_at) VALUES('pg1','panel','refresh','x','u2','2026-12-01');
INSERT INTO skills(id,name,slug,display_name) VALUES('sk1','deploy','deploy','Deploy');
INSERT INTO agent_skills(id,agent_id,skill_id) VALUES('as1','a1','sk1');
INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('ps1','w1','Nightly','p1','0 0 * * *');
INSERT INTO automations(id,workspace_id,name,event_type,action_kind,created_at,updated_at) VALUES('au1','w1','React','issue.created','issue','2026-12-01','2026-12-01');
INSERT INTO scheduled_jobs(id,workspace_id,name,cron_expr,scope) VALUES('sj1','w1','Copy','0 0 * * *','workspace');
INSERT INTO recurring_issues(id,workspace_id,crew_id,title,cron_expression) VALUES('ri1','w1','c1','Weekly','0 0 * * *');
INSERT INTO triage_rules(id,workspace_id,name,pattern) VALUES('tr1','w1','Bugs','bug');
INSERT INTO credentials(id,workspace_id,name,type,encrypted_value,oauth_refresh_token_enc,account_email,created_by) VALUES('ko','w1','Calendar','OAUTH2','secret-access','secret-refresh','one@example.test','u1');
INSERT INTO credentials(id,workspace_id,name,type,encrypted_value,created_by) VALUES('kp','w1','Login','PROVIDER_LOGIN','secret-login','u1');
INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('kp','refresh_token',1,'secret-login-refresh');
INSERT INTO credential_audit(id,credential_id,event_type) VALUES('ce1','kp','CREATE');
`

func resourceFixture(t *testing.T) (dbPath, snapshot string) {
	t.Helper()
	dbPath, snapshot = accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, resourceSeed)
	}
	return dbPath, snapshot
}

func TestRestoreSnapshotStopsForResourcesThatWouldReturn(t *testing.T) {
	original, originalSnapshot := resourceFixture(t)
	for _, tc := range []struct{ name, change, want string }{
		{"Composio key removed", `DELETE FROM composio_settings`, `Composio key "team" comes back`},
		{"Composio key replaced", `UPDATE composio_settings SET encrypted_api_key='secret-new'`, `Composio key "team" changes back: key`},
		{"Composio acts for another person", `UPDATE composio_settings SET default_user_id='other'`, `Composio key "team" changes back: default user`},
		{"sign-in disconnected", `DELETE FROM accounts`, `sign-in with another service "google for member@example.test" comes back`},
		{"sign-in moved", `UPDATE accounts SET userId='u1'`, `sign-in with another service "google for owner@example.test" changes back: account`},
		{"integration removed", `UPDATE workspace_mcp_servers SET deleted_at='2026-12-20'`, `integration of a workspace "tracker in team" comes back`},
		{"integration moved", `UPDATE workspace_mcp_servers SET endpoint='https://new.example.test'`, `changes back: address or command`},
		{"integration for chosen agents", `UPDATE workspace_mcp_servers SET default_access='bound-only'`, `agents (now "bound-only", snapshot "all")`},
		{"crew integration off", `UPDATE crew_mcp_servers SET enabled=0`, `integration of a crew "local in crew" comes back`},
		{"binding off", `UPDATE agent_mcp_bindings SET enabled=0`, `integration of an agent "agent to workspace integration" comes back`},
		{"binding without the credential", `UPDATE agent_mcp_bindings SET credential_id=NULL`, `integration of an agent "agent to workspace integration" changes back: credential`},
		{"tool off", `UPDATE mcp_tool_bindings SET enabled=0`, `tool of a workspace integration "delete of tracker" comes back`},
		{"another tool off", `INSERT INTO mcp_tool_bindings(id,mcp_server_id,mcp_server_scope,tool_name,enabled) VALUES('mt2','ms1','workspace','write',0)`, `"write of tracker" is switched off now and would be on again`},
		{"crews separated", `UPDATE crew_connections SET status='inactive'`, `connection of crews "crew and second" comes back`},
		{"files not shared", `UPDATE crew_connections SET forward_file_access='read'`, `files there (now "read", snapshot "read_write")`},
		{"address refused", `UPDATE crew_network_requests SET state='revoked'`, `approved address "api.example.test:443 for crew crew" comes back`},
		{"network closed", `UPDATE crews SET network_mode='restricted' WHERE id='c9'`, `network (now "restricted", snapshot "free")`},
		{"domain taken", `UPDATE crews SET allowed_domains='[]' WHERE id='c9'`, `crew "second" changes back: allowed domains`},
		{"crew works with approval", `UPDATE crews SET autonomy_level='strict' WHERE id='c9'`, `crew "second" changes back: autonomy`},
		{"nobody reveals secrets", `UPDATE workspaces SET credential_reveal_enabled=1-credential_reveal_enabled`, `workspace "team" changes back: secrets can be revealed`},
		{"tools of an agent", `UPDATE agents SET cli_tools='["Read"]'`, `agent "agent in team" changes back: CLI tools`},
		{"skill off", `UPDATE agent_skills SET enabled=0`, `skill of an agent "deploy for agent" comes back`},
		{"hook off", `UPDATE hooks_config SET enabled=0`, `hook "run.done in team" comes back`},
		{"hook without the host", `UPDATE hooks_config SET host_authorization=''`, `changes back: permission to run on the host`},
		{"hook that refuses", `INSERT INTO hooks_config(id,workspace_id,event,handler_kind,blocking) VALUES('hk2','w1','run.start','http',1)`, `hook "run.start in team" goes away, and it also restricts access`},
		{"channel removed", `UPDATE notification_channels SET deleted_at='2026-12-20'`, `notification channel "webhook in team" comes back`},
		{"channel secret replaced", `UPDATE notification_channels SET secret_enc='secret-new'`, `changes back: secret`},
		{"channel taken from an agent", `DELETE FROM notification_channel_agents`, `notification channel of an agent "agent" comes back`},
		{"folder closed", `UPDATE credential_folders SET reveal_policy='nobody'`, `who can reveal (now "nobody", snapshot "inherit")`},
		{"field replaced", `UPDATE credential_fields SET encrypted_value='secret-new' WHERE credential_id='k1'`, `field of a credential "pin of Key" changes back: value`},
		{"previous value ended", `UPDATE credential_rotations SET status='CANCELLED'`, `previous value of a credential "Key" comes back`},
		{"login out of a pool", `DELETE FROM provider_login_pool_members`, `login in a pool "Key" comes back`},
		{"approval used up", `UPDATE keeper_requests SET approval_consumed_at='2026-12-20'`, `approved use of a credential "Key" comes back`},
		{"Keeper on", `UPDATE keeper_governance_settings SET enabled=1`, `Keeper of a workspace "team" changes back: on (now "1", snapshot "0")`},
		{"judge set", `INSERT INTO keeper_runtime_settings(id,enabled) VALUES('singleton',1)`, `Keeper of the instance "settings" goes away`},
		{"routine withdrawn", `UPDATE pipelines SET status='disabled'`, `routine "routine in team" comes back`},
		{"approval of a version ended", `DELETE FROM routine_version_approvals`, `approved version of a routine "routine version 1" comes back`},
		{"approval of an address ended", `DELETE FROM routine_http_credential_approvals`, `credential approved for an address "API_KEY in routine" comes back`},
		{"step answered", `UPDATE pipeline_waitpoints SET status='approved'`, `waiting step "wait in team" comes back`},
		{"guests cannot write", `DELETE FROM project_guest_issue_intake`, `issues from guests "Project" comes back`},
		{"comment hidden from guests", `UPDATE mission_comments SET guest_visible=0`, `comment visible to guests "mc1" comes back`},
		{"app withdrawn", `UPDATE page_project_live SET published=0`, `published app "page" comes back`},
		{"page out of the library", `DELETE FROM artifact_library_publications`, `page in the library "page" comes back`},
		{"consent ended", `UPDATE artifact_content_consents SET ended_at='2026-12-20',end_reason='withdrawn'`, `agent adding content "agent on page" comes back`},
		{"collection hidden", `UPDATE artifact_data_collections SET hidden_from_clients=1`, `hidden from clients (now "1", snapshot "0")`},
		{"entry waits", `UPDATE artifact_data_documents SET awaits_show=1`, `shown entry "posts on page" comes back`},
		{"file taken from an agent", `UPDATE agent_files SET removed_at='2026-12-20'`, `file of an agent "page for agent" comes back`},
		{"agent cannot edit", `UPDATE craft_agent_created_documents SET edits_off_at='2026-12-20'`, `document an agent may edit "page" comes back`},
		{"agent kept out", `INSERT INTO craft_agent_consent_off(ref,workspace_id,chat_id,human_user_id,page_id,created_at) VALUES('x','w1','ch1','u1','pg1','2026-12-20')`, `agent kept from editing "page" goes away, and the agent could edit again`},
		{"file taken from a crew", `DELETE FROM crew_shared_documents`, `file shared with a crew "page for crew" comes back`},
		{"document back in its chat", `UPDATE chat_attachment_documents SET shared_at=NULL`, `shared (now "no", snapshot "yes")`},
		{"agent left the conversation", `DELETE FROM workspace_conversation_agents`, `agent in a conversation "agent in Room" comes back`},
		{"agents cannot make artifacts", `UPDATE workspace_artifact_creation_policy SET enabled=0`, `agents making artifacts "team" comes back`},
		{"saving needs a token", `UPDATE workspace_artifact_creation_policy SET save_requires_run_token=1`, `saving needs the token of a run (now "1", snapshot "0")`},
		{"crew cannot make artifacts", `DELETE FROM workspace_artifact_creation_crews`, `crew making artifacts "crew" comes back`},
		{"person refused", `INSERT INTO user_peer_consent(user_id,workspace_id,opted_out) VALUES('u2','w1',1)`, `person who refused to be remembered "member@example.test" would be remembered again`},
		{"backup key removed", `DELETE FROM backup_recipients`, `backup key "Safe" comes back`},
		{"offsite key replaced", `UPDATE backup_offsite_destinations SET secret_enc='secret-new'`, `offsite backup destination "Offsite" changes back: key`},
		{"backup destination off", `UPDATE backup_destinations SET enabled=0`, `backup destination "Disk" comes back`},
		{"instance secret replaced", `UPDATE app_settings SET value='secret-new' WHERE key='oauth.google.client_secret'`, `instance setting "oauth.google.client_secret" changes back: value`},
		{"service forbidden", `INSERT INTO app_settings(key,value) VALUES('notify.provider.telegram.enabled','false')`, `instance setting "notify.provider.telegram.enabled" goes away, and it also restricts access`},
		{"rule has another author", `UPDATE page_rule_authors SET set_by_user_id='u1'`, `author of a page rule "page" changes back: author`},
		{"panel has another source", `UPDATE page_panels SET producer_ref='y'`, `source of a page panel "panel on page" changes back: source`},
		{"schedule off", `UPDATE pipeline_schedules SET enabled=0`, `schedule of a routine "Nightly" comes back`},
		{"automation deleted", `UPDATE automations SET deleted_at='2026-12-20'`, `automation "React" comes back`},
		{"job off", `UPDATE scheduled_jobs SET enabled=0`, `scheduled job "Copy" comes back`},
		{"recurring issue off", `UPDATE recurring_issues SET enabled=0`, `recurring issue "Weekly" comes back`},
		{"triage rule off", `UPDATE triage_rules SET enabled=0`, `triage rule "Bugs" comes back`},
		{"folder archived", `UPDATE pages SET archived_at='2026-12-20' WHERE id='pg1'`, `state (now "archived", snapshot "in use")`},
		{"credential kept by another crew", `UPDATE credentials SET keeper_crew_id='c9' WHERE id='k1'`, `credential "Key in team" changes back: Keeper crew`},
		{"API key changed without a record", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='k1'`, `secret of credential "Key" was changed, and nothing proves`},
		{"API key with only a renewal on record", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='k1'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','k1','REFRESH')`, `secret of credential "Key" was changed, and nothing proves`},
		{"OAuth connected again", `UPDATE credentials SET encrypted_value='secret-new',oauth_refresh_token_enc='secret-new' WHERE id='ko'`, `secret of credential "Calendar" was changed, and nothing proves that the old one belongs to the same account`},
		{"OAuth connected again without a refresh token", `UPDATE credentials SET encrypted_value='secret-new',oauth_refresh_token_enc=NULL WHERE id='ko'`, `secret of credential "Calendar" was changed`},
		{"OAuth of another account", `UPDATE credentials SET account_email='two@example.test' WHERE id='ko'`, `credential "Calendar in team" changes back: account`},
		{"provider login replaced", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='kp'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','kp','REFRESH'),('e2','kp','ROTATE')`, `secret of credential "Login" was replaced by hand`},
		{"provider login changed without a record", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='kp'`, `secret of credential "Login" was changed`},
		{"provider login with old records gone", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='kp'; DELETE FROM credential_audit WHERE credential_id='kp'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','kp','REFRESH')`, `secret of credential "Login" was changed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.change)
			_, err := RestoreSnapshotTokens(dbPath, snapshot)
			var stop *SnapshotAccessError
			require.ErrorAs(t, err, &stop)
			require.NoError(t, stop.Err)
			found := false
			for _, item := range stop.Returns {
				require.NotContains(t, item, "secret-")
				found = found || strings.Contains(item, tc.want)
			}
			require.True(t, found, "%q is not in %q", tc.want, stop.Returns)
		})
	}
}

// What the server does by itself, and what was only added, does not stop it.
func TestRestoreSnapshotPassesWithTheSameResources(t *testing.T) {
	original, originalSnapshot := resourceFixture(t)
	for _, tc := range []struct {
		name, now string
		lost      []string
	}{
		{"nothing changed", ``, nil},
		{"OAuth token renewed", `UPDATE credentials SET encrypted_value='secret-new',oauth_token_expires_at='2027-01-01' WHERE id='ko'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','ko','REFRESH')`, nil},
		{"provider login renewed", `UPDATE credentials SET encrypted_value='secret-new' WHERE id='kp'; UPDATE credential_fields SET encrypted_value='secret-new' WHERE credential_id='kp'; INSERT INTO credential_audit(id,credential_id,event_type) VALUES('e1','kp','REFRESH')`, nil},
		{"used", `UPDATE accounts SET access_token='secret-new',expires_at=5; UPDATE pipelines SET invocation_count=9; UPDATE pipeline_schedules SET last_run_at='2026-12-20'; UPDATE composio_settings SET label='New'; UPDATE crews SET network_apply_state='applied'; UPDATE backup_destinations SET last_tested_at='2026-12-20'`, nil},
		{"less in the snapshot", `INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('nr2','c1','late.example.test',443,'active','2026-12-20','2026-12-20')`, []string{`approved address "late.example.test:443 for crew crew"`}},
		{"new workspace with a key", `INSERT INTO workspaces(id,name,slug) VALUES('w2','New','new'); INSERT INTO composio_settings(workspace_id,encrypted_api_key) VALUES('w2','secret-x'); INSERT INTO keeper_governance_settings(workspace_id,enabled) VALUES('w2',1)`, nil},
		{"things deleted", `DELETE FROM mission_comments; DELETE FROM artifact_data_documents; DELETE FROM chat_attachment_documents`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			if tc.now != "" {
				execAt(t, dbPath, tc.now)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			for _, item := range tc.lost {
				require.Contains(t, access.Lost, item)
			}
		})
	}
}

// The Composio key is a table of its own: it counts without any credential.
func TestRestoreSnapshotComparesTheComposioKeyWithoutCredentials(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	const key = `INSERT INTO composio_settings(workspace_id,encrypted_api_key) VALUES('w1','secret-composio');`
	for _, tc := range []struct{ name, now, then, want string }{
		{"removed", ``, key, `Composio key "team" comes back`},
		{"replaced", key + `UPDATE composio_settings SET encrypted_api_key='secret-new'`, key, `Composio key "team" changes back: key`},
		{"only now", key, ``, `Composio key "team" goes away, and a key in the server's environment would be used instead`},
		{"the same", key, key, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, `DELETE FROM credentials;`+tc.now)
			execAt(t, snapshot, `DELETE FROM credentials;`+tc.then)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			if tc.want == "" {
				require.Empty(t, access.Returns)
				return
			}
			require.Equal(t, []string{tc.want}, access.Returns)
		})
	}
}

// An upgrade takes a deleted credential out of an integration.
func TestRestoreSnapshotPassesWhenAnUpgradeClearedADeletedCredential(t *testing.T) {
	dbPath, snapshot := resourceFixture(t)
	execAt(t, snapshot, `UPDATE agent_mcp_bindings SET credential_id='k2'`)
	execAt(t, dbPath, `UPDATE agent_mcp_bindings SET credential_id=NULL,credential_approved_by=NULL`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
}

func TestRestoreSnapshotRemovesEveryKindOfSignIn(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, `INSERT INTO sessions(id,sessionToken,userId,expires) VALUES('s','t','u1','2099-01-01');
		INSERT INTO artifact_client_sessions(token_hash,recipient_id,created_at,expires_at) VALUES('h','r','2026-12-01','2099-01-01');
		INSERT INTO oauth_states(state,credential_id,workspace_id,redirect_uri) VALUES('st','k1','w1','x');
		INSERT INTO provider_device_logins(id,workspace_id,user_id,provider,device_auth_id,user_code,verification_url,created_at,expires_at) VALUES('d','w1','u1','OPENAI','a','c','x','2026-12-01','2099-01-01')`)
	require.NoError(t, RestoreSnapshot(dbPath, snapshot))
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer db.Close()
	for _, table := range strings.Fields(clearedSignIns) {
		var rows int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM `+table).Scan(&rows))
		require.Zero(t, rows, table)
	}
}

// Every table of the schema has its place in snapshotTables. A migration that
// adds one has to say what restoring an older copy of it means for access.
func TestSnapshotTablesNameTheWholeSchema(t *testing.T) {
	db := openMigratedTestDBAt(t, filepath.Join(t.TempDir(), "crewship.db"))
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	require.NoError(t, err)
	defer rows.Close()
	schema := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		schema[name] = true
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	classes := snapshotTables()
	for name := range schema {
		class, ok := classes[name]
		require.True(t, ok, "%s is not in snapshotTables: say whether a restored snapshot can bring access back with it", name)
		if class.class != tableCompared {
			require.NotEmpty(t, class.reason, name)
		}
	}
	for name := range classes {
		// SQLite makes its own only when it needs them, and the record of
		// upgrades begins with the first upgrade.
		require.True(t, schema[name] || strings.HasPrefix(name, "sqlite_stat") || name == upgradeAttemptTable || name == upgradeOnlyTables, "%s is in snapshotTables and not in the schema", name)
	}
}

// The columns of a compared table that sound like a secret or like access are
// compared, or columnsLeftOut says why not.
func TestSnapshotAccessExplainsColumnsItLeavesOut(t *testing.T) {
	db := openMigratedTestDBAt(t, filepath.Join(t.TempDir(), "crewship.db"))
	compared := map[string]map[string]bool{
		"credentials": {"encrypted_value": true, "oauth_refresh_token_enc": true, "encrypted_refresh_token": true},
		"users":       {"instance_role": true},
	}
	for _, kind := range accessKinds() {
		if compared[kind.table] == nil {
			compared[kind.table] = map[string]bool{}
		}
		text := kind.where + kind.key + kind.narrows
		for _, column := range kind.columns {
			text += column.expr
		}
		for _, match := range accessPlaceholder.FindAllStringSubmatch(text, -1) {
			compared[kind.table][match[1]] = true
		}
	}
	unused, unexplained := map[string]bool{}, []string{}
	for name := range columnsLeftOut {
		unused[name] = true
	}
	for table, used := range compared {
		columns, err := columnSet(db.DB, table)
		require.NoError(t, err)
		for column := range columns {
			name := table + "." + column
			if !soundsLikeAccess.MatchString(column) || used[column] {
				continue
			}
			if columnsLeftOut[name] == "" {
				unexplained = append(unexplained, name)
			}
			delete(unused, name)
		}
	}
	require.Empty(t, unexplained, "compare these columns, or say in columnsLeftOut why not")
	require.Empty(t, unused, "columnsLeftOut names columns that are compared or do not exist")
}

func TestRestoreSnapshotComparesComposioManagedCredential(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	const key = `INSERT INTO composio_settings(workspace_id,encrypted_api_key) VALUES('w1','fixture');`
	execAt(t, dbPath, key)
	execAt(t, snapshot, key+`UPDATE composio_settings SET managed_credential_id='k1'`)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, []string{`Composio key "team" changes back: managed credential`}, access.Returns)
}
