package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// workSeed is unfinished work of every kind that an older server would start,
// beside work of the same kinds that has to stay as it is.
const workSeed = `
INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,ended_at) VALUES
	('r-queued','w1','p1','routine','queued','2026-12-01',NULL),('r-running','w1','p1','routine','running','2026-12-01',NULL),
	('r-approval','w1','p1','routine','waiting','2026-12-01',NULL),('r-event','w1','p1','routine','waiting','2026-12-01',NULL),
	('r-time','w1','p1','routine','waiting','2026-12-01',NULL),('r-done','w1','p1','routine','completed','2026-12-01','2026-12-01');
INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,timeout_at) VALUES
	('w-approval','w1','r-approval','s','approval','2026-12-02T00:00:00Z'),('w-event','w1','r-event','s','event','2026-12-02T00:00:00Z');
INSERT INTO pipeline_signal_waits(id,workspace_id,run_id,step_id,event_type,created_at) VALUES('sw','w1','r-event','s','x','2026-12-01');
INSERT INTO inbox_items(id,workspace_id,kind,source_id,title) VALUES('in1','w1','waitpoint','w-approval','Approve'),('in2','w1','message','other','Hello');
INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type) VALUES
	('m-run','w1','c1','a1','t1','Run','IN_PROGRESS','orchestration'),('m-review','w1','c1','a1','t2','Review','REVIEW','issue'),
	('m-human','w1','c1','a1','t3','Human','IN_PROGRESS','issue'),('m-waits','w1','c1','a1','t4','Waits','REVIEW','issue'),('m-todo','w1','c1','a1','t5','Todo','TODO','issue');
UPDATE issue_work SET mode='human' WHERE mission_id='m-human';
INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES
	('x1','m-review',0,0,'reviewing','a1','2026-12-01','2026-12-01'),('x2','m-waits',0,0,'needs_human','a1','2026-12-01','2026-12-01');
INSERT INTO mission_tasks(id,mission_id,title,status) VALUES('t-run','m-run','a','IN_PROGRESS'),('t-ask','m-run','b','AWAITING_APPROVAL'),('t-next','m-run','c','PENDING'),('t-other','m-waits','d','AWAITING_APPROVAL');
INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES
	('as-old','w1','ch1','a1','a1','x','QUEUED','2026-12-01T00:00:00Z'),('as-young','w1','ch1','a1','a1','x','PENDING',strftime('%Y-%m-%dT%H:%M:%fZ','now')),
	('as-held','w1','ch1','a1','a1','x','QUEUED','2026-12-01T00:00:00Z'),('as-done','w1','ch1','a1','a1','x','COMPLETED','2026-12-01T00:00:00Z');
INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,state,eligible_at,created_at,updated_at) VALUES('wi1','w1','assignment','assignment','as-held','queued','2026-12-01','2026-12-01','2026-12-01');
INSERT INTO workspace_conversation_messages(id,conversation_id,sequence,author_user_id,client_id,content,created_at) VALUES('vm1','v1',1,'u1','c','x','2026-12-01');
INSERT INTO workspace_conversation_agent_jobs(id,conversation_id,message_id,agent_id,state,created_at,updated_at) VALUES('j1','v1','vm1','a1','queued','2026-12-01','2026-12-01');
INSERT INTO mission_comments(id,mission_id,author_type,author_id,body) VALUES('mc1','m-todo','user','u1','x');
INSERT INTO issue_mutation_outbox(id,workspace_id,mission_id,comment_id,kind,payload,state,lease_token,lease_expires_at,next_attempt_at,created_at) VALUES
	('om','w1','m-todo','mc1','mention','{}','processing','l','2099-01-01','2026-12-01','2026-12-01'),('oj','w1','m-todo',NULL,'journal','{}','pending',NULL,NULL,'2026-12-01','2026-12-01');
INSERT INTO mission_comment_mentions(id,workspace_id,mission_id,comment_id,agent_id,dispatch_state,state) VALUES('mw','w1','m-todo','mc1','a1','queued','pending'),('mu','w1','m-todo','mc1','a1','dispatched','consumed');
INSERT INTO backup_runs(id,trigger,scope,phase,next_attempt_at) VALUES('br-queued','schedule','instance','queued','2026-12-01T00:00:00Z'),('br-busy','manual','instance','busy_wait','2026-12-01T00:00:00Z'),('br-pack','manual','instance','pack',NULL);
INSERT INTO backup_runs(id,trigger,scope,phase,status) VALUES('br-done','manual','instance','','done');
INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,state,created_at,updated_at,authority) VALUES
	('q1','ch1','u1','x',1,'queued','2026-12-01','2026-12-01','{}'),('q2','ch1','u1','x',2,'starting','2026-12-01','2026-12-01','{}');
INSERT INTO chat_credential_waits(chat_id,message_id,user_id,agent_id,state,created_at,updated_at,authority) VALUES('ch1','cm','u1','a1','starting','2026-12-01','2026-12-01','{}');
INSERT INTO chat_ask_followups(escalation_id,chat_id,user_id,content,created_at,updated_at,authority) VALUES('e1','ch1','u1','x','2026-12-01','2026-12-01','{}');
INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('nr1','c1','api.example.test',443,'active','2026-12-01','2026-12-01');
INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority) VALUES('nr1','nrun','ch1','a1','{}');
INSERT INTO conversation_messages(id,session_id,agent_id,role,author_user_id) VALUES('cm','ch1','a1','user','u1');
UPDATE chats SET created_by='u1',visibility='private' WHERE id='ch1';
INSERT INTO document_creation_consents(message_id,workspace_id,human_user_id,chat_id,submission_id,created_at) VALUES('cm','w1','u1','ch1','s','2026-12-01');
` + principalSeed

