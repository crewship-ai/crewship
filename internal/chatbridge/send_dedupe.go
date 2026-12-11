package chatbridge

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Safe retry of a send (handoff §5.2, chatqueue/acceptances.go).
//
// A send that carries a client_message_id holds a reservation of the id
// while it is admitted. The reservation becomes the durable acceptance in
// the same transaction as the queue insert, or right before the human turn
// is saved for a send that runs at once; a send refused before anything was
// saved releases it. A send that repeats an accepted id gets the original
// outcome (*ws.MessageAlreadyAccepted) and starts nothing, also after the
// queue item ran or was removed, and after a restart.
//
// A copy that meets a reservation still pending (the original is being
// admitted right now) waits for it here, so of two concurrent copies
// exactly one runs and the other is answered as a duplicate.

// sendWaitTimeout bounds how long a copy of a send waits for the original's
// admission (a resolve, the run slot and the agent: normally milliseconds).
// A var so tests can shorten it.
var sendWaitTimeout = 30 * time.Second

// sendWaitPoll is the re-read interval for a pending reservation that this
// process does not hold a wait for (it settled between the two reads).
const sendWaitPoll = 50 * time.Millisecond

// dedupeEligible reports whether a send is a person's own send whose client
// message id is deduplicated. A server run of a queued item, a resumed or
// continued turn and a rerun carry no new acceptance.
func dedupeEligible(opt ws.ChatMessageOption) bool {
	return opt.ClientMessageID != "" && opt.QueuedItemID == "" && !opt.HumanResume && !opt.NetworkContinuation && opt.Rerun == nil
}

// ReserveSend implements ws.SendReserver. It returns the reservation the send
// carries, or the duplicate answer when the id is already accepted. Without
// a queue store there is nothing to deduplicate against: no reservation, no
// duplicate.
func (b *Bridge) ReserveSend(ctx context.Context, userID, chatID, clientMessageID string) (string, *ws.MessageAlreadyAccepted, error) {
	if b.queue == nil || clientMessageID == "" {
		return "", nil, nil
	}
	deadline := time.NewTimer(sendWaitTimeout)
	defer deadline.Stop()
	for {
		reservation, existing, err := b.queue.ReserveSend(ctx, chatID, userID, clientMessageID)
		if err != nil {
			return "", nil, err
		}
		if reservation != "" {
			b.openSendWait(reservation)
			return reservation, nil, nil
		}
		if existing.State == chatqueue.AcceptanceAccepted {
			return "", b.alreadyAccepted(ctx, existing), nil
		}
		// Pending for another send of this process (or released between
		// the insert and the read): wait for it to settle, then look again.
		wait := b.sendWait(existing.Reservation)
		if wait == nil && existing.MessageID != "" {
			if err := b.reconcilePreparedDirectSend(ctx, existing); err != nil {
				return "", nil, err
			}
			continue
		}
		var poll *time.Timer
		var polled <-chan time.Time
		if wait == nil {
			poll = time.NewTimer(sendWaitPoll)
			polled = poll.C
		}
		select {
		case <-wait:
		case <-polled:
		case <-deadline.C:
			return "", nil, ws.ErrSendInProgress
		case <-ctx.Done():
			return "", nil, ws.ErrSendInProgress
		}
		if poll != nil {
			poll.Stop()
		}
	}
}

// ReleaseSend implements ws.SendReserver: it deletes a reservation that was
// not accepted. An accepted one is kept.
func (b *Bridge) ReleaseSend(reservation string) {
	if b.queue == nil || reservation == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.ReleaseSend(ctx, reservation); err != nil {
		b.logger.Warn("send reservation not released", "error", err)
	}
	b.settleSendWait(reservation)
}

// acceptDirectSend records the acceptance of a send that runs at once,
// after its human turn messageID is saved.
func (b *Bridge) acceptDirectSend(ctx context.Context, reservation, messageID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	return b.queue.AcceptReservedSend(ctx, reservation, messageID)
}

