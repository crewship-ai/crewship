package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	// retainedSweepTimeout bounds one pass over the captured runs. A stop waits a
	// little longer for a pass that holds the lock.
	retainedSweepTimeout = 5 * time.Second
	retainedSweepWait    = retainedSweepTimeout + time.Second
	// retainedRunSlice is how long one pass copies the lines of one run to the
	// journal, retainedRunTimeout how long it may spend on that run in all.
	// The end of a run does not wait for its lines beyond the slice.
	retainedRunSlice   = time.Second
	retainedRunTimeout = time.Minute
	retainedBatch      = 256
	// finishedCaptureTimeout bounds how long a stop then takes to settle a
	// finished reply.
	finishedCaptureTimeout = 4 * time.Second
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

// retainedReply collects the reply of a captured run the way the chat bridge
// does from a live one.
type retainedReply struct {
	parts *conversation.PartAccumulator
	text  *orchestrator.Accumulator
	tools []string
	limit string // the message of a run that its time limit or its output ended
}

// readRetainedRun reads the outcome of run, and its reply when a chat waits for
// it. Nothing the agent wrote leaves here unless every secret of the run is
// known and masked.
func (s *Server) readRetainedRun(ctx context.Context, run orchestrator.RunState, chat bool) (orchestrator.RetainedAnalysis, retainedReply, error) {
	credentials, err := goapi.CredentialsForRedaction(ctx, s.db, run.WorkspaceID, run.AgentID)
	if err != nil {
		return orchestrator.RetainedAnalysis{}, retainedReply{}, err
	}
	reply := retainedReply{parts: conversation.NewPartAccumulator()}
	base, text := orchestrator.NewBufferingHandler(orchestrator.BufferingHandlerOpts{AccumulateText: true})
	reply.text = text
	var observe orchestrator.EventHandler
	if chat {
		observe = func(event orchestrator.AgentEvent) {
			reply.parts.Add(event.Type, event.Content, event.Metadata)
			base(event)
			switch content := event.Content; event.Type {
			case "tool_call":
				reply.tools = append(reply.tools, "[tool: "+content+"]")
			case "tool_result":
				if len(content) > 200 {
					content = content[:200] + "..."
				}
				reply.tools = append(reply.tools, "[result: "+content+"]")
			}
		}
	}
	analysis, err := s.orchestrator.ReadRetainedRun(ctx, run, credentials, observe)
	if err != nil {
		return analysis, retainedReply{}, err
	}
	if chat && !analysis.Withheld && reply.exposes(&analysis) {
		analysis.Withhold()
	}
	return analysis, reply, nil
}

// exposes looks for a secret that the agent wrote in pieces, over several texts
// or several tool calls. Each piece passes the scrubber alone.
func (r retainedReply) exposes(analysis *orchestrator.RetainedAnalysis) bool {
	joined := map[string]*strings.Builder{}
	for _, part := range r.parts.Parts() {
		b := joined[part.Type]
		if b == nil {
			b = &strings.Builder{}
			joined[part.Type] = b
		}
		if part.Type == "tool_call" {
			for _, value := range stringLeaves(part.Metadata) {
				b.WriteString(value)
			}
			continue
		}
		b.WriteString(part.Content)
	}
	for _, b := range joined {
		if analysis.Exposes(b.String()) {
			return true
		}
	}
	return false
}

// stringLeaves returns the texts of a tool call's input.
func stringLeaves(metadata any) []string {
	raw, err := json.Marshal(metadata)
	var m struct {
		Input any `json:"input"`
	}
	if err != nil || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			out = append(out, t)
		case []any:
			for _, inner := range t {
				walk(inner)
			}
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(t)) {
				walk(t[key])
			}
		}
	}
	walk(m.Input)
	return out
}

