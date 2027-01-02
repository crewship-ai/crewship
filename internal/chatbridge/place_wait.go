package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A message that is already saved when its crew or the server turns out to be
// full cannot go to the chat's queue, whose items are saved when they run. It
// waits like a message without a model credential instead (chat_queue.go): a
// durable wait, one automatic start, no time limit. That is the first message
// of a crew whose environment was being built, and a message that lost its
// place while its run was being created.

const (
	waitsForCrewPlaceText   = "Your message is saved and runs on its own when a place is free: this crew already runs as many agents as it can at once."
	waitsForServerPlaceText = "Your message is saved and runs on its own when a place is free: the server already runs as many agents as it can at once."
	// waitsForPlaceCode is the not_run_reason of a message that waits for a place.
	waitsForPlaceCode = "waiting_for_place"
	// waitsForPlaceKey marks its note and event, as waiting_for_credential does.
	waitsForPlaceKey = "waiting_for_place"
)

// placeRetryDelay is how long a waiting message that was told of a free place
// and then lost it leaves before it looks again. Nothing may wake it: what it
// lost the place to can have been seen ending already.
const placeRetryDelay = time.Second

// placeSweepTimeout bounds one look at the waiting messages.
const placeSweepTimeout = 30 * time.Second

// keepWaitingForPlace lets a saved message wait for the place it was refused.
// handled is false when it cannot wait; the caller then refuses it as before.
func (b *Bridge) keepWaitingForPlace(
	ctx context.Context,
	info *ChatInfo,
	userID, chatID, messageID string,
	full ledgerVerdict,
	streamFn func(ws.ChatEvent),
	opt ws.ChatMessageOption,
	resend bool,
	stopped func() error,
	cause error,
) (handled bool, result error) {
	if b.queue == nil || info.HumanAuthority == nil || info.Visibility == "group" || (full != ledgerCrewFull && full != ledgerServerFull) {
		return false, nil
	}
	text, scope := waitsForServerPlaceText, ws.ErrServerCapacity
	if full == ledgerCrewFull {
		text, scope = waitsForCrewPlaceText, fmt.Errorf("%w: %w", ws.ErrCrewCapacity, ws.ErrServerCapacity)
	}
	if resend {
		// Only a message that waits already goes on waiting; its note is there.
		held, err := b.queue.WaitsForPlace(ctx, chatID, messageID)
		if err != nil || !held {
			return false, nil
		}
	} else if opt.QueuedItemID == "" && !opt.QueueIfBusy || opt.NetworkContinuation || opt.Rerun != nil || opt.AcceptDocument != nil || hasMetadataBeyondOpenDocument(opt.Metadata) {
		// The sender's client does not expect an automatic start, or the
		// message is checked against live state when it runs.
		return false, nil
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.AddWait(saveCtx, chatqueue.Wait{ChatID: chatID, MessageID: messageID, UserID: userID, AgentID: info.AgentID,
		Reason: chatqueue.WaitPlace, Authority: encodeAuthority(info.HumanAuthority)}); err != nil {
		b.logger.Error("a message cannot wait for a run place", "chat_id", chatID, "message_id", messageID, "error", err)
		return false, nil
	}
	// From here on a stop takes the wait along. One that came just before did
	// not know of it.
	b.storeEarlyStop(ctx, chatID, opt, messageID)
	if ws.StopRequested(ctx) {
		if err := b.queue.DeleteWait(saveCtx, chatID, messageID); err != nil {
			b.logger.Error("a stopped message still waits for a run place", "chat_id", chatID, "message_id", messageID, "error", err)
		}
		return true, stopped()
	}
	if !resend {
		meta := map[string]any{"reason": waitsForPlaceCode, waitsForPlaceKey: true}
		if full == ledgerCrewFull {
			meta[ws.CapacityScopeKey] = ws.CapacityScopeCrew
		}
		if err := b.recordNotRun(ctx, chatID, messageID, text, meta); err != nil {
			b.logger.Error("failed to record a message that waits for a run place", "chat_id", chatID, "message_id", messageID, "error", err)
			if err := b.queue.DeleteWait(saveCtx, chatID, messageID); err != nil {
				b.logger.Error("a refused message still waits for a run place", "chat_id", chatID, "message_id", messageID, "error", err)
			}
			return false, nil
		}
		event := map[string]any{"message_id": messageID, "status": "not_run", "not_run_reason": waitsForPlaceCode}
		for k, v := range meta {
			event[k] = v
		}
		streamFn(ws.ChatEvent{Type: "error", Content: text, Metadata: event})
	}
	if ws.StopRequested(ctx) {
		return true, stopped() // it took the wait along
	}
	b.broadcastQueue(chatID)
	// The place may have come free before the wait was recorded.
	time.AfterFunc(placeRetryDelay, b.pokePlaceWaits)
	err := fmt.Errorf("agent %s: %w: %w", info.AgentID, ws.ErrWaitsForPlace, scope)
	if cause != nil {
		err = errors.Join(err, cause)
	}
	return true, &ws.MessageNotRun{MessageID: messageID, Code: waitsForPlaceCode, Err: err, Reason: text}
}

// pokePlaceWaits starts the oldest message that can have a place now. Calls
// that come while it looks are answered by one more look.
func (b *Bridge) pokePlaceWaits() {
	if b.queue == nil || b.placeSweeps.Add(1) > 1 {
		return
	}
	go func() {
		for {
			seen := b.placeSweeps.Load()
			ctx, cancel := context.WithTimeout(context.Background(), placeSweepTimeout)
			b.sweepPlaceWaits(ctx)
			cancel()
			if b.placeSweeps.CompareAndSwap(seen, 0) {
				return
			}
		}
	}()
}

// sweepPlaceWaits starts the oldest waiting message whose agent is free and has
// a place. One at a time keeps their order: once it holds its place the next
// one is looked at (releasePlace).
func (b *Bridge) sweepPlaceWaits(ctx context.Context) int {
	if b.queue == nil || chatQueueHeld() {
		return 0
	}
	resolver, ok := b.resolver.(HumanChatResolver)
	if !ok {
		return 0
	}
	waits, err := b.queue.PlaceWaits(ctx, 50)
	if err != nil {
		b.logger.Warn("cannot list messages waiting for a run place", "error", err)
		return 0
	}
	for _, w := range waits {
		if b.agentRunLock.InFlight(w.AgentID) || b.ledgerAdmission(ctx, w.AgentID, w.ChatID, true) != ledgerOpen {
			continue
		}
		if b.startWait(ctx, resolver, w, func(*ChatInfo) bool { return true }) {
			return 1
		}
	}
	return 0
}

// placeWaitHolds reports whether an older message of this chat waits for a
// place, so a new one queues behind it.
func (b *Bridge) placeWaitHolds(ctx context.Context, chatID string) bool {
	if b.queue == nil {
		return false
	}
	held, err := b.queue.WaitsForPlace(ctx, chatID, "")
	if err != nil {
		b.logger.Warn("cannot check the chat's waiting message", "chat_id", chatID, "error", err)
	}
	return held
}

const withdrawnWaitText = "This message was taken back and will not run on its own."

// noteWithdrawn ends the promise of a waiting message in the chat. The wait is
// gone already: a lost note must not let the message run.
func (b *Bridge) noteWithdrawn(ctx context.Context, chatID, messageID string) {
	if b.convStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	if err := b.convStore.Append(ctx, chatID, conversation.Message{
		ID:        "credwait-withdrawn-" + messageID,
		Role:      conversation.RoleSystem,
		Content:   withdrawnWaitText,
		Parts:     []conversation.Part{{Type: "text", Content: withdrawnWaitText}},
		Metadata:  map[string]any{"waiting_for_credential": false, waitsForPlaceKey: false, "withdrawn": true, "message_id": messageID},
		Timestamp: time.Now().UTC(),
	}); err != nil {
		b.logger.Warn("cannot note a message that was taken back", "chat_id", chatID, "message_id", messageID, "error", err)
	} else if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
		b.logger.Warn("increment message count (message taken back)", "chat_id", chatID, "error", err)
	}
}
