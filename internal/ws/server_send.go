package ws

import (
	"context"
	"errors"
	"sync"
)

// Server-side first send (PRD chat v5, B10).
//
// A new chat's first message used to reach the agent only through a socket
// `send_message`. The new chat page creates the chat, stores its files and
// sends the message in one idempotent HTTP request instead, so the send has to
// be startable without a socket. SubmitChatMessage is that entry point. It
// runs the SAME lifecycle handleSendMessage runs — one run per user+chat in
// the cancel registry (so Stop works on it), the shared SessionRun recording
// (so every subscriber, a reload and a resume see it), the run detached from
// the caller onto the hub's server-lifetime context — and differs only in who
// hears about the outcome: the HTTP caller, through the return value, rather
// than a socket.

// ErrChatUnavailable means the hub has no chat handler wired (early boot).
var ErrChatUnavailable = errors.New("chat not available")

// ErrChatAccessDenied means the user may not post to this chat's channel.
var ErrChatAccessDenied = errors.New("access denied")

// ErrRunInProgress means this user already has a run on this chat.
var ErrRunInProgress = errors.New("a message is already being processed")

// SubmitResult is what the caller learns about a submitted message.
type SubmitResult struct {
	// MessageID of the saved human turn; empty when nothing was saved.
	MessageID string
	// NotRun is true when the message was saved but did not start a run
	// (the agent was busy, its environment was unavailable). The person can
	// send it again from the chat.
	NotRun bool
	// Queued is true when the message was not saved or run but accepted into
	// the chat's durable queue (a QueueIfBusy send whose agent was busy). It
	// runs, and is saved, once the agent is free. QueuedItemID names the
	// queue item; MessageID is empty.
	Queued       bool
	QueuedItemID string
	// Duplicate is true when opt.ClientMessageID was already accepted in
	// this chat for this person (safe retry): nothing was saved, queued or
	// started now. MessageID and/or QueuedItemID name the original; Queued is
	// true while it still waits in the queue, and Removed when its author
	// removed it from the queue before it ran.
	Duplicate bool
	Removed   bool
}

// duplicateResult is the SubmitResult of a repeated client message id.
func duplicateResult(d *MessageAlreadyAccepted) SubmitResult {
	return SubmitResult{
		Duplicate:    true,
		MessageID:    d.MessageID,
		QueuedItemID: d.QueuedItemID,
		Queued:       d.Status == AcceptedStatusQueued,
		Removed:      d.Status == AcceptedStatusRemoved,
	}
}

