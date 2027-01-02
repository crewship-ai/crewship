package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// leftCommandChatMessage closes such a turn when nobody can say that all of its
// work has ended. Sent again at once, the message could do that work twice.
const leftCommandChatMessage = "The agent has stopped. A command or routine step it had started may still finish, with its effects. Check what it did before you send your message again."

// unknownResultChatMessage closes a turn whose agent ended by itself after its
// stream was lost or its stop had failed. Nobody may call that a stop.
const unknownResultChatMessage = "The agent has ended, but its result is not known. Check what it did before you send your message again."

// unknownResultCommandChatMessage is the same while the container still runs, so
// that nobody can rule out that something the agent had started goes on.
const unknownResultCommandChatMessage = "The agent has ended, but its result is not known. A command or routine step it had started may still finish, with its effects. Check what it did before you send your message again."

// outlivedServerChatMessage closes the turn of an agent that was found at work
// after a restart, itself or a command it had started. That ended later, and nobody was left to read its reply.
const outlivedServerChatMessage = "The server restarted while the agent was working. The agent, or a command it started, went on and has ended since, but the reply was lost. Check what it did before you send your message again."

// settleInterruptedChat settles the host chat turn of runID once its runtime
// is confirmed gone, and reports whether the turn is (now or already) closed
// as interrupted. Any other work keeps its own outcome authority. origin is that
// of the recorded end: the turn must close as the history will say, or the two
// disagree for good.
func (s *Server) settleInterruptedChat(ctx context.Context, runID, origin string) (bool, error) {
	settled, err := s.settleGoneChat(ctx, runID, origin)
	if err != nil || settled {
		return settled, err
	}
	// A retry after a partly projected settlement finds the turn already
	// closed by this path and finishes its history.
	var interrupted bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=? AND (a.run_status='CANCELLED' AND a.end_reason=? OR a.run_status='FAILED' AND a.end_reason=?))`,
		runID, string(work.SourceChat), work.DomainHostChatTurn, work.HostChatInterruptedReason, work.HostChatLostReason).Scan(&interrupted)
	return interrupted, err
}

// settleGoneChat closes the turn as failed when its agent ended without a known
// result, and as cancelled after a stop or a restart.
func (s *Server) settleGoneChat(ctx context.Context, runID, origin string) (bool, error) {
	store := work.NewStore(s.db)
	if origin == orchestrator.DetachedConfirmedGoneOrigin || origin == orchestrator.LoopDetectedOrigin {
		return store.SettleLostHostChat(ctx, runID)
	}
	return store.SettleInterruptedHostChat(ctx, runID)
}

// recoveredChatID names the chat a recovered run was replying into: the
// runtime record when it carries one, otherwise the run's own journal start.
func (s *Server) recoveredChatID(ctx context.Context, run orchestrator.RunState, workspace string) string {
	if run.ChatID != "" {
		return run.ChatID
	}
	var chatID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload,'$.chat_id'),'') FROM journal_entries
 WHERE workspace_id=? AND trace_id=? AND agent_id=? AND entry_type='run.started' LIMIT 1`, workspace, run.ID, run.AgentID).Scan(&chatID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && s.logger != nil {
		s.logger.Warn("find chat of interrupted run", "run_id", run.ID, "error", err)
	}
	return chatID
}

