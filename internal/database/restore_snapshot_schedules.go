package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A schedule of the snapshot is due at the time it was due then. The older
// server catches up a time that has passed, so it would repeat what ran since.
// Every schedule goes on from the later of both times. It never goes back. One
// that does something else today, or at other times, is switched off instead.

// scheduleKind is a table of schedules. Every column that is not the key is in
// one of the lists: what the schedule does and when, what an agent is set up as,
// or what a run or a save writes and what only names it.
type scheduleKind struct {
	what, table, next, enabled, on, name string
	does, setup, rest                    string
}

var scheduleKinds = []scheduleKind{
	{
		what: "schedule of a routine", table: "pipeline_schedules", next: "next_run_at", enabled: "enabled", on: "enabled<>0 AND deleted_at IS NULL", name: "name",
		does: "workspace_id target_pipeline_id target_pipeline_version cron_expr timezone inputs_json catchup_policy spread_seconds spread_offset_seconds " +
			"wake_pipeline_id wake_inputs_json wake_fail_closed max_consecutive_failures activation chat_origin_id creator_kind creator_user_id creator_member_id creator_set_at",
		rest: "name enabled deleted_at next_run_at last_run_at last_status last_run_id last_skip_reason last_missed_count wake_check_count wake_fire_count " +
			"last_wake_at last_wake_status consecutive_failures disabled_reason created_at updated_at creator_setup_sha256",
	},
	{
		what: "schedule of an agent", table: "agents", next: "schedule_next_run", enabled: "schedule_enabled", on: "schedule_enabled<>0 AND deleted_at IS NULL", name: "slug",
		does: "workspace_id crew_id schedule_cron schedule_prompt",
		setup: "description role_title agent_role cli_adapter llm_provider llm_model system_prompt_legacy temperature max_tokens timeout_seconds tool_profile " +
			"cli_tools mcp_config_json memory_enabled memory_config lead_mode restricted_execution_profile",
		rest: "name slug status deleted_at schedule_enabled schedule_next_run schedule_last_run schedule_set_by_user_id schedule_set_by_member_id schedule_set_at " +
			"schedule_set_config_sha256 persona_revision memory_revision created_at updated_at created_by_user_id webhook_secret previous_webhook_secret previous_webhook_secret_expires_at " +
			"webhook_require_timestamp webhook_secret_set_by_user_id webhook_secret_set_by_member_id webhook_secret_set_at webhook_secret_set_config_sha256 " +
			"delegation_timeout_s max_delegation_depth max_parallel_delegates avatar_seed avatar_style avatar_svg avatar_svg_hash ephemeral expires_at expired_at " +
			"parent_lead_id hire_reason self_learning_enabled self_learning_set_by_user_id self_learning_set_at self_learning_reason suggested_prompts ask_forms",
	},
	{
		what: "recurring issue", table: "recurring_issues", next: "next_run", enabled: "enabled", on: "enabled<>0", name: "title",
		does: "workspace_id crew_id title description priority project_id milestone_id assignee_type assignee_id labels_json cron_expression created_by chat_origin_id",
		rest: "enabled next_run last_run run_count created_at updated_at",
	},
	{
		// planBackups switches these off.
		what: "backup plan", table: "backup_plans", next: "next_run_at", enabled: "enabled", on: "enabled<>0", name: "name",
		rest: backupPlanFields + " name enabled next_run_at last_run_at created_at created_by updated_at updated_by",
	},
}

// The routine itself is part of what a schedule does: without a fixed version it
// runs the current one, and with one that is missing it does not run.
const (
	routineRuns = `CASE WHEN target_pipeline_version IS NULL THEN (SELECT p.definition_hash FROM pipelines p WHERE p.id=target_pipeline_id) ` +
		`ELSE (SELECT v.definition_hash FROM pipeline_versions v WHERE v.pipeline_id=target_pipeline_id AND v.version=target_pipeline_version) END`
	wakeRuns = `(SELECT p.definition_hash FROM pipelines p WHERE p.id=wake_pipeline_id)`
)

type schedule struct {
	name, next  string
	on          bool
	does, setup map[string]string // by column
	failures    int               // in a row; the older server switches off after too many
}

func (s schedule) text(column string) string { return strings.TrimPrefix(s.does[column], "=") }

// all says that it makes up for every missed time. With a check before the run
// it makes up for one time only.
func (s schedule) all() bool {
	return s.text("catchup_policy") == "all" && s.text("wake_pipeline_id") == ""
}

