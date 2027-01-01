package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	unfinishedReplyChatMessage = "The agent ended before it finished its reply. Check what it did before you send your message again."
	// supersedeRecovered marks the fragment that a lost observer had saved.
	supersedeRecovered = "recovered_reply"
)

// retainedChatTurn returns the chat of a host chat turn that waits for its
// captured result. It is empty for other work, a turn somebody else settles,
// and a chat deleted meanwhile, whose transcript must not come back.
func (s *Server) retainedChatTurn(ctx context.Context, runID string) (string, error) {
	var chatID string
	err := s.db.QueryRowContext(ctx, `SELECT c.id FROM work_attempts a
 JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 JOIN chats c ON c.id=w.session_id AND c.workspace_id=w.workspace_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=? AND w.state=? AND a.ended_at IS NOT NULL AND a.run_status=''`,
		runID, string(work.SourceChat), work.DomainHostChatTurn, string(work.StateNeedsReconciliation)).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return chatID, err
}

// saveRetainedChatReply writes the captured reply of a chat turn that lost its
// observer. The stable message ID makes a repeated pass find the earlier write.
// The caller has confirmed that the run ended.
func (s *Server) saveRetainedChatReply(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot, success bool) error {
	chatID, err := s.retainedChatTurn(ctx, run.ID)
	if err != nil || chatID == "" {
		return err
	}
	if s.convStore == nil {
		return errors.New("conversation store is unavailable")
	}
	saved, err := s.runReplies(ctx, chatID, run.ID)
	if err != nil {
		return err
	}
	id := "msg_recovery_" + run.ID
	var fragments []string
	done := false
	for _, m := range saved {
		if m.ID == id {
			done = true
		} else {
			fragments = append(fragments, m.ID)
		}
	}
	if !done {
		message, err := s.retainedReplyMessage(ctx, run, snapshot, success)
		if err != nil {
			return err
		}
		// The observer may have saved the whole turn and died before it said so.
		if n := len(saved); n > 0 && failureText(saved[n-1]) == failureText(message) && saved[n-1].Content == message.Content {
			return s.convStore.SyncSession(ctx, chatID)
		}
		message.ID = id
		err = s.convStore.Append(ctx, chatID, message)
		if errors.Is(err, conversation.ErrMessageTooLarge) {
			text := orchestrator.ErrRunOutputIncomplete.Error()
			message.Role, message.Content, message.RunResults = conversation.RoleSystem, text, nil
			message.Parts = []conversation.Part{{Type: "error", Content: text}}
			err = s.convStore.Append(ctx, chatID, message)
		}
		if err != nil {
			return err
		}
		if len(saved) == 0 {
			if _, err := s.db.ExecContext(ctx, `UPDATE chats SET message_count = message_count + 1 WHERE id = ?`, chatID); err != nil && s.logger != nil {
				s.logger.Warn("bump message count after recovered reply", "chat_id", chatID, "error", err)
			}
		}
	}
	if len(fragments) > 0 {
		if _, err := s.convStore.Supersede(ctx, chatID, conversation.SupersedeRecord{MessageIDs: fragments, Reason: supersedeRecovered, ByRunID: run.ID}); err != nil {
			return err
		}
	}
	return s.convStore.SyncSession(ctx, chatID)
}

// runReplies returns what the chat currently shows as the answer of runID.
func (s *Server) runReplies(ctx context.Context, chatID, runID string) ([]conversation.Message, error) {
	messages, err := s.convStore.Read(ctx, chatID, 0, 0)
	if err != nil {
		return nil, err
	}
	var out []conversation.Message
	for _, m := range messages {
		if m.RunID == runID && m.Role != conversation.RoleUser {
			out = append(out, m)
		}
	}
	return out, nil
}

// retainedReplyMessage builds the turn the chat bridge would have saved.
func (s *Server) retainedReplyMessage(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot, success bool) (conversation.Message, error) {
	var none conversation.Message
	credentials, err := goapi.CredentialsForRedaction(ctx, s.db, run.AgentID)
	if err != nil {
		return none, err
	}
	parts := conversation.NewPartAccumulator()
	base, acc := orchestrator.NewBufferingHandler(orchestrator.BufferingHandlerOpts{AccumulateText: true})
	var tools []string
	analysis, err := s.orchestrator.ReadRetainedReply(ctx, run, credentials, func(event orchestrator.AgentEvent) {
		parts.Add(event.Type, event.Content, event.Metadata)
		base(event)
		switch text := event.Content; event.Type {
		case "tool_call":
			tools = append(tools, "[tool: "+text+"]")
		case "tool_result":
			if len(text) > 200 {
				text = text[:200] + "..."
			}
			tools = append(tools, "[result: "+text+"]")
		}
	})
	if err != nil {
		return none, err
	}
	if extra := len(tools) - 10; extra > 0 {
		tools = append(tools[:10], fmt.Sprintf("...and %d more", extra))
	}
	message := conversation.Message{RunID: run.ID, AgentID: run.AgentID, Role: conversation.RoleAssistant, Content: acc.Text(),
		Parts: parts.Parts(), RunResults: parts.Results(), ToolSummary: strings.Join(tools, "\n"), Timestamp: time.Now().UTC()}
	empty := message.Content == "" && len(message.Parts) == 0
	explanation := ""
	switch {
	case success && empty:
		explanation = chatbridge.NoOutputChatMessage
	case success:
		return message, nil
	case snapshot.Result.Reason == "exited" && analysis.ErrorMessage != "":
		explanation = analysis.ErrorMessage
	default:
		explanation = unfinishedReplyChatMessage
	}
	if empty {
		message.Role, message.Content = conversation.RoleSystem, explanation
	}
	message.Parts = append(message.Parts, conversation.Part{Type: "error", Content: explanation})
	return message, nil
}

// failureText is the explanation a saved turn ends with, if any.
func failureText(m conversation.Message) string {
	if n := len(m.Parts); n > 0 && m.Parts[n-1].Type == "error" {
		return m.Parts[n-1].Content
	}
	return ""
}

// announceRetainedChatReply tells an open chat about the recovered turn. The
// caller calls it once, when it records the end of the run. The new revision in
// the run state makes the page load the reply.
func (s *Server) announceRetainedChatReply(ctx context.Context, runID string) {
	var chatID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(w.session_id,'') FROM work_attempts a JOIN work_items w ON w.id=a.work_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=?`, runID, string(work.SourceChat), work.DomainHostChatTurn).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (chatID == "" || s.convStore == nil) {
		return
	}
	var saved []conversation.Message
	if err == nil {
		saved, err = s.runReplies(ctx, chatID, runID)
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("announce recovered chat reply", "run_id", runID, "error", err)
		}
		return
	}
	if len(saved) == 0 {
		return
	}
	reply := saved[len(saved)-1]
	event := ws.ChatEvent{Type: "error", Content: failureText(reply), Metadata: map[string]any{"reason": "recovered_failure", "run_id": runID}}
	if event.Content == "" {
		metadata := map[string]any{"run_id": runID, "message_id": reply.ID, "replied_at": reply.Timestamp.UTC().Format("2006-01-02T15:04:05.000Z")}
		if rev, err := s.convStore.Revision(ctx, chatID); err == nil {
			metadata["revision"] = rev
		}
		event = ws.ChatEvent{Type: chatbridge.MessageSavedEventType, Metadata: metadata}
	}
	if s.broadcastSessionEvent != nil {
		s.broadcastSessionEvent(chatID, event)
	}
	if s.wsHub != nil {
		s.wsHub.PublishRunState(chatID)
	}
}
