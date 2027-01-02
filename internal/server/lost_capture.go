package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

// lostCaptureGrace lets the helper of a run write the result after the end of
// its container. Without a result by then, none is coming.
const lostCaptureGrace = 30 * time.Second

// errLostCaptureWaits reports that a stop has to leave the turn for now, as the
// reply of the ended agent may still come.
var errLostCaptureWaits = errors.New("the run has ended, but its reply may still come")

// A capture that exists but cannot be read may hold a finished reply. The chat
// waits for it, but not for good; a person who asks to stop it waits less.
const (
	unreadableCaptureGrace = 10 * time.Minute
	unreadableStopGrace    = time.Minute
)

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
// be proven, with nothing of it left; asked is a stop, which needs only that of the agent itself and
// waits only shortly for an unreadable result, and for a late one only while the
// container runs on. The caller of a stop may have proven that already
// (agentEnded). It holds retainedOutputMu and knows that the turn is parked. It
// reports whether it settled the turn.
func (s *Server) settleLostCapture(ctx context.Context, run orchestrator.RunState, asked, agentEnded bool) (bool, error) {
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
	ended, gone, err := s.lostCaptureEnded(ctx, run, snapshot, readErr, asked, agentEnded)
	if err != nil || !ended {
		return false, err
	}
	if unverified {
		if !readable { // one with a result is ended by the sweep
			if err := s.orchestrator.EndUnverifiedCapture(ctx, run, refusal.reason); err != nil {
				return false, err
			}
		}
		return s.settleUnverifiedCapture(ctx, run, !gone)
	}
	grace := lostCaptureGrace
	unreadable := orchestrator.CaptureUnreadable(readErr)
	switch {
	case unreadable && asked:
		grace = unreadableStopGrace
	case unreadable:
		grace = unreadableCaptureGrace
	case asked && gone:
		grace = 0
	}
	if s.lostCaptures == nil {
		s.lostCaptures = map[string]time.Time{}
	}
	since, seen := s.lostCaptures[run.ID]
	if !seen {
		since = time.Now()
		s.lostCaptures[run.ID] = since
	}
	if grace > 0 && (!seen || time.Since(since) < grace) {
		if asked {
			return false, errors.Join(errLostCaptureWaits, readErr)
		}
		if unreadable {
			return false, fmt.Errorf("read the result of an ended run: %w", readErr)
		}
		return false, nil
	}
	if err := s.orchestrator.SettleLostCapture(ctx, run, !gone); err != nil {
		return false, err
	}
	if err := s.flushRecoveredStops(ctx); err != nil || s.runSettled(ctx, run.ID) {
		return true, err
	}
	// The history has no start of this run, so its projection left the turn.
	origin := orchestrator.DetachedConfirmedGoneOrigin
	if run.StopUnderWay() && run.StopRequest.Origin != "" {
		origin = run.StopRequest.Origin // as SettleLostCapture recorded it
	}
	settled, err := s.settleGoneChat(ctx, run.ID, origin)
	if err == nil && settled {
		s.announceInterruptedChatReply(ctx, run.ChatID, run.AgentID, run.ID, orchestrator.DetachedConfirmedGoneOrigin, !gone)
	}
	return settled, err
}

// lostCaptureEnded reports whether run provably ended, and whether nothing of it
// can be left. Without a stop it asks for the same proof as an interrupted
// assignment. A stop (asked) accepts the end of the agent itself, as its
// complete capture tells it or, without one, the runtime.
func (s *Server) lostCaptureEnded(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot, readErr error, asked, agentEnded bool) (ended, gone bool, err error) {
	if !asked {
		gone, why, err := s.noProcessLeft(ctx, run, true)
		if err == nil && !gone {
			s.heldChats = append(s.heldChats, fmt.Errorf("run %s: %s", run.ID, why))
		}
		return gone, gone, err
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	gone, err = orchestrator.RunRuntimeEnded(probe, s.container, run)
	if err == nil && gone {
		return true, true, nil
	}
	switch {
	case readErr == nil && snapshot.Complete:
		ended = s.orchestrator.RetainedEndConfirmed(ctx, run, snapshot)
	default:
		ended = agentEnded
		if !ended {
			var endErr error
			ended, endErr = s.orchestrator.RunEndedWithoutCapture(ctx, run)
			err = errors.Join(err, endErr)
		}
	}
	if ended {
		return true, false, nil
	}
	return false, false, err
}

// settleUnverifiedCapture fails the turn with a fixed reason. Work that names
// another owner than the run record stays as it is.
func (s *Server) settleUnverifiedCapture(ctx context.Context, run orchestrator.RunState, mayFinish bool) (bool, error) {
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
		if mayFinish {
			text = work.ReasonUnverifiedCaptureCommand
		}
		if err := s.saveRetainedChatReply(ctx, chatID, run, conversation.Message{
			ID: recoveredReplyID(run.ID), RunID: run.ID, AgentID: run.AgentID, Role: conversation.RoleSystem, Content: text,
			Parts: []conversation.Part{{Type: "error", Content: text}}, Timestamp: time.Now().UTC(),
		}, true); err != nil {
			return false, err
		}
	}
	settled, err := store.SettleUnverifiedCapture(ctx, run.ID, run.WorkspaceID, run.AgentID, mayFinish)
	if err == nil && settled && chatID != "" {
		s.publishRecoveredReply(ctx, chatID, run.ID)
	}
	return settled, err
}

// stopLostCapture settles the turn of runID for a stop, whatever status the
// record of the run has, and reports whether the turn is over. waiting says that
// the agent has ended, but the turn still waits for its reply.
// agentEnded tells that a stop has just proven that end.
func (s *Server) stopLostCapture(ctx context.Context, runID string, agentEnded bool) (settled, waiting bool) {
	if s.state == nil || s.journalWriter == nil {
		return false, false
	}
	raw, err := s.state.Get(ctx, "agent_runs", runID)
	var run orchestrator.RunState
	if err != nil || len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.ID != runID ||
		run.Output == nil || run.Output.Version != 2 {
		return false, false
	}
	// Asked before the wait: a stop of an agent that still works must not wait.
	snapshot, readErr := s.orchestrator.ReadRetainedRunResult(ctx, run)
	if ended, _, err := s.lostCaptureEnded(ctx, run, snapshot, readErr, true, agentEnded); err != nil || !ended || !s.lockRetainedOutput(ctx) {
		return false, false
	}
	defer s.retainedOutputMu.Unlock()
	if s.runSettled(ctx, runID) {
		return true, false
	}
	parked, err := s.parkedChatRuns(ctx)
	if err == nil && parked[runID] {
		_, err = s.settleLostCapture(ctx, run, true, agentEnded)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("settle a lost capture for its stop", "run_id", runID, "error", err)
	}
	return s.runSettled(ctx, runID), errors.Is(err, errLostCaptureWaits)
}