// retainedReplyMessage builds the turn the chat bridge would have saved.
func retainedReplyMessage(run orchestrator.RunState, snapshot runoutput.Snapshot, analysis orchestrator.RetainedAnalysis, reply retainedReply, success, stopped bool) conversation.Message {
	message := conversation.Message{ID: recoveredReplyID(run.ID), RunID: run.ID, AgentID: run.AgentID, Role: conversation.RoleAssistant, Timestamp: time.Now().UTC()}
	if stopped {
		message.Metadata = map[string]any{chatbridge.InterruptedMetadataKey: true}
	}
	if !analysis.Withheld {
		tools := reply.tools
		if extra := len(tools) - 10; extra > 0 {
			tools = append(tools[:10:10], fmt.Sprintf("...and %d more", extra))
		}
		message.Content, message.Parts, message.RunResults = reply.text.Text(), reply.parts.Parts(), reply.parts.Results()
		message.ToolSummary = strings.Join(tools, "\n")
	}
	empty := message.Content == "" && len(message.Parts) == 0
	explanation := ""
	switch {
	case analysis.Withheld:
		explanation = orchestrator.RetainedWithheldMessage
	case stopped && run.CommandMayFinish:
		explanation = leftCommandChatMessage
	case stopped:
		return message
	case success && empty:
		explanation = chatbridge.NoOutputChatMessage
	case success:
		return message
	case reply.limit != "":
		explanation = reply.limit
	case snapshot.Result.Reason == "exited" && analysis.ErrorMessage != "":
		explanation = analysis.ErrorMessage
	default:
		explanation = unfinishedReplyChatMessage
	}
	if empty && !stopped {
		message.Role, message.Content = conversation.RoleSystem, explanation
	}
	message.Parts = append(message.Parts, conversation.Part{Type: "error", Content: explanation})
	return message
}

func recoveredReplyID(runID string) string { return "msg_recovery_" + runID }

// saveRetainedChatReply writes the captured reply of a chat turn that lost its
// observer. The stable message ID makes a repeated pass find the earlier write.
// The caller has confirmed that the run ended. keepFragments leaves what the
// observer had saved, which it had masked with the secrets of the run.
func (s *Server) saveRetainedChatReply(ctx context.Context, chatID string, run orchestrator.RunState, message conversation.Message, keepFragments bool) error {
	if s.convStore == nil {
		return errors.New("conversation store is unavailable")
	}
	saved, err := s.runReplies(ctx, chatID, run.ID)
	if err != nil {
		return err
	}
	var fragments []string
	done := false
	for _, m := range saved {
		if m.ID == message.ID {
			done = true
		} else {
			fragments = append(fragments, m.ID)
		}
	}
	if !done {
		// The observer may have saved the whole turn and died before it said so.
		if n := len(saved); n > 0 && failureText(saved[n-1]) == failureText(message) && saved[n-1].Content == message.Content &&
			isInterrupted(saved[n-1].Metadata) == isInterrupted(message.Metadata) {
			return s.finishRecoveredReply(ctx, chatID)
		}
		err = s.convStore.Append(ctx, chatID, message)
		if errors.Is(err, conversation.ErrMessageTooLarge) {
			text := orchestrator.ErrRunOutputIncomplete.Error()
			if why := failureText(message); why != "" {
				text = why + " " + text
			}
			message.Role, message.Content, message.RunResults, message.ToolSummary = conversation.RoleSystem, text, nil, ""
			message.Parts = []conversation.Part{{Type: "error", Content: text}}
			err = s.convStore.Append(ctx, chatID, message)
		}
		if err != nil {
			return err
		}
	}
	if len(fragments) > 0 && !keepFragments {
		if _, err := s.convStore.Supersede(ctx, chatID, conversation.SupersedeRecord{MessageIDs: fragments, Reason: supersedeRecovered, ByRunID: run.ID}); err != nil {
			return err
		}
	}
	return s.finishRecoveredReply(ctx, chatID)
}

