package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/missionactivity"
	"github.com/crewship-ai/crewship/internal/work"
)

// interruptedCommandNote follows the reason when the run ended but a command it
// had started did not.
const interruptedCommandNote = " A command it had started may still be running. Wait for it to end, or stop the crew, before you start the work again."

// interruptedIssueTx tells the issue of an interrupted assignment what happened
// and, once no other agent works in the same round, sets it to Failed. That
// happens in the transaction that closes the assignment, so that the lead does
// not start to review work that nobody finished. A person starts it again, as
// after a restore. It returns the issue it set to Failed.
//
// An assignment can have waited for days. An issue that has moved on since, by
// a person, an end or a newer round, is left alone and told nothing.
// commandLeft says that a command of the run may still be running.
func interruptedIssueTx(ctx context.Context, tx *sql.Tx, assignmentID, agentID, now string, commandLeft bool) (string, error) {
	var issue, status, round, stage, routine, name string
	var newer bool
	err := tx.QueryRowContext(ctx, `SELECT m.id,m.status,COALESCE(a.issue_execution_id,''),COALESCE(x.stage,''),COALESCE(x.routine_run_id,''),ag.name,
 EXISTS(SELECT 1 FROM assignments n WHERE n.mission_id=m.id AND n.assigned_to_id=a.assigned_to_id AND n.id<>a.id AND n.created_at>a.created_at)
 FROM assignments a JOIN missions m ON m.id=COALESCE(NULLIF(a.mission_id,''),NULLIF(a.group_id,''),a.chat_id) AND m.workspace_id=a.workspace_id
 JOIN agents ag ON ag.id=? AND ag.workspace_id=a.workspace_id
 LEFT JOIN issue_executions x ON x.id=a.issue_execution_id AND x.mission_id=m.id WHERE a.id=?`, agentID, assignmentID).
		Scan(&issue, &status, &round, &stage, &routine, &name, &newer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the issue of interrupted work: %w", err)
	}
	working := status == "IN_PROGRESS" || status == "REVIEW"
	if round != "" {
		if !working || stage != "working" && stage != "reviewing" {
			return "", nil
		}
	} else if newer || !working && status != "BACKLOG" && status != "TODO" && status != "PLANNING" {
		return "", nil
	}
	// The ids of any other result, so that it is told once.
	body := fmt.Sprintf("**%s was interrupted.** %s", name, work.ReasonAssignmentInterrupted)
	if commandLeft {
		body += interruptedCommandNote
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at) VALUES(?,?,'agent',?,?,?,?) ON CONFLICT(id) DO NOTHING`,
		"assignment-comment:"+assignmentID, issue, agentID, body, now, now)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 1 {
		if _, err := missionactivity.EmitTx(ctx, tx, missionactivity.Entry{ID: "assignment-activity:" + assignmentID, MissionID: issue,
			ActorType: "agent", ActorID: agentID, Action: "task_failed", Details: body, SourceKind: "assignment", SourceID: assignmentID}); err != nil {
			return "", err
		}
	}
	if round == "" || routine != "" {
		return "", nil
	}
	res, err = tx.ExecContext(ctx, `UPDATE missions SET status='FAILED',updated_at=?,completed_at=? WHERE id=? AND status IN ('IN_PROGRESS','REVIEW')
 AND NOT EXISTS(SELECT 1 FROM assignments o WHERE o.issue_execution_id=? AND o.id<>? AND o.status NOT IN ('COMPLETED','FAILED','CANCELLED','TIMEOUT'))`,
		now, now, issue, round, assignmentID)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", err
	}
	// A trigger does this for an issue in progress, but not for one in review.
	_, err = tx.ExecContext(ctx, `UPDATE issue_executions SET stage='failed',updated_at=? WHERE id=? AND stage IN ('working','reviewing')`, now, round)
	return issue, err
}
