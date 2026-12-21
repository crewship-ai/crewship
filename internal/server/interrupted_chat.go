package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stoppedChatMessage closes a chat turn the user stopped after the server
// that was streaming it had gone.
const stoppedChatMessage = "The agent's reply was stopped before it finished. Send your message again to retry."

// settleInterruptedChat settles the host chat turn of runID once its runtime
// is confirmed gone, and reports whether the turn is (now or already) closed
// as interrupted. Any other work keeps its own outcome authority.
func (s *Server) settleInterruptedChat(ctx context.Context, runID string) (bool, error) {
	settled, err := work.NewStore(s.db).SettleInterruptedHostChat(ctx, runID)
	if err != nil || settled {
		return settled, err
	}
	// A retry after a partly projected settlement finds the turn already
	// closed by this path and finishes its history.
	var interrupted bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=? AND a.run_status='CANCELLED' AND a.end_reason=?)`,
		runID, string(work.SourceChat), work.DomainHostChatTurn, work.HostChatInterruptedReason).Scan(&interrupted)
	return interrupted, err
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
func (s *Server) announceInterruptedChatReply(ctx context.Context, chatID, agentID, runID string, restart bool) {
	if chatID == "" || s.convStore == nil {
		return
	}
	message, reason := interruptedChatMessage, "server_restart"
	if !restart {
		message, reason = stoppedChatMessage, "stopped_after_restart"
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
}

// stopDetachedChat stops the chat turn a server restart left holding chatID.
// The user who started the turn may stop it, and so may an unrestricted owner
// or administrator of its workspace, who can otherwise not free a chat whose
// author is away. It reports whether the turn is now settled.
func (s *Server) stopDetachedChat(ctx context.Context, userID, chatID string) bool {
	if s.db == nil || s.orchestrator == nil || userID == "" || chatID == "" {
		return false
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
		if !errors.Is(err, sql.ErrNoRows) && s.logger != nil {
			s.logger.Warn("find detached chat turn", "chat_id", chatID, "error", err)
		}
		return false
	}
	if err := s.orchestrator.StopRecoveredChatRun(ctx, runID); err != nil {
		if !errors.Is(err, orchestrator.ErrRunNotRecovered) && s.logger != nil {
			s.logger.Warn("stop detached chat turn", "chat_id", chatID, "run_id", runID, "error", err)
		}
		return false
	}
	if err := s.flushRecoveredStops(ctx); err != nil && s.logger != nil {
		s.logger.Warn("project detached chat stop", "chat_id", chatID, "run_id", runID, "error", err)
	}
	var settled bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'')`, runID).Scan(&settled); err != nil {
		return false
	}
	return settled
}
