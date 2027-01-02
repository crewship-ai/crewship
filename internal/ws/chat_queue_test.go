package ws

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// queueStubHandler is a chat handler with the queue capabilities.
type queueStubHandler struct {
	stubChatHandler
	queued  *MessageQueued
	removed []string
}

func (q *queueStubHandler) EnqueueIfBusy(_ context.Context, _, _, _ string, _ ChatMessageOption) (*MessageQueued, error) {
	return q.queued, nil
}

func (q *queueStubHandler) ChatQueueSnapshot(_ context.Context, chatID string) (any, error) {
	return map[string]any{"chat_id": chatID, "items": []any{}}, nil
}

func (q *queueStubHandler) RemoveQueued(_ context.Context, _, itemID, _ string) error {
	if itemID == "missing" {
		return &stubQueueErr{"not_found"}
	}
	q.removed = append(q.removed, itemID)
	return nil
}

func (q *queueStubHandler) SendQueuedNow(context.Context, string, string, string) (bool, error) {
	return true, nil
}

type stubQueueErr struct{ code string }

func (e *stubQueueErr) Error() string           { return e.code }
func (e *stubQueueErr) QueueActionCode() string { return e.code }

func nextFrame(t *testing.T, c *Client, want string) ServerMessage {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case raw := <-c.send:
			var msg ServerMessage
			_ = json.Unmarshal(raw, &msg)
			if msg.Type == want {
				return msg
			}
		case <-deadline:
			t.Fatalf("no %s frame", want)
		}
	}
}

// send_message with queue_if_busy during a run answers the sender with a
// message_queued frame and never calls HandleChatMessage.
func TestSendMessageQueueIfBusyAcksQueued(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	handler := &queueStubHandler{queued: &MessageQueued{ItemID: "cq_1", Position: 2}}
	hub.SetChatHandler(handler)
	c := newClient(t, hub, "u1")
	c.subscribe("session:s1")
	body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "next", QueueIfBusy: true, ReceiptID: "r1"})
	c.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	msg := nextFrame(t, c, MessageQueuedFrameType)
	p, _ := msg.Payload.(map[string]any)
	if p["item_id"] != "cq_1" || p["position"] != float64(2) || p["receipt_id"] != "r1" || p["session_id"] != "s1" {
		t.Fatalf("message_queued payload: %+v", p)
	}
	time.Sleep(50 * time.Millisecond)
	handler.mu.Lock()
	calls := handler.calls
	handler.mu.Unlock()
	if calls != 0 {
		t.Fatalf("a queued send reached HandleChatMessage %d times", calls)
	}
}

// The queue verbs answer on the requesting socket and need channel access.
func TestQueueVerbs(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	handler := &queueStubHandler{}
	hub.SetChatHandler(handler)
	c := newClient(t, hub, "u1")

	body, _ := json.Marshal(map[string]any{"session_id": "s1"})
	c.handleQueueMessage(ClientMessage{Type: QueueListMessageType, Payload: body})
	if msg := nextFrame(t, c, QueueUpdatedEventType); msg.Channel != "session:s1" {
		t.Fatalf("queue_list answered on %q", msg.Channel)
	}
	body, _ = json.Marshal(map[string]any{"session_id": "s1", "item_id": "cq_1", "request_id": "q1"})
	c.handleQueueMessage(ClientMessage{Type: QueueRemoveMessageType, Payload: body})
	p, _ := nextFrame(t, c, QueueActionResultType).Payload.(map[string]any)
	if p["ok"] != true || p["request_id"] != "q1" || len(handler.removed) != 1 {
		t.Fatalf("remove result: %+v", p)
	}
	body, _ = json.Marshal(map[string]any{"session_id": "s1", "item_id": "missing"})
	c.handleQueueMessage(ClientMessage{Type: QueueRemoveMessageType, Payload: body})
	p, _ = nextFrame(t, c, QueueActionResultType).Payload.(map[string]any)
	if p["ok"] != false || p["error"] != "not_found" {
		t.Fatalf("missing remove result: %+v", p)
	}
	body, _ = json.Marshal(map[string]any{"session_id": "s1", "item_id": "cq_2"})
	c.handleQueueMessage(ClientMessage{Type: QueueSendNowMessageType, Payload: body})
	p, _ = nextFrame(t, c, QueueActionResultType).Payload.(map[string]any)
	if p["ok"] != true || p["started"] != true {
		t.Fatalf("send now result: %+v", p)
	}

	denied := newRunningHub(t)
	denied.SetChannelAuthorizer(denyAllAuthorizer{})
	denied.SetChatHandler(handler)
	d := newClient(t, denied, "u2")
	body, _ = json.Marshal(map[string]any{"session_id": "s1", "item_id": "cq_3"})
	d.handleQueueMessage(ClientMessage{Type: QueueRemoveMessageType, Payload: body})
	nextFrame(t, d, "error")
	if len(handler.removed) != 1 {
		t.Fatal("a denied socket removed a queued message")
	}
}