// announceInterruptedChatReply tells the chat why its reply never came.
// Journal and work cleanup alone leave the user's message with no answer and
// no explanation. The turn uses the store and part shape the chatbridge
// persists, so a reloaded history renders it as an error, and it is broadcast
// to anyone already subscribed to the chat. Callers announce once, after they
// recorded the run's terminal entry.
//
// The frame goes through Hub.Broadcast, not the per-run replay buffer, so it
// carries no seq and cannot disturb resume reassembly of later runs.
func (s *Server) announceInterruptedChatReply(ctx context.Context, chatID, agentID, runID, origin string, mayFinish bool) {
	outlived := s.forgetSurvivor(runID)
	if chatID == "" || s.convStore == nil {
		return
	}
	message, reason := leftCommandChatMessage, "stopped_after_restart"
	switch origin {
	case "recovered_absence":
		if s.replyExplained(ctx, chatID, runID) {
			s.publishTurnEnd(chatID) // it already says why the run ended
			return
		}
		message, reason = interruptedChatMessage, "server_restart"
		if outlived {
			message = outlivedServerChatMessage
		}
	case orchestrator.DetachedConfirmedGoneOrigin, orchestrator.LoopDetectedOrigin:
		shown, _, err := s.savedReply(ctx, chatID, runID)
		if err != nil && !s.staysUnreadable(runID, false) {
			if s.logger != nil {
				s.logger.Warn("look for the reply of an ended run", "chat_id", chatID, "run_id", runID, "error", err)
			}
			return
		}
		if shown {
			s.publishTurnEnd(chatID) // the chat must not show a reply and deny it
			return
		}
		message, reason = unknownResultChatMessage, "result_unknown"
		if mayFinish {
			message = unknownResultCommandChatMessage
		}
	default:
		if !mayFinish {
			s.markStoppedReply(ctx, chatID, agentID, runID)
			return
		}
	}
	if s.recoveredReplySaved(ctx, chatID, runID) {
		// Recovery got as far as the reply, which says more than this notice.
		s.publishRecoveredReply(ctx, chatID, runID)
		return
	}
	if err := s.convStore.Append(ctx, chatID, conversation.Message{
		ID:        fmt.Sprintf("msg_recovery_%s", runID),
		AgentID:   agentID,
		Role:      conversation.RoleSystem,
		Content:   message,
		Parts:     []conversation.Part{{Type: "error", Content: message}},
		Timestamp: time.Now().UTC(),
	}); err != nil {
		if s.logger != nil {
			s.logger.Warn("persist interrupted-reply turn", "chat_id", chatID, "run_id", runID, "error", err)
		}
		return
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE chats SET message_count = message_count + 1 WHERE id = ?`, chatID); err != nil && s.logger != nil {
		s.logger.Warn("bump message count after interrupted reply", "chat_id", chatID, "error", err)
	}
	if s.broadcastSessionEvent != nil {
		s.broadcastSessionEvent(chatID, ws.ChatEvent{
			Type:     "error",
			Content:  message,
			Metadata: map[string]any{"reason": reason, "run_id": runID},
		})
	}
	if s.wsHub != nil {
		s.wsHub.PublishRunState(chatID)
	}
}

// markStoppedReply shows a stop whose end is proven like that of a run which had
// kept its server: an empty reply marked as stopped, and no words about it. It
// counts as no message.
func (s *Server) markStoppedReply(ctx context.Context, chatID, agentID, runID string) {
	saved := map[string]any{"run_id": runID, chatbridge.InterruptedMetadataKey: true}
	if s.recoveredReplySaved(ctx, chatID, runID) {
		s.publishRecoveredReply(ctx, chatID, runID)
		return
	}
	tail, err := s.convStore.ReadTail(ctx, chatID, 20)
	marked := false // the earlier server may have got as far as that
	for _, m := range tail {
		marked = marked || m.RunID == runID && m.Role == conversation.RoleAssistant && m.Metadata != nil && isInterrupted(m.Metadata)
	}
	if err == nil && !marked {
		id, at := "msg_recovery_"+runID, time.Now().UTC()
		if err = s.convStore.Append(ctx, chatID, conversation.Message{ID: id, RunID: runID, AgentID: agentID, Role: conversation.RoleAssistant,
			Metadata: map[string]any{chatbridge.InterruptedMetadataKey: true}, Timestamp: at}); err == nil {
			saved["message_id"], saved["replied_at"] = id, at.Format("2006-01-02T15:04:05.000Z")
			if rev, revErr := s.convStore.Revision(ctx, chatID); revErr == nil {
				saved["revision"] = rev
			}
			if s.broadcastSessionEvent != nil {
				s.broadcastSessionEvent(chatID, ws.ChatEvent{Type: chatbridge.MessageSavedEventType, Metadata: saved})
			}
		}
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("mark a stopped reply", "chat_id", chatID, "run_id", runID, "error", err)
	}
	if s.wsHub != nil {
		s.wsHub.PublishRunState(chatID)
	}
}

// replyExplained reports whether the last thing saved of the run's reply is an
// error, the explanation an earlier server gave before the end was confirmed.
func (s *Server) replyExplained(ctx context.Context, chatID, runID string) bool {
	tail, err := s.convStore.ReadTail(ctx, chatID, 200)
	explained := false
	for _, m := range tail {
		if m.RunID == runID && m.Role != conversation.RoleUser {
			explained = len(m.Parts) > 0 && m.Parts[len(m.Parts)-1].Type == "error"
		}
	}
	return err == nil && explained
}

func isInterrupted(metadata any) bool {
	raw, err := json.Marshal(metadata)
	var m map[string]any
	return err == nil && json.Unmarshal(raw, &m) == nil && m[chatbridge.InterruptedMetadataKey] == true
}

// stopDetachedChat stops the chat turn a server restart left holding chatID.
// The user who started the turn may stop it, and so may an unrestricted owner
// or administrator of its workspace, who can otherwise not free a chat whose
// author is away. It reports whether the stop
// ended the turn, and when it did not, why (a cancel_result reason, or "" when
// there was nothing to stop).
func (s *Server) stopDetachedChat(ctx context.Context, userID, chatID string) (bool, string) {
	if s.db == nil || s.orchestrator == nil || userID == "" || chatID == "" {
		return false, ""
	}
	var runID string
	err := s.db.QueryRowContext(ctx, `SELECT a.run_id FROM work_items w
 JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.source=? AND w.domain_kind=? AND w.session_id=?
   AND (w.authorized_by_user_id=? OR EXISTS (SELECT 1 FROM workspace_members m WHERE m.workspace_id=w.workspace_id AND m.user_id=?
        AND m.role IN ('OWNER','ADMIN') AND COALESCE(m.access_mode,'')<>'restricted'))
   AND w.state IN ('starting','running','needs_reconciliation') AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL
 ORDER BY w.created_at DESC LIMIT 1`, string(work.SourceChat), work.DomainHostChatTurn, chatID, userID, userID).Scan(&runID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			if s.logger != nil {
				s.logger.Warn("find detached chat turn", "chat_id", chatID, "error", err)
			}
			return false, ws.CancelReasonUnconfirmed
		}
		if errors.Is(err, sql.ErrNoRows) && s.heldByAnotherPerson(ctx, userID, chatID) {
			return false, ws.CancelReasonNotAllowed
		}
		return false, ""
	}
	if s.settleFinishedCapture(ctx, runID) {
		return false, ws.CancelReasonEnded
	}
	if settled, waiting := s.stopLostCapture(ctx, runID, false); settled {
		return false, ws.CancelReasonEnded
	} else if waiting {
		return false, ws.CancelReasonUnconfirmed // nothing is left to signal
	}
	err = s.orchestrator.StopRecoveredChatRun(ctx, runID)
	if errors.Is(err, orchestrator.ErrRunNotRecovered) {
		if end := s.endUnclosedTurn(ctx, runID); end != turnStillOpen {
			if err := s.flushRecoveredStops(ctx); err != nil && s.logger != nil {
				s.logger.Warn("project an ended chat turn", "chat_id", chatID, "run_id", runID, "error", err)
			}
			switch end {
			case turnStopped:
				return true, ""
			case turnStoppedCommandMayFinish:
				return true, ws.CancelReasonCommandMayFinish
			default:
				return false, ws.CancelReasonEnded
			}
		}
		err = s.orchestrator.StopRecoveredChatRun(ctx, runID) // its record may have been completed just now
	}
	if errors.Is(err, orchestrator.ErrRunNotRecovered) {
		var run orchestrator.RunState
		if run, err = s.parkedChatRun(ctx, runID); err == nil {
			err = s.orchestrator.StopParkedChatRun(ctx, run)
		}
	}
	ended := errors.Is(err, orchestrator.ErrRunEndedUnstopped)
	if err != nil && !ended {
		// The stop may have proven the end, which starts the wait for the reply.
		if settled, _ := s.stopLostCapture(ctx, runID, errors.Is(err, orchestrator.ErrEndedCaptureUnreadable)); settled {
			return false, ws.CancelReasonEnded
		}
		if s.logger != nil {
			s.logger.Warn("stop detached chat turn", "chat_id", chatID, "run_id", runID, "error", err)
		}
		if errors.Is(err, orchestrator.ErrStopUnsupported) {
			return false, ws.CancelReasonUnsupported
		}
		if errors.Is(err, orchestrator.ErrStopRefused) {
			return false, ws.CancelReasonRefused
		}
		// Another stop, or recovery, may have closed the turn meanwhile.
		if s.attemptClosed(ctx, runID) {
			return false, ws.CancelReasonEnded
		}
		return false, ws.CancelReasonUnconfirmed
	}
	if err := s.flushRecoveredStops(ctx); err != nil && s.logger != nil {
		s.logger.Warn("project detached chat stop", "chat_id", chatID, "run_id", runID, "error", err)
	}
	var settled bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'')`, runID).Scan(&settled); err != nil || !settled {
		return false, ws.CancelReasonUnconfirmed
	}
	if ended {
		return false, ws.CancelReasonEnded
	}
	if s.orchestrator.StopLeftCommands(runID) {
		return true, ws.CancelReasonCommandMayFinish
	}
	return true, ""
}

// heldByAnotherPerson reports whether a turn that userID may not stop holds the
// chat although nobody works on it any more. Only somebody who may read the
// chat learns that. A turn that is still going is not one: an owner or an
// administrator cannot stop that either.
func (s *Server) heldByAnotherPerson(ctx context.Context, userID, chatID string) bool {
	if s.wsHub == nil || s.wsHub.SessionRunActive(chatID) || s.wsHub.ChatTurnActive(chatID) {
		return false
	}
	var runID string
	if err := s.db.QueryRowContext(ctx, `SELECT a.run_id FROM work_items w
 JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.source=? AND w.domain_kind=? AND w.session_id=?
   AND w.state IN ('starting','running','needs_reconciliation') AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL
 ORDER BY w.created_at DESC LIMIT 1`, string(work.SourceChat), work.DomainHostChatTurn, chatID).Scan(&runID); err != nil || s.orchestrator.RunInHand(runID) {
		return false
	}
	allowed, err := s.wsHub.CanSubscribeChannel(ctx, userID, "session:"+chatID)
	return err == nil && allowed
}
