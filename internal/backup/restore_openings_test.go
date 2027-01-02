package backup_test

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

const openingList = `SELECT id||' '||status||' '||COALESCE(token_hash,'') FROM port_exposures
	UNION ALL SELECT id||' '||CASE WHEN revoked_at IS NULL THEN 'open' ELSE 'closed' END||' '||token_hash FROM page_webhooks
	UNION ALL SELECT id||' '||CASE WHEN revoked_at IS NULL THEN 'open' ELSE 'closed' END||' '||uses FROM waitpoint_trust_grants ORDER BY 1`

// A port, a page webhook and a standing approval work without a sign-in. One
// from a backup works only when it works here today, and as it does today.
func TestRestoreOpensNothingThatIsClosedToday(t *testing.T) {
	source := openMigratedDB(t)
	ws := seedWorkspace(t, source)
	rightsExec(t, source,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`,
		`INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('a-open','c_alpha','ws_e2e_1','Opener','opener')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page','ws_e2e_1','page','Page','u_admin','{}')`,
		`INSERT INTO page_panels(id,page_id,panel_id,schema,owner_crew_id,producer_kind,producer_ref,sla_seconds) VALUES('panel','page','sales','table.v1','c_alpha','webhook','hook',3600)`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('routine','ws_e2e_1','routine','Routine','{}','hash')`,
		`INSERT INTO port_exposures(id,workspace_id,crew_id,agent_id,token,token_hash,container_id,container_ip,container_port,expires_at) VALUES('port','ws_e2e_1','c_alpha','a-open','port-token','old','c','127.0.0.1',8080,'2099-01-01T00:00:00Z')`,
		`INSERT INTO page_webhooks(id,panel_id,token_hash,created_by_user_id) VALUES('hook','panel','old','u_admin')`,
		`INSERT INTO waitpoint_trust_grants(id,workspace_id,pipeline_id,step_id,definition_hash,granted_by_user_id,max_uses,uses) VALUES('trust','ws_e2e_1','routine','step','hash','u_admin',5,1)`,
	)
	created := memberBackup(t, source, ws)

	t.Run("new server", func(t *testing.T) {
		target := openMigratedDB(t)
		restoreMembers(t, target, backup.RestoreOptions{Path: created.Path})
		if got, want := rightsList(t, target, openingList), []string{"hook closed old", "port REVOKED old", "trust closed 1"}; !slices.Equal(got, want) {
			t.Errorf("after the restore %q, want %q", got, want)
		}
	})
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "merge", true: "replace"}[replace], func(t *testing.T) {
			rightsExec(t, source,
				`UPDATE port_exposures SET token_hash='today'`, `UPDATE page_webhooks SET token_hash='today'`, `UPDATE waitpoint_trust_grants SET uses=4`)
			restoreMembers(t, source, backup.RestoreOptions{Path: created.Path, Replace: replace})
			if got, want := rightsList(t, source, openingList), []string{"hook open today", "port ACTIVE today", "trust open 4"}; !slices.Equal(got, want) {
				t.Errorf("after the restore %q, want %q", got, want)
			}
		})
	}
}

// What was made private after the backup stays private, and a withdrawn or
// unanswered invitation from the bundle lets nobody in.
func TestReplaceKeepsTodaysAudience(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`,
		`INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('a-talk','c_alpha','ws_e2e_1','Talker','talker')`,
		`INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility,jsonl_path) VALUES('talk','a-talk','ws_e2e_1','u_admin','workspace','talk.jsonl')`,
		`INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,agent_access,created_at,updated_at) VALUES('folder','ws_e2e_1','folder','Folder','c_alpha','propose','2026-01-01','2026-01-01')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,folder_id) VALUES('page','ws_e2e_1','page','Page','u_admin','{}','folder')`,
		`INSERT INTO workspace_conversations(id,workspace_id,kind,title,created_at,updated_at,visibility) VALUES('room','ws_e2e_1','channel','Room','2026-01-01','2026-01-01','public')`,
		`INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at) VALUES('asked','ws_e2e_1','asked@test.invalid','ADMIN','u_admin','sha256:v1:old','2099-01-01T00:00:00Z')`,
	)
	created := memberBackup(t, db, ws)
	rightsExec(t, db,
		`UPDATE chats SET visibility='private' WHERE id='talk'`,
		`UPDATE pages SET private_audience=1, folder_id=NULL WHERE id='page'`,
		`UPDATE page_folders SET agent_access='none' WHERE id='folder'`,
		`UPDATE workspace_conversations SET visibility='private' WHERE id='room'`,
		`DELETE FROM workspace_invitations WHERE id='asked'`,
	)
	restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, Replace: true})
	got := rightsList(t, db, `SELECT 'chat '||visibility FROM chats WHERE id='talk'
		UNION ALL SELECT 'page '||private_audience||' '||COALESCE(folder_id,'no folder') FROM pages WHERE id='page'
		UNION ALL SELECT 'folder '||agent_access FROM page_folders WHERE id='folder'
		UNION ALL SELECT 'room '||visibility FROM workspace_conversations WHERE id='room'
		UNION ALL SELECT 'invitation '||token FROM workspace_invitations WHERE id='asked' ORDER BY 1`)
	if want := []string{"chat private", "folder none", "invitation revoked:restore:asked", "page 1 no folder", "room private"}; !slices.Equal(got, want) {
		t.Errorf("after the restore %q, want %q", got, want)
	}
}
