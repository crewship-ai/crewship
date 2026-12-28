package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// SnapshotWork is the work a snapshot holds and what restoring it does with it.
type SnapshotWork struct {
	Stopped []string // ended in the restored copy; somebody has to start it again
	Resend  []string // chat messages that wait until their author sends them
	Held    []string // waits behind a hold until an administrator resumes it
	Holds   []string // the holds the restored server starts with

	Services []SnapshotService // stay stopped until somebody starts them
	Backups  []string          // backup plans that are switched off, with the reason
	Moved    []string          // schedules that ran since and go on from their next time

	Schedules []string // switched off, with the reason
	Skipped   []string // times of routines of which only the check before is known to have started
	Agents    []string // with a schedule, and set up in another way since

	Retention []SnapshotRetention // how long data is kept, where it differs

	// Ended are the rows behind Stopped and Resend by table. It is filled when
	// the copy was changed and goes to the restore record.
	Ended map[string][]string
}

// Repeats reports whether anything could have an outside effect twice.
func (w SnapshotWork) Repeats() bool { return len(w.Stopped)+len(w.Resend)+len(w.Held) > 0 }

// HeldAll reports whether everything is on hold, not only single features.
func (w SnapshotWork) HeldAll() bool { return slices.Contains(w.Holds, "all") }

// snapshotWorkError says that some work could not be kept from starting.
type snapshotWorkError struct{ err error }

func (e *snapshotWorkError) Error() string { return e.err.Error() }
func (e *snapshotWorkError) Unwrap() error { return e.err }

// snapshotStopNote is what a person reads on work the restore ended.
const snapshotStopNote = "Stopped when the server was restored from a snapshot. Check what it already did, then start it again."

// workKind is work an older server would start by itself. That server knows the
// holds, but it does not ask them before every start, so this work is ended in
// the copy with the states the older server writes itself. Its rows are listed
// in temp.ended first, so that ending one table does not change what the next
// statement sees.
type workKind struct {
	what, table string
	id          string // how the restore record names a row
	possible    string // rows that may be open, by columns of the table alone
	open        string // which of them would go on; may use the tables in with
	with        string // tables and columns that ending needs, "table" or "table.column"
	resend      bool
	mark        string // set when open also depends on @today, see todayWork
	end         []string
	check       []workCheck
}

// workCheck counts what must not be left in a table that another step or a
// trigger changes. An older version may not have the table.
type workCheck struct {
	what, table, count string
	args               []any
}

const (
	openMissions = `(status='IN_PROGRESS' OR (status='REVIEW' AND EXISTS(SELECT 1 FROM issue_executions x WHERE x.mission_id=missions.id AND x.stage IN ('working','reviewing'))))`
	// The rest of the assignments belongs to work_items, which wait for the hold.
	openAssignments = `status IN ('PENDING','QUEUED','RUNNING') AND NOT EXISTS(SELECT 1 FROM work_items w WHERE w.source='assignment' AND w.domain_kind='assignment' AND w.domain_id=assignments.id)`
)

// Work that waits for the hold on the queue starts as soon as somebody lifts
// it. It goes on waiting only when today it is the same wait as in the snapshot:
// the mark holds everything that a start, an attempt, a cancellation or a new
// date changes, and it has to be equal. No value stands for another one.
// Whatever differs, or is not there today, is ended.
const (
	unfinishedItem = `state IN ('queued','starting','running','waiting','retry_wait','needs_reconciliation')`
	itemMark       = `json_array(state,state_reason,generation,attempts,eligible_at,deadline_at,updated_at,source,domain_kind,domain_id,agent_id,authorized_by_user_id,authorized_scope,target_revision,input_json,
		(SELECT json_group_array(json_array(t.run_id,t.generation,t.runtime_phase,t.lease_expires_at,t.heartbeat_at,t.ended_at,t.cancel_requested_at,t.run_status)) FROM (SELECT * FROM work_attempts WHERE work_id=work_items.id ORDER BY attempt) t),
		(SELECT json_array(a.status,a.cancel_requested_at,a.assigned_to_id) FROM assignments a WHERE work_items.domain_kind='assignment' AND a.id=work_items.domain_id AND a.workspace_id=work_items.workspace_id))`
	itemMarkColumns = "work_attempts.runtime_phase work_attempts.cancel_requested_at work_attempts.run_status assignments.cancel_requested_at "
	waitingStart    = `(status='pending' OR (status='fired' AND COALESCE(fired_run_id,'')='' AND COALESCE(reason_code,'')<>'recovery_unknown'))`
	startMark       = `json_array(status,fired_run_id,run_id,reason_code,dispatch_attempts,next_attempt_at,last_error,fire_at,due_at,expires_at,debounce_max_at,updated_at,pipeline_id,pinned_version,inputs_json,invoking_user_id,invocation_authority)`
	unsentNotice    = `status IN ('pending','failed') AND attempts<5`
	noticeMark      = `json_array(status,attempts,error,sent_at,updated_at,channel_id,user_id)`
)

