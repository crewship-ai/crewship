package backup

import (
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const workEndedNote = "Restored from a backup, so it was not continued. Start it again if you still need it."

// endWork ends the work that was under way or waiting when the bundle was made.
// The server continues such rows by itself, some at its next start, and nobody
// here asked for it. A routine that waits for a person's approval goes on
// waiting, and an issue that a person works on stays with them. It returns how
// many pieces of work it ended, without those that are here already: a plain restore
// does not write over them. notes says how many comments it added to the bundle's.
func endWork(dump *DBDump, here func(table, id string) (bool, error)) (ended, notes int, err error) {
	now := tsformat.Format(time.Now())
	var failed error
	count := func(table string, row map[string]any) (new bool) {
		known, err := here(table, rowString(row, "id"))
		if err != nil && failed == nil {
			failed = err
		}
		if !known {
			ended++
		}
		return !known
	}
	set := func(row map[string]any, pairs ...any) {
		for i := 0; i < len(pairs); i += 2 {
			row[pairs[i].(string)] = pairs[i+1]
		}
	}
	is := func(row map[string]any, column string, values ...string) bool {
		value := rowString(row, column)
		for _, v := range values {
			if value == v {
				return true
			}
		}
		return false
	}

	asked := map[string]bool{} // runs that wait for an approval
	for _, row := range dump.Tables["pipeline_waitpoints"] {
		if is(row, "status", "pending") && is(row, "kind", "approval") {
			asked[rowString(row, "pipeline_run_id")] = true
		}
	}
	stopped := map[string]bool{}
	for _, row := range dump.Tables["pipeline_runs"] {
		if is(row, "status", "queued", "running") || is(row, "status", "waiting") && !asked[rowString(row, "id")] {
			set(row, "status", "interrupted", "ended_at", now, "error_message", workEndedNote, "outcome", "FAILED", "updated_at", now)
			stopped[rowString(row, "id")] = true
			count("pipeline_runs", row)
		}
	}
	for _, row := range dump.Tables["pipeline_waitpoints"] {
		if is(row, "status", "pending") && stopped[rowString(row, "pipeline_run_id")] {
			set(row, "status", "cancelled", "decided_at", now)
		}
	}
	for _, row := range dump.Tables["pending_runs"] {
		if is(row, "status", "", "pending") || is(row, "status", "fired") && rowString(row, "fired_run_id") == "" {
			set(row, "status", "cancelled", "next_attempt_at", nil, "last_error", workEndedNote, "updated_at", now)
			count("pending_runs", row)
		}
	}

	byPerson := map[string]bool{}
	for _, row := range dump.Tables["issue_work"] {
		if is(row, "mode", "human") {
			byPerson[rowString(row, "mission_id")] = true
		}
	}
	rounds := map[string]bool{}
	for _, row := range dump.Tables["issue_executions"] {
		if is(row, "stage", "working", "reviewing") {
			rounds[rowString(row, "mission_id")] = true
		}
	}
	missions := map[string]bool{}
	for _, row := range dump.Tables["missions"] {
		id := rowString(row, "id")
		if !byPerson[id] && (is(row, "status", "IN_PROGRESS") || is(row, "status", "REVIEW") && rounds[id]) {
			set(row, "status", "FAILED", "completed_at", now, "updated_at", now)
			missions[id] = true
			if count("missions", row) {
				notes++
				dump.Tables["mission_comments"] = append(dump.Tables["mission_comments"], map[string]any{
					"id": newRemapCUID(), "mission_id": id, "author_type": "agent", "author_id": row["lead_agent_id"],
					"body": workEndedNote, "created_at": now, "updated_at": now,
				})
			}
		}
	}
	for _, row := range dump.Tables["issue_executions"] {
		if missions[rowString(row, "mission_id")] && is(row, "stage", "working", "reviewing") {
			set(row, "stage", "failed", "updated_at", now)
		}
	}
	for _, row := range dump.Tables["mission_tasks"] {
		if missions[rowString(row, "mission_id")] && is(row, "status", "IN_PROGRESS", "AWAITING_APPROVAL") {
			set(row, "status", "FAILED", "error_message", workEndedNote, "completed_at", now, "updated_at", now)
		}
	}
	for _, row := range dump.Tables["assignments"] {
		if is(row, "status", "", "PENDING", "QUEUED", "RUNNING") {
			set(row, "status", "FAILED", "error_message", workEndedNote, "finished_at", now, "outcome", "FAILED")
			count("assignments", row)
		}
	}
	for _, row := range dump.Tables["workspace_conversation_agent_jobs"] {
		if is(row, "state", "pending", "queued") {
			set(row, "state", "failed", "error", workEndedNote, "updated_at", now)
			count("workspace_conversation_agent_jobs", row)
		}
	}
	for _, row := range dump.Tables["issue_mutation_outbox"] {
		// The other kind only finishes writing history.
		if is(row, "kind", "mention") && is(row, "state", "pending", "processing") {
			set(row, "state", "failed", "failed_at", now, "failure_code", "restore_interrupted", "lease_token", nil, "lease_expires_at", nil, "last_error", workEndedNote)
			count("issue_mutation_outbox", row)
		}
	}
	for _, row := range dump.Tables["mission_comment_mentions"] {
		if is(row, "state", "pending") {
			set(row, "state", "failed", "dispatch_state", "refused", "dispatch_detail", workEndedNote)
			count("mission_comment_mentions", row)
		}
	}
	return ended, notes, failed
}
