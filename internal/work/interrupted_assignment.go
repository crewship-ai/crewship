package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// ReasonAssignmentInterrupted is what a person reads on an assignment whose run
// was cut off and has ended. What the run had done by then is not known.
const ReasonAssignmentInterrupted = "The work was interrupted, for example by a server restart, and has no confirmed result. Check what it already did, then start it again."

// ParkedAssignment is an assignment that waits for an outcome nobody reports.
type ParkedAssignment struct {
	RunID string
	// Ended tells that the end of its run is already proven.
	Ended bool
}

const parkedAssignmentSQL = ` FROM work_items w JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.state='` + string(StateNeedsReconciliation) + `' AND w.source='` + string(SourceAssignment) + `' AND w.domain_kind='` + DomainAssignment + `'
 AND a.ended_at IS NOT NULL AND a.run_status IN ('','FAILED','CANCELLED')`

// ParkedAssignments lists the runs of assignments parked for reconciliation.
func (s *Store) ParkedAssignments(ctx context.Context) ([]ParkedAssignment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.run_id, a.runtime_end_confirmed_at IS NOT NULL`+parkedAssignmentSQL+` ORDER BY w.updated_at, w.id`)
	if err != nil {
		return nil, fmt.Errorf("work: list parked assignments: %w", err)
	}
	defer rows.Close()
	var out []ParkedAssignment
	for rows.Next() {
		var p ParkedAssignment
		if err := rows.Scan(&p.RunID, &p.Ended); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SettleInterruptedAssignment closes a parked assignment whose run has ended:
// as cancelled when somebody had asked to stop it, otherwise as failed. Nobody
// resolves one by hand, so its issue stayed in progress with no agent at work.
// Nothing is started again.
//
// ended says that the caller has just proven that no process of the run is left.
// Without it, only an end that is already recorded counts. A result that was
// recorded for the run is kept. It reports whether it closed the assignment.
func (s *Store) SettleInterruptedAssignment(ctx context.Context, runID string, ended bool) (bool, error) {
	message := ReasonAssignmentInterrupted
	result, err := json.Marshal(RunResult{ErrorMessage: &message, Metadata: map[string]any{"runtime_status": "INTERRUPTED"}})
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var workID, status, assignment string
	var generation int64
	var confirmed, stopped bool
	err = tx.QueryRowContext(ctx, `SELECT w.id, COALESCE((SELECT d.status FROM assignments d WHERE d.id=w.domain_id AND d.workspace_id=w.workspace_id),''), a.generation, a.run_status, a.runtime_end_confirmed_at IS NOT NULL,
 a.cancel_requested_at IS NOT NULL OR EXISTS(SELECT 1 FROM assignments d WHERE d.id=w.domain_id AND d.workspace_id=w.workspace_id AND d.cancel_requested_at IS NOT NULL)`+
		parkedAssignmentSQL+` AND a.run_id=?`, runID).Scan(&workID, &assignment, &generation, &status, &confirmed, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("work: read parked assignment: %w", err)
	}
	if !confirmed && !ended {
		return false, nil
	}
	it, err := getItemTx(ctx, tx, workID)
	if err != nil {
		return false, err
	}
	to, reason := StateFailed, ReasonAssignmentInterrupted
	if stopped || status == "CANCELLED" {
		to, reason = StateCancelled, "runtime confirmed stopped after a cancel request"
	}
	// An assignment that has an outcome keeps it, and nobody is told again.
	settled := true
	switch assignment {
	case "COMPLETED":
		to, reason = StateSucceeded, "completed"
	case "FAILED", "TIMEOUT":
		to = StateFailed
	case "CANCELLED":
		to = StateCancelled
	default:
		settled = false
	}
	now := s.now().UTC()
	if err := s.setStateTx(ctx, tx, it, to, runID, generation, reason, now); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE work_attempts SET
 run_status=CASE WHEN run_status='' THEN ? ELSE run_status END,
 exit_evidence=CASE WHEN run_status='' THEN 'runtime_absent' ELSE exit_evidence END,
 end_reason=CASE WHEN run_status='' THEN ? ELSE end_reason END,
 run_result_json=COALESCE(run_result_json,?),
 runtime_end_confirmed_at=COALESCE(runtime_end_confirmed_at,?)
 WHERE run_id=? AND work_id=? AND generation=?`,
		runStatusForState(to), reason, string(result), tsformat.Format(now), runID, workID, generation)
	if err != nil {
		return false, fmt.Errorf("work: close interrupted attempt: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, fmt.Errorf("%w: interrupted assignment changed binding", ErrNotBound)
	}
	if settled {
		if _, err := tx.ExecContext(ctx, `UPDATE assignments SET work_projected_at=COALESCE(work_projected_at,?) WHERE id=? AND workspace_id=?`,
			tsformat.Format(now), it.DomainID, it.WorkspaceID); err != nil {
			return false, fmt.Errorf("work: keep the outcome of an assignment: %w", err)
		}
	}
	return true, commitAndWake(tx, it.AgentID)
}