// todayWork reads, by table and id, the marks of the work that waits today.
// Work does not wait when its cancellation was asked for, or when the
// assignment it belongs to is missing, over or cancelled.
var todayWork = []struct{ table, mark, where string }{
	{"work_items", itemMark, unfinishedItem + `
		AND NOT EXISTS(SELECT 1 FROM work_attempts t WHERE t.work_id=work_items.id AND t.generation=work_items.generation AND t.cancel_requested_at IS NOT NULL)
		AND (domain_kind<>'assignment' OR EXISTS(SELECT 1 FROM assignments a WHERE a.id=work_items.domain_id AND a.workspace_id=work_items.workspace_id AND a.cancel_requested_at IS NULL AND a.status IN ('PENDING','QUEUED','RUNNING')))`},
	{"pending_runs", startMark, waitingStart},
	{"notification_deliveries", noticeMark, unsentNotice},
}

func readTodayWork(db *sql.DB) (map[string]map[string]string, error) {
	today := map[string]map[string]string{}
	for _, kind := range todayWork {
		columns, err := columnSet(db, kind.table)
		if err != nil {
			return nil, err
		}
		if len(columns) == 0 {
			continue
		}
		marks := map[string]string{}
		rows, err := db.Query(`SELECT id,` + kind.mark + ` FROM ` + kind.table + ` WHERE ` + kind.where) // nosemgrep: gosql-sqli — constants
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, mark string
			if err := rows.Scan(&id, &mark); err != nil {
				_ = rows.Close()
				return nil, err
			}
			marks[id] = mark
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		today[kind.table] = marks
	}
	return today, nil
}

// notWaitingToday is true for rows of the snapshot that are not the same wait
// today, or not there.
func notWaitingToday(mark string) string {
	// Outside of json_each, which has a column id of its own.
	return ` AND id||char(10)||` + mark + ` NOT IN (SELECT key||char(10)||value FROM json_each(@today))`
}

// today gives @today to the statements of a kind that need it.
func (k workKind) today(current currentWork) ([]any, error) {
	if k.mark == "" {
		return nil, nil
	}
	marks := current.today[k.table]
	if marks == nil {
		marks = map[string]string{}
	}
	data, err := json.Marshal(marks)
	return []any{sql.Named("today", string(data))}, err
}

// endItems ends work items the way the older server does: the attempt closes,
// the history gets a line, and a failed item is never claimed again.
func endItems(ids string) []string {
	return []string{
		`INSERT INTO work_events(work_id,seq,at,from_state,to_state,generation,reason) SELECT id,(SELECT COALESCE(max(e.seq),0)+1 FROM work_events e WHERE e.work_id=work_items.id),@now,state,'failed',generation,@note FROM work_items WHERE ` + unfinishedItem + ` AND id IN ` + ids,
		`UPDATE work_attempts SET ended_at=@now,end_reason=@note WHERE ended_at IS NULL AND work_id IN (SELECT id FROM work_items WHERE ` + unfinishedItem + ` AND id IN ` + ids + `)`,
		`UPDATE work_items SET state='failed',state_reason=@note,updated_at=@now,terminal_at=@now WHERE ` + unfinishedItem + ` AND id IN ` + ids,
	}
}

