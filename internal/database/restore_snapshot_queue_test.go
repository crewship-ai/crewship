package database

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// queueSeed is work behind the hold on the queue: one row of each kind for
// everything that can happen to it after the snapshot.
func queueSeed() string {
	var b strings.Builder
	for _, id := range []string{"waits", "cancelled", "done", "gone", "asked", "started"} {
		fmt.Fprintf(&b, `INSERT INTO work_items(id,workspace_id,source,domain_kind,state,generation,eligible_at,created_at,updated_at) VALUES('hook-%[1]s','w1','webhook','agent_run','queued',1,'2026-12-01','2026-12-01','2026-12-01');
			INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES('q-%[1]s','w1','ch1','a1','a1','x','QUEUED','2026-12-01T00:00:00Z');
			INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,state,generation,eligible_at,created_at,updated_at) VALUES('as-%[1]s','w1','assignment','assignment','q-%[1]s','queued',1,'2026-12-01','2026-12-01','2026-12-01');
			INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,fire_at,status,updated_at) VALUES('run-%[1]s','w1','p1','routine','2026-12-01','pending','2026-12-01');
			INSERT INTO notification_deliveries(id,workspace_id,channel_id,category,dedup_key,updated_at) VALUES('note-%[1]s','w1','x','x','%[1]s','2026-12-01');
		`, id)
	}
	b.WriteString(`INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('open','hook-done',1,1,'o','2026-12-01','2026-12-01','2026-12-01');`)
	for i, id := range []string{"pending", "running", "finished"} {
		state, job := map[string]string{"pending": "queued", "running": "running", "finished": "succeeded"}[id], id
		if id == "finished" {
			job = "completed"
		}
		fmt.Fprintf(&b, `INSERT INTO access_attempts(id,handle_hash,member_id,member_revision,workspace_id,principal_id,agent_id,chat_id,generation,rights,created_at) VALUES('right-%[1]s','h-%[1]s','m1',1,'w1','u1','a1','ch1',%[2]d,'[]','2026-12-01');
			UPDATE access_attempts SET completed_at='2026-12-01' WHERE id='right-%[1]s';
			INSERT INTO restricted_workflow_jobs(id,workspace_id,principal_id,member_id,member_revision,pipeline_id,recipe_hash,recipe_json,agent_id,execution_profile,chat_id,origin_attempt_id,origin_handle_ciphertext,source_kind,inputs_json,state,created_at,fire_at,expires_at) VALUES('private-%[1]s','w1','u1','m1',1,'p1','h','{}','a1','responses_text','ch1','right-%[1]s','x','manual','{}','%[4]s','2026-12-01','2026-12-01','2099-01-01');
			INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,state,eligible_at,created_at,updated_at) VALUES('private-%[1]s','w1','manual','restricted_workflow','private-%[1]s','%[3]s','2026-12-01','2026-12-01','2026-12-01');
		`, id, 100+i, state, job)
	}
	return b.String()
}

// queueToday is what happened after the snapshot. Private workflows did not
// change at all, and still none of them goes on.
const queueToday = `
UPDATE work_items SET state='cancelled',terminal_at='2026-12-20' WHERE id IN ('hook-cancelled','as-cancelled');
UPDATE assignments SET status='CANCELLED' WHERE id='q-cancelled';
UPDATE work_items SET state='succeeded',terminal_at='2026-12-20' WHERE id IN ('hook-done','as-done');
UPDATE assignments SET status='COMPLETED' WHERE id='q-done';
DELETE FROM work_items WHERE id IN ('hook-gone','as-gone');
UPDATE work_items SET state='running',generation=2 WHERE id IN ('hook-started','as-started','hook-asked');
INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,cancel_requested_at) VALUES('asked','hook-asked',2,2,'o','2026-12-20','2026-12-20','2026-12-20','2026-12-20');
UPDATE assignments SET cancel_requested_at='2026-12-20' WHERE id='q-asked';
UPDATE pending_runs SET status='cancelled' WHERE id IN ('run-cancelled','run-asked');
UPDATE pending_runs SET status='expired' WHERE id='run-done';
UPDATE pending_runs SET status='fired',fired_run_id='r' WHERE id='run-started';
DELETE FROM pending_runs WHERE id='run-gone';
UPDATE notification_deliveries SET status='sent' WHERE id IN ('note-done','note-started');
UPDATE notification_deliveries SET status='dropped_pref' WHERE id IN ('note-cancelled','note-asked');
DELETE FROM notification_deliveries WHERE id='note-gone';
`

