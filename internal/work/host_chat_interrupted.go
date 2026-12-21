package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// HostChatInterruptedReason is the work history reason recorded when a chat
// turn lost its host and its runtime was confirmed gone.
const HostChatInterruptedReason = "host chat turn interrupted: its server stopped observing it and the runtime is confirmed absent"

// SettleInterruptedHostChat cancels a host chat turn whose observer is gone.
//
// A chat turn streams its answer through the server process that started it.
// When that process stops, nobody can deliver the answer any more, and lease
// recovery parks the turn for reconciliation. Nobody resolves a chat turn by
// hand, so without this the turn holds its session, agent and slot for good
// (#4820). The caller must first confirm that the runtime is absent, either
// by an exact run probe or by a confirmed stop. This method only records
// what that proof established.
//
// Only a host chat turn without a recorded outcome is settled. A turn that a
// live observer, a retained capture or an operator already settled keeps its
// outcome, and background work keeps its own reconciliation. The boolean
// reports whether this call settled the turn.
func (s *Store) SettleInterruptedHostChat(ctx context.Context, runID string) (bool, error) {
	if runID == "" {
		return false, fmt.Errorf("%w: interrupted chat turn needs a run", ErrNotBound)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var workID, locator, status string
	var generation int64
	var confirmed sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT a.work_id,a.generation,a.runtime_locator,a.run_status,a.runtime_end_confirmed_at
 FROM work_attempts a JOIN work_items w ON w.id=a.work_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=?`, runID, string(SourceChat), DomainHostChatTurn).
		Scan(&workID, &generation, &locator, &status, &confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status != "" || confirmed.Valid {
		return false, nil
	}
	it, err := getItemTx(ctx, tx, workID)
	if err != nil {
		return false, err
	}
	if it.Generation != generation {
		return false, ErrStaleGeneration
	}
	switch it.State {
	case StateStarting, StateRunning, StateNeedsReconciliation:
	default:
		return false, nil
	}
	if locator != "" && locator != "agent-run:"+runID {
		return false, fmt.Errorf("%w: attempt %s runs at %q", ErrNotBound, runID, locator)
	}
	message := "The reply was interrupted because the server stopped while the agent was working."
	result, err := json.Marshal(RunResult{ErrorMessage: &message, Metadata: map[string]any{"runtime_status": "INTERRUPTED"}})
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	if err := s.setStateTx(ctx, tx, it, StateCancelled, runID, generation, HostChatInterruptedReason, now); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE work_attempts
 SET ended_at=COALESCE(ended_at,?),end_reason=?,exit_evidence=?,run_status='CANCELLED',
     run_result_json=COALESCE(run_result_json,?),runtime_end_confirmed_at=?
 WHERE run_id=? AND work_id=? AND generation=? AND run_status='' AND runtime_end_confirmed_at IS NULL`,
		tsformat.Format(now), HostChatInterruptedReason, "runtime_absent", string(result), tsformat.Format(now),
		runID, workID, generation)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, fmt.Errorf("%w: interrupted chat settlement changed binding", ErrNotBound)
	}
	return true, commitAndWake(tx, it.AgentID)
}