func workKinds() []workKind {
	const (
		endedPrivate  = `(SELECT id FROM temp.ended WHERE tbl='restricted_workflow_jobs')`
		endedItems    = `(SELECT id FROM temp.ended WHERE tbl='work_items')`
		itemColumns   = "work_items.terminal_at work_items.state_reason work_items.generation work_attempts.end_reason work_events.reason "
		endedRuns     = `(SELECT id FROM temp.ended WHERE tbl='pipeline_runs')`
		endedMissions = `(SELECT id FROM temp.ended WHERE tbl='missions')`
		cards         = `kind='waitpoint' AND state<>'resolved' AND source_id IN (SELECT token FROM pipeline_waitpoints WHERE pipeline_run_id IN ` + endedRuns + `)`
	)
	rows := func(table string) string {
		return ` WHERE rowid IN (SELECT row FROM temp.ended WHERE tbl='` + table + `')`
	}
	return []workKind{
		{
			what: "routine run", table: "pipeline_runs", id: "id",
			possible: `status IN ('queued','running','waiting')`, open: `status IN ('queued','running','waiting')`,
			with: "pipeline_runs.ended_at pipeline_runs.error_message pipeline_runs.outcome pipeline_waitpoints.decided_at inbox_items.resolved_action",
			end: []string{
				`UPDATE inbox_items SET state='resolved',resolved_at=COALESCE(resolved_at,@now),resolved_action=COALESCE(resolved_action,'cancelled'),updated_at=@now WHERE ` + cards,
				`UPDATE pipeline_waitpoints SET status='cancelled',decided_at=@now WHERE status='pending' AND pipeline_run_id IN ` + endedRuns,
				`UPDATE pipeline_runs SET status='interrupted',ended_at=COALESCE(ended_at,@now),error_message=@note,outcome=COALESCE(outcome,'FAILED'),updated_at=@now` + rows("pipeline_runs"),
			},
			check: []workCheck{
				{what: "approvals and events of stopped runs", table: "pipeline_waitpoints", count: `SELECT count(*) FROM pipeline_waitpoints WHERE status='pending' AND pipeline_run_id IN ` + endedRuns},
				{what: "inbox cards of stopped runs", table: "inbox_items", count: `SELECT count(*) FROM inbox_items WHERE ` + cards},
				// A trigger ends these together with the run.
				{what: "waits of stopped runs", table: "pipeline_signal_waits", count: `SELECT count(*) FROM pipeline_signal_waits WHERE status IN ('pending','delivered') AND run_id IN ` + endedRuns},
			},
		},
		{
			// Also an issue held by a person: the older server starts the loop of
			// every issue in progress without asking who holds it.
			what: "mission or issue in progress", table: "missions", id: "id", possible: `status IN ('IN_PROGRESS','REVIEW')`, open: openMissions,
			with: "missions.completed_at issue_executions.stage mission_tasks.error_message mission_comments.author_type",
			end: []string{
				`UPDATE mission_tasks SET status='FAILED',error_message=@note,updated_at=@now,completed_at=@now WHERE status IN ('IN_PROGRESS','AWAITING_APPROVAL') AND mission_id IN ` + endedMissions,
				`INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) SELECT 'm_'||lower(hex(randomblob(12))),id,'agent',lead_agent_id,@note,@now,@now FROM missions` + rows("missions"),
				`UPDATE missions SET status='FAILED',updated_at=@now,completed_at=@now` + rows("missions"),
			},
			check: []workCheck{
				// A trigger closes the round together with its issue.
				{what: "open rounds of stopped issues", table: "issue_executions", count: `SELECT count(*) FROM issue_executions WHERE stage IN ('working','reviewing') AND mission_id IN ` + endedMissions},
				{what: "open steps of stopped missions", table: "mission_tasks", count: `SELECT count(*) FROM mission_tasks WHERE status IN ('IN_PROGRESS','AWAITING_APPROVAL') AND mission_id IN ` + endedMissions},
			},
		},
		{
			what: "assignment", table: "assignments", id: "id", possible: `status IN ('PENDING','QUEUED','RUNNING')`, open: openAssignments,
			with: "assignments.finished_at assignments.error_message assignments.outcome work_items.domain_id",
			end:  []string{`UPDATE assignments SET status='FAILED',error_message=@note,finished_at=@now,outcome='FAILED'` + rows("assignments")},
		},
		{
			what: "reply of an agent in a conversation", table: "workspace_conversation_agent_jobs", id: "id", possible: `state IN ('pending','queued')`, open: `state IN ('pending','queued')`,
			with: "workspace_conversation_agent_jobs.error",
			end:  []string{`UPDATE workspace_conversation_agent_jobs SET state='failed',error=@note,updated_at=@now` + rows("workspace_conversation_agent_jobs")},
		},
		{
			// The jobs of the other kind only finish writing history.
			what: "mention of an agent", table: "issue_mutation_outbox", id: "id", possible: `state IN ('pending','processing')`, open: `state IN ('pending','processing') AND kind='mention'`,
			with: "issue_mutation_outbox.kind issue_mutation_outbox.failed_at issue_mutation_outbox.failure_code",
			end:  []string{`UPDATE issue_mutation_outbox SET state='failed',failed_at=@now,failure_code='restore_interrupted',lease_token=NULL,lease_expires_at=NULL,last_error=@note` + rows("issue_mutation_outbox")},
		},
		{
			// It starts the agent when its next run on the issue ends.
			what: "mention waiting for the next run of an agent", table: "mission_comment_mentions", id: "id", possible: `state='pending'`, open: `state='pending'`,
			with: "mission_comment_mentions.dispatch_state mission_comment_mentions.dispatch_detail",
			end:  []string{`UPDATE mission_comment_mentions SET state='failed',dispatch_state='refused',dispatch_detail=@note` + rows("mission_comment_mentions")},
		},
		{
			what: "queued chat message", table: "chat_queued_messages", id: "id", possible: `state IN ('queued','starting')`, open: `state IN ('queued','starting')`, resend: true,
			with: "chat_queued_messages.updated_at",
			end:  []string{`UPDATE chat_queued_messages SET state='paused',updated_at=@now` + rows("chat_queued_messages")},
		},
		{
			// A queued one starts and an interrupted one is repeated once.
			what: "backup", table: "backup_runs", id: "id", possible: `status='running'`, open: `status='running'`,
			with: "backup_runs.phase backup_runs.next_attempt_at backup_runs.ended_at backup_runs.error",
			end:  []string{`UPDATE backup_runs SET status='interrupted',phase='',next_attempt_at=NULL,ended_at=@now,error=@note` + rows("backup_runs")},
		},
		{
			// Without the authority of its author the server only asks in the chat
			// to send the message again.
			what: "chat message waiting for a credential", table: "chat_credential_waits", id: "chat_id||'/'||message_id", possible: `1`, open: `authority<>''`, resend: true,
			with: "chat_credential_waits.authority",
			end:  []string{`UPDATE chat_credential_waits SET authority='',state='waiting',updated_at=@now` + rows("chat_credential_waits")},
		},
		{
			// It becomes a paused message in the chat.
			what: "answer waiting for the next turn of a chat", table: "chat_ask_followups", id: "escalation_id", possible: `state='pending'`, open: `state='pending' AND authority<>''`, resend: true,
			with: "chat_ask_followups.authority",
			end:  []string{`UPDATE chat_ask_followups SET authority='',updated_at=@now` + rows("chat_ask_followups")},
		},
		{
			what: "chat waiting for an approved address", table: "crew_network_request_runs", id: "request_id||'/'||run_id", possible: `1`, open: `wait_authority IS NOT NULL`, resend: true,
			with: "crew_network_request_runs.wait_authority crew_network_request_runs.wait_closed_reason",
			end:  []string{`UPDATE crew_network_request_runs SET wait_authority=NULL,wait_closed_reason=COALESCE(wait_closed_reason,'authority_changed')` + rows("crew_network_request_runs")},
		},
		{
			// It keeps the rights it was accepted with and is checked only against
			// the restored database, which knows no later cancellation. So none
			// goes on, whatever it is today. The work item has the id of the job.
			what: "private workflow", table: "restricted_workflow_jobs", id: "id", possible: `state IN ('pending','running')`, open: `state IN ('pending','running')`,
			with: itemColumns + "restricted_workflow_jobs.origin_attempt_id restricted_workflow_jobs.finished_at access_attempts.revoked_at",
			end: append(endItems(endedPrivate),
				`UPDATE access_attempts SET revoked_at=@now WHERE revoked_at IS NULL AND id IN (SELECT origin_attempt_id FROM restricted_workflow_jobs WHERE id IN `+endedPrivate+`)`,
				`UPDATE restricted_workflow_jobs SET state='failed',finished_at=@now`+rows("restricted_workflow_jobs")),
			check: []workCheck{
				{what: "queued items of private workflows", table: "work_items", count: `SELECT count(*) FROM work_items WHERE ` + unfinishedItem + ` AND id IN ` + endedPrivate},
				{what: "rights of stopped private workflows", table: "access_attempts", count: `SELECT count(*) FROM access_attempts WHERE revoked_at IS NULL AND id IN (SELECT origin_attempt_id FROM restricted_workflow_jobs WHERE id IN ` + endedPrivate + `)`},
			},
		},
		{
			// A private workflow is ended above.
			what: "queued work that was cancelled, done, started or changed since the snapshot", table: "work_items", id: "id", mark: itemMark,
			possible: unfinishedItem + ` AND domain_kind<>'restricted_workflow'`,
			open:     unfinishedItem + ` AND domain_kind<>'restricted_workflow'` + notWaitingToday(itemMark),
			with:     itemColumns + itemMarkColumns + "assignments.outcome assignments.finished_at assignments.work_projected_at",
			// Marked as projected, so the older server does not carry on from it.
			end: append(endItems(endedItems),
				`UPDATE assignments SET status='FAILED',error_message=@note,finished_at=@now,outcome='FAILED',work_projected_at=@now WHERE status IN ('PENDING','QUEUED','RUNNING') AND id IN (SELECT domain_id FROM work_items WHERE domain_kind='assignment' AND id IN `+endedItems+`)`),
		},
		{
			what: "delayed routine run that was cancelled, started or changed since the snapshot", table: "pending_runs", id: "id", mark: startMark,
			possible: `status='pending' OR (status='fired' AND COALESCE(fired_run_id,'')='')`, open: waitingStart + notWaitingToday(startMark),
			with: "pending_runs.reason_code pending_runs.last_error pending_runs.next_attempt_at pending_runs.dispatch_attempts pending_runs.run_id pending_runs.due_at pending_runs.pinned_version pending_runs.invocation_authority",
			end:  []string{`UPDATE pending_runs SET status='cancelled',reason_code='unknown',next_attempt_at=NULL,last_error=@note,updated_at=@now` + rows("pending_runs")},
		},
		{
			// After five attempts the older server gives up on a notification.
			what: "notification that was sent, dropped or tried again since the snapshot", table: "notification_deliveries", id: "id", mark: noticeMark,
			possible: unsentNotice, open: unsentNotice + notWaitingToday(noticeMark),
			with: "notification_deliveries.error notification_deliveries.updated_at",
			end:  []string{`UPDATE notification_deliveries SET status='failed',attempts=5,error=@note,updated_at=@now` + rows("notification_deliveries")},
		},
	}
}

