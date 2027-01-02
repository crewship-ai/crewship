package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// MessageQueuedFrameType is the private ack a sender receives when its
// send_message was put in the chat's queue instead of running (Chat v5 B4).
const MessageQueuedFrameType = "message_queued"

// QueueUpdatedEventType is broadcast on the chat's session channel whenever
// its queue changes, with the full list, so every viewer shows the same
// queued messages.
const QueueUpdatedEventType = "queue_updated"

// MessageQueued answers a send that did not run now but was queued to run
// after the current one. It is returned (as an error) by the chat handler;
// handleSendMessage turns it into a private message_queued frame.
type MessageQueued struct {
	ItemID   string
	Position int
}

func (e *MessageQueued) Error() string {
	return fmt.Sprintf("message queued as %s at position %d", e.ItemID, e.Position)
}

// ChatQueuer is the optional chat-handler capability behind
// send_message.queue_if_busy. EnqueueIfBusy queues the message when the chat
// has a live run and returns nil, nil when it does not (the send then takes
// the ordinary path).
type ChatQueuer interface {
	EnqueueIfBusy(ctx context.Context, userID, chatID, content string, opt ChatMessageOption) (*MessageQueued, error)
}

// ServerRunContext is the context a server-started run derives from: the
// hub's server lifetime, never a socket.
func (h *Hub) ServerRunContext() context.Context {
	if h == nil {
		return context.Background()
	}
	return h.baseRunContext()
}

// RegisterServerRun makes a run the server started on a person's behalf (a
// queued message, a message that waited for a credential) stoppable with
// that person's ordinary cancel_message, exactly like a run their socket
// started. ok is false when the person already has a registered run in this
// chat. release must be called once when the run returns, with its error: that
// answers any socket waiting on a cancel_result.
func (h *Hub) RegisterServerRun(userID, chatID string, cancel context.CancelFunc) (release func(err error), ok bool) {
	return h.registerServerRun(userID, chatID, cancel, nil)
}

// RegisterStoppableRun is RegisterServerRun for a run whose stop has to be
// stored before it is accepted.
func (h *Hub) RegisterStoppableRun(userID, chatID string, stop *RunStop) (release func(err error), ok bool) {
	return h.registerServerRun(userID, chatID, func() { stop.cancel(ErrExplicitStopRequested) }, stop)
}

func (h *Hub) registerServerRun(userID, chatID string, cancel context.CancelFunc, stop *RunStop) (release func(err error), ok bool) {
	if h == nil || userID == "" || chatID == "" || cancel == nil {
		return func(error) {}, false
	}
	key := userID + ":" + chatID
	h.cancelMu.Lock()
	if _, exists := h.cancelFns[key]; exists {
		h.cancelMu.Unlock()
		return func(error) {}, false
	}
	done := &cancelCompletion{done: make(chan struct{})}
	h.cancelFns[key] = cancel
	h.cancelDone[key] = done
	if stop != nil {
		h.runStops[key] = stop
	}
	h.cancelMu.Unlock()
	released := false
	return func(err error) {
		h.cancelMu.Lock()
		defer h.cancelMu.Unlock()
		if released {
			return
		}
		released = true
		if h.cancelDone[key] == done {
			delete(h.cancelFns, key)
			delete(h.cancelDone, key)
			delete(h.runStops, key)
		}
		done.settle(err)
		close(done.done)
	}, true
}

// sendMessageQueued answers the sender alone. It is not part of the
// resumable run stream (no seq); the broadcast queue_updated carries the
// shared state.
func (c *Client) sendMessageQueued(channel, chatID, receiptID string, q *MessageQueued) {
	payload := map[string]any{"session_id": chatID, "item_id": q.ItemID, "position": q.Position}
	if len(receiptID) > 0 && len(receiptID) <= 64 {
		payload["receipt_id"] = receiptID
	}
	data, err := json.Marshal(ServerMessage{Type: MessageQueuedFrameType, Channel: channel, Payload: payload})
	if err == nil {
		c.safeSend(data)
	}
}

