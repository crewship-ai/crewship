package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Safe retry of a send (send_message.client_message_id, POST …/chats/start).
//
// The server accepts a client message id at most once per chat and sender
// and remembers it for at least 30 days, also after the message ran and across a
// restart. A send that repeats an accepted id is answered with the original
// outcome and starts nothing:
//
//   - still waiting in the chat's queue: the private message_queued frame,
//     with duplicate: true;
//   - otherwise: the private message_accepted frame, with duplicate: true,
//     status (saved · removed) and the original message_id and/or item_id.
//
// Two concurrent sends with the same id: exactly one is accepted. The other
// waits until the first is admitted or refused, then gets the duplicate
// answer (or, when the first was refused before anything was saved, goes on
// as a send of its own).

// MessageAcceptedFrameType is the private answer to a send whose
// client_message_id was already accepted and no longer waits in the queue.
const MessageAcceptedFrameType = "message_accepted"

// Statuses of MessageAlreadyAccepted.
const (
	// AcceptedStatusQueued: the original still waits in the chat's queue.
	AcceptedStatusQueued = "queued"
	// AcceptedStatusSaved: the original is a saved transcript message (it
	// ran, runs now, or was kept as not run).
	AcceptedStatusSaved = "saved"
	// AcceptedStatusRemoved: the original was queued and removed by its
	// author before it ran.
	AcceptedStatusRemoved = "removed"
)

// MessageAlreadyAccepted answers a send whose client message id this chat
// and sender already used. It is returned (as an error) by the chat handler;
// nothing was saved, queued or started for it.
type MessageAlreadyAccepted struct {
	ClientMessageID string
	// QueuedItemID is the queue item the original send was accepted as, ""
	// when it ran at once.
	QueuedItemID string
	// Position is the item's place in the queue while Status is queued.
	Position int
	// MessageID is the original's saved human turn, "" while it waits in the
	// queue or when it was removed.
	MessageID string
	Status    string
}

func (e *MessageAlreadyAccepted) Error() string {
	return fmt.Sprintf("client message id %q was already accepted (%s)", e.ClientMessageID, e.Status)
}

// ErrSendInProgress: another send with the same client message id is still
// being admitted and did not settle in time. Nothing was accepted for this
// one; sending again with the same id later gets the outcome.
var ErrSendInProgress = errors.New("a send with this client_message_id is still being processed")

// SendReserver is the optional chat-handler capability behind safe retry.
// ReserveSend claims a client message id for one send before anything about
// it is decided. It returns the reservation the send carries
// (ChatMessageOption.SendReservation) or, when the id was already accepted,
// the duplicate answer. ReleaseSend ends a reservation that was not accepted
// (the send was refused before anything was saved or queued); after an
// acceptance it changes nothing.
type SendReserver interface {
	ReserveSend(ctx context.Context, userID, chatID, clientMessageID string) (reservation string, duplicate *MessageAlreadyAccepted, err error)
	ReleaseSend(reservation string)
}

// SendDeduplicator is an optional refinement of SendReserver: a handler that
// implements it says whether it can recognise a repeat as it is set up now.
type SendDeduplicator interface {
	DeduplicatesSends() bool
}

// pong answers a client's ping. It promises to recognise a repeated
// client_message_id only when the handler really does.
func (h *Hub) pong() []byte {
	if _, ok := h.chatHandler.(SendReserver); !ok {
		return pongMessageBytes
	}
	if d, ok := h.chatHandler.(SendDeduplicator); ok && !d.DeduplicatesSends() {
		return pongMessageBytes
	}
	return pongDedupeMessageBytes
}

// reserveSend claims a send's client message id through the handler. ok is
// false when the sender has already been answered (duplicate or refusal).
// release must be called once the send is over.
func (h *Hub) reserveSend(ctx context.Context, userID, chatID, clientMessageID string) (reservation string, release func(), duplicate *MessageAlreadyAccepted, err error) {
	release = func() {}
	if clientMessageID == "" || h == nil || h.chatHandler == nil {
		return "", release, nil, nil
	}
	reserver, ok := h.chatHandler.(SendReserver)
	if !ok {
		return "", release, nil, nil
	}
	reservation, duplicate, err = reserver.ReserveSend(ctx, userID, chatID, clientMessageID)
	if err != nil || duplicate != nil {
		return "", release, duplicate, err
	}
	return reservation, func() { reserver.ReleaseSend(reservation) }, nil, nil
}

// sendAlreadyAccepted answers the sender alone, like sendMessageQueued.
func (c *Client) sendAlreadyAccepted(channel, chatID, receiptID string, d *MessageAlreadyAccepted) {
	frameType := MessageAcceptedFrameType
	payload := map[string]any{"session_id": chatID, "duplicate": true, "status": d.Status}
	if d.ClientMessageID != "" {
		payload["client_message_id"] = d.ClientMessageID
	}
	if d.MessageID != "" {
		payload["message_id"] = d.MessageID
	}
	if d.QueuedItemID != "" {
		payload["item_id"] = d.QueuedItemID
	}
	if d.Status == AcceptedStatusQueued && d.QueuedItemID != "" {
		// A client that knows only message_queued reads this as its ack.
		frameType = MessageQueuedFrameType
		payload["position"] = d.Position
	}
	if len(receiptID) > 0 && len(receiptID) <= 64 {
		payload["receipt_id"] = receiptID
	}
	data, err := json.Marshal(ServerMessage{Type: frameType, Channel: channel, Payload: payload})
	if err == nil {
		c.safeSend(data)
	}
}
