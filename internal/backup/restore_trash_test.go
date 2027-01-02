package backup_test

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/conversation"
)

// everyRow is the content of the whole database, by table and primary key.
func everyRow(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	return rowKeys{}.everyRow(t, db)
}

// Reuse only the key layout of identical table definitions. Read the
// current schema and every row again on each side of both restores.
type rowKeys map[string][]string

func (keysByDDL rowKeys) everyRow(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	schema, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type='table' AND sql NOT LIKE 'CREATE VIRTUAL%' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%_fts%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer schema.Close()
	var tables []string
	definitions := map[string]string{}
	for schema.Next() {
		var table, definition string
		if err := schema.Scan(&table, &definition); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, table)
		definitions[table] = definition
	}
	if err := schema.Err(); err != nil {
		t.Fatal(err)
	}
	counts := countTableRows(t, db, tables)
	for _, table := range tables {
		if counts[table] == 0 {
			continue
		}
		ddl := definitions[table]
		key, known := keysByDDL[ddl]
		if !known {
			key = rightsList(t, db, `SELECT name FROM pragma_table_info(?) WHERE pk>0 ORDER BY pk`, table)
			keysByDDL[ddl] = key
		}
		order := strings.Join(key, ",")
		if len(key) == 0 {
			order = "rowid"
		}
		func() {
			rows, err := db.Query(`SELECT ` + order + `,* FROM "` + table + `"`)
			if err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			defer rows.Close()
			columns, err := rows.Columns()
			if err != nil {
				t.Fatal(err)
			}
			keys := max(len(key), 1)
			values, targets := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			n := 0
			for rows.Next() {
				n++
				if err := rows.Scan(targets...); err != nil {
					t.Fatal(err)
				}
				out[fmt.Sprintf("%s %v", table, values[:keys])] = fmt.Sprintf("%#v", values[keys:])
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if n != counts[table] {
				t.Fatalf("%s: read %d rows, counted %d", table, n, counts[table])
			}
		}()
	}
	return out
}

// A count alone cannot show whether a restore edited an unrelated row.
// Reuse the key cache across each change, as the restore cases do.
func TestRestoreRowSnapshotsTrackChanges(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	keys := rowKeys{}
	rightsExec(t, db, `CREATE TABLE agents (id TEXT PRIMARY KEY, name TEXT)`)
	empty := keys.everyRow(t, db)
	rightsExec(t, db, `INSERT INTO agents VALUES ('a_bob','Bob')`)
	before := keys.everyRow(t, db)
	rightsExec(t, db, `UPDATE agents SET name='Rob' WHERE id='a_bob'`)
	after := keys.everyRow(t, db)
	const row = "agents [a_bob]"
	if len(empty) != 0 || before[row] == "" || after[row] == "" || before[row] == after[row] {
		t.Fatal("a new row or a change to an existing row was missed")
	}
	rightsExec(t, db, `DELETE FROM agents`)
	if !maps.Equal(keys.everyRow(t, db), empty) {
		t.Fatal("a removed row remained in the snapshot")
	}
}

// bedrockBindings gives the crew of a_dan a sign-in, which the agent has from it.
func bedrockBindings() []string {
	return []string{
		`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,provider,type) VALUES('bedrock','ws_e2e_1','BEDROCK','x','u_admin','AWS_BEDROCK','PROVIDER_LOGIN')`,
		`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot,bedrock_model) VALUES('bind-crew','ws_e2e_1','bedrock','CREW','c_beta','AWS_BEARER_TOKEN_BEDROCK','model')`,
		`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot,inherited_from_binding_id) VALUES('bind-agent','ws_e2e_1','bedrock','AGENT','a_dan','AWS_BEARER_TOKEN_BEDROCK','bind-crew')`,
	}
}