// finishRecoveredReply indexes the transcript and raises the chat's message
// count to what it shows. Repeating it changes nothing.
func (s *Server) finishRecoveredReply(ctx context.Context, chatID string) error {
	if err := s.convStore.SyncSession(ctx, chatID); err != nil {
		return err
	}
	messages, err := s.convStore.Read(ctx, chatID, 0, 0)
	if err != nil {
		return err
	}
	shown := 0
	for _, m := range messages {
		if m.Content != "" || len(m.Parts) > 0 { // an empty stopped reply is no message
			shown++
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE chats SET message_count = ? WHERE id = ? AND message_count < ?`, shown, chatID, shown)
	return err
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

// recoveredReplySaved reports whether recovery has already written the reply.
func (s *Server) recoveredReplySaved(ctx context.Context, chatID, runID string) bool {
	tail, err := s.convStore.ReadTail(ctx, chatID, 20)
	if err != nil {
		return false
	}
	for _, m := range tail {
		if m.ID == recoveredReplyID(runID) {
			return true
		}
	}
	return false
}

// failureText is the explanation a saved turn ends with, if any.
func failureText(m conversation.Message) string {
	if n := len(m.Parts); n > 0 && m.Parts[n-1].Type == "error" {
		return m.Parts[n-1].Content
	}
	return ""
}

// announceRetainedChatReply tells an open chat about the recovered turn. The
// caller calls it once, when it records the end of the run.
func (s *Server) announceRetainedChatReply(ctx context.Context, runID string) {
	var chatID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(w.session_id,'') FROM work_attempts a JOIN work_items w ON w.id=a.work_id
 WHERE a.run_id=? AND w.source=? AND w.domain_kind=?`, runID, string(work.SourceChat), work.DomainHostChatTurn).Scan(&chatID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && s.logger != nil {
			s.logger.Warn("announce recovered chat reply", "run_id", runID, "error", err)
		}
		return
	}
	if chatID != "" && s.convStore != nil {
		s.publishRecoveredReply(ctx, chatID, runID)
	}
}

// publishRecoveredReply sends one event for the saved reply of runID. The new
// revision in the run state makes the page load it.
func (s *Server) publishRecoveredReply(ctx context.Context, chatID, runID string) {
	saved, err := s.runReplies(ctx, chatID, runID)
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
		if isInterrupted(reply.Metadata) {
			metadata[chatbridge.InterruptedMetadataKey] = true
		}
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

// settleFinishedCapture settles the turn of runID from its capture when the
// agent had finished before somebody asked to stop it, and reports whether the
// turn is over. Stopping first would close it with an unknown result and lose
// the reply. It gives up after a short time, and then the stop frees the chat.
func (s *Server) settleFinishedCapture(ctx context.Context, runID string) bool {
	if s.state == nil || s.journalWriter == nil {
		return false
	}
	// Asked before the wait: a stop of an agent that still works must not wait.
	run, _, ok := s.finishedCapture(ctx, runID)
	if !ok {
		return false
	}
	if !s.lockRetainedOutput(ctx) { // a sweep may be at this very run
		return false
	}
	defer s.retainedOutputMu.Unlock()
	if !s.runSettled(ctx, runID) && !s.settleFinishedCaptureLocked(ctx, runID) {
		return false
	}
	// Whatever the agent left running was to be stopped too.
	stopCtx, stopCancel := context.WithTimeout(ctx, finishedCaptureTimeout)
	defer stopCancel()
	if _, err := s.orchestrator.StopRunAt(stopCtx, orchestrator.RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID, Managed: run.ManagedLaunch != nil}); err != nil && s.logger != nil {
		s.logger.Warn("stop what a finished reply left running", "run_id", runID, "error", err)
	}
	return true
}

// lockRetainedOutput waits for a running sweep, and gives up if it takes longer
// than a sweep may.
func (s *Server) lockRetainedOutput(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, retainedSweepWait)
	defer cancel()
	for !s.retainedOutputMu.TryLock() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	return true
}

func (s *Server) settleFinishedCaptureLocked(ctx context.Context, runID string) bool {
	projectCtx, cancel := context.WithTimeout(ctx, finishedCaptureTimeout)
	defer cancel()
	run, snapshot, ok := s.finishedCapture(projectCtx, runID)
	if !ok {
		return false
	}
	if _, err := s.checkRetainedOwnership(projectCtx, run); err != nil {
		return false // the sweep settles such a run without its output
	}
	// The captured lines reach the journal with the next sweep.
	if err := s.completeRetainedOutput(projectCtx, run, snapshot); err != nil && s.logger != nil {
		s.logger.Warn("settle a finished reply before its stop", "run_id", runID, "error", err)
	}
	return s.runSettled(ctx, runID)
}

// finishedCapture returns runID when its agent has ended and its whole output
// waits to be projected.
func (s *Server) finishedCapture(ctx context.Context, runID string) (run orchestrator.RunState, snapshot runoutput.Snapshot, ok bool) {
	raw, err := s.state.Get(ctx, "agent_runs", runID)
	if err != nil || len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.ID != runID ||
		run.Output == nil || run.Output.Version != 2 || run.Output.Collected || run.Output.Unprojected != "" {
		return run, snapshot, false
	}
	snapshot, err = s.orchestrator.ReadRetainedRunResult(ctx, run)
	return run, snapshot, err == nil && snapshot.Complete
}

func (s *Server) runSettled(ctx context.Context, runID string) bool {
	var settled bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'')`, runID).Scan(&settled)
	return err == nil && settled
}
