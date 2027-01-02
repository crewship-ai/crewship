package chatbridge

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A person can stop a message before its agent has started. Nothing ran then,
// which is what the stop asked for and no failure of the container runtime.

// untilSaved derives a context that a stop, or the server's shutdown, ends only
// after a bounded time. A message that was taken from the person must reach the
// chat first: a stop is no reason to lose it. The caller's own deadline counts.
func untilSaved(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, release := context.WithoutCancel(parent), context.CancelFunc(func() {})
	if deadline, ok := parent.Deadline(); ok {
		ctx, release = context.WithDeadline(ctx, deadline)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	unlimited := context.AfterFunc(parent, func() {
		time.AfterFunc(ledgerWriteTimeout, func() { cancel(context.Cause(parent)) })
	})
	return ctx, func() {
		unlimited()
		cancel(nil)
		release()
	}
}

// savedContext ends with the caller's context again, with the values that were
// added while the message was being saved. It has to be the caller's own end, not
// one passed on: whether a stop came before or after the agent's end is decided
// by looking at the context right then.
type savedContext struct {
	context.Context
	values context.Context
}

func (c savedContext) Value(key any) any {
	v := c.values.Value(key)
	if _, ok := v.(context.Context); ok {
		return c.Context.Value(key) // how contexts find the one that cancels them
	}
	return v
}

// storeEarlyStop keeps such a stop for the time before the run has a record of
// its own. Only a message this server started by itself needs it: the next
// server would start that one again. A message the person has just sent never
// starts by itself after a restart, unless it waits for a model credential:
// waiting names such a message.
func (b *Bridge) storeEarlyStop(ctx context.Context, chatID string, opt ws.ChatMessageOption, waiting string) {
	if waiting == "" {
		waiting, _ = opt.Metadata[ResendOfMetadataKey].(string)
	}
	if b.queue == nil || opt.QueuedItemID == "" && waiting == "" {
		return
	}
	store := func() (bool, error) {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
		defer cancel()
		var err error
		if waiting != "" {
			if err := b.queue.DeleteWait(saveCtx, chatID, waiting); err != nil {
				return false, err
			}
		}
		switch {
		case opt.QueuedItemID == "":
		case opt.NetworkContinuation:
			err = b.queue.RetireNetworkContinuation(saveCtx, chatID, opt.QueuedItemID)
		default:
			// Without its mark the item pauses after a restart, and the
			// person decides.
			err = b.queue.ClearAgentWait(saveCtx, chatID)
		}
		return err == nil, err
	}
	ws.OnStopRequest(ctx, store)
}

// pauseBehindStop pauses what waits behind a message that was stopped before it
// owned the chat. Nothing else would start or pause it any more.
func (b *Bridge) pauseBehindStop(chatID string) {
	if b.queue == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	n, err := b.queue.PauseChat(ctx, chatID)
	if err != nil {
		b.logger.Error("cannot pause the messages behind a stopped one", "chat_id", chatID, "error", err)
	}
	if n > 0 {
		b.broadcastQueue(chatID)
	}
}

// recordStoppedStart shows the stop in the chat like that of a running agent:
// an empty reply marked as stopped.
func (b *Bridge) recordStoppedStart(ctx context.Context, chatID, agentID string, streamFn func(ws.ChatEvent), count func(context.Context, int) error, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	at, id := time.Now().UTC(), generateMsgID()
	if err := b.convStore.Append(ctx, chatID, conversation.Message{
		ID: id, AgentID: agentID, Role: conversation.RoleAssistant,
		Metadata: map[string]any{InterruptedMetadataKey: true}, Timestamp: at,
	}); err != nil {
		b.logger.Error("failed to record a stop before the start", "error", err, "chat_id", chatID)
	} else {
		saved := map[string]any{"message_id": id, InterruptedMetadataKey: true, "replied_at": at.Format("2006-01-02T15:04:05.000Z")}
		if rev, err := b.convStore.Revision(ctx, chatID); err == nil {
			saved["revision"] = rev
		}
		streamFn(ws.ChatEvent{Type: MessageSavedEventType, Metadata: saved})
	}
	if count != nil {
		if err := count(ctx, 1); err != nil {
			b.logger.Warn("failed to update message count", "chat_id", chatID, "error", err)
		}
	}
	return errors.Join(ws.ErrRunCancelled, cause)
}