// The binding of a crew is compared also when an agent that has it from there is
// in the trash: a change of it stops the restore, and both stay as they are.
func TestRestoreComparesTheBindingAnAgentInTheTrashFollows(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`)
	rightsExec(t, db, bedrockBindings()...)
	created := memberBackup(t, db, ws)
	rightsExec(t, db, `UPDATE credential_bindings SET bedrock_model='another' WHERE id='bind-crew'`, `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id='a_dan'`)
	for _, dry := range []bool{true, false} {
		if _, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, DryRun: dry}); !errors.Is(err, backup.ErrCredentialRelationshipConflict) {
			t.Errorf("dry run %t: %v", dry, err)
		}
	}
	if n := memberRows(t, db, `SELECT count(*) FROM credential_bindings WHERE (id='bind-crew' AND bedrock_model='another') OR (id='bind-agent' AND inherited_from_binding_id='bind-crew')`); n != 2 {
		t.Errorf("%d of the two bindings are as they were", n)
	}
}

// What was thrown away here can have newer things hanging on it, which no
// backup has. A restore never takes one of them, and it does not leave them
// without what they hang on: such a thing stays in the trash and is named.
func TestRestoreLeavesNothingBehindInTheTrash(t *testing.T) {
	const (
		trashAgent = `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id=`
		freeSlug   = `UPDATE agents SET slug=slug||'_deleted_'||id WHERE id=`
		newChat    = `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_new',%s,'ws_e2e_1','u_admin','Since the backup','ACTIVE')`
	)
	chatOf := func(agent string) string { return fmt.Sprintf(newChat, agent) }
	versionOf := func(slug string) string {
		return `INSERT INTO memory_versions(id,workspace_id,path,tier,sha256,bytes,payload_ref) VALUES('version-` + slug + `','ws_e2e_1','agent:` + slug + `/AGENT.md','persona','` + strings.Repeat("a", 64) + `',1,'persona')`
	}
	const takeKey = `DELETE FROM agent_credentials`
	withKey := []string{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('key','ws_e2e_1','KEY','x','u_admin')`,
		`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('use','a_dan','key','KEY')`}
	withoutKey := map[string]int{`SELECT count(*) FROM agent_credentials`: 0, `SELECT count(*) FROM chats WHERE id='ch_alice_1'`: 1}
	bedrock := bedrockBindings()
	cases := map[string]struct {
		before []string
		since  []string
		stays  map[string]string // what stays in the trash: its row, its name
		back   []string          // what returns
		counts map[string]int    // afterwards
		silent []string          // names nobody mentions
	}{
		"an agent with a newer chat": {
			since: []string{chatOf(`'a_bob'`), trashAgent + `'a_bob'`},
			stays: map[string]string{"agents [a_bob]": "Bob"},
		},
		"an agent whose address another one has": {
			since: []string{trashAgent + `'a_dan'`, freeSlug + `'a_dan'`, `DELETE FROM agent_slug_reservations WHERE agent_id='a_dan'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Another Dan','dan','IDLE')`},
			stays: map[string]string{"agents [a_dan]": "Dan"},
		},
		"an agent with chats whose address another one has": {
			since: []string{trashAgent + `'a_alice'`, freeSlug + `'a_alice'`, `DELETE FROM agent_slug_reservations WHERE agent_id='a_alice'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_alpha','ws_e2e_1','Another Alice','alice','IDLE')`},
			stays: map[string]string{"agents [a_alice]": "Alice"},
		},
		"a lead whose crew has another lead": {
			before: []string{`UPDATE agents SET agent_role='LEAD' WHERE id='a_dan'`},
			since: []string{trashAgent + `'a_dan'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status,agent_role) VALUES('a_new','c_beta','ws_e2e_1','New lead','new-lead','IDLE','LEAD')`},
			stays: map[string]string{"agents [a_dan]": "Dan"},
		},
		"a bare agent with a newer chat whose address another one has": {
			since: []string{chatOf(`'a_dan'`), trashAgent + `'a_dan'`, freeSlug + `'a_dan'`, `DELETE FROM agent_slug_reservations WHERE agent_id='a_dan'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Another Dan','dan','IDLE')`},
			stays: map[string]string{"agents [a_dan]": "Dan"},
		},
		"a bare lead with a newer chat whose crew has another lead": {
			before: []string{`UPDATE agents SET agent_role='LEAD' WHERE id='a_dan'`},
			since: []string{chatOf(`'a_dan'`), trashAgent + `'a_dan'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status,agent_role) VALUES('a_new','c_beta','ws_e2e_1','New lead','new-lead','IDLE','LEAD')`},
			stays: map[string]string{"agents [a_dan]": "Dan"},
		},
		"a crew with a newer agent": {
			since: []string{`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Later','later','IDLE')`,
				chatOf(`'a_new'`), `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`,
				`UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`},
			stays: map[string]string{"crews [c_beta]": "Beta Crew"},
		},
		"a chat of the backup that was renamed since": {
			since: []string{`UPDATE chats SET title='Renamed since' WHERE id='ch_alice_1'`, trashAgent + `'a_alice'`},
			stays: map[string]string{"agents [a_alice]": "Alice"},
		},
		"an agent that an issue is delegated to since": {
			before: []string{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title) VALUES('issue','ws_e2e_1','c_beta','a_carol','trace','Issue')`},
			since:  []string{`UPDATE missions SET delegate_agent_id='a_dan' WHERE id='issue'`, trashAgent + `'a_dan'`},
			stays:  map[string]string{"agents [a_dan]": "Dan"},
		},
		"a routine with a newer run": {
			before: []string{`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('routine','ws_e2e_1','routine','Routine','{"dsl_version":"1.0","name":"routine","steps":[]}','h')`},
			since: []string{`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at) VALUES('run-new','ws_e2e_1','routine','routine','completed','2026-03-01T00:00:00Z')`,
				`UPDATE pipelines SET deleted_at='2026-03-02T00:00:00Z' WHERE id='routine'`},
			stays: map[string]string{"pipelines [routine]": "Routine"},
		},
		"a conversation with a newer message": {
			before: []string{`INSERT INTO workspace_conversations(id,workspace_id,kind,title,created_at,updated_at,visibility) VALUES('room','ws_e2e_1','channel','Room','2026-01-01','2026-01-01','public')`},
			since: []string{`INSERT INTO workspace_conversation_messages(id,conversation_id,sequence,author_user_id,client_id,content,created_at) VALUES('message-new','room',1,'u_admin','client','Since the backup','2026-03-01')`,
				`UPDATE workspace_conversations SET deleted_at='2026-03-02' WHERE id='room'`},
			stays: map[string]string{"workspace_conversations [room]": "Room"},
		},
		"a crew that owns an artifact": {
			before: []string{`INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES('page','ws_e2e_1','page','Page','c_beta','{}')`},
			since:  []string{`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`},
			stays:  map[string]string{"crews [c_beta]": "Beta Crew"},
		},
		"an agent that nobody used": {
			since: []string{trashAgent + `'a_dan'`},
			back:  []string{"agents [a_dan]"},
		},
		"an unused agent next to one with a newer chat": {
			since: []string{chatOf(`'a_bob'`), trashAgent + `'a_bob'`, trashAgent + `'a_dan'`},
			stays: map[string]string{"agents [a_bob]": "Bob"},
			back:  []string{"agents [a_dan]"},
		},
		"an unused agent with a skill": {since: []string{trashAgent + `'a_carol'`}, back: []string{"agents [a_carol]"},
			counts: map[string]int{`SELECT count(*) FROM agent_skills WHERE id='as_4' AND agent_id='a_carol'`: 1}},
		"an unused agent whose skill was taken away since": {since: []string{`DELETE FROM agent_skills WHERE id='as_4'`, trashAgent + `'a_carol'`}, back: []string{"agents [a_carol]"},
			counts: map[string]int{`SELECT count(*) FROM agent_skills WHERE agent_id='a_carol'`: 0}},
		"an unused agent whose skill was changed since": {since: []string{`UPDATE agent_skills SET enabled=0 WHERE id='as_4'`, trashAgent + `'a_carol'`},
			stays: map[string]string{"agents [a_carol]": "Carol"}},
		"an unused agent somebody answers for today": {
			since: []string{`UPDATE agents SET created_by_user_id='u_admin' WHERE id='a_dan'`,
				`INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_by_user_id,set_at,ended_by_user_id,ended_at) VALUES
					('o1','ws_e2e_1','a_dan','u_admin','u_admin','2026-01-01T00:00:00Z','u_admin','2026-02-01T00:00:00Z'),
					('o2','ws_e2e_1','a_dan',NULL,NULL,'2026-02-01T00:00:00Z',NULL,NULL)`, trashAgent + `'a_dan'`},
			stays:  map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM agents WHERE id='a_dan' AND created_by_user_id='u_admin'`: 1, `SELECT count(*) FROM agent_approval_owners`: 2}},
		"an unused agent with today's creator": {
			since:  []string{`UPDATE agents SET created_by_user_id='u_admin' WHERE id='a_dan'`, trashAgent + `'a_dan'`},
			back:   []string{"agents [a_dan]"},
			counts: map[string]int{`SELECT count(*) FROM agents WHERE id='a_dan' AND created_by_user_id='u_admin'`: 1}},
		"an unused agent whose creator was erased since": {
			before: []string{`UPDATE agents SET created_by_user_id='u_admin' WHERE id='a_dan'`,
				`INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_by_user_id,set_at) VALUES('o1','ws_e2e_1','a_dan','u_admin','u_admin','2026-01-01T00:00:00Z')`},
			since:  []string{`UPDATE agents SET created_by_user_id=NULL WHERE id='a_dan'`, `DELETE FROM agent_approval_owners`, trashAgent + `'a_dan'`},
			back:   []string{"agents [a_dan]"},
			counts: map[string]int{`SELECT count(*) FROM agents WHERE id='a_dan' AND created_by_user_id IS NULL`: 1, `SELECT count(*) FROM agent_approval_owners`: 0}},
		"a crew that nobody used": {
			since: []string{`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`},
			back:  []string{"crews [c_beta]", "agents [a_carol]", "agents [a_dan]"}},
		"an unused agent that moved to another crew since": {
			since: []string{`UPDATE agents SET crew_id='c_alpha' WHERE id='a_dan'`, trashAgent + `'a_dan'`}, stays: map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM agent_slug_reservations WHERE agent_id='a_dan' AND crew_id='c_alpha'`: 1}},
		"an unused agent that was renamed since": {
			since: []string{`UPDATE agents SET slug='dan2' WHERE id='a_dan'`, trashAgent + `'a_dan'`}, stays: map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM agent_slug_reservations WHERE agent_id='a_dan'`: 2}},
		"an unused agent that was renamed before the backup": {
			before: []string{`UPDATE agents SET slug='dan2' WHERE id='a_dan'`}, since: []string{trashAgent + `'a_dan'`}, stays: map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM agent_slug_reservations WHERE agent_id='a_dan'`: 2}},
		"an agent whose name is reserved for another one in the trash": {
			since: []string{trashAgent + `'a_dan'`, freeSlug + `'a_dan'`, `DELETE FROM agent_slug_reservations WHERE agent_id='a_dan'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Another Dan','dan','IDLE')`,
				trashAgent + `'a_new'`, freeSlug + `'a_new'`},
			stays: map[string]string{"agents [a_dan]": "Dan"}},
		"a tool server with a tool that was allowed since": {
			before: []string{`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name) VALUES('server','ws_e2e_1','server','Server')`},
			since: []string{`INSERT INTO mcp_tool_bindings(id,mcp_server_id,mcp_server_scope,tool_name) VALUES('tool-new','server','workspace','search')`,
				`UPDATE workspace_mcp_servers SET deleted_at='2026-03-02T00:00:00Z' WHERE id='server'`},
			stays: map[string]string{"workspace_mcp_servers [server]": "server"}},
		"an agent that was in the trash when the backup was made": {
			before: []string{chatOf(`'a_dan'`), trashAgent + `'a_dan'`}, silent: []string{"Dan"}},
		"parts of an agent that was in the trash when the backup was made": {
			before: []string{chatOf(`'a_dan'`), trashAgent + `'a_dan'`}, since: []string{`DELETE FROM chats WHERE id='ch_new'`}, silent: []string{"Dan"},
			counts: map[string]int{`SELECT count(*) FROM chats WHERE id='ch_new'`: 0}},
		"memory of an agent that was renamed before the backup": {
			before: []string{`UPDATE agents SET slug='dan2' WHERE id='a_dan'`, versionOf("dan"), versionOf("dan2"), versionOf("carol"), versionOf("nobody")},
			since:  []string{`DELETE FROM memory_versions`, trashAgent + `'a_dan'`},
			stays:  map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM memory_versions WHERE id IN ('version-dan','version-dan2')`: 0, `SELECT count(*) FROM memory_versions`: 2}},
		"memory under a name that two agents had": {
			before: []string{`UPDATE agents SET slug='dan2' WHERE id='a_dan'`, `UPDATE agents SET crew_id='c_alpha',slug='dan' WHERE id='a_carol'`, versionOf("dan"), versionOf("dan2")},
			since:  []string{`DELETE FROM memory_versions`, trashAgent + `'a_dan'`},
			stays:  map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM memory_versions`: 0}},
		"what belonged to a crew that stays": {
			before: []string{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title) VALUES('issue','ws_e2e_1','c_beta','a_carol','trace','Issue')`,
				`INSERT INTO mission_tasks(id,mission_id,title) VALUES('task','issue','Task')`,
				`INSERT INTO memory_versions(id,workspace_id,path,tier,sha256,bytes,payload_ref) VALUES('memory','ws_e2e_1','agent:carol/AGENT.md','persona','` + strings.Repeat("a", 64) + `',1,'persona')`},
			since: []string{`DELETE FROM mission_tasks`, `DELETE FROM missions`, `DELETE FROM memory_versions`, chatOf(`'a_carol'`),
				`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`},
			stays:  map[string]string{"crews [c_beta]": "Beta Crew", "agents [a_carol]": "Carol", "agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM missions`: 0, `SELECT count(*) FROM mission_tasks`: 0, `SELECT count(*) FROM memory_versions`: 0}},
		"work of another crew that names an agent that stays": {
			before: []string{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,delegate_agent_id,trace_id,title) VALUES('issue','ws_e2e_1','c_alpha','a_carol','a_carol','trace','Issue')`},
			since:  []string{`DELETE FROM missions`, chatOf(`'a_carol'`), trashAgent + `'a_carol'`},
			stays:  map[string]string{"agents [a_carol]": "Carol"},
			counts: map[string]int{`SELECT count(*) FROM missions WHERE lead_agent_id='a_carol' AND delegate_agent_id='a_carol'`: 1}},
		"a chat that was deleted since, of an agent that stays": {
			since:  []string{`DELETE FROM chats`, chatOf(`'a_alice'`), trashAgent + `'a_alice'`},
			stays:  map[string]string{"agents [a_alice]": "Alice"},
			counts: map[string]int{`SELECT count(*) FROM chats WHERE id='ch_alice_1'`: 0, `SELECT count(*) FROM chats`: 1}},
		"the task of a chat that is not here any more": {
			before: []string{`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task) VALUES('task','ws_e2e_1','ch_alice_1','a_alice','a_bob','Task')`,
				`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('origin','ws_e2e_1','run','ch_alice_1','message','{}','2026-01-01T00:00:00Z')`},
			since:  []string{`DELETE FROM execution_origins`, `DELETE FROM assignments`, `DELETE FROM chats`, chatOf(`'a_alice'`), trashAgent + `'a_alice'`},
			stays:  map[string]string{"agents [a_alice]": "Alice"},
			counts: map[string]int{`SELECT count(*) FROM chats WHERE id='ch_alice_1'`: 0, `SELECT count(*) FROM assignments`: 0, `SELECT count(*) FROM execution_origins`: 1}},
		"an agent that moved out of a crew that stays": {
			before: []string{`INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_dan','a_dan','ws_e2e_1','u_admin','Dan','ACTIVE')`},
			since: []string{`DELETE FROM chats WHERE id='ch_dan'`, `UPDATE agents SET crew_id='c_alpha' WHERE id='a_dan'`, chatOf(`'a_carol'`),
				trashAgent + `'a_carol'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`},
			stays:  map[string]string{"crews [c_beta]": "Beta Crew", "agents [a_carol]": "Carol"},
			counts: map[string]int{`SELECT count(*) FROM chats WHERE id='ch_dan'`: 1, `SELECT count(*) FROM agents WHERE id='a_dan' AND crew_id='c_alpha' AND deleted_at IS NULL`: 1}},
		"an unused agent whose credential was taken away since": {before: withKey, since: []string{takeKey, trashAgent + `'a_dan'`, `DELETE FROM chats WHERE id='ch_alice_1'`},
			stays: map[string]string{"agents [a_dan]": "Dan (a_dan): its access to a credential is different today"}, counts: withoutKey},
		"an unused agent whose credential was taken away since, with a record of it": {before: withKey,
			since: []string{takeKey, `INSERT INTO credential_audit(id,credential_id,event_type,agent_id,workspace_id) VALUES('record','key','REVOKE','a_dan','ws_e2e_1')`, trashAgent + `'a_dan'`, `DELETE FROM chats WHERE id='ch_alice_1'`},
			stays: map[string]string{"agents [a_dan]": "Dan"}, counts: withoutKey},
		"an agent with a newer chat whose credential was taken away since": {before: withKey, since: []string{takeKey, chatOf(`'a_dan'`), trashAgent + `'a_dan'`, `DELETE FROM chats WHERE id='ch_alice_1'`},
			stays: map[string]string{"agents [a_dan]": "Dan"}, counts: withoutKey},
		"an unused agent whose access ends otherwise": {before: withKey, since: []string{`UPDATE agent_credentials SET expires_at='2030-01-01T00:00:00Z'`, trashAgent + `'a_dan'`},
			stays: map[string]string{"agents [a_dan]": "Dan"}, counts: map[string]int{`SELECT count(*) FROM agent_credentials WHERE expires_at='2030-01-01T00:00:00Z'`: 1}},
		"an unused agent whose binding no longer follows the one of its crew": {
			before: bedrock, since: []string{`UPDATE credential_bindings SET inherited_from_binding_id=NULL WHERE id='bind-agent'`, trashAgent + `'a_dan'`},
			stays: map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM credential_bindings WHERE id='bind-crew' AND bedrock_model='model'`: 1,
				`SELECT count(*) FROM credential_bindings WHERE id='bind-agent' AND inherited_from_binding_id IS NULL`: 1, `SELECT count(*) FROM credential_bindings`: 2}},
		"an unused agent whose binding was taken away since": {
			before: []string{withKey[0], `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot) VALUES('bind','ws_e2e_1','key','AGENT','a_dan','KEY')`},
			since:  []string{`DELETE FROM credential_bindings`, trashAgent + `'a_dan'`, `DELETE FROM chats WHERE id='ch_alice_1'`},
			stays:  map[string]string{"agents [a_dan]": "Dan"},
			counts: map[string]int{`SELECT count(*) FROM credential_bindings`: 0, `SELECT count(*) FROM chats WHERE id='ch_alice_1'`: 1}},
		"an agent that is not here and whose address another one has": {
			since: []string{`DELETE FROM agents WHERE id='a_carol'`,
				`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Another Carol','carol','IDLE')`},
			stays:  map[string]string{"agents [a_carol]": "Carol"},
			counts: map[string]int{`SELECT count(*) FROM agents WHERE id='a_carol'`: 0, `SELECT count(*) FROM agent_skills WHERE agent_id='a_carol'`: 0}},
	}
	source := openMigratedDB(t)
	ws := seedWorkspace(t, source)
	rightsExec(t, source, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`)
	base := backup.NewRestoreFixture(t, source, "")
	// Only identical pre-backup statements can share a bundle. Keep the
	// matching database too, including any timestamps assigned by SQLite.
	uses := map[string]int{}
	for _, c := range cases {
		uses[strings.Join(c.before, "\x00")]++
	}
	var reading, restoring time.Duration
	keys := rowKeys{}
	shared := map[string]backup.RestoreFixture{}
	for name, c := range cases {
		key := strings.Join(c.before, "\x00")
		fixture := base
		if cached, ok := shared[key]; ok {
			fixture = cached
		} else if uses[key] > 1 {
			db, _, release := base.Copy(t)
			rightsExec(t, db, c.before...)
			fixture = backup.NewRestoreFixture(t, db, memberBackup(t, db, ws).Path)
			release()
			shared[key] = fixture
		}
		t.Run(name, func(t *testing.T) {
			db, path, release := fixture.Copy(t)
			defer release()
			if uses[key] == 1 {
				rightsExec(t, db, c.before...)
				path = memberBackup(t, db, ws).Path
			}
			rightsExec(t, db, c.since...)
			snapshot := func() map[string]string {
				start := time.Now()
				rows := keys.everyRow(t, db)
				reading += time.Since(start)
				return rows
			}
			restore := func(dry bool) (*backup.RestoreResult, error) {
				start := time.Now()
				defer func() { restoring += time.Since(start) }()
				return backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, DryRun: dry})
			}
			// The restore adds the account that runs it, which is no part of this.
			dry, dryErr := restore(true)
			before := snapshot()
			var listed []backup.RestoreChange
			for i, round := range []string{"restore", "second restore"} {
				result, err := restore(false)
				after := snapshot()
				if err != nil {
					t.Errorf("%s: %v", round, err)
				}
				if i == 0 {
					if (err == nil) != (dryErr == nil) {
						t.Errorf("the dry run said %v, the restore %v", dryErr, err)
					}
					if err == nil && dryErr == nil && !reflect.DeepEqual(dry.Changes, result.Changes) {
						t.Errorf("the dry run listed\n%+v\nthe restore\n%+v", dry.Changes, result.Changes)
					}
				}
				if result != nil {
					listed = result.Changes
				}
				returned := map[string]bool{}
				for _, row := range c.back {
					returned[row] = true
				}
				for _, row := range slices.Sorted(maps.Keys(before)) {
					now, here := after[row]
					switch {
					case !here && slices.ContainsFunc(c.back, func(thing string) bool {
						return row == map[string]string{
							"agents [a_dan]": "agent_slug_reservations [c_beta dan]", "agents [a_carol]": "agent_slug_reservations [c_beta carol]"}[thing]
					}):
						// The agent has its address itself again.
					case !here:
						t.Errorf("%s: %s is gone", round, row)
					case now != before[row] && !returned[row] && keepsContent(row):
						t.Errorf("%s: %s changed from\n%s\nto\n%s", round, row, before[row], now)
					}
				}
				for row, called := range c.stays {
					if !slices.ContainsFunc(listed, func(change backup.RestoreChange) bool {
						return change.State == backup.RestoredNot && slices.ContainsFunc(change.Names, func(name string) bool { return strings.Contains(name, called) })
					}) {
						t.Errorf("%s: nobody says that %s (%s) stays in the trash: %+v", round, row, called, listed)
					}
				}
			}
			for query, want := range c.counts {
				if got := memberRows(t, db, query); got != want {
					t.Errorf("%s: %d, want %d", query, got, want)
				}
			}
			for _, change := range listed {
				for _, name := range c.silent {
					if change.State == backup.RestoredNot && slices.ContainsFunc(change.Names, func(said string) bool { return strings.Contains(said, name) }) {
						t.Errorf("%s is mentioned: %+v", name, change)
					}
				}
			}
			if result := backup.ClassifyRestore(dry, nil); len(c.stays) > 0 && result != backup.RestoreResultPartial {
				t.Errorf("the result is %s", result)
			}
			for _, row := range c.back {
				table, id, _ := strings.Cut(strings.TrimSuffix(row, "]"), " [")
				if n := memberRows(t, db, `SELECT count(*) FROM "`+table+`" WHERE id=? AND deleted_at IS NULL`, id); n != 1 {
					t.Errorf("%s did not return", row)
				}
			}
		})
	}
	t.Logf("Restore calls including dry runs took %v, full row snapshots took %v", restoring, reading)
}

// A new trigger that deletes rows has to be looked at here: a thing in the trash
// that loses a row this way must stay there.
func TestWhatGoesWithARowByATriggerIsKnown(t *testing.T) {
	db := openMigratedDB(t)
	clear, opaque, err := backup.TrashTriggers(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"access_attempts > access_attempts.parent_id", "access_attempts > access_context.attempt_id", "chats > assignments.chat_id",
		"crew_mcp_servers > mcp_tool_bindings.mcp_server_id", "pages > artifact_storage_pages.page_id", "pending_runs > run_trigger_authors.run_ref",
		"pipeline_runs > run_trigger_authors.run_ref", "workspace_mcp_servers > mcp_tool_bindings.mcp_server_id"}; !slices.Equal(clear, want) {
		t.Errorf("triggers\n%q\nwant\n%q", clear, want)
	}
	if want := []string{"access_grants", "artifact_data_documents", "artifact_entry_approved_photos", "artifact_entry_photos", "artifact_entry_proposals", "project_files"}; !slices.Equal(opaque, want) {
		t.Errorf("not clear\n%q\nwant\n%q", opaque, want)
	}
	// Those that only change rows take access away or count a revision up. A new
	// one must not touch what somebody would miss.
	if got, want := rightsList(t, db, `SELECT tbl_name||' '||name FROM sqlite_master WHERE type='trigger' AND sql LIKE '%DELETE ON%'
		AND tbl_name IN ('agents','crews','pipelines','workspace_conversations','workspace_mcp_servers','crew_mcp_servers','provider_login_pools','pages') ORDER BY 1`), []string{
		"agents access_agent_delete", "agents access_crew_agent_delete", "agents mooring_relevant_agent_delete", "crew_mcp_servers trg_mcp_tool_bindings_cascade_on_crew_server_delete",
		"crews mooring_epoch_crews_delete", "crews mooring_relevant_crew_delete", "crews service_backup_fence_crew_delete", "pages mooring_epoch_pages_delete",
		"pages mooring_relevant_page_delete", "pages pages_storage_scope_delete", "pages restricted_workflow_page_delete", "pipelines access_routine_delete",
		"pipelines restricted_workflow_recipe_delete", "workspace_mcp_servers trg_mcp_tool_bindings_cascade_on_ws_server_delete"}; !slices.Equal(got, want) {
		t.Errorf("triggers\n%q\nwant\n%q", got, want)
	}
}

// --files-only writes no rows, but the folders of an agent in the trash stay
// as they are too, and the agent is named.
func TestRestoreOfFilesNamesAnAgentInTheTrash(t *testing.T) {
	db := openMigratedDB(t)
	seedWorkspace(t, db)
	dump := &backup.DBDump{Tables: map[string][]map[string]any{"crews": {{"id": "c_alpha", "slug": "alpha"}, {"id": "c_beta", "slug": "beta"}},
		"agent_slug_reservations": {{"crew_id": "c_beta", "slug": "dan-before", "agent_id": "a_dan"}, {"crew_id": "c_alpha", "slug": "dan-moved", "agent_id": "a_dan"}, {"crew_id": "c_beta", "slug": "carol-before", "agent_id": "a_carol"}}, "agents": {
			{"id": "a_alice", "crew_id": "c_alpha", "slug": "alice", "name": "Alice"}, {"id": "a_dan", "crew_id": "c_beta", "slug": "dan", "name": "Dan"},
			{"id": "a_gone", "crew_id": "c_beta", "slug": "carol", "name": "Gone"}, {"id": "a_missing", "crew_id": "c_beta", "slug": "missing", "name": "Missing"}}}}
	rightsExec(t, db, `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id='a_dan'`)
	// Alice keeps her own old address. A reservation in another crew does
	// not affect the missing agent in beta.
	rightsExec(t, db, `UPDATE agents SET slug='alice-now' WHERE id='a_alice'`,
		`INSERT INTO agent_slug_reservations(crew_id,slug,workspace_id,agent_id,reason) VALUES('c_alpha','missing','ws_e2e_1','a_alice','renamed')`)
	changes, skips, err := backup.FilesOfTrashedAgents(t.Context(), db, dump)
	if err != nil || len(changes) != 1 || !slices.Equal(changes[0].Names, []string{"Dan (a_dan): it is in the trash here", "Gone (a_gone): another one has its name now: a_carol"}) {
		t.Errorf("listed %+v, %v", changes, err)
	}
	for name, want := range map[string]bool{"beta agents/dan/file.txt": true, "beta agents/dan/.memory/daily/today.md": true, "beta runs/dan/x": true, "beta agents/dan-before/x": true,
		"beta agents/carol/x": true, "beta agents/carol-before/x": false, "beta agents/nobody/x": true, "beta shared/x": false, "alpha agents/dan-moved/x": true, "alpha agents/dan/x": true,
		"alpha agents/alice/x": false, "beta agents/missing/x": false} {
		crew, file, _ := strings.Cut(name, " ")
		if skips(crew, "crew-memory", file, false) != want {
			t.Errorf("%s is left out: %t", name, !want)
		}
	}
}

// A folder needs its crew. When it is gone here and the crew stays in the
// trash, nothing is restored, and the dry run says so too.
func TestRestoreStopsWhenAPartCannotBeLeftOut(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`,
		`INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('folder','ws_e2e_1','folder','Plans','c_beta','2026-01-01','2026-01-01')`)
	created := memberBackup(t, db, ws)
	rightsExec(t, db, `DELETE FROM page_folders`,
		`INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_new','a_dan','ws_e2e_1','u_admin','Since the backup','ACTIVE')`,
		`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`)
	before := everyRow(t, db)
	for _, dry := range []bool{true, false} {
		_, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "folder Plans (folder)") || !strings.Contains(err.Error(), "crew Beta Crew (c_beta)") {
			t.Errorf("dry run %t: %v", dry, err)
		}
		if after := everyRow(t, db); !maps.Equal(before, after) {
			t.Errorf("dry run %t changed the database", dry)
		}
	}
}