// A server-started run is stoppable with the person's ordinary
// cancel_message, and a second registration for the same person and chat
// is refused until the first is released.
func TestRegisterServerRunIsStoppable(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	ctx, cancel := context.WithCancelCause(hub.ServerRunContext())
	defer cancel(nil)
	release, ok := hub.RegisterServerRun("u1", "s1", func() { cancel(ErrExplicitStopRequested) })
	if !ok {
		t.Fatal("first registration refused")
	}
	if _, again := hub.RegisterServerRun("u1", "s1", func() {}); again {
		t.Fatal("a second run of the same person and chat was registered")
	}
	c := newClient(t, hub, "u1")
	body, _ := json.Marshal(map[string]any{"session_id": "s1"})
	c.handleCancelMessage(ClientMessage{Type: "cancel_message", Payload: body})
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrExplicitStopRequested) {
			t.Fatalf("cancel cause %v", context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("cancel_message did not stop the server run")
	}
	release(ErrRunCancelled)
	release(ErrRunCancelled) // idempotent
	if r, ok := hub.RegisterServerRun("u1", "s1", func() {}); !ok {
		t.Fatal("registration not freed by release")
	} else {
		r(nil)
	}
}

// optRecordingHandler records the options of the last send.
type optRecordingHandler struct {
	got chan ChatMessageOption
}

func (h *optRecordingHandler) HandleChatMessage(ctx context.Context, u, c, m string, stream func(ChatEvent), opts ...ChatMessageOption) error {
	var o ChatMessageOption
	if len(opts) > 0 {
		o = opts[0]
	}
	h.got <- o
	return nil
}

// The Chat v5 opt-ins reach the handler only when the client sends them.
func TestSendMessageForwardsV5OptIns(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		payload sendMessagePayload
		want    bool
	}{
		"v5 client":  {sendMessagePayload{ChatID: "s1", Content: "hi", DeferOnMissingCredential: true, NativeAttachments: true, StreamReasoning: true}, true},
		"old client": {sendMessagePayload{ChatID: "s1", Content: "hi"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			hub := newRunningHub(t)
			hub.SetChannelAuthorizer(allowAllAuthorizer{})
			h := &optRecordingHandler{got: make(chan ChatMessageOption, 1)}
			hub.SetChatHandler(h)
			cl := newClient(t, hub, "u1")
			body, _ := json.Marshal(c.payload)
			cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
			select {
			case o := <-h.got:
				if o.ReceivedAt.IsZero() {
					t.Fatal("missing server receive timestamp")
				}
				if o.DeferOnMissingCredential != c.want || o.NativeAttachments != c.want || o.StreamReasoning != c.want {
					t.Fatalf("options %+v, want opt-ins %v", o, c.want)
				}
			case <-time.After(time.Second):
				t.Fatal("handler not called")
			}
		})
	}
}
