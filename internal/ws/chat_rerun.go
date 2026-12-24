package ws

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/crewship-ai/crewship/internal/auth"
)

// Chat v5 B1: "Answer again" for the last finished turn and an edit of the
// person's last message. Both arrive over HTTP (internal/api/chat_rerun.go),
// are validated and admitted by the chat handler under the chat's run slot,
// and then stream on the chat's session channel exactly like a send_message
// run, so Stop (cancel_message) and resume work unchanged.

// Rerun kinds.
const (
	RerunAnswerAgain = "answer_again"
	RerunEditLast    = "edit_last"
)

// Rerun refusal reasons. Each maps to HTTP 409 with this machine-readable
// reason.
const (
	// The turn is not the last finished turn, or the message is not the
	// person's last message.
	RerunNotLastTurn = "not_last_turn"
	// The transcript changed since the client's expected revision (a message
	// from another tab, another version).
	RerunConversationChanged = "conversation_changed"
	// A run is still running in this chat.
	RerunRunActive = "run_active"
	// The agent is running elsewhere (another chat, an assignment).
	RerunAgentBusy = "agent_busy"
	// Group chats do not offer versions.
	RerunUnsupportedChat = "unsupported_chat"
	// The turn carries a purpose that a rerun cannot repeat (an Ask form
	// answer, a document or project intent, a native Craft instruction).
	RerunUnsupportedTurn = "unsupported_turn"
	// The agent's environment must be built first; a normal send starts it.
	RerunEnvironmentNotReady = "environment_not_ready"
)

// RerunRequest rides on ChatMessageOption.Rerun. It is server-owned: the
// WebSocket decoder never constructs it.
type RerunRequest struct {
	Kind string
	// TurnID names the turn. answer_again: the answer's message id or run id,
	// or the person's last message id when it has no answer. edit_last: the
	// person's message id.
	TurnID string
	// ExpectedRevision is the transcript revision the client acted on (the
	// same integer the history and run_state report). Nil skips the check;
	// the turn checks still apply.
	ExpectedRevision *int64
	// Chat v5 opt-ins the rerun runs with, as on send_message.
	NativeAttachments bool
	StreamReasoning   bool

	admit func(RerunAdmission)
}

// Admit is called by the chat handler once the rerun holds the chat's run
// slot and the older version is marked. Nil-safe.
func (r *RerunRequest) Admit(a RerunAdmission) {
	if r != nil && r.admit != nil {
		r.admit(a)
	}
}

// OnAdmit sets the callback Admit calls. StartChatRerun sets it; tests of a
// chat handler set their own.
func (r *RerunRequest) OnAdmit(fn func(RerunAdmission)) { r.admit = fn }

// RerunAdmission is what an admitted rerun reports back to the HTTP caller.
type RerunAdmission struct {
	RunID                string   `json:"run_id"`
	TriggerMessageID     string   `json:"trigger_message_id"`
	SupersededMessageIDs []string `json:"superseded_message_ids"`
	Revision             int64    `json:"revision"`
}

// RerunRefusal refuses a rerun before anything was changed.
type RerunRefusal struct {
	Reason   string
	Message  string
	Revision int64
}

func (e *RerunRefusal) Error() string { return e.Message }

// RerunResult is the outcome of a started rerun: an admission, or the error
// that stopped it before admission (with the handler's own error text).
type RerunResult struct {
	Admission *RerunAdmission
	Err       error
	Message   string
}

var (
	// ErrRerunForbidden means the person cannot use this chat's channel.
	ErrRerunForbidden = errors.New("chat not available")
	// ErrRerunUnavailable means the server runs no chat handler.
	ErrRerunUnavailable = errors.New("chat runs are not available")
)

// StartChatRerun starts an answer_again or edit_last run for userID on
// chatID. It registers the run under the same cancel key a WebSocket send
// uses, so the person's Stop reaches it, and returns a channel that delivers
// exactly one RerunResult: the admission, or the refusal. After admission
// the run streams on session:<chatID>. content is the edited text for
// edit_last and ignored for answer_again.
func (h *Hub) StartChatRerun(ctx context.Context, userID, chatID, content string, req RerunRequest, credential auth.OriginalCredential) (<-chan RerunResult, error) {
	if h == nil || h.chatHandler == nil {
		return nil, ErrRerunUnavailable
	}
	if userID == "" || chatID == "" {
		return nil, ErrRerunForbidden
	}
	if h.channelAuth == nil {
		return nil, ErrRerunForbidden
	}
	if ok, err := h.channelAuth.CanSubscribe(ctx, userID, "session:"+chatID); err != nil || !ok {
		return nil, ErrRerunForbidden
	}

	runCtx, runCancelCause := context.WithCancelCause(h.baseRunContext())
	runCancel := func() { runCancelCause(ErrExplicitStopRequested) }
	cancelKey := userID + ":" + chatID
	h.cancelMu.Lock()
	if _, exists := h.cancelFns[cancelKey]; exists {
		h.cancelMu.Unlock()
		runCancelCause(nil)
		return nil, &RerunRefusal{Reason: RerunRunActive, Message: "A reply is still running in this chat."}
	}
	runDone := &cancelCompletion{done: make(chan struct{})}
	h.cancelFns[cancelKey] = runCancel
	h.cancelDone[cancelKey] = runDone
	h.cancelMu.Unlock()

	results := make(chan RerunResult, 1)
	var deliverOnce sync.Once
	deliver := func(r RerunResult) { deliverOnce.Do(func() { results <- r }) }
	var admitted atomic.Bool
	req.OnAdmit(func(a RerunAdmission) {
		admitted.Store(true)
		deliver(RerunResult{Admission: &a})
	})

	go func() {
		defer runCancelCause(nil)
		defer func() {
			h.cancelMu.Lock()
			delete(h.cancelFns, cancelKey)
			delete(h.cancelDone, cancelKey)
			close(runDone.done)
			h.cancelMu.Unlock()
		}()
		var run SessionRun
		var streamStart sync.Once
		defer func() {
			if run != nil {
				run.End()
			}
		}()
		var refusalText string
		var streamedError bool
		// Before admission nothing is broadcast: a refused rerun changed
		// nothing and its reason belongs to the requester alone.
		streamFn := func(ev ChatEvent) {
			if !admitted.Load() {
				if ev.Type == "error" {
					refusalText = ev.Content
				}
				return
			}
			streamStart.Do(func() { run = h.beginSessionRun(chatID, nil) })
			if ev.ReportsFailure() {
				streamedError = true
			}
			run.Emit(ev)
		}
		rerun := req
		err := h.chatHandler.HandleChatMessage(runCtx, userID, chatID, content, streamFn, ChatMessageOption{
			OriginalCredential: credential,
			Rerun:              &rerun,
			NativeAttachments:  req.NativeAttachments,
			StreamReasoning:    req.StreamReasoning,
		})
		runDone.cancelled = errors.Is(err, ErrRunCancelled)
		if !admitted.Load() {
			if err == nil {
				err = errors.New("rerun was not admitted")
			}
			deliver(RerunResult{Err: err, Message: refusalText})
			return
		}
		if err == nil {
			return
		}
		if runCtx.Err() == context.Canceled || errors.Is(err, ErrRunCancelled) {
			streamFn(ChatEvent{Type: "done"})
			return
		}
		h.logger.Error("chat rerun error", "error", err, "session_id", chatID)
		if !streamedError {
			streamFn(ChatEvent{Type: "error", Content: "an error occurred processing your message"})
		}
		streamFn(ChatEvent{Type: "done"})
	}()
	return results, nil
}