// SubmitChatMessage persists content as the user's message on chatID and
// starts the agent run, exactly like a socket send. It returns once the human
// turn is saved (its message id), refused, or ctx ends; the run itself keeps
// going after it returns. A refusal that saved nothing returns an error and
// an empty MessageID, so the caller may safely try again.
func (h *Hub) SubmitChatMessage(ctx context.Context, userID, chatID, content string, opt ChatMessageOption) (SubmitResult, error) {
	if h == nil || h.chatHandler == nil {
		return SubmitResult{}, ErrChatUnavailable
	}
	if userID == "" || chatID == "" || content == "" {
		return SubmitResult{}, errors.New("user, chat and content are required")
	}
	if h.channelAuth != nil {
		ok, err := h.channelAuth.CanSubscribe(ctx, userID, "session:"+chatID)
		if err != nil || !ok {
			return SubmitResult{}, ErrChatAccessDenied
		}
	}

	// Safe retry: a repeated client message id answers the original and
	// starts nothing; of two concurrent copies exactly one goes on.
	reservation, releaseReservation, duplicate, err := h.reserveSend(ctx, userID, chatID, opt.ClientMessageID)
	if duplicate != nil {
		return duplicateResult(duplicate), nil
	}
	if err != nil {
		return SubmitResult{}, err
	}
	if reservation != "" {
		opt.SendReservation = reservation
	}

	cancelKey := userID + ":" + chatID
	runCtx, runCancelCause := context.WithCancelCause(h.baseRunContext())
	runCancel := func() { runCancelCause(ErrExplicitStopRequested) }
	h.cancelMu.Lock()
	if _, exists := h.cancelFns[cancelKey]; exists {
		h.cancelMu.Unlock()
		runCancelCause(nil)
		releaseReservation()
		return SubmitResult{}, ErrRunInProgress
	}
	runDone := &cancelCompletion{done: make(chan struct{})}
	h.cancelFns[cancelKey] = runCancel
	h.cancelDone[cancelKey] = runDone
	h.cancelMu.Unlock()

	type outcome struct {
		res SubmitResult
		err error
	}
	answer := make(chan outcome, 1)
	var answered sync.Once
	reply := func(res SubmitResult, err error) {
		answered.Do(func() { answer <- outcome{res, err} })
	}

	go func() {
		defer runCancelCause(nil)
		defer releaseReservation()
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
		var mu sync.Mutex
		var savedID string
		var streamedError bool
		streamFn := func(ev ChatEvent) {
			if ev.Type == "user_message" {
				if md, ok := ev.Metadata.(map[string]any); ok && md["author_user_id"] == userID {
					if id, _ := md["message_id"].(string); id != "" {
						mu.Lock()
						savedID = id
						mu.Unlock()
						// A kept, not-run message is answered as not run:
						// the echo comes before HandleChatMessage returns
						// *MessageNotRun, and the first answer wins.
						defer reply(SubmitResult{MessageID: id, NotRun: ev.KeptNotRun}, nil)
					}
				}
			}
			streamStart.Do(func() { run = h.BeginSessionRun(chatID) })
			if ev.ReportsFailure() {
				mu.Lock()
				streamedError = true
				mu.Unlock()
			}
			run.Emit(ev)
		}

		err := h.chatHandler.HandleChatMessage(runCtx, userID, chatID, content, streamFn, opt)
		runDone.cancelled = errors.Is(err, ErrRunCancelled)
		mu.Lock()
		id, said := savedID, streamedError
		mu.Unlock()
		if err == nil {
			reply(SubmitResult{MessageID: id}, nil)
			return
		}
		if runCtx.Err() == context.Canceled || errors.Is(err, ErrRunCancelled) {
			if run != nil {
				streamFn(ChatEvent{Type: "done"})
			}
			reply(SubmitResult{MessageID: id}, nil)
			return
		}
		var notRun *MessageNotRun
		if errors.As(err, &notRun) && notRun.MessageID != "" {
			// Saved, not run. Nothing goes on the shared channel: a busy
			// refusal must never finish another user's live turn.
			reply(SubmitResult{MessageID: notRun.MessageID, NotRun: true}, nil)
			return
		}
		var accepted *MessageAlreadyAccepted
		if errors.As(err, &accepted) {
			// The id was accepted by another send meanwhile: answer it.
			reply(duplicateResult(accepted), nil)
			return
		}
		var queued *MessageQueued
		if errors.As(err, &queued) && queued.ItemID != "" {
			// Accepted into the chat's queue: a success, not a failure. Nothing
			// was saved and nothing goes on the shared channel; the handler
			// already announced the queue (queue_updated).
			reply(SubmitResult{Queued: true, QueuedItemID: queued.ItemID}, nil)
			return
		}
		if errors.Is(err, ErrAgentBusy) {
			reply(SubmitResult{}, err)
			return
		}
		if errors.Is(err, ErrCrewProvisioning) {
			// The build card is already on the channel. The message ran only
			// if its human turn was saved; otherwise the caller keeps it.
			if run != nil {
				streamFn(ChatEvent{Type: "done"})
			}
			if id != "" {
				reply(SubmitResult{MessageID: id}, nil)
			} else {
				reply(SubmitResult{}, err)
			}
			return
		}
		h.logger.Error("server chat submit error", "error", err, "session_id", chatID)
		if id != "" {
			// The human turn is saved; the failure belongs to the run and is
			// reported on the channel like any other run error.
			if !said {
				streamFn(ChatEvent{Type: "error", Content: "an error occurred processing your message"})
			}
			streamFn(ChatEvent{Type: "done"})
			reply(SubmitResult{MessageID: id}, nil)
			return
		}
		if run != nil {
			if !said {
				streamFn(ChatEvent{Type: "error", Content: "an error occurred processing your message"})
			}
			streamFn(ChatEvent{Type: "done"})
		}
		reply(SubmitResult{}, err)
	}()

	select {
	case out := <-answer:
		return out.res, out.err
	case <-ctx.Done():
		return SubmitResult{}, ctx.Err()
	}
}

// ChatRunActive reports whether userID has a run in flight on chatID, started
// over the socket or by SubmitChatMessage.
func (h *Hub) ChatRunActive(userID, chatID string) bool {
	if h == nil {
		return false
	}
	h.cancelMu.Lock()
	defer h.cancelMu.Unlock()
	_, ok := h.cancelFns[userID+":"+chatID]
	return ok
}