const confirmationSeed = `INSERT INTO craft_agent_confirmations(id,workspace_id,page_id,chat_id,run_id,user_id,agent_id,app,tool,call_sha256,base_version,summary,state,expires_at) VALUES
	('confirm-1','w1','pg1','ch1','run','u1','a1','sheet','edit','0000000000000000000000000000000000000000000000000000000000000000',1,'x','confirmed',4102444800);
`

const principalSeed = `INSERT INTO artifact_run_principals(run_id,workspace_id,agent_id,crew_id,human_user_id,chat_id,message_id,member_id,member_revision,chat_generation,chat_revision,expires_at) VALUES('run','w1','a1','c1','u1','ch1','cm','m1',1,'g',1,'2099-01-01T00:00:00Z');
`

func workFixture(t *testing.T) (dbPath, snapshot string) {
	t.Helper()
	dbPath, snapshot = accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, workSeed+confirmationSeed)
	}
	return dbPath, snapshot
}

// column reads one text column of the database at path, one value a line.
func column(t *testing.T, path, query string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value sql.NullString
		require.NoError(t, rows.Scan(&value))
		values = append(values, value.String)
	}
	require.NoError(t, rows.Err())
	return strings.Join(values, " ")
}

func TestRestoreSnapshotEndsWorkThatWouldStart(t *testing.T) {
	dbPath, snapshot := workFixture(t)
	before, err := os.ReadFile(snapshot)
	require.NoError(t, err)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Equal(t, []string{"routine run: 5", "mission or issue in progress: 3", "assignment: 2", "reply of an agent in a conversation: 1", "mention of an agent: 1", "mention waiting for the next run of an agent: 1", "backup: 3"}, access.Work.Stopped)
	require.Equal(t, []string{"queued chat message: 2", "chat message waiting for a credential: 1", "answer waiting for the next turn of a chat: 1", "chat waiting for an approved address: 1"}, access.Work.Resend)

	result, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, access.Work.Stopped, result.Work.Stopped)
	for query, want := range map[string]string{
		`SELECT status FROM pipeline_runs ORDER BY id`: "interrupted completed interrupted interrupted interrupted interrupted",
		`SELECT count(*) FROM pipeline_runs WHERE status='interrupted' AND ended_at IS NOT NULL AND outcome='FAILED' AND error_message LIKE 'Stopped when%'`: "5",
		`SELECT status FROM pipeline_waitpoints ORDER BY token`:                                                    "cancelled cancelled",
		`SELECT count(*) FROM pipeline_waitpoints WHERE decided_at IS NOT NULL`:                                    "2",
		`SELECT status FROM pipeline_signal_waits`:                                                                 "cancelled",
		`SELECT state||':'||COALESCE(resolved_action,'') FROM inbox_items ORDER BY id`:                             "resolved:cancelled unread:",
		`SELECT status FROM missions ORDER BY id`:                                                                  "FAILED FAILED FAILED TODO REVIEW",
		`SELECT count(*) FROM missions WHERE status='FAILED' AND completed_at=updated_at`:                          "3",
		`SELECT stage FROM issue_executions ORDER BY id`:                                                           "failed needs_human",
		`SELECT status FROM mission_tasks ORDER BY id`:                                                             "FAILED PENDING AWAITING_APPROVAL FAILED",
		`SELECT count(*) FROM mission_comments WHERE author_type='agent' AND body LIKE 'Stopped when%'`:            "3",
		`SELECT status FROM assignments ORDER BY id`:                                                               "COMPLETED QUEUED FAILED FAILED",
		`SELECT state FROM workspace_conversation_agent_jobs`:                                                      "failed",
		`SELECT state||':'||failure_code FROM issue_mutation_outbox ORDER BY id`:                                   "pending: failed:restore_interrupted",
		`SELECT count(*) FROM issue_mutation_outbox WHERE lease_token IS NOT NULL OR lease_expires_at IS NOT NULL`: "0",
		`SELECT state||':'||dispatch_state FROM mission_comment_mentions ORDER BY id`:                              "consumed:dispatched failed:refused",
		`SELECT status FROM backup_runs ORDER BY id`:                                                               "interrupted done interrupted interrupted",
		`SELECT count(*) FROM backup_runs WHERE status='interrupted' AND ended_at IS NOT NULL AND next_attempt_at IS NULL AND phase='' AND error LIKE 'Stopped when%'`: "3",
		`SELECT state FROM chat_queued_messages`:                                                         "paused paused",
		`SELECT state||':'||authority FROM chat_credential_waits`:                                        "waiting:",
		`SELECT state||':'||authority FROM chat_ask_followups`:                                           "pending:",
		`SELECT COALESCE(wait_authority,'none')||':'||wait_closed_reason FROM crew_network_request_runs`: "none:authority_changed",
		`SELECT state FROM work_items`:                                                                   "queued",
		`SELECT count(*) FROM pages`:                                                                     "2",
		`SELECT private_artifact_author_user_id FROM chats`:                                              "u1",
	} {
		require.Equal(t, want, column(t, dbPath, query), query)
	}
	for _, table := range strings.Fields(clearedConsents + " " + clearedRights) {
		require.Equal(t, "0", column(t, dbPath, `SELECT count(*) FROM `+table), table)
	}
	after, err := os.ReadFile(snapshot)
	require.NoError(t, err)
	require.Equal(t, before, after, "the snapshot changed")

	// The replaced database stays as it was, and the record names every row.
	require.Equal(t, "5", column(t, result.Previous, `SELECT count(*) FROM pipeline_runs WHERE status IN ('queued','running','waiting')`))
	info, err := os.Stat(result.Record)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	data, err := os.ReadFile(result.Record)
	require.NoError(t, err)
	var record struct {
		Previous string              `json:"previous_database"`
		Rows     map[string][]string `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(data, &record))
	require.Equal(t, result.Previous, record.Previous)
	require.Equal(t, []string{"r-approval", "r-event", "r-queued", "r-running", "r-time"}, record.Rows["pipeline_runs"])
	require.Equal(t, []string{"as-old", "as-young"}, record.Rows["assignments"])
	require.Equal(t, []string{"ch1/cm"}, record.Rows["chat_credential_waits"])
}

// A chat marked private only by its consents stays private without them.
func TestRestoreSnapshotKeepsAChatPrivateWithoutItsConsents(t *testing.T) {
	dbPath, snapshot := workFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, `DROP TRIGGER IF EXISTS chat_private_artifact_context_immutable; UPDATE chats SET private_artifact_author_user_id=NULL`)
	}
	require.NoError(t, RestoreSnapshot(dbPath, snapshot))
	require.Equal(t, "u1", column(t, dbPath, `SELECT private_artifact_author_user_id FROM chats`))
}

func TestRestoreSnapshotJoinsHolds(t *testing.T) {
	const quiet = `UPDATE agents SET webhook_secret=NULL; UPDATE pipeline_webhooks SET enabled=0`
	copies := seededAccessCopies(t, quiet)
	hold := func(keys ...string) string {
		var b strings.Builder
		for _, key := range keys {
			b.WriteString(`INSERT INTO instance_holds(key,reason) VALUES('` + key + `','by hand');`)
		}
		return b.String()
	}
	const fired = `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,fire_at,updated_at,status,fired_run_id,reason_code) VALUES`
	for _, tc := range []struct{ name, both, live, old, want string }{
		{name: "nothing waits"},
		{name: "the current holds stay", live: hold("queue", "all"), want: "all queue"},
		{name: "the older holds stay", old: hold("routines"), want: "routines"},
		{name: "both", live: hold("queue"), old: hold("all"), want: "all queue"},
		{name: "a delayed run", both: fired + `('d1','w1','p1','routine','2026-12-01','2026-12-01','pending',NULL,NULL)`, want: "queue"},
		{name: "a start that was fired without a run", both: fired + `('d1','w1','p1','routine','2026-12-01','2026-12-01','fired',NULL,NULL)`, want: "queue"},
		{name: "a start that ran", both: fired + `('d1','w1','p1','routine','2026-12-01','2026-12-01','fired','r1',NULL)`},
		{name: "a start nobody recovers", both: fired + `('d1','w1','p1','routine','2026-12-01','2026-12-01','fired',NULL,'recovery_unknown')`},
		{name: "a notification", both: `INSERT INTO notification_deliveries(id,workspace_id,channel_id,category,dedup_key,updated_at) VALUES('n1','w1','x','x','x','2026-12-01')`, want: "queue"},
		{name: "a schedule", both: `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr) VALUES('s1','w1','Nightly','p1','0 0 * * *')`, want: "routines"},
		{name: "a schedule that is off", both: `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,enabled) VALUES('s1','w1','Nightly','p1','0 0 * * *',0)`},
		{name: "a webhook", both: `UPDATE pipeline_webhooks SET enabled=1`, want: "webhooks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copies(t)
			for _, path := range []string{dbPath, snapshot} {
				if tc.both != "" {
					execAt(t, path, tc.both)
				}
			}
			if tc.live != "" {
				execAt(t, dbPath, tc.live)
			}
			if tc.old != "" {
				execAt(t, snapshot, tc.old)
			}
			result, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, tc.want, strings.Join(result.Work.Holds, " "))
			require.Equal(t, tc.want, column(t, dbPath, `SELECT key FROM instance_holds ORDER BY key`))
		})
	}
}

// Work that cannot be ended or held stops the restore before anything changes.
func TestRestoreSnapshotStopsWhenWorkWouldStart(t *testing.T) {
	for _, tc := range []struct{ name, change, want string }{
		{"no holds in the version of the snapshot", `DROP TABLE instance_holds`, "has no holds"},
		{"no reason column", `ALTER TABLE workspace_conversation_agent_jobs DROP COLUMN error`, "has no workspace_conversation_agent_jobs.error"},
		{"the round of an issue stays open", `DROP TRIGGER issue_execution_stopped`, "open rounds of stopped issues: 1 would still be open"},
		{"the wait of a run stays open", `DROP TRIGGER pipeline_signal_waits_run_terminal`, "waits of stopped runs: 1 would still be open"},
		{"a run starts again", `CREATE TRIGGER again AFTER UPDATE OF status ON pipeline_runs WHEN NEW.id='r-time' BEGIN UPDATE pipeline_runs SET status='queued' WHERE id=NEW.id; END`, "routine run: 1 would still be open"},
		{"another kind of work opens", `UPDATE workspace_conversation_agent_jobs SET state='completed'; CREATE TRIGGER other AFTER UPDATE OF status ON missions WHEN NEW.id='m-run' BEGIN UPDATE workspace_conversation_agent_jobs SET state='queued'; END`, "reply of an agent in a conversation: 1 would still be open"},
		{"a step loses its mission", `CREATE TRIGGER lost AFTER UPDATE OF status ON missions BEGIN UPDATE mission_tasks SET status='IN_PROGRESS' WHERE id='t-run'; END`, "open steps of stopped missions: 1 would still be open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := workFixture(t)
			execAt(t, snapshot, tc.change)
			_, err := RestoreSnapshotReport(dbPath, snapshot)
			require.ErrorContains(t, err, tc.want)
			var stop *SnapshotAccessError
			if errors.As(err, &stop) {
				require.ErrorContains(t, err, "could start by itself")
			}
			require.Equal(t, "5", column(t, dbPath, `SELECT count(*) FROM pipeline_runs WHERE status IN ('queued','running','waiting')`))
			entries, err := os.ReadDir(strings.TrimSuffix(dbPath, "/crewship.db"))
			require.NoError(t, err)
			for _, entry := range entries {
				require.NotContains(t, entry.Name(), "restore-record")
			}
		})
	}
}

// The snapshot of a real upgrade has the schema of the version before it.
func TestRestoreSnapshotOfRC5EndsAndHoldsItsWork(t *testing.T) {
	old, path := upgradeFixture(t)
	require.NoError(t, old.Close())
	execAt(t, path, accessSeed)
	execAt(t, path, workSeed)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	dbPath := filepath.Join(t.TempDir(), "crewship.db")
	snapshot := dbPath + tokenSnapshotSuffix
	require.NoError(t, os.WriteFile(dbPath, data, 0o600))
	require.NoError(t, os.WriteFile(snapshot, data, 0o600))
	db, err := Open("file:" + dbPath)
	require.NoError(t, err)
	require.NoError(t, Migrate(t.Context(), db.DB, slog.New(slog.DiscardHandler)))
	require.NoError(t, db.Close())

	result, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	require.Len(t, result.Work.Stopped, 7)
	require.Len(t, result.Work.Resend, 4)
	require.Equal(t, "queue webhooks", column(t, dbPath, `SELECT key FROM instance_holds ORDER BY key`))
	for query, want := range map[string]string{
		`SELECT max(version) FROM _migrations`:                                                                  strconv.Itoa(rc5Version),
		`SELECT count(*) FROM pipeline_runs WHERE status IN ('queued','running','waiting')`:                     "0",
		`SELECT count(*) FROM pipeline_runs WHERE status='interrupted' AND strftime('%s',ended_at) IS NULL`:     "0",
		`SELECT count(*) FROM pipeline_signal_waits WHERE status IN ('pending','delivered')`:                    "0",
		`SELECT count(*) FROM missions WHERE status='IN_PROGRESS'`:                                              "0",
		`SELECT count(*) FROM issue_executions WHERE stage IN ('working','reviewing')`:                          "0",
		`SELECT status FROM assignments ORDER BY id`:                                                            "COMPLETED QUEUED FAILED FAILED",
		`SELECT count(*) FROM issue_mutation_outbox WHERE kind='mention' AND state IN ('pending','processing')`: "0",
		`SELECT count(*) FROM mission_comment_mentions WHERE state='pending'`:                                   "0",
		`SELECT count(*) FROM backup_runs WHERE status='running'`:                                               "0",
		`SELECT count(*) FROM chat_queued_messages WHERE state IN ('queued','starting')`:                        "0",
		`SELECT count(*) FROM document_creation_consents`:                                                       "0",
		`SELECT count(*) FROM artifact_run_principals`:                                                          "0",
	} {
		require.Equal(t, want, column(t, dbPath, query), query)
	}
}
