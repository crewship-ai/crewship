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

// HostChatLostReason is the same for a turn whose agent ended without a known
// result: nobody stopped it and no restart cut it off. Its history says failed.
const HostChatLostReason = "host chat turn failed: its agent ended without a known result and the runtime is confirmed absent"

// SettleLostHostChat is SettleInterruptedHostChat for a turn that failed.
func (s *Store) SettleLostHostChat(ctx context.Context, runID string) (bool, error) {
	message := "The agent ended, but its result is not known."
	return s.settleRun(ctx, runID, true, HostChatLostReason,
		RunResult{ErrorMessage: &message, Metadata: map[string]any{"runtime_status": "LOST"}},
		runEnd{StateFailed, "FAILED", "runtime_absent"})
}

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
	message := "The reply was interrupted because the server stopped while the agent was working."
	return s.settleGoneRun(ctx, runID, true, HostChatInterruptedReason,
		RunResult{ErrorMessage: &message, Metadata: map[string]any{"runtime_status": "INTERRUPTED"}})
}

// SettleStoppedRun cancels background work whose agent a person stopped, after
// the server that was running it had gone. The caller has proven that nothing
// of the run is left and that the stop was asked for on this very run; without
// both the work stays for a person to decide. origin says what was stopped.
// Asking again, or for an attempt that has an outcome, changes nothing.
func (s *Store) SettleStoppedRun(ctx context.Context, runID, origin string) (bool, error) {
	message := ReasonAgentStopped
	return s.settleGoneRun(ctx, runID, false, ReasonAgentStopped,
		RunResult{ErrorMessage: &message, Metadata: map[string]any{"reason": "canceled", "stop_origin": origin}})
}

// SettleCancelledRun is SettleStoppedRun for work that was cancelled itself.
func (s *Store) SettleCancelledRun(ctx context.Context, runID, origin string) (bool, error) {
	message := "runtime confirmed stopped after a cancel request"
	return s.settleGoneRun(ctx, runID, false, message,
		RunResult{ErrorMessage: &message, Metadata: map[string]any{"reason": "canceled", "stop_origin": origin}})
}

// SettleFinishedHostChat completes a host chat turn whose agent had finished and
// whose reply is saved, but which its server never closed. Asking again, or for
// a turn that has an outcome, changes nothing.
func (s *Store) SettleFinishedHostChat(ctx context.Context, runID string) (bool, error) {
	exit := 0
	return s.settleRun(ctx, runID, true, "the reply was saved before the turn was closed", RunResult{ExitCode: &exit},
		runEnd{StateSucceeded, "COMPLETED", "recorded_exit:0"})
}

// runEnd is how settleRun closes the work and its attempt.
type runEnd struct {
	state            State
	status, evidence string
}

func (s *Store) settleGoneRun(ctx context.Context, runID string, hostChat bool, reason string, outcome RunResult) (bool, error) {
	return s.settleRun(ctx, runID, hostChat, reason, outcome, runEnd{StateCancelled, "CANCELLED", "runtime_absent"})
}

func (s *Store) settleRun(ctx context.Context, runID string, hostChat bool, reason string, outcome RunResult, end runEnd) (bool, error) {
	if runID == "" {
		return false, fmt.Errorf("%w: settling an ended run needs its id", ErrNotBound)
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
 WHERE a.run_id=? AND (w.source=? AND w.domain_kind=?)=?`, runID, string(SourceChat), DomainHostChatTurn, hostChat).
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
	result, err := json.Marshal(outcome)
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	if err := s.setStateTx(ctx, tx, it, end.state, runID, generation, reason, now); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE work_attempts
 SET ended_at=COALESCE(ended_at,?),end_reason=?,exit_evidence=?,run_status=?,
     run_result_json=COALESCE(run_result_json,?),runtime_end_confirmed_at=?,
     cancel_requested_at=CASE WHEN ? THEN cancel_requested_at ELSE COALESCE(cancel_requested_at,?) END,
     cancel_reason=CASE WHEN ? OR cancel_requested_at IS NOT NULL THEN cancel_reason ELSE ? END
 WHERE run_id=? AND work_id=? AND generation=? AND run_status='' AND runtime_end_confirmed_at IS NULL`,
		tsformat.Format(now), reason, end.evidence, end.status, string(result), tsformat.Format(now),
		hostChat, tsformat.Format(now), hostChat, reason,
		runID, workID, generation)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, fmt.Errorf("%w: settlement of an ended run changed binding", ErrNotBound)
	}
	return true, commitAndWake(tx, it.AgentID)
}