// heldKind is work that every server with the holds keeps back while one is set.
type heldKind struct{ hold, what, table, where, with string }

func heldKinds() []heldKind {
	return []heldKind{
		{"queue", "queued work item", "work_items", `state IN ('queued','starting','running','waiting','retry_wait')`, ""},
		{"queue", "notification to send again", "notification_deliveries", `status IN ('pending','failed') AND attempts<5`, ""},
		// A start that was fired without a run goes back to the queue at boot.
		{"queue", "delayed routine run", "pending_runs", `status='pending' OR (status='fired' AND COALESCE(fired_run_id,'')='' AND COALESCE(reason_code,'')<>'recovery_unknown')`, "reason_code"},
		{"routines", "schedule of an agent", "agents", `schedule_enabled=1 AND deleted_at IS NULL`, "schedule_enabled"},
		{"routines", "schedule of a routine", "pipeline_schedules", `enabled=1 AND deleted_at IS NULL`, ""},
		{"routines", "recurring issue", "recurring_issues", `enabled=1`, ""},
		{"webhooks", "webhook of a routine", "pipeline_webhooks", `enabled=1 AND deleted_at IS NULL`, ""},
		{"webhooks", "webhook of an agent", "agents", `COALESCE(webhook_secret,'')<>'' AND deleted_at IS NULL`, "webhook_secret"},
	}
}

