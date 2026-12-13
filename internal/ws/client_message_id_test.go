package ws

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// queueOptRecorder queues every send and records the option it was given.
type queueOptRecorder struct {
	stubChatHandler
	got chan ChatMessageOption
}

func (q *queueOptRecorder) EnqueueIfBusy(_ context.Context, _, _, _ string, opt ChatMessageOption) (*MessageQueued, error) {
	q.got <- opt
	return &MessageQueued{ItemID: "cq_1", Position: 1}, nil
}

func TestValidClientMessageID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		"":                                     true,
		"3f1c2a9e-8d4b-4c1e-9a7f-0b2d6e5c4a11": true,
		"web:01HZX.abc_DEF-9":                  true,
		strings.Repeat("a", 128):               true,
		strings.Repeat("a", 129):               false,
		"has space":                            false,
		"slash/id":                             false,
		"ünicode":                              false,
		"new\nline":                            false,
	} {
		if got := validClientMessageID(id); got != want {
			t.Errorf("validClientMessageID(%q) = %v, want %v", id, got, want)
		}
	}
}

// A send_message's client_message_id reaches the handler on both the ordinary
// path and the queue_if_busy path; an omitted one stays empty.
func TestSendMessageForwardsClientMessageID(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		payload string
		want    string
	}{
		"valid":   {`{"session_id":"s1","content":"hi","client_message_id":"cm-1"}`, "cm-1"},
		"missing": {`{"session_id":"s1","content":"hi"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			hub := newRunningHub(t)
			hub.SetChannelAuthorizer(allowAllAuthorizer{})
			h := &optRecordingHandler{got: make(chan ChatMessageOption, 1)}
			hub.SetChatHandler(h)
			cl := newClient(t, hub, "u1")
			cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: json.RawMessage(c.payload)})
			select {
			case o := <-h.got:
				if o.ClientMessageID != c.want {
					t.Fatalf("ClientMessageID = %q, want %q", o.ClientMessageID, c.want)
				}
			case <-time.After(time.Second):
				t.Fatal("handler not called")
			}
		})
	}
}

func TestSendMessageQueueIfBusyForwardsClientMessageID(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	q := &queueOptRecorder{got: make(chan ChatMessageOption, 1)}
	hub.SetChatHandler(q)
	cl := newClient(t, hub, "u1")
	body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "next", QueueIfBusy: true, ClientMessageID: "cm-queued"})
	cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
	select {
	case o := <-q.got:
		if o.ClientMessageID != "cm-queued" {
			t.Fatalf("queued ClientMessageID = %q", o.ClientMessageID)
		}
	case <-time.After(time.Second):
		t.Fatal("EnqueueIfBusy not called")
	}
	nextFrame(t, cl, MessageQueuedFrameType)
}

// A too long or malformed id is refused on the chat's channel and never
// reaches the handler.
func TestSendMessageRefusesInvalidClientMessageID(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{
		"too long": strings.Repeat("x", maxClientMessageIDBytes+1),
		"charset":  "bad id!",
	} {
		t.Run(name, func(t *testing.T) {
			hub := newRunningHub(t)
			hub.SetChannelAuthorizer(allowAllAuthorizer{})
			h := &optRecordingHandler{got: make(chan ChatMessageOption, 1)}
			hub.SetChatHandler(h)
			cl := newClient(t, hub, "u1")
			body, _ := json.Marshal(sendMessagePayload{ChatID: "s1", Content: "hi", ClientMessageID: id})
			cl.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:s1", Payload: body})
			msg := nextFrame(t, cl, "error")
			if msg.Channel != "session:s1" {
				t.Fatalf("refusal on channel %q", msg.Channel)
			}
			select {
			case o := <-h.got:
				t.Fatalf("handler called with %+v", o)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}