// reconcilePreparedDirectSend runs only after the originating send stopped
// writing, or before the server admits new requests during startup.
func (b *Bridge) reconcilePreparedDirectSend(ctx context.Context, send chatqueue.Acceptance) error {
	// Only one recovery may write and sync the not-run notice before any
	// concurrent retry can publish the same receipt.
	b.directSendRecoveryMu.Lock()
	defer b.directSendRecoveryMu.Unlock()
	current, found, err := b.queue.AcceptedSend(ctx, send.ChatID, send.UserID, send.ClientMessageID)
	if err != nil {
		return err
	}
	if !found || current.State != chatqueue.AcceptancePending || current.Reservation != send.Reservation {
		return nil
	}
	messages, err := b.convStore.ReadTranscriptForRecovery(ctx, send.ChatID)
	if err != nil {
		return err
	}
	var saved, reported bool
	for _, message := range messages {
		saved = saved || (message.ID == send.MessageID && message.Role == conversation.RoleUser)
		reported = reported || message.ID == "notrun-"+send.MessageID
	}
	if saved {
		if !reported {
			if err := b.recordNotRun(ctx, send.ChatID, send.MessageID, "The message was saved, but execution was interrupted before it could start.", nil); err != nil {
				return err
			}
		}
		if err := b.convStore.SyncSession(ctx, send.ChatID); err != nil {
			return err
		}
		err := b.acceptDirectSend(ctx, send.Reservation, send.MessageID)
		if errors.Is(err, chatqueue.ErrReservationLost) {
			return nil // A concurrent retry already settled the reservation.
		}
		return err
	}
	return b.queue.DiscardPreparedDirectSend(ctx, send)
}

// alreadyAccepted is the duplicate answer for an accepted record.
func (b *Bridge) alreadyAccepted(ctx context.Context, a chatqueue.Acceptance) *ws.MessageAlreadyAccepted {
	d := &ws.MessageAlreadyAccepted{
		ClientMessageID: a.ClientMessageID,
		QueuedItemID:    a.QueuedItemID,
		MessageID:       a.MessageID,
		Status:          ws.AcceptedStatusSaved,
	}
	if a.MessageID == "" && a.QueuedItemID != "" {
		it, err := b.queue.Get(ctx, a.ChatID, a.QueuedItemID)
		switch {
		case err == nil:
			d.Status, d.Position = ws.AcceptedStatusQueued, it.Position
		case errors.Is(err, chatqueue.ErrNotFound):
			// Gone without a saved message: its author removed it.
			d.Status = ws.AcceptedStatusRemoved
		default:
			b.logger.Warn("cannot read the queued item of an accepted send", "chat_id", a.ChatID, "item_id", a.QueuedItemID, "error", err)
			d.Status = ws.AcceptedStatusQueued
		}
	}
	return d
}

func (b *Bridge) openSendWait(reservation string) {
	b.sendWaitMu.Lock()
	defer b.sendWaitMu.Unlock()
	if b.sendWaits == nil {
		b.sendWaits = map[string]chan struct{}{}
	}
	if _, ok := b.sendWaits[reservation]; !ok {
		b.sendWaits[reservation] = make(chan struct{})
	}
}

func (b *Bridge) sendWait(reservation string) <-chan struct{} {
	b.sendWaitMu.Lock()
	defer b.sendWaitMu.Unlock()
	if ch, ok := b.sendWaits[reservation]; ok {
		return ch
	}
	return nil
}

// settleSendWait wakes the copies waiting for a reservation: it was accepted
// or released.
func (b *Bridge) settleSendWait(reservation string) {
	b.sendWaitMu.Lock()
	defer b.sendWaitMu.Unlock()
	if ch, ok := b.sendWaits[reservation]; ok {
		close(ch)
		delete(b.sendWaits, reservation)
	}
}
