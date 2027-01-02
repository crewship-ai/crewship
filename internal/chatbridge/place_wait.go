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
	// waitsBehindText: an older message of the chat waits already.
	waitsBehindText = "Your message is saved and runs on its own after your earlier message in this chat, which waits for a free place."
	// waitsForPlaceText is for a wait whose own note was lost with the server.
	waitsForPlaceText = "Your message is saved and runs on its own when a place is free."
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

// heldNoteAfter is how long the previous turn of a waiting message's chat is
// parked before the chat says so. A turn that a restart interrupted is often
// settled by the server itself. A variable so a test need not wait.
var heldNoteAfter = time.Minute

// canWaitForPlace reports whether a message may start by itself later. The
// sender's client has to expect that, and the message must not be one that is
// checked against live state when it runs.
func canWaitForPlace(info *ChatInfo, opt ws.ChatMessageOption) bool {
	return info.HumanAuthority != nil && info.Visibility != "group" && (opt.QueuedItemID != "" || opt.QueueIfBusy) &&
		!opt.NetworkContinuation && opt.Rerun == nil && opt.AcceptDocument == nil && !hasMetadataBeyondOpenDocument(opt.Metadata)
}

// keepWaitingForPlace lets a saved message wait for the place it was refused,
// or, with full ledgerOpen, behind an older message of its chat that does.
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
	if b.queue == nil || info.HumanAuthority == nil || info.Visibility == "group" {
		return false, nil
	}
	text, waits := "", ws.ErrWaitsForPlace
	switch full {
	case ledgerCrewFull:
		text, waits = waitsForCrewPlaceText, fmt.Errorf("%w: %w: %w", waits, ws.ErrCrewCapacity, ws.ErrServerCapacity)
	case ledgerServerFull:
		text, waits = waitsForServerPlaceText, fmt.Errorf("%w: %w", waits, ws.ErrServerCapacity)
	case ledgerOpen:
		text = waitsBehindText
	default:
		return false, nil
	}
	if resend {
		// Only a message that waits already goes on waiting; its note is there.
		held, err := b.queue.WaitsForPlace(ctx, chatID, messageID)
		if err != nil || !held {
			return false, nil
		}
	} else if !canWaitForPlace(info, opt) {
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
	err := fmt.Errorf("agent %s: %w", info.AgentID, waits)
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

// restorePlaceNote writes the note of a wait that was recorded just before the
// server went down. Without it the message could never be sent again.
func (b *Bridge) restorePlaceNote(ctx context.Context, w chatqueue.Wait) bool {
	err := b.recordNotRun(ctx, w.ChatID, w.MessageID, waitsForPlaceText, map[string]any{"reason": waitsForPlaceCode, waitsForPlaceKey: true})
	if err == nil {
		return true
	}
	b.logger.Error("failed to restore the note of a message that waits for a run place", "chat_id", w.ChatID, "message_id", w.MessageID, "error", err)
	if err := b.queue.ReleaseWait(ctx, w.ChatID, w.MessageID); err != nil {
		b.logger.Warn("cannot release a place wait", "chat_id", w.ChatID, "message_id", w.MessageID, "error", err)
	}
	return false
}

// pausePlaceWait keeps a message that starts now from being tried again within
// placeRetryDelay. Its own end wakes the sweep, so a check that always finds a
// place and a start that never gets it would otherwise repeat without a break.
func (b *Bridge) pausePlaceWait(messageID string) {
	b.placeTried.Store(messageID, struct{}{})
	time.AfterFunc(placeRetryDelay, func() { b.placeTried.Delete(messageID) })
}

// heldNoted marks a waiting message whose chat already says what holds it.
type heldNoted struct{}

// notePlaceHeld says once that w no longer waits for a place: the previous turn
// of its chat is parked and may stay so until a person ends it.
func (b *Bridge) notePlaceHeld(ctx context.Context, w chatqueue.Wait) {
	hold := b.reconciliationHold(ctx, w.AgentID, w.ChatID, true)
	if hold == nil {
		b.placeHeld.Delete(w.MessageID)
		return
	}
	held, _ := b.placeHeld.LoadOrStore(w.MessageID, time.Now())
	since, pending := held.(time.Time)
	if !pending || b.convStore == nil || time.Since(since) < heldNoteAfter {
		return
	}
	id := "placewait-held-" + w.MessageID
	msgs, err := b.convStore.ReadTranscript(ctx, w.ChatID)
	if err != nil {
		b.logger.Warn("cannot read the chat of a waiting message", "chat_id", w.ChatID, "error", err)
		return
	}
	for _, m := range msgs {
		if m.ID == id {
			b.placeHeld.Store(w.MessageID, heldNoted{})
			return
		}
	}
	text := "Your message still waits. The previous turn in this chat is held by a run the server lost track of (work item " + hold.WorkID + "). It may not free itself. " +
		reconciliationNextStep(hold, w.UserID) + " Your message then runs on its own."
	if err := b.convStore.Append(ctx, w.ChatID, conversation.Message{
		ID:        id,
		Role:      conversation.RoleSystem,
		Content:   text,
		Parts:     []conversation.Part{{Type: "text", Content: text}},
		Metadata:  map[string]any{waitsForPlaceKey: true, "message_id": w.MessageID, "work_id": hold.WorkID},
		Timestamp: time.Now().UTC(),
	}); err != nil {
		b.logger.Warn("cannot note what a waiting message waits for", "chat_id", w.ChatID, "error", err)
		return
	}
	b.placeHeld.Store(w.MessageID, heldNoted{})
	if err := b.resolver.IncrementMessageCount(ctx, w.ChatID, 1); err != nil {
		b.logger.Warn("increment message count (waiting message held)", "chat_id", w.ChatID, "error", err)
	}
	b.broadcastQueue(w.ChatID)
}

// StopWaiting implements ws.WaitingMessageStopper: a stop in a chat where
// nothing runs takes back the person's messages that wait there. Like any stop
// it pauses what is queued behind them.
func (b *Bridge) StopWaiting(ctx context.Context, userID, chatID string) (bool, error) {
	if b.queue == nil {
		return false, nil
	}
	ids, err := b.queue.WithdrawWaits(ctx, chatID, userID)
	for _, id := range ids {
		b.noteWithdrawn(ctx, chatID, id)
	}
	if len(ids) > 0 {
		b.pauseBehindStop(chatID)
		b.broadcastQueue(chatID)
	}
	return len(ids) > 0, err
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
	waits, err := b.queue.PlaceWaits(ctx)
	if err != nil {
		b.logger.Warn("cannot list messages waiting for a run place", "error", err)
		return 0
	}
	refused := map[string]bool{} // agents without a place: their other chats have none either
	paused := map[string]bool{}  // chats whose older message was just tried: the others stay behind it
	for _, w := range waits {
		if _, tried := b.placeTried.Load(w.MessageID); tried {
			paused[w.ChatID] = true
		}
		if paused[w.ChatID] || refused[w.AgentID] || b.agentRunLock.InFlight(w.AgentID) {
			continue
		}
		switch b.ledgerAdmission(ctx, w.AgentID, w.ChatID, true) {
		case ledgerOpen:
			if b.startWait(ctx, resolver, w, func(*ChatInfo) bool { return true }) {
				return 1
			}
		case ledgerSessionBusy:
			b.notePlaceHeld(ctx, w)
		default:
			refused[w.AgentID] = true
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
	b.placeHeld.Delete(messageID)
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