// queueIfBusy offers a queue_if_busy send to the handler's queue. handled is
// true when the sender has been answered (queued, or refused).
func (c *Client) queueIfBusy(ctx context.Context, channel string, payload sendMessagePayload, opt ChatMessageOption, refuse func(string)) (handled bool) {
	if !payload.QueueIfBusy {
		return false
	}
	queuer, ok := c.hub.chatHandler.(ChatQueuer)
	if !ok {
		return false
	}
	queued, err := queuer.EnqueueIfBusy(ctx, c.userID, payload.ChatID, payload.Content, opt)
	if err != nil {
		var asQueued *MessageQueued
		if errors.As(err, &asQueued) {
			c.sendMessageQueued(channel, payload.ChatID, payload.ReceiptID, asQueued)
			return true
		}
		var accepted *MessageAlreadyAccepted
		if errors.As(err, &accepted) {
			c.sendAlreadyAccepted(channel, payload.ChatID, payload.ReceiptID, accepted)
			return true
		}
		c.hub.logger.Info("queue_if_busy refused", "session_id", payload.ChatID, "user_id", c.userID, "error", err)
		refuse(queueRefusalText(err))
		return true
	}
	if queued == nil {
		return false
	}
	c.sendMessageQueued(channel, payload.ChatID, payload.ReceiptID, queued)
	return true
}

// QueueRefusal is a queue error whose text may be shown to the sender.
type QueueRefusal interface{ QueueRefusal() string }

func queueRefusalText(err error) string {
	var r QueueRefusal
	if errors.As(err, &r) {
		return r.QueueRefusal()
	}
	return "Your message could not be queued. Try again when the agent has finished."
}

// Client → server queue verbs (Chat v5 B4). Each carries
// {"session_id", "item_id"?, "request_id"?} and needs the same channel
// authorization as subscribe.
const (
	QueueListMessageType    = "queue_list"
	QueueRemoveMessageType  = "queue_remove"
	QueueSendNowMessageType = "queue_send_now"
	// QueueActionResultType answers queue_remove / queue_send_now to the
	// requesting socket alone.
	QueueActionResultType = "queue_action_result"
)

// ChatQueueController is the optional chat-handler capability behind the
// queue verbs. The chat bridge implements it.
type ChatQueueController interface {
	// ChatQueueSnapshot is the queue_updated payload for one chat.
	ChatQueueSnapshot(ctx context.Context, chatID string) (any, error)
	RemoveQueued(ctx context.Context, chatID, itemID, userID string) error
	SendQueuedNow(ctx context.Context, chatID, itemID, userID string) (started bool, err error)
}

type queueMessagePayload struct {
	ChatID    string `json:"session_id"`
	ItemID    string `json:"item_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

func (c *Client) handleQueueMessage(msg ClientMessage) {
	var payload queueMessagePayload
	raw := unwrapDoubleEncoded(msg.Payload)
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ChatID == "" || len(payload.RequestID) > 128 || len(payload.ItemID) > 128 {
		c.sendError(msg.Channel, "invalid queue request")
		return
	}
	channel := "session:" + payload.ChatID
	controller, ok := c.hub.chatHandler.(ChatQueueController)
	if !ok {
		c.sendError(channel, "chat queue not available")
		return
	}
	// Same gate as sending; authorizer errors fail closed.
	if c.hub.channelAuth == nil {
		c.sendError(channel, "access denied")
		return
	}
	if allowed, err := c.hub.canAct(c.ctx, c.userID, payload.ChatID); err != nil || !allowed {
		c.hub.logger.Warn("queue request denied", "user_id", c.userID, "channel", channel, "error", err)
		c.sendError(channel, "access denied")
		return
	}
	switch msg.Type {
	case QueueListMessageType:
		snapshot, err := controller.ChatQueueSnapshot(c.ctx, payload.ChatID)
		if err != nil {
			c.sendError(channel, "chat queue not available")
			return
		}
		if data, err := json.Marshal(ServerMessage{Type: QueueUpdatedEventType, Channel: channel, Payload: snapshot}); err == nil {
			c.safeSend(data)
		}
	case QueueRemoveMessageType, QueueSendNowMessageType:
		result := map[string]any{"session_id": payload.ChatID, "item_id": payload.ItemID, "action": msg.Type, "ok": true}
		if payload.RequestID != "" {
			result["request_id"] = payload.RequestID
		}
		var err error
		if msg.Type == QueueRemoveMessageType {
			err = controller.RemoveQueued(c.ctx, payload.ChatID, payload.ItemID, c.userID)
		} else {
			var started bool
			started, err = controller.SendQueuedNow(c.ctx, payload.ChatID, payload.ItemID, c.userID)
			result["started"] = started
		}
		if err != nil {
			result["ok"] = false
			result["error"] = queueActionErrorCode(err)
		}
		if data, mErr := json.Marshal(ServerMessage{Type: QueueActionResultType, Channel: channel, Payload: result}); mErr == nil {
			c.safeSend(data)
		}
	}
}

// QueueActionError lets the controller name a stable error code.
type QueueActionError interface{ QueueActionCode() string }

func queueActionErrorCode(err error) string {
	var coded QueueActionError
	if errors.As(err, &coded) {
		return coded.QueueActionCode()
	}
	return "unavailable"
}