type snapshotHold struct {
	key, reason, detail, created string
	count                        int
}

// readHolds reads instance_holds. A schema without the table holds nothing.
func readHolds(db *sql.DB) (holds []snapshotHold, present bool, err error) {
	columns, err := columnSet(db, "instance_holds")
	if err != nil || len(columns) == 0 {
		return nil, false, err
	}
	rows, err := db.Query(`SELECT key,COALESCE(reason,''),COALESCE(count,0),COALESCE(detail,''),COALESCE(created_at,'') FROM instance_holds ORDER BY key`)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var hold snapshotHold
		if err := rows.Scan(&hold.key, &hold.reason, &hold.count, &hold.detail, &hold.created); err != nil {
			return nil, true, err
		}
		holds = append(holds, hold)
	}
	return holds, true, rows.Err()
}

// workPlan is what has to happen to the work of one snapshot.
type workPlan struct {
	SnapshotWork
	end        []workKind
	holds      []snapshotHold    // all rows instance_holds gets; nil when nothing has to wait
	backupsOff map[string]string // by id
	retention  []retentionChange
	schedules  schedulePlan
}

// planSnapshotWork reads what is open in the snapshot and which holds are set
// now. It fails when some of it could not be kept from starting by itself.
func planSnapshotWork(current currentWork, snapshot *sql.DB, now time.Time) (workPlan, error) {
	var plan workPlan
	services, err := readServices(snapshot)
	if err != nil {
		return plan, fmt.Errorf("services in the snapshot: %w", err)
	}
	if plan.Services, err = planServices(current.services, services); err != nil {
		return plan, err
	}
	backups, err := readBackupPlans(snapshot)
	if err != nil {
		return plan, fmt.Errorf("backup plans in the snapshot: %w", err)
	}
	plan.backupsOff = planBackups(current, backups)
	for _, backup := range plan.backupsOff {
		plan.Backups = append(plan.Backups, backup)
	}
	slices.Sort(plan.Backups)
	schedules, err := readSchedules(snapshot)
	if err != nil {
		return plan, fmt.Errorf("schedules in the snapshot: %w", err)
	}
	if plan.schedules, err = planSchedules(current.plans, schedules, plan.backupsOff, now); err != nil {
		return plan, err
	}
	plan.Skipped, plan.Agents = plan.schedules.skip, plan.schedules.agents
	for _, off := range plan.schedules.off {
		plan.Schedules = append(plan.Schedules, off.reason)
	}
	slices.Sort(plan.Schedules)
	moved := map[string]int{}
	for _, move := range plan.schedules.moves {
		if !move.silent {
			moved[move.what]++
		}
	}
	for _, kind := range scheduleKinds {
		if n := moved[kind.what]; n > 0 {
			plan.Moved = append(plan.Moved, fmt.Sprintf("%s: %d", kind.what, n))
		}
	}
	if plan.Retention, plan.retention, err = planRetention(current.retention, snapshot); err != nil {
		return plan, err
	}
	tables := map[string]map[string]bool{}
	has := func(name string) (bool, error) {
		table, column, _ := strings.Cut(name, ".")
		if _, ok := tables[table]; !ok {
			columns, err := columnSet(snapshot, table)
			if err != nil {
				return false, err
			}
			tables[table] = columns
		}
		if column == "" {
			return len(tables[table]) > 0, nil
		}
		return tables[table][column], nil
	}
	count := func(table, where string, args ...any) (n int, err error) {
		err = snapshot.QueryRow(`SELECT count(*) FROM `+table+` WHERE `+where, args...).Scan(&n) // nosemgrep: gosql-sqli — constants
		return n, err
	}
	ended := map[string]workKind{}
	for _, kind := range workKinds() {
		if ok, err := has(kind.table); err != nil {
			return plan, err
		} else if !ok {
			continue
		}
		possible, err := count(kind.table, kind.possible)
		if err != nil {
			return plan, fmt.Errorf("open work in %s: %w", kind.table, err)
		}
		if possible == 0 {
			continue
		}
		for _, name := range strings.Fields(kind.with) {
			if ok, err := has(name); err != nil {
				return plan, err
			} else if !ok {
				return plan, fmt.Errorf("the snapshot has open work in %s, and its version has no %s to end it with", kind.table, name)
			}
		}
		today, err := kind.today(current)
		if err != nil {
			return plan, err
		}
		n, err := count(kind.table, kind.open, today...)
		if err != nil {
			return plan, fmt.Errorf("open work in %s: %w", kind.table, err)
		}
		if n == 0 {
			continue
		}
		plan.end = append(plan.end, kind)
		ended[kind.table] = kind
		if line := fmt.Sprintf("%s: %d", kind.what, n); kind.resend {
			plan.Resend = append(plan.Resend, line)
		} else {
			plan.Stopped = append(plan.Stopped, line)
		}
	}

	waiting := map[string]int{}
	details := map[string][]string{}
	for _, kind := range heldKinds() {
		if ok, err := has(kind.table); err != nil {
			return plan, err
		} else if !ok {
			continue
		}
		where := kind.where
		if kind.with != "" {
			if ok, err := has(kind.table + "." + kind.with); err != nil {
				return plan, err
			} else if !ok && kind.table == "pending_runs" {
				where = `status='pending' OR (status='fired' AND COALESCE(fired_run_id,'')='')`
			} else if !ok {
				continue // the feature did not exist yet
			}
		}
		// What ends does not wait. The item of a private workflow ends with it.
		var args []any
		if end, ok := ended[kind.table]; ok && end.mark != "" {
			where = `(` + where + `) AND NOT (` + end.open + `)`
			if args, err = end.today(current); err != nil {
				return plan, err
			}
		}
		if _, ok := ended["restricted_workflow_jobs"]; ok && kind.table == "work_items" {
			where = `(` + where + `) AND id NOT IN (SELECT id FROM restricted_workflow_jobs WHERE state IN ('pending','running'))`
		}
		n, err := count(kind.table, where, args...)
		if err != nil {
			return plan, fmt.Errorf("waiting work in %s: %w", kind.table, err)
		}
		if n > 0 {
			line := fmt.Sprintf("%s: %d", kind.what, n)
			waiting[kind.hold] += n
			details[kind.hold] = append(details[kind.hold], line)
			plan.Held = append(plan.Held, line)
		}
	}

	stored, present, err := readHolds(snapshot)
	if err != nil {
		return plan, fmt.Errorf("holds in the snapshot: %w", err)
	}
	if !present {
		if len(current.holds) > 0 {
			return plan, errors.New("automations are on hold now, and the version of the snapshot has no holds")
		}
		if len(plan.Held) > 0 {
			return plan, fmt.Errorf("the version of the snapshot has no holds, and it would start by itself: %s", strings.Join(plan.Held, ", "))
		}
		return plan, nil
	}
	merged := map[string]snapshotHold{}
	for _, holds := range [][]snapshotHold{stored, current.holds} {
		for _, hold := range holds {
			merged[hold.key] = hold
		}
	}
	for key, n := range waiting {
		if _, ok := merged[key]; !ok {
			merged[key] = snapshotHold{key: key, reason: "snapshot restore", count: n, detail: strings.Join(details[key], ", "), created: now.UTC().Format(time.RFC3339)}
		}
	}
	for _, key := range []string{"all", "queue", "routines", "webhooks"} {
		if hold, ok := merged[key]; ok {
			plan.holds = append(plan.holds, hold)
			plan.Holds = append(plan.Holds, key)
			delete(merged, key)
		}
	}
	for key := range merged {
		return plan, fmt.Errorf("the hold %q is not known, so it cannot be kept", key)
	}
	return plan, nil
}

