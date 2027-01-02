package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// ReasonUnverifiedCapture is all that is said about a chat turn whose captured
// output may belong to somebody else.
const ReasonUnverifiedCapture = "The agent has ended. Its output is not shown, because the server cannot verify whose run it belongs to. Check what it did before you send your message again."

// ReasonUnverifiedCaptureCommand is the same after a stop that could not rule out
// that something the agent had started still runs.
const ReasonUnverifiedCaptureCommand = "The agent has stopped. Its output is not shown, because the server cannot verify whose run it belongs to. A command or routine step it had started may still finish, with its effects. Check what it did before you send your message again."

// SettleUnverifiedCapture fails the parked host chat turn of runID without its
// output. The caller has proven that the agent ended. workspaceID and agentID
// are what the run record says; a turn of anybody else is left alone, and so is
// one that has an outcome. mayFinish says that something it started may still
// run. The boolean reports whether this call settled it.
func (s *Store) SettleUnverifiedCapture(ctx context.Context, runID, workspaceID, agentID string, mayFinish bool) (bool, error) {
	message, metadata := ReasonUnverifiedCapture, map[string]any{"output_withheld": true}
	if mayFinish {
		message, metadata["command_may_finish"] = ReasonUnverifiedCaptureCommand, true
	}
	result, err := json.Marshal(RunResult{ErrorMessage: &message, Metadata: metadata})
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var workID string
	var generation int64
	err = tx.QueryRowContext(ctx, `SELECT a.work_id,a.generation FROM work_attempts a JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=? AND w.state=? AND w.workspace_id=? AND w.agent_id=?
   AND a.ended_at IS NOT NULL AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL`,
		runID, string(SourceChat), DomainHostChatTurn, string(StateNeedsReconciliation), workspaceID, agentID).Scan(&workID, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	it, err := getItemTx(ctx, tx, workID)
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	if err := s.setStateTx(ctx, tx, it, StateFailed, runID, generation, message, now); err != nil {
		return false, err
	}
	// The result replaces a staged one, which may quote the output.
	res, err := tx.ExecContext(ctx, `UPDATE work_attempts SET run_result_json=?,run_status='FAILED',exit_evidence=?,end_reason=?,runtime_end_confirmed_at=?
 WHERE run_id=? AND work_id=? AND generation=? AND run_status=''`,
		string(result), "protected host capture of unverified ownership", message, tsformat.Format(now), runID, workID, generation)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, fmt.Errorf("%w: settlement of an unverified capture changed binding", ErrNotBound)
	}
	return true, commitAndWake(tx, it.AgentID)
}