func checkRestoredQueue(t *testing.T, dbPath string) {
	t.Helper()
	for query, want := range map[string]string{
		`SELECT id FROM work_items WHERE state NOT IN ('failed','succeeded') ORDER BY id`: "as-waits hook-waits",
		`SELECT id FROM work_items WHERE state='succeeded'`:                               "private-finished",
		`SELECT count(*) FROM work_items WHERE state='failed'`:                            "12",
		`SELECT count(*) FROM work_items w WHERE state='failed' AND state_reason LIKE 'Stopped when%' AND terminal_at IS NOT NULL AND EXISTS(SELECT 1 FROM work_events e WHERE e.work_id=w.id AND e.to_state='failed' AND e.reason LIKE 'Stopped when%')`: "12",
		`SELECT count(*) FROM work_attempts WHERE ended_at IS NULL`:                                                            "0",
		`SELECT id FROM assignments WHERE status='QUEUED' ORDER BY id`:                                                         "q-waits",
		`SELECT count(*) FROM assignments WHERE status='FAILED' AND work_projected_at IS NOT NULL AND finished_at IS NOT NULL`: "5",
		`SELECT id FROM pending_runs WHERE status<>'cancelled'`:                                                                "run-waits",
		`SELECT id FROM notification_deliveries WHERE attempts<5`:                                                              "note-waits",
		`SELECT state FROM restricted_workflow_jobs ORDER BY id`:                                                               "completed failed failed",
		`SELECT count(*) FROM restricted_workflow_jobs WHERE state='failed' AND finished_at IS NOT NULL AND inputs_json='{}'`:  "2",
		`SELECT id FROM access_attempts WHERE revoked_at IS NULL`:                                                              "right-finished",
		`SELECT count(*) FROM instance_holds WHERE key='queue'`:                                                                "1",
	} {
		require.Equal(t, want, column(t, dbPath, query), query)
	}
}

// Only what waits today may start when the hold on the queue is lifted.
func TestRestoreSnapshotEndsQueuedWorkThatDoesNotWaitToday(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, queueSeed())
	}
	execAt(t, dbPath, queueToday)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Equal(t, []string{
		"private workflow: 2",
		"queued work that was cancelled, done, started or changed since the snapshot: 10",
		"delayed routine run that was cancelled, started or changed since the snapshot: 5",
		"notification that was sent, dropped or tried again since the snapshot: 5",
	}, access.Work.Stopped)
	result, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, access.Work.Stopped, result.Work.Stopped)
	checkRestoredQueue(t, dbPath)
	record, err := os.ReadFile(result.Record)
	require.NoError(t, err)
	for _, id := range []string{"private-pending", "hook-gone", "run-gone", "note-gone"} {
		require.Contains(t, string(record), id)
	}
}

// Without anything left to wait there is no hold for the queue.
func TestRestoreSnapshotHoldsNoQueueForEndedWork(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, queueSeed())
	}
	execAt(t, dbPath, `DELETE FROM work_items; DELETE FROM pending_runs; DELETE FROM notification_deliveries;`)
	result, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	require.NotContains(t, result.Work.Holds, "queue")
	require.Equal(t, "0", column(t, dbPath, `SELECT count(*) FROM work_items WHERE state NOT IN ('failed','succeeded')`))
}

// Rights that cannot be revoked in the copy stop the restore.
func TestRestoreSnapshotStopsWhenAPrivateWorkflowKeepsItsRights(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	for _, path := range []string{dbPath, snapshot} {
		execAt(t, path, queueSeed())
	}
	execAt(t, snapshot, `CREATE TRIGGER again AFTER UPDATE OF state ON restricted_workflow_jobs BEGIN UPDATE access_attempts SET revoked_at=NULL WHERE id=NEW.origin_attempt_id; END`)
	_, err := RestoreSnapshotReport(dbPath, snapshot)
	require.ErrorContains(t, err, "rights of stopped private workflows: 2 would still be open")
	require.Equal(t, "2", column(t, dbPath, `SELECT count(*) FROM restricted_workflow_jobs WHERE state IN ('pending','running')`))
}

func TestRestoreSnapshotOfRC5EndsQueuedWork(t *testing.T) {
	old, path := upgradeFixture(t)
	require.NoError(t, old.Close())
	execAt(t, path, accessSeed)
	execAt(t, path, queueSeed())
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
	execAt(t, dbPath, queueToday)
	_, err = RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	checkRestoredQueue(t, dbPath)
}