func TestRestoreLeavesOutTheMessagesOfAnAgentInTheTrash(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`,
		`UPDATE chats SET message_count=1`, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status,message_count) VALUES('ch_bob','a_bob','ws_e2e_1','u_admin','Bob','ACTIVE',1)`)
	root := t.TempDir()
	store := conversation.NewStore(root, slog.New(slog.DiscardHandler))
	for _, chat := range []string{"ch_alice_1", "ch_bob"} {
		if err := store.Append(t.Context(), chat, conversation.Message{ID: "m-" + chat, Role: conversation.RoleUser, Content: "Hello"}); err != nil {
			t.Fatal(err)
		}
	}
	store.Close()
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: memberRemovalActor,
		Passphrase: memberRemovalPassphrase, ConversationRoot: root, LockTranscripts: store.LockTranscripts})
	if err != nil {
		t.Fatal(err)
	}
	rightsExec(t, db, `DELETE FROM chats`, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_new','a_alice','ws_e2e_1','u_admin','Since the backup','ACTIVE')`,
		`UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id='a_alice'`)
	target := t.TempDir()
	for _, dry := range []bool{true, false, false} {
		if _, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, ConversationRoot: target, DryRun: dry}); err != nil {
			t.Fatalf("dry run %t: %v", dry, err)
		}
	}
	for chat, want := range map[string]bool{"ch_alice_1": false, "ch_bob": true} {
		if _, err := os.Stat(filepath.Join(target, "conversations", chat+".jsonl")); (err == nil) != want {
			t.Errorf("messages of %s: %v, want them here: %t", chat, err, want)
		}
	}
}