// differ names the columns that both know and that differ.
func differ(a, b map[string]string) []string {
	var names []string
	for name, value := range a {
		if other, known := b[name]; known && other != value {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

type scheduleState struct {
	schedules map[string]map[string]schedule // by table and id
	// taken are the times of routines that were accepted. The schedule moves on
	// only after the run, so a server that stopped in between leaves the time
	// behind. The other kinds move on in the transaction that accepts.
	taken map[string]bool
}

// scheduleMove is a new next time. It is silent when the instant stays, or the
// schedule is off.
type scheduleMove struct {
	what, table, column, id, next string
	silent                        bool
}

type scheduleOff struct {
	kind             scheduleKind
	id, next, reason string
}

// reservation is what the older server writes before it creates a recurring
// issue, for exactly this time.
type reservation struct{ workspace, id, key string }

type schedulePlan struct {
	reserved []reservation
	moves    []scheduleMove
	failed   map[string]int // failures in a row that today knows and the snapshot does not, by id
	off      []scheduleOff
	skip     []string // only the check before the run is known to have started
	agents   []string // set up in another way since
}

func readSchedules(db querier) (scheduleState, error) {
	state := scheduleState{schedules: map[string]map[string]schedule{}, taken: map[string]bool{}}
	for _, kind := range scheduleKinds {
		columns, err := columnSet(db, kind.table)
		if err != nil {
			return state, err
		}
		if !columns[kind.next] {
			continue
		}
		var names, values []string
		for i, list := range []string{kind.does, kind.setup} {
			for _, column := range strings.Fields(list) {
				if columns[column] {
					names = append(names, []string{"", "setup "}[i]+column)
					values = append(values, `COALESCE('='||`+column+`,'')`)
				}
			}
		}
		if columns["target_pipeline_version"] {
			names, values = append(names, "definition of the routine"), append(values, `COALESCE(`+routineRuns+`,'')`)
		}
		if columns["wake_pipeline_id"] {
			names, values = append(names, "definition of the check before it"), append(values, `COALESCE(`+wakeRuns+`,'')`)
		}
		failures := `0`
		if columns["consecutive_failures"] {
			failures = `COALESCE(consecutive_failures,0)`
		}
		query := `SELECT ` + strings.Join(append([]string{`id`, kind.name + `||COALESCE((SELECT ' in '||w.slug FROM workspaces w WHERE w.id=workspace_id),'')`,
			`COALESCE(` + kind.next + `,'')`, `COALESCE(` + kind.on + `,0)`, failures}, values...), `,`) + ` FROM ` + kind.table
		if kind.table == "backup_plans" {
			query = `SELECT id,name,COALESCE(next_run_at,''),enabled<>0,0 FROM backup_plans`
		}
		rows, err := db.Query(query) // nosemgrep: gosql-sqli — constants
		if err != nil {
			return state, fmt.Errorf("read %s: %w", kind.table, err)
		}
		found := map[string]schedule{}
		for rows.Next() {
			var id string
			one := schedule{does: map[string]string{}, setup: map[string]string{}}
			texts := make([]string, len(names))
			into := []any{&id, &one.name, &one.next, &one.on, &one.failures}
			for i := range texts {
				into = append(into, &texts[i])
			}
			if err := rows.Scan(into...); err != nil {
				return state, errors.Join(err, rows.Close())
			}
			for i, name := range names {
				if column, setup := strings.CutPrefix(name, "setup "); setup {
					one.setup[column] = texts[i]
				} else {
					one.does[name] = texts[i]
				}
			}
			found[id] = one
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return state, fmt.Errorf("read %s: %w", kind.table, err)
		}
		state.schedules[kind.table] = found
	}
	for _, source := range []struct{ table, needs, query string }{
		{"pipeline_run_idempotency", "idempotency_key", `SELECT idempotency_key,'' FROM pipeline_run_idempotency WHERE idempotency_key LIKE 'sched-%'`},
		{"pending_runs", "id", `SELECT id,'' FROM pending_runs WHERE id LIKE 'pnd_sched-%'`},
		{"pipeline_runs", "due_at", `SELECT triggered_by_id,due_at FROM pipeline_runs WHERE triggered_via='schedule' AND triggered_by_id IS NOT NULL AND due_at IS NOT NULL`},
	} {
		columns, err := columnSet(db, source.table)
		if err != nil {
			return state, err
		}
		if !columns[source.needs] {
			continue
		}
		rows, err := db.Query(source.query)
		if err != nil {
			return state, fmt.Errorf("read %s: %w", source.table, err)
		}
		for rows.Next() {
			var key, due string
			if err := rows.Scan(&key, &due); err != nil {
				return state, errors.Join(err, rows.Close())
			}
			if due != "" {
				at, err := scheduleTime(due)
				if err != nil {
					return state, errors.Join(fmt.Errorf("a run of schedule %s: %w", key, err), rows.Close())
				}
				key = takenRun(key, at)
			}
			state.taken[key] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return state, fmt.Errorf("read %s: %w", source.table, err)
		}
	}
	return state, nil
}

func takenRun(id string, at time.Time) string { return fmt.Sprintf("%s\n%d", id, at.Unix()) }

// wasTaken says whether a routine was started or queued for this time, and
// whether at least the check before it was. The keys are those of pipeline.ScheduledFireIdempotencyKey.
func (s scheduleState) wasTaken(id string, at time.Time) (run, check bool) {
	key := func(kind string) string { return scheduleKey(kind, id, at.UTC().Format(time.RFC3339)) }
	run = s.taken[key("sched")] || s.taken["pnd_"+key("sched")] || s.taken[takenRun(id, at)]
	return run, run || s.taken[key("sched-wake")]
}

// scheduleKey is pipeline.ScheduledFireIdempotencyKey.
func scheduleKey(kind, id, bucket string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + id + "\x00" + bucket))
	return kind + "-" + hex.EncodeToString(sum[:16])
}

func scheduleTime(text string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05"} {
		if at, err := time.Parse(layout, text); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("the time %q cannot be read", text)
}

// sortable says whether the older server, which compares times as text, takes
// this one at the right moment.
func sortable(text string) bool {
	return len(text) > 10 && text[10] == 'T' && strings.HasSuffix(text, "Z")
}

// planSchedules says which schedules of the snapshot have to go on from a later
// time and which are switched off. When it cannot tell whether a time already
// ran, it fails. backupsOff are the backup plans that are switched off anyway.
func planSchedules(current, old scheduleState, backupsOff map[string]string, now time.Time) (schedulePlan, error) {
	plan := schedulePlan{failed: map[string]int{}}
	for _, kind := range scheduleKinds {
		for id, was := range old.schedules[kind.table] {
			if _, off := backupsOff[id]; off && kind.table == "backup_plans" {
				continue
			}
			is, exists := current.schedules[kind.table][id]
			if exists && is.does["workspace_id"] != was.does["workspace_id"] {
				return plan, fmt.Errorf("%s %s belongs to another workspace today", kind.what, id)
			}
			if kind.table == "recurring_issues" && was.next != "" {
				plan.reserved = append(plan.reserved, reservation{was.text("workspace_id"), id, scheduleKey("recurring_issue", id, was.next)})
			}
			if !was.on {
				// Switched on again, it would catch up from its old time.
				at, errOld := scheduleTime(was.next)
				today, errNow := scheduleTime(is.next)
				if errOld == nil && errNow == nil && today.After(at) {
					plan.moves = append(plan.moves, scheduleMove{kind.what, kind.table, kind.next, id, tsformat.Format(today), true})
				}
				continue
			}
			if kind.does != "" && current.schedules != nil {
				reason := ""
				if changed := differ(is.does, was.does); !exists {
					reason = "deleted since the snapshot"
				} else if !is.on {
					reason = "switched off since the snapshot"
				} else if len(changed) > 0 {
					reason = "changed since the snapshot (" + strings.Join(changed, ", ") + "); review it and turn it on again"
				}
				if reason != "" {
					next := ""
					if kind.table == "recurring_issues" {
						// The older server does not set a new time when this one is
						// switched on, so it must not find one that has passed.
						at, err := timeAfter(schedule{does: map[string]string{"cron_expr": was.does["cron_expression"]}}, now, now)
						if err != nil {
							return plan, fmt.Errorf("%s %s has to be switched off, and its next time is not known: %w", kind.what, id, err)
						}
						if today, err := scheduleTime(is.next); err == nil && today.After(at) {
							at = today
						}
						next = tsformat.Format(at)
					}
					plan.off = append(plan.off, scheduleOff{kind, id, next, kind.what + " " + was.name + ": " + reason})
					continue
				}
				if len(differ(is.setup, was.setup)) > 0 {
					plan.agents = append(plan.agents, was.name)
				}
			}
			if is.failures > was.failures {
				plan.failed[id] = is.failures
			}
			if was.next == "" {
				continue // gets its next time at the start
			}
			at, err := scheduleTime(was.next)
			if err != nil {
				return plan, fmt.Errorf("%s %s in the snapshot: %w", kind.what, id, err)
			}
			if exists && is.next == "" {
				plan.moves = append(plan.moves, scheduleMove{kind.what, kind.table, kind.next, id, "", false})
				continue
			}
			first := at
			if exists {
				today, err := scheduleTime(is.next)
				if err != nil {
					return plan, fmt.Errorf("%s %s: %w", kind.what, id, err)
				}
				if today.After(at) {
					at = today
				}
			}
			for kind.table == "pipeline_schedules" {
				run, check := current.wasTaken(id, at)
				runThen, checkThen := old.wasTaken(id, at)
				if !check && !checkThen {
					break
				}
				if !run && !runThen {
					plan.skip = append(plan.skip, was.name+" at "+at.UTC().Format(time.RFC3339))
				}
				taken := at
				if at, err = timeAfter(was, at, now); err != nil {
					return plan, fmt.Errorf("%s %s already ran at %s, and its next time is not known: %w", kind.what, id, tsformat.Format(taken), err)
				}
			}
			if moved := !at.Equal(first); moved || !sortable(was.next) {
				plan.moves = append(plan.moves, scheduleMove{kind.what, kind.table, kind.next, id, tsformat.Format(at), !moved})
			}
		}
	}
	slices.Sort(plan.skip)
	slices.Sort(plan.agents)
	return plan, nil
}

// timeAfter is where the older server goes on after a time that already ran:
// at the next one when it makes up for every missed time, else in the future.
func timeAfter(s schedule, at, now time.Time) (time.Time, error) {
	parsed, err := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor).Parse(s.text("cron_expr"))
	if err != nil {
		return time.Time{}, err
	}
	zone, err := time.LoadLocation(s.text("timezone"))
	if err != nil {
		zone = time.UTC
	}
	if !s.all() && now.After(at) {
		at = now
	}
	next := parsed.Next(at.In(zone))
	if !next.After(at) {
		return time.Time{}, errors.New("the schedule has no further time")
	}
	return next, nil
}

