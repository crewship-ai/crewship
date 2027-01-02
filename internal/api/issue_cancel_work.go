package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/crewship-ai/crewship/internal/work"
)

// issueStopReason marks an assignment that ended because its issue did.
const issueStopReason = "issue stopped"

// endsIssueWork reports whether an issue in this status wants no more work.
// DONE is not one of them: a run may still finish what was accepted.
func endsIssueWork(status string) bool { return status == "CANCELLED" || status == "DUPLICATE" }

// issueWorkCaller names an agent and its run. The run id comes with the
// request, so it spares only a run of that very agent, never somebody else's.
type issueWorkCaller struct{ agentID, runID string }

// stopIssueWorkTx ends the work of an issue in the caller's transaction:
// waiting routines, open tasks and every live assignment. Stop, a move to
// Cancelled or Duplicate and a deletion all go through here, so none of them
// can leave an agent at work on an issue nobody wants any more.
//
// caller is the agent run that asks, if one does. It is left to finish its
// turn: an agent told to cancel an issue must still be able to say so.
func stopIssueWorkTx(ctx context.Context, tx *sql.Tx, missionID string, caller issueWorkCaller, now string) ([]cancelTarget, error) {
	if err := cancelParkedIssueRoutinesTx(ctx, tx, missionID, now); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mission_tasks SET status = 'CANCELLED', updated_at = ? WHERE mission_id = ? AND status IN ('PENDING', 'IN_PROGRESS', 'BLOCKED')`,
		now, missionID); err != nil {
		return nil, err
	}
	return requestAssignmentCancelTx(ctx, tx, now, issueStopReason, assignmentMatch+`
		AND id NOT IN (SELECT w.domain_id FROM work_attempts t JOIN work_items w ON w.id = t.work_id
			WHERE t.run_id = ? AND w.agent_id = ? AND w.source = ? AND w.domain_kind = ?)`,
		missionID, missionID, missionID, caller.runID, caller.agentID, work.SourceAssignment, work.DomainAssignment)
}

// errIssueWorkUnstoppable refuses a deletion that would leave a run nobody
// can reach: the run was started without a work record, so only a stop that
// signals its process ends it, and that stop finds it through the issue.
var errIssueWorkUnstoppable = errors.New("an agent of the issue cannot be stopped by deleting it")

const issueWorkUnstoppable = "An agent still works on this issue, and deleting the issue would not stop it. Stop the issue first, then delete it."

// stopDeletedIssueWorkTx ends the work of an issue that is about to be deleted.
func stopDeletedIssueWorkTx(ctx context.Context, tx *sql.Tx, missionID, now string) error {
	targets, err := stopIssueWorkTx(ctx, tx, missionID, issueWorkCaller{}, now)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if target.Status != "RUNNING" {
			continue
		}
		var owned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_items WHERE source=? AND domain_kind=? AND domain_id=?)`,
			work.SourceAssignment, work.DomainAssignment, target.ID).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return errIssueWorkUnstoppable
		}
	}
	return nil
}

// assignmentStopped reports whether an assignment may no longer start. Its own
// stop is the usual answer. The issue is asked too, for work that no stop
// reached: it waited when the issue was cancelled, or a run that is being
// stopped with its issue handed it over, unless that work belongs to another
// issue, which nobody cancelled. Work a person asks for on an issue
// that is already cancelled is newer than the cancellation and may run.
func assignmentStopped(ctx context.Context, db *sql.DB, assignmentID string) (bool, error) {
	var stopped bool
	err := db.QueryRowContext(ctx, `
		SELECT a.cancel_requested_at IS NOT NULL
			OR EXISTS(SELECT 1 FROM assignments p WHERE p.id = a.parent_assignment_id AND p.workspace_id = a.workspace_id
				AND p.cancel_requested_at IS NOT NULL AND p.cancel_reason = ?
				AND (a.mission_id IS NULL OR p.mission_id IS NULL OR a.mission_id IN (p.mission_id, p.chat_id, p.group_id)))
			OR EXISTS(SELECT 1 FROM missions m WHERE m.id IN (a.mission_id, a.chat_id, a.group_id) AND m.workspace_id = a.workspace_id
				AND m.status IN ('CANCELLED', 'DUPLICATE') AND julianday(a.created_at) < julianday(m.completed_at))
		FROM assignments a WHERE a.id = ?`, issueStopReason, assignmentID).Scan(&stopped)
	return stopped, err
}