// agentFolders is a crew whose containers hold folders of Dan, Carol and nobody
// known. It remembers what a restore writes, by container.
type agentFolders struct {
	recordingOps
	landed []string
}

func (o *agentFolders) CopyFrom(ctx context.Context, id, src string) (io.ReadCloser, error) {
	var names []string
	switch src {
	case backup.ContainerCrewPath:
		names = []string{"crew/agents/dan/.memory/today.md", "crew/agents/dan/file.txt", "crew/agents/carol/.memory/today.md", "crew/agents/nobody/file.txt"}
	case backup.ContainerOutputPath:
		names = []string{"output/dan/report.txt", "output/carol/report.txt", "output/nobody/report.txt", "output/report.txt"}
	default:
		return o.recordingOps.CopyFrom(ctx, id, src)
	}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	// Docker sends the folder itself first.
	if err := tw.WriteHeader(&tar.Header{Name: strings.Trim(src, "/") + "/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1001, Gid: 1001}); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := errors.Join(tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 1, Uid: 1001, Gid: 1001}), second(tw.Write([]byte("x")))); err != nil {
			return nil, err
		}
	}
	return io.NopCloser(&out), tw.Close()
}

func second(_ int, err error) error { return err }

func (o *agentFolders) CopyToPath(_ context.Context, id string, _ backup.ExtractSpec, content io.Reader) error {
	tr := tar.NewReader(content)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		o.landed = append(o.landed, id+" "+h.Name)
	}
}

