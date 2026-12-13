package ws

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// reservingHandler is a chat handler with the safe-retry capability: the
// first send of an id gets a reservation, every later one the duplicate
// answer it was given.
type reservingHandler struct {
	optRecordingHandler
	mu        sync.Mutex
	taken     map[string]bool
	duplicate MessageAlreadyAccepted
	released  []string
}

func (h *reservingHandler) ReserveSend(_ context.Context, userID, chatID, id string) (string, *MessageAlreadyAccepted, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := userID + "/" + chatID + "/" + id
	if h.taken[key] {
		d := h.duplicate
		d.ClientMessageID = id
		return "", &d, nil
	}
	if h.taken == nil {
		h.taken = map[string]bool{}
	}
	h.taken[key] = true
	return "res-" + id, nil, nil
}

func (h *reservingHandler) ReleaseSend(reservation string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = append(h.released, reservation)
}

func payloadOf(t *testing.T, msg ServerMessage) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(msg.Payload)
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// The socket reserves the id before the handler runs and hands the
// reservation on; a resend of the id is answered privately with
// message_accepted (duplicate) and never reaches the handler.
func TestSendMessageDuplicateClientMessageIDAnsweredWithoutRun(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	h := &reservingHandler{optRecordingHandler: optRecordingHandler{got: make(chan ChatMessageOption, 2)}, duplicate: MessageAlreadyAccepted{MessageID: "msg-1", Status: AcceptedStatusSaved}}
	hub.SetChatHandler(h)
	cl := newClient(t, hub, "u1")
	body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "hi", ClientMessageID: "cm-1", ReceiptID: "r1"})
	cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	select {
	case o := <-h.got:
		if o.SendReservation != "res-cm-1" || o.ClientMessageID != "cm-1" {
			t.Fatalf("handler got %+v, want the reservation", o)
		}
	case <-time.After(time.Second):
		t.Fatal("first send not handled")
	}

	cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	msg := nextFrame(t, cl, MessageAcceptedFrameType)
	p := payloadOf(t, msg)
	if p["duplicate"] != true || p["status"] != AcceptedStatusSaved || p["message_id"] != "msg-1" || p["client_message_id"] != "cm-1" || p["receipt_id"] != "r1" || p["session_id"] != "s1" {
		t.Fatalf("duplicate answer = %+v", p)
	}
	if msg.Channel != "session:s1" {
		t.Fatalf("answer on channel %q", msg.Channel)
	}
	select {
	case o := <-h.got:
		t.Fatalf("the duplicate reached the handler: %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
}

// A duplicate whose original still waits in the queue is answered with the
// message_queued ack an older client already understands.
func TestSendMessageDuplicateStillQueuedUsesMessageQueued(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	h := &reservingHandler{optRecordingHandler: optRecordingHandler{got: make(chan ChatMessageOption, 2)}, duplicate: MessageAlreadyAccepted{QueuedItemID: "cq_9", Position: 3, Status: AcceptedStatusQueued}}
	h.taken = map[string]bool{"u1/s1/cm-q": true}
	hub.SetChatHandler(h)
	cl := newClient(t, hub, "u1")
	body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "hi", ClientMessageID: "cm-q", QueueIfBusy: true, ReceiptID: "r2"})
	cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	p := payloadOf(t, nextFrame(t, cl, MessageQueuedFrameType))
	if p["item_id"] != "cq_9" || p["position"] != float64(3) || p["duplicate"] != true || p["receipt_id"] != "r2" {
		t.Fatalf("queued duplicate answer = %+v", p)
	}
}

// The handler may also answer a duplicate itself (the id was accepted while
// this send was being admitted).
func TestSendMessageHandlerDuplicateAnswered(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetChatHandler(stubChatHandlerFunc(func() error {
		return &MessageAlreadyAccepted{ClientMessageID: "cm-h", MessageID: "msg-h", Status: AcceptedStatusSaved}
	}))
	cl := newClient(t, hub, "u1")
	body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "hi", ClientMessageID: "cm-h"})
	cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	if p := payloadOf(t, nextFrame(t, cl, MessageAcceptedFrameType)); p["message_id"] != "msg-h" {
		t.Fatalf("answer = %+v", p)
	}
}

type stubChatHandlerFunc func() error

func (f stubChatHandlerFunc) HandleChatMessage(context.Context, string, string, string, func(ChatEvent), ...ChatMessageOption) error {
	return f()
}

// The server send (POST …/chats/start) answers a repeated id as a duplicate
// result without starting a run, and passes the reservation on otherwise.
func TestSubmitChatMessage_DuplicateClientMessageID(t *testing.T) {
	h := &reservingHandler{optRecordingHandler: optRecordingHandler{got: make(chan ChatMessageOption, 2)}, duplicate: MessageAlreadyAccepted{MessageID: "msg-s", Status: AcceptedStatusSaved}}
	hub := newSubmitHub(t, h)
	opt := ChatMessageOption{ClientMessageID: "cm-s"}
	if _, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-s", "hi", opt); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-h.got:
		if o.SendReservation != "res-cm-s" {
			t.Fatalf("handler got reservation %q", o.SendReservation)
		}
	case <-time.After(time.Second):
		t.Fatal("first submit not handled")
	}
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-s", "hi", opt)
	if err != nil || !res.Duplicate || res.MessageID != "msg-s" || res.Queued {
		t.Fatalf("duplicate submit = %+v %v", res, err)
	}
	select {
	case o := <-h.got:
		t.Fatalf("the duplicate reached the handler: %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
	// The first send's reservation is released once its goroutine ends.
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.mu.Lock()
		n := len(h.released)
		h.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("released %d reservations, want 1", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
