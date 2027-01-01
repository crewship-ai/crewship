package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

// lostCaptureGrace lets the helper of a run write the result after the end of
// its container. Without a result by then, none is coming.
const lostCaptureGrace = 30 * time.Second

// parkedChatRuns returns the runs of host chat turns that wait for an outcome.
func (s *Server) parkedChatRuns(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.run_id FROM work_items w JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.state=? AND w.source=? AND w.domain_kind=? AND a.ended_at IS NOT NULL AND a.run_status=''`,
		string(work.StateNeedsReconciliation), string(work.SourceChat), work.DomainHostChatTurn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		runs[id] = true
	}
	return runs, rows.Err()
}

// settleLostCapture closes the parked chat turn of run when its capture will
// never give a reply that may be shown: nobody can verify whose it is, or the
// result is missing or unreadable. Nothing of the output is used. The end must
// be proven; asked is a stop, which needs only that of the agent itself and
// does not wait for a late result. The caller holds retainedOutputMu and knows
// that the turn is parked. It reports whether it settled the turn.
func (s *Server) settleLostCapture(ctx context.Context, run orchestrator.RunState, asked bool) (bool, error) {
	if s.orchestrator.RunLocallyOwned(run.ID) {
		return false, nil
	}
	_, err := s.checkRetainedOwnership(ctx, run)
	var refusal *retainedOwnershipRefusal
	unverified := errors.As(err, &refusal)
	if err != nil && !unverified {
		return false, err
	}
	snapshot, readErr := s.orchestrator.ReadRetainedRunResult(ctx, run)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	readable := readErr == nil && snapshot.Complete
	if readable && !unverified {
		return false, nil // projected with its output
	}
	if ended, err := s.lostCaptureEnded(ctx, run, snapshot, readable && asked); err != nil || !ended {
		return false, err
	}
	if unverified {
		return s.settleUnverifiedCapture(ctx, run)
	}
	if !asked {
		since, seen := s.lostCaptures[run.ID]
		if !seen {
			s.lostCaptures[run.ID] = time.Now()
		}
		if !seen || time.Since(since) < lostCaptureGrace {
			return false, nil
		}
	}
	if err := s.orchestrator.SettleLostCapture(ctx, run); err != nil {
		return false, err
	}
	if err := s.flushRecoveredStops(ctx); err != nil || s.runSettled(ctx, run.ID) {
		return true, err
	}
	// The history has no start of this run, so its projection left the turn.
	settled, err := work.NewStore(s.db).SettleInterruptedHostChat(ctx, run.ID)
	if err == nil && settled {
		s.announceInterruptedChatReply(ctx, run.ChatID, run.AgentID, run.ID, orchestrator.DetachedConfirmedGoneOrigin, false)
	}
	return settled, err
}

// lostCaptureEnded reports whether run provably ended. agentOnly accepts the end
// of the agent itself, as its complete capture tells it.
func (s *Server) lostCaptureEnded(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot, agentOnly bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if agentOnly && s.orchestrator.RetainedEndConfirmed(ctx, run, snapshot) {
		return true, nil
	}
	return orchestrator.RunRuntimeEnded(ctx, s.container, run)
}

// settleUnverifiedCapture fails the turn with a fixed reason. Work that names
// another owner than the run record stays as it is.
func (s *Server) settleUnverifiedCapture(ctx context.Context, run orchestrator.RunState) (bool, error) {
	store := work.NewStore(s.db)
	attempt, host, err := store.HostChatAttempt(ctx, run.ID)
	if err != nil || !host || attempt.WorkspaceID != run.WorkspaceID || attempt.AgentID != run.AgentID {
		return false, err
	}
	chatID, err := s.retainedChatTurn(ctx, run.ID)
	if err != nil {
		return false, err
	}
	if chatID != "" { // first, as settling frees the chat
		text := work.ReasonUnverifiedCapture
		if err := s.saveRetainedChatReply(ctx, chatID, run, conversation.Message{
			ID: recoveredReplyID(run.ID), RunID: run.ID, AgentID: run.AgentID, Role: conversation.RoleSystem, Content: text,
			Parts: []conversation.Part{{Type: "error", Content: text}}, Timestamp: time.Now().UTC(),
		}, true); err != nil {
			return false, err
		}
	}
	settled, err := store.SettleUnverifiedCapture(ctx, run.ID, run.WorkspaceID, run.AgentID)
	if err == nil && settled && chatID != "" {
		s.publishRecoveredReply(ctx, chatID, run.ID)
	}
	return settled, err
}

// stopLostCapture settles the turn of runID for a stop, whatever status the
// record of the run has, and reports whether the turn is over.
func (s *Server) stopLostCapture(ctx context.Context, runID string) bool {
	if s.state == nil || s.journalWriter == nil {
		return false
	}
	raw, err := s.state.Get(ctx, "agent_runs", runID)
	var run orchestrator.RunState
	if err != nil || len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.ID != runID ||
		run.Output == nil || run.Output.Version != 2 {
		return false
	}
	// Asked before the wait: a stop of an agent that still works must not wait.
	snapshot, err := s.orchestrator.ReadRetainedRunResult(ctx, run)
	if ended, endErr := s.lostCaptureEnded(ctx, run, snapshot, err == nil && snapshot.Complete); endErr != nil || !ended || !s.lockRetainedOutput(ctx) {
		return false
	}
	defer s.retainedOutputMu.Unlock()
	if s.runSettled(ctx, runID) {
		return true
	}
	parked, err := s.parkedChatRuns(ctx)
	if err == nil && parked[runID] {
		_, err = s.settleLostCapture(ctx, run, true)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("settle a lost capture for its stop", "run_id", runID, "error", err)
	}
	return s.runSettled(ctx, runID)
}