// The whole way through a restore, and through --files-only after it: files of
// an agent in the trash are not added to its crew, and a crew that stays in the
// trash is not offered to be started.
func TestRestoreAddsNoFilesOfWhatStaysInTheTrash(t *testing.T) {
	const chat = `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_new','a_dan','ws_e2e_1','u_admin','Chat','ACTIVE')`
	const trashDan, trashCrew = `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id='a_dan'`, `UPDATE crews SET deleted_at='2026-03-02T00:00:00Z' WHERE id='c_beta'`
	container := func(id, _ string) string { return id }
	// The folder contents depend on who was in the trash at backup time.
	type fileFixture struct {
		backup.RestoreFixture
		workspace string
	}
	fixtures := map[string]fileFixture{}
	for name, c := range map[string]struct {
		before, since []string
		named, crew   bool
	}{
		"an agent that is used today":             {nil, []string{chat, trashDan}, true, true},
		"an agent in the trash before the backup": {[]string{trashDan}, nil, false, true},
		"an absent agent whose name another agent reserved": {nil, []string{
			`DELETE FROM agents WHERE id='a_dan'`,
			`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_new','c_beta','ws_e2e_1','Other','dan','IDLE')`,
			`UPDATE agents SET slug='other' WHERE id='a_new'`,
		}, true, true},
		"a crew": {nil, []string{chat, `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE crew_id='c_beta'`, trashCrew}, true, false},
		"a crew whose name another one has": {nil, []string{`DELETE FROM agents WHERE crew_id='c_beta'`, `DELETE FROM crews WHERE id='c_beta'`,
			`INSERT INTO crews(id,workspace_id,name,slug) VALUES('c_new','ws_e2e_1','New Beta','beta')`}, false, false},
	} {
		key := strings.Join(c.before, "\x00")
		fixture, ok := fixtures[key]
		if !ok {
			source := openMigratedDB(t)
			ws := seedWorkspace(t, source)
			rightsExec(t, source, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER')`)
			rightsExec(t, source, c.before...)
			created, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: memberRemovalActor,
				Passphrase: memberRemovalPassphrase, CrewContainerName: container, DockerOps: &agentFolders{}})
			if err != nil {
				t.Fatal(err)
			}
			fixture = fileFixture{backup.NewRestoreFixture(t, source, created.Path), ws}
			fixtures[key] = fixture
		}
		t.Run(name, func(t *testing.T) {
			db, path, release := fixture.Copy(t)
			defer release()
			rightsExec(t, db, c.since...)
			for _, files := range []bool{false, true} {
				for _, dry := range []bool{true, false} {
					ops := &agentFolders{}
					opts := backup.RestoreOptions{Path: path, Passphrase: memberRemovalPassphrase, Actor: memberRemovalActor, DryRun: dry, DockerOps: ops, ContainerFor: container}
					if files {
						opts.FilesOnly, opts.ResumeWorkspaceID = true, fixture.workspace
					}
					result, err := backup.RestoreConfirmed(t.Context(), db, opts)
					if err != nil {
						t.Fatalf("files only %t, dry run %t: %v", files, dry, err)
					}
					var said string
					for _, change := range result.Changes {
						said += strings.Join(change.Names, "\n") + "\n"
					}
					if strings.Contains(said, "Dan (a_dan)") != c.named {
						t.Errorf("files only %t, dry run %t: Dan is named: %t\n%s", files, dry, !c.named, said)
					}
					if c.crew && !strings.Contains(said, "beta: output/nobody") {
						t.Errorf("files only %t, dry run %t: nobody's folder is not named\n%s", files, dry, said)
					}
					if slices.Contains(result.DroppedCrewFilesystems, "beta") && (!files || !c.crew) {
						t.Errorf("files only %t, dry run %t: the crew is offered to be started: %q", files, dry, result.DroppedCrewFilesystems)
					}
					if c.crew {
						i := slices.IndexFunc(result.CrewFiles, func(f backup.CrewFiles) bool { return f.Crew == "beta" })
						if i < 0 {
							t.Fatalf("files only %t, dry run %t: missing plan for beta", files, dry)
						}
						plan := result.CrewFiles[i]
						if plan.Memory != 1 || len(plan.MemoryFiles) != 1 || !strings.HasSuffix(plan.MemoryFiles[0], "carol/.memory/today.md") {
							t.Errorf("files only %t, dry run %t: unexpected memory plan %+v", files, dry, plan)
						}
					}
					var beta []string
					for _, landed := range ops.landed {
						if strings.HasPrefix(landed, "c_beta ") {
							beta = append(beta, landed)
						}
					}
					all := strings.Join(beta, "\n")
					if strings.Contains(all, "dan/") || strings.Contains(all, "nobody/") || (dry || !c.crew) && all != "" {
						t.Errorf("files only %t, dry run %t: came back\n%s", files, dry, all)
					}
					if !dry && c.crew && !slices.Contains(beta, "c_beta report.txt") {
						t.Errorf("files only %t: missing shared report in %v", files, beta)
					}
					if !dry && c.crew && (!strings.Contains(all, "carol/.memory/today.md") || !strings.Contains(all, "carol/report.txt")) {
						t.Errorf("files only %t: Carol's files are missing\n%s", files, all)
					}
				}
			}
		})
	}
}

