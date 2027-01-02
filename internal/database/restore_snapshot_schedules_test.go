package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	routineSchedule = `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,next_run_at) VALUES('s1','w1','Nightly','p1','0 3 * * *','2026-12-01T03:00:00.000000000Z');`
	takenRunSQL     = `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,triggered_via,triggered_by_id,due_at) VALUES('taken','w1','p1','routine','cancelled','2026-12-01','schedule','s1','2026-12-01T03:00:00.000000000Z');`
	routineNext     = `SELECT COALESCE(next_run_at,'-') FROM pipeline_schedules`
)

// The older server runs what is due. After a restore nothing is due that ran
// today, and nothing is lost that did not.
func TestRestoreSnapshotMovesSchedulesForward(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	future := func(t *testing.T, got string) {
		at, err := time.Parse(time.RFC3339Nano, got)
		require.NoError(t, err)
		require.True(t, at.After(time.Now()) && at.Before(time.Now().Add(25*time.Hour)), got)
		require.Equal(t, 3, at.UTC().Hour())
	}
	const agent = `UPDATE agents SET schedule_enabled=1,schedule_cron='0 3 * * *',schedule_next_run='2026-12-01T03:00:00Z' WHERE id='a1';`
	const issue = `INSERT INTO recurring_issues(id,workspace_id,crew_id,title,cron_expression,next_run) VALUES('r1','w1','c1','Weekly','0 3 * * *','2026-12-01T03:00:00.000000000Z');`
	const all = `UPDATE pipeline_schedules SET catchup_policy='all';`
	const nextAgent, nextIssue, nextBackup = `SELECT schedule_next_run FROM agents WHERE id='a1'`, `SELECT next_run FROM recurring_issues`, `SELECT next_run_at FROM backup_plans`
	const key, wakeKey = "sched-@", "sched-wake-@"
	for _, tc := range []struct {
		name, both, now, old, read, want, moved string
	}{
		{"a routine that did not run", routineSchedule, "", "", routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"a routine that ran", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2099-01-01T03:00:00.000000000Z',last_run_id='missing'`, "", routineNext, "2099-01-01T03:00:00.000000000Z", "schedule of a routine: 1"},
		{"a routine whose next time has passed too", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2026-12-02T03:00:00.000000000Z'`, "", routineNext, "2026-12-02T03:00:00.000000000Z", "schedule of a routine: 1"},
		{"never back", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2026-11-01T03:00:00.000000000Z'`, "", routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"the same instant written in another way", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2026-12-01T04:00:00+01:00'`, "", routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"a later text that is an earlier instant", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2026-12-01T03:30:00+01:00'`, "", routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"an earlier text that is a later instant", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2026-12-01T02:30:00-05:00'`, "", routineNext, "2026-12-01T07:30:00.000000000Z", "schedule of a routine: 1"},
		{"no further time today", routineSchedule, `UPDATE pipeline_schedules SET next_run_at=NULL`, "", routineNext, "-", "schedule of a routine: 1"},
		{"off in the snapshot", routineSchedule, `UPDATE pipeline_schedules SET next_run_at='2099-01-01T03:00:00Z'`, `UPDATE pipeline_schedules SET enabled=0`, routineNext, "2099-01-01T03:00:00.000000000Z", ""},
		{"another spelling in the snapshot", routineSchedule, "", `UPDATE pipeline_schedules SET next_run_at='2026-11-30T22:00:00-05:00'`, routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"started, not moved on", routineSchedule, takenRunSQL, "", routineNext, "", "schedule of a routine: 1"},
		{"started before the snapshot, not moved on", routineSchedule, "", takenRunSQL, routineNext, "", "schedule of a routine: 1"},
		{"reserved, not moved on", routineSchedule, `INSERT INTO pipeline_run_idempotency(workspace_id,pipeline_id,idempotency_key,run_id,expires_at) VALUES('w1','p1','` + key + `','x','2026-12-02')`, "", routineNext, "", "schedule of a routine: 1"},
		{"queued, not moved on", routineSchedule, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,fire_at,status) VALUES('pnd_` + key + `','w1','p1','routine','2026-12-01','pending')`, "", routineNext, "", "schedule of a routine: 1"},
		{"the check before it ran", routineSchedule, `INSERT INTO pipeline_run_idempotency(workspace_id,pipeline_id,idempotency_key,run_id,expires_at) VALUES('w1','p1','` + wakeKey + `','x','2026-12-02')`, "", routineNext, "", "schedule of a routine: 1"},
		{"every missed time, the first one started", routineSchedule + all, takenRunSQL, "", routineNext, "2026-12-02T03:00:00.000000000Z", "schedule of a routine: 1"},
		{"every missed time, two done and the third started", routineSchedule + all, `UPDATE pipeline_schedules SET next_run_at='2026-12-03T03:00:00.000000000Z';` + strings.ReplaceAll(takenRunSQL, "2026-12-01T", "2026-12-03T"), "", routineNext, "2026-12-04T03:00:00.000000000Z", "schedule of a routine: 1"},
		{"a run by hand is not a time of the schedule", routineSchedule, strings.ReplaceAll(takenRunSQL, "'schedule'", "'manual'"), "", routineNext, "2026-12-01T03:00:00.000000000Z", ""},
		{"an agent", agent, `UPDATE agents SET schedule_next_run='2099-01-01T03:00:00Z' WHERE id='a1'`, "", nextAgent, "2099-01-01T03:00:00.000000000Z", "schedule of an agent: 1"},
		{"an agent that did not run", agent, "", "", nextAgent, "2026-12-01T03:00:00Z", ""},
		{"a recurring issue", issue, `UPDATE recurring_issues SET next_run='2099-01-01T03:00:00Z',last_run='2026-12-20',run_count=9`, "", nextIssue, "2099-01-01T03:00:00.000000000Z", "recurring issue: 1"},
		{"a backup plan", backupPlanSeed, `UPDATE backup_plans SET next_run_at='2099-01-01T03:00:00Z'`, "", nextBackup, "2099-01-01T03:00:00.000000000Z", "backup plan: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			tc.now = strings.NewReplacer(key, testScheduleKey("sched"), wakeKey, testScheduleKey("sched-wake")).Replace(tc.now)
			execAt(t, dbPath, tc.both+tc.now)
			execAt(t, snapshot, tc.both+tc.old)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			require.Equal(t, tc.moved, strings.Join(access.Work.Moved, ";"))
			result, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, access.Work.Moved, result.Work.Moved)
			got := column(t, dbPath, tc.read)
			if tc.want == "" {
				future(t, got)
			} else {
				require.Equal(t, tc.want, got)
			}
			if strings.Contains(tc.both, "pipeline_schedules") {
				require.Equal(t, "-", column(t, dbPath, `SELECT COALESCE(last_run_id,'-') FROM pipeline_schedules`))
			}
			record, err := os.ReadFile(result.Record)
			require.NoError(t, err)
			require.Contains(t, string(record), tc.moved)
		})
	}
}

// testScheduleKey is the key of schedule s1 at 2026-12-01T03:00:00Z, as
// pipeline.ScheduledFireIdempotencyKey writes it. The test of the scheduler
// there proves that both agree.
func testScheduleKey(kind string) string {
	return map[string]string{"sched": "sched-3c35201d23917337b5c9610d24f98c70", "sched-wake": "sched-wake-e4037d1707229bff67e919c06749fc8f"}[kind]
}

func TestRestoreSnapshotStopsWhenAScheduleIsNotCertain(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct{ name, now, old, want string }{
		{"today's time cannot be read", `UPDATE pipeline_schedules SET next_run_at='soon'`, "", `schedule of a routine s1: the time "soon" cannot be read`},
		{"the time of the snapshot cannot be read", "", `UPDATE pipeline_schedules SET next_run_at='soon'`, `schedule of a routine s1 in the snapshot: the time "soon" cannot be read`},
		{"started, and the next time is not known", takenRunSQL + `UPDATE pipeline_schedules SET cron_expr='sometimes'`, `UPDATE pipeline_schedules SET cron_expr='sometimes'`, "schedule of a routine s1 already ran at 2026-12-01T03:00:00.000000000Z, and its next time is not known"},
		{"the time of a run cannot be read", strings.ReplaceAll(takenRunSQL, "2026-12-01T03:00:00.000000000Z", "soon"), "", `a run of schedule s1: the time "soon" cannot be read`},
		{"off in the snapshot, in another workspace today", `INSERT INTO workspaces(id,name,slug) VALUES('w9','Other','other'); UPDATE pipeline_schedules SET enabled=0,workspace_id='w9'`, `UPDATE pipeline_schedules SET enabled=0`, "belongs to another workspace today"},
		{"another workspace today", `INSERT INTO workspaces(id,name,slug) VALUES('w9','Other','other'); UPDATE pipeline_schedules SET workspace_id='w9'`, "", "belongs to another workspace today"},
		{"changed, and stays on", `UPDATE pipeline_schedules SET inputs_json='{"a":1}'`, `CREATE TRIGGER again AFTER UPDATE OF enabled ON pipeline_schedules WHEN NEW.enabled=0 BEGIN UPDATE pipeline_schedules SET enabled=1 WHERE id=NEW.id; END`, "would still run"},
		{"a trigger puts the time back", `UPDATE pipeline_schedules SET next_run_at='2099-01-01T03:00:00Z'`, `CREATE TRIGGER back AFTER UPDATE OF next_run_at ON pipeline_schedules BEGIN UPDATE pipeline_schedules SET next_run_at=OLD.next_run_at WHERE id=NEW.id; END`, "would repeat a time that already ran"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, routineSchedule+tc.now)
			execAt(t, snapshot, routineSchedule+tc.old)
			_, err := RestoreSnapshotReport(dbPath, snapshot)
			require.ErrorContains(t, err, tc.want)
			require.NotEqual(t, "0", column(t, dbPath, `SELECT count(*) FROM pipeline_schedules`))
			require.NoFileExists(t, dbPath+".restoring")
		})
	}
}

// Every column decides something or is known to decide nothing.
func TestScheduleColumnsAreAllKnown(t *testing.T) {
	db := openMigratedTestDBAt(t, filepath.Join(t.TempDir(), "crewship.db"))
	for _, kind := range scheduleKinds {
		columns, err := columnSet(db.DB, kind.table)
		require.NoError(t, err)
		listed := map[string]int{"id": 1}
		for _, name := range strings.Fields(kind.does + " " + kind.setup + " " + kind.rest) {
			listed[name]++
			require.Equal(t, 1, listed[name], "%s.%s is listed twice", kind.table, name)
			require.True(t, columns[name], "%s.%s does not exist", kind.table, name)
		}
		for name := range columns {
			require.Contains(t, listed, name, kind.table)
		}
	}
}

// A schedule that does something else today, or at other times, does not go
// back to its old work. Switched on again, it does not catch up.
func TestRestoreSnapshotSwitchesOffChangedSchedules(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	const (
		agent = `UPDATE agents SET schedule_enabled=1,schedule_cron='0 3 * * *',schedule_prompt='look',schedule_next_run='2026-12-01T03:00:00Z' WHERE id='a1';`
		issue = `INSERT INTO recurring_issues(id,workspace_id,crew_id,title,cron_expression,next_run) VALUES('r1','w1','c1','Weekly','0 3 * * *','2026-12-01T03:00:00Z');`
		wake  = `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id) SELECT 'p2',workspace_id,'check','check','{}','h2',author_crew_id FROM pipelines WHERE id='p1';`
	)
	type kind struct{ table, seed, state string }
	routine := kind{"pipeline_schedules", wake + routineSchedule + `UPDATE pipeline_schedules SET wake_pipeline_id='p2';`, `SELECT enabled||' '||COALESCE(next_run_at,'-')||' '||COALESCE(disabled_reason,'') FROM pipeline_schedules`}
	agents := kind{"agents", agent, `SELECT schedule_enabled||' '||COALESCE(schedule_next_run,'-') FROM agents WHERE id='a1'`}
	issues := kind{"recurring_issues", issue, `SELECT enabled||' '||next_run FROM recurring_issues`}
	version := func(hash string) string {
		return `INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id) VALUES('v7','p1',7,'{}','` + hash + `','user','u1');UPDATE pipeline_schedules SET target_pipeline_version=7;`
	}
	// Seed the three schedule kinds once, before changing individual columns.
	copies := make(map[string]func(*testing.T) (string, string))
	for _, k := range []kind{routine, agents, issues} {
		dbPath, snapshot := copyFixture(t, original, originalSnapshot)
		for _, path := range []string{dbPath, snapshot} {
			execAt(t, path, `PRAGMA foreign_keys=OFF;`+k.seed)
		}
		copies[k.table] = func(t *testing.T) (string, string) { return copyFixture(t, dbPath, snapshot) }
	}
	t.Run("memory revision alone keeps the agent schedule", func(t *testing.T) {
		dbPath, snapshot := copies[agents.table](t)
		execAt(t, dbPath, `UPDATE agents SET memory_revision=memory_revision+1 WHERE id='a1'`)
		before := column(t, snapshot, agents.state)
		require.Equal(t, "1 2026-12-01T03:00:00Z", before)
		preview, err := CompareSnapshotAccess(dbPath, snapshot)
		require.NoError(t, err)
		require.Empty(t, preview.Work.Schedules)
		require.Empty(t, preview.Work.Agents)
		result, err := RestoreSnapshotReport(dbPath, snapshot)
		require.NoError(t, err)
		require.Empty(t, result.Work.Schedules)
		require.Empty(t, result.Work.Agents)
		require.Equal(t, before, column(t, dbPath, agents.state))
	})
	seen := map[string]bool{}
	for _, tc := range []struct {
		kind
		column, value string
	}{
		{routine, "target_pipeline_version", "7"},
		{routine, "cron_expr", "'0 * * * *'"},
		{routine, "timezone", "'Europe/Prague'"},
		{routine, "inputs_json", `'{"a":1}'`},
		{routine, "catchup_policy", "'all'"},
		{routine, "spread_seconds", "60"},
		{routine, "spread_offset_seconds", "5"},
		{routine, "wake_pipeline_id", "NULL"},
		{routine, "wake_inputs_json", `'{"a":1}'`},
		{routine, "wake_fail_closed", "1"},
		{routine, "max_consecutive_failures", "9"},
		{routine, "chat_origin_id", "'o1'"},
		{routine, "creator_member_id", "'m9'"},
		{routine, "creator_set_at", "'2026-12-20'"},
		{agents, "schedule_cron", "'0 * * * *'"},
		{agents, "schedule_prompt", "'delete'"},
		{issues, "title", "'Daily'"},
		{issues, "description", "'more'"},
		{issues, "priority", "'high'"},
		{issues, "project_id", "'x'"},
		{issues, "milestone_id", "'x'"},
		{issues, "labels_json", `'["a"]'`},
		{issues, "cron_expression", "'0 * * * *'"},
		{issues, "created_by", "'u2'"},
		{issues, "chat_origin_id", "'o1'"},
		{routine, "definition of the routine", `UPDATE pipelines SET definition_hash='new' WHERE id='p1'`},
		{routine, "definition of the check before it", `UPDATE pipelines SET definition_hash='new' WHERE id='p2'`},
	} {
		t.Run(tc.table+"/"+tc.column, func(t *testing.T) {
			seen[tc.table+"."+tc.column] = true
			dbPath, snapshot := copies[tc.table](t)
			change := tc.value
			if !strings.HasPrefix(change, "UPDATE") {
				change = `UPDATE ` + tc.table + ` SET ` + tc.column + `=` + tc.value
			}
			execAt(t, dbPath, `PRAGMA foreign_keys=OFF;`+change)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Empty(t, access.Returns)
			result, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Len(t, access.Work.Schedules, 1)
			require.Equal(t, access.Work.Schedules, result.Work.Schedules)
			require.Contains(t, result.Work.Schedules[0], "changed since the snapshot (")
			require.Contains(t, result.Work.Schedules[0], tc.column)
			require.Contains(t, result.Work.Schedules[0], "review it and turn it on again")
			got := column(t, dbPath, tc.state)
			switch tc.table {
			case "pipeline_schedules":
				require.Equal(t, "0 - "+scheduleOffNote, got)
			case "agents":
				require.Equal(t, "0 -", got)
			default:
				at, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(got, "0 "))
				require.NoError(t, err)
				require.True(t, at.After(time.Now()), got)
			}
		})
	}
	// These stop the restore, or are set together with one that is tested.
	other := map[string]bool{"pipeline_schedules.activation": true, "pipeline_schedules.creator_kind": true}
	for _, name := range []string{"pipeline_schedules.workspace_id", "pipeline_schedules.target_pipeline_id", "pipeline_schedules.creator_user_id",
		"agents.workspace_id", "agents.crew_id", "recurring_issues.workspace_id", "recurring_issues.crew_id", "recurring_issues.assignee_type", "recurring_issues.assignee_id"} {
		other[name] = true
	}
	for _, kind := range scheduleKinds {
		for _, name := range strings.Fields(kind.does) {
			require.True(t, seen[kind.table+"."+name] || other[kind.table+"."+name], "%s.%s has no test", kind.table, name)
		}
	}

	for _, tc := range []struct{ name, seed, now, off, agents string }{
		{"what a run writes", routine.seed, `UPDATE pipeline_schedules SET name='Other',last_run_at='2026-12-20',last_status='FAILED',wake_check_count=9,last_missed_count=2,updated_at='2026-12-20'`, "", ""},
		{"what a run of an issue writes", issue, `UPDATE recurring_issues SET last_run='2026-12-20',run_count=9,updated_at='2026-12-20'`, "", ""},
		{"a fixed version, and the routine changed", routine.seed + version("h7"), `UPDATE pipelines SET definition_hash='new' WHERE id='p1'`, "", ""},
		{"the fixed version itself", routine.seed + version("h7"), `UPDATE pipeline_versions SET definition_hash='new'`, "definition of the routine", ""},
		{"the fixed version is missing on both sides, and the routine changed", routine.seed + `UPDATE pipeline_schedules SET target_pipeline_version=7;`, `UPDATE pipelines SET definition_hash='new' WHERE id='p1'`, "", ""},
		{"the fixed version is missing today", routine.seed + version("d1"), `DELETE FROM pipeline_versions`, "definition of the routine", ""},
		{"an agent set up in another way", agent, `UPDATE agents SET system_prompt_legacy='private words' WHERE id='a1'`, "", " in "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.seed+tc.now)
			execAt(t, snapshot, tc.seed)
			result, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Contains(t, strings.Join(result.Work.Schedules, ";"), tc.off)
			require.Equal(t, tc.off == "", len(result.Work.Schedules) == 0)
			require.Contains(t, strings.Join(result.Work.Agents, ";"), tc.agents)
			require.Equal(t, tc.agents == "", len(result.Work.Agents) == 0)
			require.NotContains(t, strings.Join(result.Work.Agents, ";"), "private words")
		})
	}
}

// The count of failures in a row switches a schedule off, so it does not start
// again from an older one.
func TestRestoreSnapshotKeepsTheFailuresOfASchedule(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct{ now, then, want string }{{"4", "1", "4"}, {"0", "3", "3"}} {
		dbPath, snapshot := copyFixture(t, original, originalSnapshot)
		execAt(t, dbPath, routineSchedule+`UPDATE pipeline_schedules SET consecutive_failures=`+tc.now)
		execAt(t, snapshot, routineSchedule+`UPDATE pipeline_schedules SET consecutive_failures=`+tc.then)
		_, err := RestoreSnapshotReport(dbPath, snapshot)
		require.NoError(t, err)
		require.Equal(t, tc.want, column(t, dbPath, `SELECT enabled*consecutive_failures FROM pipeline_schedules`))
	}
}

func TestRestoreSnapshotSaysWhenOnlyTheCheckStarted(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, dbPath, routineSchedule+`INSERT INTO pipeline_run_idempotency(workspace_id,pipeline_id,idempotency_key,run_id,expires_at) VALUES('w1','p1','`+testScheduleKey("sched-wake")+`','x','2026-12-02')`)
	execAt(t, snapshot, routineSchedule)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Len(t, access.Work.Skipped, 1)
	require.Contains(t, access.Work.Skipped[0], "Nightly")
	require.Contains(t, access.Work.Skipped[0], "at 2026-12-01T03:00:00Z")
}

// Clients choose keys in the table where a recurring issue is reserved. Only the
// reservation of this issue for this time goes, all else still finds its run.
func TestRestoreSnapshotFreesOnlyTheReservationOfAnIssue(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	const next = "2026-12-01T04:00:00+01:00" // the key has the text, not the instant
	key := scheduleKey("recurring_issue", "r1", next)
	row := func(workspace, pipeline, key, run string) string {
		return `INSERT INTO pipeline_run_idempotency(workspace_id,pipeline_id,idempotency_key,run_id,expires_at) VALUES('` + workspace + `','` + pipeline + `','` + key + `','` + run + `','2099-01-01');`
	}
	issue := `INSERT INTO recurring_issues(id,workspace_id,crew_id,title,cron_expression,next_run) VALUES('r1','w1','c1','Weekly','0 3 * * *','` + next + `');`
	execAt(t, dbPath, issue+row("w1", "r1", key, "r1"))
	execAt(t, snapshot, issue+row("w1", "r1", key, "r1")+
		row("w1", "p1", "recurring_issue-export", "kept-1")+
		row("w1", "p1", key, "kept-2")+
		row("w1", "r1", scheduleKey("recurring_issue", "r1", "2026-12-01T03:00:00.000000000Z"), "kept-3")+
		row("w2", "r1", key, "kept-4"))
	_, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, "kept-1 kept-2 kept-3 kept-4", column(t, dbPath, `SELECT group_concat(run_id,' ') FROM (SELECT run_id FROM pipeline_run_idempotency ORDER BY run_id)`))
}
