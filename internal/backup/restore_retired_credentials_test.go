package backup_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A credential that was deleted since the backup stays deleted, and nothing is
// given to it again: its slot is free for the one that replaces it.
func TestRestoreLeavesTheSlotsOfADeletedCredentialFree(t *testing.T) {
	links := []string{
		`INSERT INTO credential_crews(credential_id,crew_id) VALUES('key','c_beta')`,
		`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('bind-crew','ws_e2e_1','key','CREW','c_beta','KEY')`,
		`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot) VALUES('bind-agent','ws_e2e_1','key','AGENT','a_carol','KEY')`,
		`INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('key','part',1,'old')`,
		`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('use','a_carol','key','KEY')`,
	}
	const (
		plain   = `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('key','ws_e2e_1','KEY','x','u_admin')`
		bedrock = `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,provider,type) VALUES('key','ws_e2e_1','KEY','x','u_admin','AWS_BEDROCK','PROVIDER_LOGIN')`
		service = `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,provider,created_by_actor_type,provisioned_for_service) VALUES('key','ws_e2e_1','KEY','x','u_admin','AUTO_MANAGED','system',(SELECT slug FROM crews WHERE id='c_beta')||'/postgres')`
		remove  = `UPDATE credentials SET deleted_at='2026-03-02T00:00:02Z' WHERE id='key'`
		left    = `(SELECT count(*) FROM credential_bindings WHERE credential_id='key')+(SELECT count(*) FROM credential_fields WHERE credential_id='key')+(SELECT count(*) FROM agent_credentials WHERE credential_id='key')`
	)
	unlink := []string{`DELETE FROM credential_bindings`, `DELETE FROM agent_credentials`}
	source := openMigratedDB(t)
	ws := seedWorkspace(t, source)
	rightsExec(t, source, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`)
	base := backup.NewRestoreFixture(t, source, "")
	plainLinks := append([]string{plain}, links...)
	rightsExec(t, source, plainLinks...)
	linked := backup.NewRestoreFixture(t, source, memberBackup(t, source, ws).Path)
	for name, c := range map[string]struct {
		before, since []string
		named         bool // the result says that access did not return
		links, crews  int  // afterwards
	}{
		"deleted": {before: plainLinks, since: append([]string{remove}, unlink...), named: true, crews: 1},
		"deleted, and its crew links are gone too": {before: plainLinks,
			since: append([]string{remove, `DELETE FROM credential_crews`}, unlink...), named: true},
		"deleted, and an agent had it from its crew": {before: []string{bedrock,
			`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot,bedrock_model) VALUES('bind-crew','ws_e2e_1','key','CREW','c_beta','AWS_BEARER_TOKEN_BEDROCK','model')`,
			`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot,inherited_from_binding_id) VALUES('bind-agent','ws_e2e_1','key','AGENT','a_carol','AWS_BEARER_TOKEN_BEDROCK','bind-crew')`},
			since: append([]string{remove}, unlink...), named: true},
		"deleted before the backup": {before: []string{plain, links[0], remove}},
		"of a service, deleted with its crew": {before: append([]string{service}, links...),
			since: append([]string{`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`,
				remove, `DELETE FROM credential_crews`}, unlink...), links: 4, crews: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := base
			if slices.Equal(c.before, plainLinks) {
				fixture = linked
			}
			db, path, release := fixture.Copy(t)
			defer release()
			if path == "" {
				rightsExec(t, db, c.before...)
				path = memberBackup(t, db, ws).Path
			}
			rightsExec(t, db, c.since...)
			if name == "deleted before the backup" {
				rightsExec(t, db, `DELETE FROM credential_crews`)
			}
			var planned []backup.RestoreChange
			for i, dry := range []bool{true, false, false} {
				result, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, DryRun: dry})
				if err != nil {
					t.Fatalf("dry run %t: %v", dry, err)
				}
				if len(result.RowsInsertedShortfalls) > 0 {
					t.Errorf("short: %+v", result.RowsInsertedShortfalls)
				}
				var named bool
				for _, change := range result.Changes {
					if strings.Contains(change.What, "credentials that are deleted") {
						named = change.State == backup.RestoredNot && change.Count > 0 && reflect.DeepEqual(change.Names, []string{"KEY (key)"})
					}
				}
				if named != c.named {
					t.Errorf("round %d: named %t, want %t: %+v", i, named, c.named, result.Changes)
				}
				want := backup.RestoreResultOK
				if c.named {
					want = backup.RestoreResultPartial
				}
				if got := backup.ClassifyRestore(result, nil); got != want {
					t.Errorf("round %d: the result is %s, want %s", i, got, want)
				}
				if i == 0 {
					planned = result.Changes
				} else if i == 1 && !reflect.DeepEqual(planned, result.Changes) {
					t.Errorf("the dry run listed\n%+v\nthe restore\n%+v", planned, result.Changes)
				}
			}
			if n := memberRows(t, db, `SELECT `+left); n != c.links {
				t.Errorf("%d links, want %d", n, c.links)
			}
			if n := memberRows(t, db, `SELECT count(*) FROM credential_crews`); n != c.crews {
				t.Errorf("%d crews, want %d", n, c.crews)
			}
			if c.links == 0 {
				rightsExec(t, db, `INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('new','ws_e2e_1','NEW','y','u_admin')`,
					`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('new-crew','ws_e2e_1','new','CREW','c_beta','KEY')`,
					`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot) VALUES('new-agent','ws_e2e_1','new','AGENT','a_carol','KEY')`)
			}
		})
	}
}