// Between the first look and the write somebody can use what would return, and
// a change nobody foresaw must not get through.
func TestRestoreLooksAtTheTrashAgain(t *testing.T) {
	db := openMigratedDB(t)
	seedWorkspace(t, db)
	rightsExec(t, db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,delegate_agent_id,trace_id,title) VALUES('issue','ws_e2e_1','c_alpha','a_alice','a_bob','trace','Issue')`)
	fixture := backup.NewRestoreFixture(t, db, "")
	const newChat = `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('ch_new','a_dan','ws_e2e_1','u_admin','Meanwhile','ACTIVE')`
	for name, c := range map[string]struct {
		meanwhile, writes string
		again, after      error
	}{
		"nothing happened":        {"", "", nil, nil},
		"somebody used it":        {newChat, "", backup.ErrTrashChanged, nil},
		"a row was lost":          {"", `DELETE FROM chats WHERE id='ch_alice_1'`, nil, backup.ErrTrashLoss},
		"a link was cut":          {"", `UPDATE missions SET delegate_agent_id=NULL WHERE id='issue'`, nil, backup.ErrTrashLoss},
		"an agent did not return": {"", `UPDATE agents SET deleted_at='2026-03-02' WHERE id='a_dan'`, nil, backup.ErrTrashLoss},
		"a skill came otherwise":  {"", `UPDATE agent_skills SET enabled=0 WHERE id='as_4'`, nil, backup.ErrTrashLoss},
	} {
		t.Run(name, func(t *testing.T) {
			// This check runs directly against the private database. It never
			// enters the process-wide backup guard or restore admission.
			t.Parallel()
			db, _, release := fixture.Copy(t)
			defer release()
			dump := &backup.DBDump{Tables: map[string][]map[string]any{
				"agents":       {{"id": "a_dan", "workspace_id": "ws_e2e_1", "crew_id": "c_beta", "slug": "dan", "name": "Dan"}, {"id": "a_carol", "workspace_id": "ws_e2e_1", "crew_id": "c_beta", "slug": "carol", "name": "Carol"}},
				"agent_skills": {wholeRow(t, db, `SELECT * FROM agent_skills WHERE id='as_4'`)},
			}}
			rightsExec(t, db, `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z' WHERE id IN ('a_dan','a_carol')`)
			stillSo, unharmed, stay, err := backup.KeepTodaysTrash(t.Context(), db, dump)
			if err != nil || stay != 0 {
				t.Fatalf("%d stay, %v", stay, err)
			}
			if c.meanwhile != "" {
				rightsExec(t, db, c.meanwhile)
			}
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if err := stillSo(tx); !errors.Is(err, c.again) {
				t.Fatalf("the second look said %v, want %v", err, c.again)
			} else if err != nil {
				return
			}
			// The restore writes both agents anew.
			if _, err := tx.Exec(`UPDATE agents SET deleted_at=NULL WHERE id IN ('a_dan','a_carol')`); err != nil {
				t.Fatal(err)
			}
			if c.writes != "" {
				if _, err := tx.Exec(c.writes); err != nil {
					t.Fatal(err)
				}
			}
			if err := unharmed(tx); !errors.Is(err, c.after) {
				t.Errorf("the check said %v, want %v", err, c.after)
			}
		})
	}
}

func wholeRow(t *testing.T, db *sql.DB, query string) map[string]any {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil || !rows.Next() {
		t.Fatalf("%s: no row, %v", query, err)
	}
	values, targets, out := make([]any, len(columns)), make([]any, len(columns)), map[string]any{}
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		t.Fatal(err)
	}
	for i, column := range columns {
		out[column] = values[i]
	}
	return out
}

// keepsContent: a restore changes no row of these tables that is here.
func keepsContent(row string) bool {
	table, _, _ := strings.Cut(row, " ")
	return slices.Contains([]string{"agents", "crews", "chats", "agent_skills", "missions", "pages", "pipelines", "pipeline_runs",
		"workspace_conversations", "workspace_conversation_messages", "agent_approval_owners", "mcp_tool_bindings", "workspace_mcp_servers"}, table)
}