// The same row can wait today for another reason than in the snapshot. Bringing
// the older wait back would forget the attempts and the delay since then.
func TestRestoreSnapshotEndsAWaitThatChanged(t *testing.T) {
	copies := seededAccessCopies(t, queueSeed())
	const (
		item   = `SELECT state FROM work_items WHERE id='hook-waits'`
		task   = `SELECT state FROM work_items WHERE id='as-waits'`
		run    = `SELECT status FROM pending_runs WHERE id='run-waits'`
		notice = `SELECT status||' '||attempts FROM notification_deliveries WHERE id='note-waits'`
	)
	hook := func(set string) string { return `UPDATE work_items SET ` + set + ` WHERE id='hook-waits'` }
	delayed := func(set string) string { return `UPDATE pending_runs SET ` + set + ` WHERE id='run-waits'` }
	note := func(set string) string { return `UPDATE notification_deliveries SET ` + set + ` WHERE id='note-waits'` }
	for name, tc := range map[string]struct{ both, today, query, want string }{
		"nothing: work":         {"", "", item, "queued"},
		"nothing: assignment":   {"", "", task, "queued"},
		"nothing: delayed run":  {"", "", run, "pending"},
		"nothing: notification": {"", "", notice, "pending 0"},
		"nothing: retry":        {hook(`state='retry_wait',generation=3,attempts=2,eligible_at='2026-12-09'`), "", item, "retry_wait"},
		"nothing: tried notice": {note(`status='failed',attempts=3,error='x'`), "", notice, "failed 3"},

		"queued, now a retry":        {"", hook(`state='retry_wait',generation=2,attempts=1,eligible_at='2027-01-09'`), item, "failed"},
		"retry, now queued":          {hook(`state='retry_wait'`), hook(`state='queued'`), item, "failed"},
		"another generation":         {"", hook(`generation=2`), item, "failed"},
		"another number of attempts": {"", hook(`attempts=1`), item, "failed"},
		"another time to start":      {"", hook(`eligible_at='2027-01-09'`), item, "failed"},
		"another author":             {"", hook(`authorized_by_user_id='u2'`), item, "failed"},
		"a new attempt":              {"", `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at) VALUES('new','hook-waits',1,1,'o','2026-12-20','2026-12-20','2026-12-20','2026-12-20')`, item, "failed"},
		"the same running attempt went on": {hook(`state='running'`) + `;INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('new','hook-waits',1,1,'o','2026-12-01','2026-12-01','2026-12-01')`,
			`UPDATE work_attempts SET heartbeat_at='2026-12-20' WHERE run_id='new'`, item, "failed"},

		"assignment is gone, its work is not": {"", `PRAGMA foreign_keys=OFF; DELETE FROM assignments WHERE id='q-waits'`, task, "failed"},
		"assignment is over, its work is not": {"", `UPDATE assignments SET status='CANCELLED' WHERE id='q-waits'`, task, "failed"},
		"assignment started":                  {"", `UPDATE assignments SET status='RUNNING' WHERE id='q-waits'`, task, "failed"},
		"cancellation of the assignment":      {"", `UPDATE assignments SET cancel_requested_at='2026-12-20' WHERE id='q-waits'`, task, "failed"},

		"delayed run tried":        {"", delayed(`dispatch_attempts=1,next_attempt_at='2027-01-09'`), run, "cancelled"},
		"delayed run moved":        {"", delayed(`fire_at='2027-01-09'`), run, "cancelled"},
		"delayed run, other input": {"", delayed(`inputs_json='{"a":1}'`), run, "cancelled"},
		"delayed run fired":        {"", delayed(`status='fired'`), run, "cancelled"},

		"notification tried four times": {"", note(`status='failed',attempts=4`), notice, "failed 5"},
		"notification tried once more":  {note(`status='failed',attempts=1`), note(`attempts=2`), notice, "failed 5"},
		"notification of another state": {"", note(`status='failed'`), notice, "failed 5"},
	} {
		t.Run(name, func(t *testing.T) {
			dbPath, snapshot := copies(t)
			if tc.both != "" {
				execAt(t, dbPath, tc.both)
				execAt(t, snapshot, tc.both)
			}
			if tc.today != "" {
				execAt(t, dbPath, tc.today)
			}
			_, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, tc.want, column(t, dbPath, tc.query))
		})
	}
}