// clearedConsents and clearedRights are what somebody allowed one message or
// one run to do, and the open editors of runs. A consent has no expiry before a
// run takes it, and one that was used or withdrawn since would be valid again.
// Children come before their parents.
const (
	clearedConsents = "artifact_content_requests artifact_project_message_intents artifact_project_run_consents document_creation_consents document_iteration_intents craft_agent_confirmations artifact_message_refs"
	clearedRights   = "artifact_run_scope artifact_run_access artifact_unattended_run_access artifact_unattended_runs artifact_run_principals gridcraft_intents gridcraft_sessions mooring_session_owners"
)

// settleStagedWork ends or holds the work in the staged copy and removes the
// consents and rights of single messages and runs, all in one transaction.
func settleStagedWork(path string, current currentWork, now time.Time) (SnapshotWork, error) {
	staged, err := sql.Open("sqlite", path)
	if err != nil {
		return SnapshotWork{}, err
	}
	defer staged.Close()
	staged.SetMaxOpenConns(1)
	if _, err := staged.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		return SnapshotWork{}, err
	}
	plan, err := planSnapshotWork(current, staged, now)
	if err != nil {
		return SnapshotWork{}, err
	}
	present := map[string]map[string]bool{}
	for _, table := range strings.Fields(clearedConsents + " " + clearedRights + " chats") {
		if present[table], err = columnSet(staged, table); err != nil {
			return SnapshotWork{}, err
		}
	}
	tx, err := staged.Begin()
	if err != nil {
		return SnapshotWork{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var broken, brokenAfter int
	const violations = `SELECT count(*) FROM pragma_foreign_key_check`
	if err := tx.QueryRow(violations).Scan(&broken); err != nil {
		return SnapshotWork{}, fmt.Errorf("check references: %w", err)
	}
	stamp := tsformat.Format(now)
	if _, err := tx.Exec(`CREATE TEMP TABLE ended(tbl TEXT NOT NULL, row INTEGER NOT NULL, id TEXT NOT NULL)`); err != nil {
		return SnapshotWork{}, err
	}
	for _, kind := range plan.end {
		today, err := kind.today(current)
		if err != nil {
			return SnapshotWork{}, err
		}
		if _, err := tx.Exec(`INSERT INTO temp.ended(tbl,row,id) SELECT '`+kind.table+`',rowid,`+kind.id+` FROM `+kind.table+` WHERE `+kind.open, today...); err != nil { // nosemgrep: gosql-sqli — constants
			return SnapshotWork{}, fmt.Errorf("list %s: %w", kind.what, err)
		}
	}
	for _, kind := range plan.end {
		for _, statement := range kind.end {
			var args []any
			for name, value := range map[string]string{"now": stamp, "note": snapshotStopNote} {
				if strings.Contains(statement, "@"+name) {
					args = append(args, sql.Named(name, value))
				}
			}
			if _, err := tx.Exec(statement, args...); err != nil {
				return SnapshotWork{}, fmt.Errorf("end %s: %w", kind.what, err)
			}
		}
	}
	if len(plan.Services) > 0 {
		if err := stopServices(tx, current.services, plan.Services, stamp); err != nil {
			return SnapshotWork{}, err
		}
	}
	if len(plan.backupsOff) > 0 {
		if err := switchOffBackups(tx, current, plan.backupsOff, stamp); err != nil {
			return SnapshotWork{}, err
		}
	}
	if err := moveSchedules(tx, current.plans, plan.schedules, plan.backupsOff, stamp, now); err != nil {
		return SnapshotWork{}, err
	}
	if len(plan.retention) > 0 {
		if err := keepLongerRetention(tx, current.retention, plan.retention, stamp); err != nil {
			return SnapshotWork{}, err
		}
	}
	if len(plan.holds) > 0 {
		if _, err := tx.Exec(`DELETE FROM instance_holds`); err != nil {
			return SnapshotWork{}, fmt.Errorf("set holds: %w", err)
		}
		for _, hold := range plan.holds {
			if _, err := tx.Exec(`INSERT INTO instance_holds(key,reason,count,detail,created_at) VALUES(?,?,?,?,?)`, hold.key, hold.reason, hold.count, hold.detail, hold.created); err != nil {
				return SnapshotWork{}, fmt.Errorf("set holds: %w", err)
			}
		}
	}
	// A consent also marks its chat as private to its author. Keep the mark of
	// a chat that has it only there.
	if len(present["document_creation_consents"]) > 0 && present["chats"]["private_artifact_author_user_id"] {
		if _, err := tx.Exec(`UPDATE chats SET private_artifact_author_user_id=CASE
				WHEN visibility='private' AND NOT EXISTS(SELECT 1 FROM document_creation_consents c WHERE c.chat_id=chats.id AND c.human_user_id IS NOT chats.created_by) THEN created_by ELSE '' END
			WHERE private_artifact_author_user_id IS NULL AND EXISTS(SELECT 1 FROM document_creation_consents c WHERE c.chat_id=chats.id)`); err != nil {
			return SnapshotWork{}, fmt.Errorf("keep private chats: %w", err)
		}
	}
	for _, table := range strings.Fields(clearedConsents + " " + clearedRights) {
		if len(present[table]) == 0 {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil { // nosemgrep: gosql-sqli — table names are constants
			return SnapshotWork{}, fmt.Errorf("remove consents of single messages and runs: %w", err)
		}
	}
	// Read the result back, for every kind of work and not only for what was
	// ended: a trigger that is missing or does something else must not leave or
	// open work that starts by itself.
	for _, kind := range workKinds() {
		var possible int
		if columns, err := columnSet(tx, kind.table); err != nil {
			return SnapshotWork{}, err
		} else if len(columns) == 0 {
			continue
		}
		if err := tx.QueryRow(`SELECT count(*) FROM ` + kind.table + ` WHERE ` + kind.possible).Scan(&possible); err != nil { // nosemgrep: gosql-sqli — constants
			return SnapshotWork{}, fmt.Errorf("check %s: %w", kind.what, err)
		}
		checks := slices.Clone(kind.check)
		if possible > 0 {
			today, err := kind.today(current)
			if err != nil {
				return SnapshotWork{}, err
			}
			checks = append(checks, workCheck{what: kind.what, table: kind.table, count: `SELECT count(*) FROM ` + kind.table + ` WHERE ` + kind.open, args: today})
		}
		for _, check := range checks {
			var exists, left int
			if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, check.table).Scan(&exists); err != nil {
				return SnapshotWork{}, err
			}
			if exists == 0 {
				continue
			}
			if err := tx.QueryRow(check.count, check.args...).Scan(&left); err != nil {
				return SnapshotWork{}, fmt.Errorf("check %s: %w", check.what, err)
			}
			if left > 0 {
				return SnapshotWork{}, fmt.Errorf("%s: %d would still be open", check.what, left)
			}
		}
	}
	if plan.Ended, err = endedRows(tx); err != nil {
		return SnapshotWork{}, err
	}
	if err := tx.QueryRow(violations).Scan(&brokenAfter); err != nil {
		return SnapshotWork{}, fmt.Errorf("check references: %w", err)
	}
	if brokenAfter > broken {
		return SnapshotWork{}, fmt.Errorf("check references: %d rows lost what they refer to", brokenAfter-broken)
	}
	if err := tx.Commit(); err != nil {
		return SnapshotWork{}, err
	}
	if _, err := staged.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return SnapshotWork{}, fmt.Errorf("checkpoint staged db: %w", err)
	}
	return plan.SnapshotWork, staged.Close()
}