// scheduleOffNote is what the older server shows for a routine's schedule.
const scheduleOffNote = "changed since the snapshot; review and turn it on again"

func moveSchedules(tx *sql.Tx, current scheduleState, plan schedulePlan, backupsOff map[string]string, stamp string, now time.Time) error {
	for _, off := range plan.off {
		note, args := "", []any{off.next, stamp}
		if off.kind.table == "pipeline_schedules" {
			note, args = `,disabled_reason=?`, append(args, scheduleOffNote)
		}
		if _, err := tx.Exec(`UPDATE `+off.kind.table+` SET `+off.kind.enabled+`=0,`+off.kind.next+`=NULLIF(?,''),updated_at=?`+note+` WHERE id=?`, append(args, off.id)...); err != nil { // nosemgrep: gosql-sqli — constants
			return fmt.Errorf("switch off %s: %w", off.reason, err)
		}
	}
	for _, move := range plan.moves {
		if _, err := tx.Exec(`UPDATE `+move.table+` SET `+move.column+`=NULLIF(?,'') WHERE id=?`, move.next, move.id); err != nil { // nosemgrep: gosql-sqli — constants
			return fmt.Errorf("move %s %s: %w", move.what, move.id, err)
		}
	}
	for id, failures := range plan.failed {
		if _, err := tx.Exec(`UPDATE pipeline_schedules SET consecutive_failures=? WHERE id=?`, failures, id); err != nil {
			return fmt.Errorf("keep the failures of schedule %s: %w", id, err)
		}
	}
	// A recurring issue is created in the transaction that moves its time on. A
	// reservation alone created nothing, but the older server would take it for a
	// duplicate for a day. Clients choose keys in the same table, so only the exact
	// row goes that the older server writes for the time in the snapshot.
	if columns, err := columnSet(tx, "pipeline_run_idempotency"); err != nil {
		return err
	} else if columns["idempotency_key"] {
		for _, one := range plan.reserved {
			if _, err := tx.Exec(`DELETE FROM pipeline_run_idempotency WHERE workspace_id=? AND pipeline_id=? AND run_id=? AND idempotency_key=?`, one.workspace, one.id, one.id, one.key); err != nil {
				return fmt.Errorf("free recurring issue %s: %w", one.id, err)
			}
		}
	}
	after, err := readSchedules(tx)
	if err != nil {
		return fmt.Errorf("check schedules: %w", err)
	}
	left, err := planSchedules(current, after, backupsOff, now)
	if err != nil {
		return fmt.Errorf("check schedules: %w", err)
	}
	for _, off := range left.off {
		return fmt.Errorf("%s would still run", off.reason)
	}
	if len(left.failed) > 0 {
		return errors.New("a schedule would forget its failures")
	}
	for _, move := range left.moves {
		return fmt.Errorf("%s %s would repeat a time that already ran", move.what, move.id)
	}
	return nil
}