// endedRows reads which rows were ended, by table.
func endedRows(tx *sql.Tx) (map[string][]string, error) {
	rows, err := tx.Query(`SELECT tbl,id FROM temp.ended ORDER BY tbl,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ended := map[string][]string{}
	for rows.Next() {
		var table, id string
		if err := rows.Scan(&table, &id); err != nil {
			return nil, err
		}
		ended[table] = append(ended[table], id)
	}
	return ended, rows.Err()
}

// currentWork is what people put on hold or stopped in the current database.
type currentWork struct {
	holds    []snapshotHold
	services serviceState // also says when nothing could be read
	backups  map[string]backupPlan
	plans    scheduleState
	today    map[string]map[string]string // what waits in the queue, by table and id; nothing when it is not known

	retention map[string]workspaceRetention // by workspace
	unread    error                         // why the database that is there could not be read
	damaged   bool                          // the database has damage that does not stop the restore
	repair    snapshotRepair
}

// readCurrentWork reads what is on hold or stopped now. When that cannot be
// read, everything stays on hold and every service stays stopped.
func readCurrentWork(dbPath string, now time.Time) currentWork {
	unknown := currentWork{
		holds:    []snapshotHold{{key: "all", reason: "snapshot restore", detail: "the holds of the replaced database could not be read", created: now.UTC().Format(time.RFC3339)}},
		services: serviceState{unknown: true},
	}
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			unknown.holds = nil
		}
		return unknown
	}
	unknown.unread = errors.New("the current database could not be read again")
	db, err := sql.Open("sqlite", currentPath(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return unknown
	}
	defer db.Close()
	current := currentWork{}
	if current.holds, _, err = readHolds(db); err != nil {
		return unknown
	}
	if current.services, err = readServices(db); err != nil {
		return unknown
	}
	if current.backups, err = readBackupPlans(db); err != nil {
		return unknown
	}
	if current.plans, err = readSchedules(db); err != nil {
		return unknown
	}
	if current.today, err = readTodayWork(db); err != nil {
		return unknown
	}
	if current.retention, _, err = readRetention(db, false); err != nil {
		return unknown
	}
	return current
}

// SnapshotRestore says what a restore did.
type SnapshotRestore struct {
	Tokens    SnapshotCLITokens
	Work      SnapshotWork
	Files     SnapshotFiles // copied aside before the swap
	Chats     SnapshotChats
	Composio  SnapshotComposio
	Ended     SnapshotEndedLinks
	Suspended int    // accounts that stay suspended
	Previous  string // the copy of the replaced database
	Record    string // the record of this restore
	Unsynced  error  // the snapshot is in place, but a power failure now could undo that
}

// writeRestoreRecord leaves a record beside the database. The history inside
// the restored database knows nothing about the restore or about what happened
// after the snapshot, so the record cannot be only there.
func writeRestoreRecord(dbPath, snapshotPath string, result SnapshotRestore, now time.Time) (string, error) {
	record := struct {
		Restored  string              `json:"restored_at"`
		Database  string              `json:"database"`
		Snapshot  string              `json:"snapshot"`
		Previous  string              `json:"previous_database"`
		Holds     []string            `json:"holds"`
		Held      []string            `json:"held"`
		Stopped   []string            `json:"stopped"`
		Resend    []string            `json:"send_again"`
		Services  []SnapshotService   `json:"stopped_services"`
		Backups   []string            `json:"switched_off_backup_plans"`
		Moved     []string            `json:"moved_schedules"`
		Off       []string            `json:"switched_off_schedules"`
		Skipped   []string            `json:"skipped_after_check"`
		Agents    []string            `json:"agents_set_up_differently"`
		Windows   []SnapshotRetention `json:"retention"`
		Rows      map[string][]string `json:"rows"`
		Kept      int                 `json:"cli_tokens_kept"`
		Revoked   int                 `json:"cli_tokens_revoked"`
		Files     SnapshotFiles       `json:"files_copied_aside"`
		Chats     SnapshotChats       `json:"chats_kept_private"`
		Composio  SnapshotComposio    `json:"composio"`
		Ended     SnapshotEndedLinks  `json:"links_ended"`
		Suspended int                 `json:"accounts_kept_suspended"`
	}{
		now.UTC().Format(time.RFC3339), dbPath, snapshotPath, result.Previous, result.Work.Holds, result.Work.Held,
		result.Work.Stopped, result.Work.Resend, result.Work.Services, result.Work.Backups, result.Work.Moved, result.Work.Schedules, result.Work.Skipped, result.Work.Agents, result.Work.Retention, result.Work.Ended, result.Tokens.Kept, result.Tokens.Revoked, result.Files, result.Chats, result.Composio, result.Ended, result.Suspended,
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return "", err
	}
	return writeRestoreTemp(filepath.Dir(dbPath), filepath.Base(dbPath)+".restore-record-"+now.UTC().Format("20060102T150405Z")+"-*.json", append(data, '\n'))
}
