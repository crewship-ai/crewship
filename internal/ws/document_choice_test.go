package ws

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type documentQueue struct {
	stubChatHandler
	full      bool
	attempted atomic.Bool
}

func (q *documentQueue) EnqueueIfBusy(context.Context, string, string, string, ChatMessageOption) (*MessageQueued, error) {
	q.attempted.Store(true)
	if q.full {
		return nil, errors.New("queue full")
	}
	return &MessageQueued{ItemID: "queued", Position: 1}, nil
}

// A stale tab still believes the chat is free. The first tab is already running.
func TestDocumentChoiceBusySkipsQueue(t *testing.T) {
	for _, full := range []bool{false, true} {
		hub := newRunningHub(t)
		hub.SetChannelAuthorizer(allowAllAuthorizer{})
		handler := &documentQueue{full: full}
		hub.SetChatHandler(handler)
		sender := newClient(t, hub, "person")
		hub.cancelMu.Lock()
		hub.cancelFns["person:budget"] = func() {}
		hub.cancelMu.Unlock()
		sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:budget", Payload: json.RawMessage(`{"session_id":"budget","content":"read","queue_if_busy":true,"document_choice":true,"receipt_id":"chosen-1","metadata":{"open_document":{"page_id":"budget","view":"viewing"}}}`)})
		f := nextFrame(t, sender, "document_send_refused")
		if handler.attempted.Load() || f.Payload.(map[string]any)["receipt_id"] != "chosen-1" {
			t.Fatal("wrong receipt")
		}
	}
}

func TestDocumentChoiceReceiptOnlyOnSendingConnection(t *testing.T) {
	for _, saved := range []bool{true, false} {
		hub := newRunningHub(t)
		hub.SetChannelAuthorizer(allowAllAuthorizer{})
		hub.SetChatHandler(sheetSendReceiptHandler{saved: saved})
		sender, otherTab, otherPerson := newClient(t, hub, "owner"), newClient(t, hub, "owner"), newClient(t, hub, "peer")
		for _, c := range []*Client{sender, otherTab, otherPerson} {
			c.subscribe("session:budget")
		}
		sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:budget", Payload: json.RawMessage(`{"session_id":"budget","content":"read","document_choice":true,"receipt_id":"chosen-2","metadata":{"open_document":{"page_id":"budget","view":"viewing"}}}`)})
		want := "document_send_refused"
		if saved {
			want = "sheet_send_accepted"
		}
		f := nextFrame(t, sender, want)
		if f.Channel != "session:budget" || f.Seq != 0 || f.Payload.(map[string]any)["receipt_id"] != "chosen-2" {
			t.Fatal("wrong private receipt")
		}
		for _, c := range []*Client{otherTab, otherPerson} {
			deadline := time.After(35 * time.Millisecond)
		drain:
			for {
				select {
				case raw := <-c.send:
					if strings.Contains(string(raw), "chosen-2") {
						t.Fatal("another connection received a receipt")
					}
				case <-deadline:
					break drain
				}
			}
		}
	}
}

func TestDocumentChoiceRejectsInvalidReceipt(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetChatHandler(sheetSendReceiptHandler{saved: true})
	sender := newClient(t, hub, "owner")
	for _, id := range []string{"", "invalid id", "line\nbreak", strings.Repeat("x", 65)} {
		body, _ := json.Marshal(sendMessagePayload{ChatID: "budget", Content: "read", DocumentChoice: true, ReceiptID: id, Metadata: map[string]any{"open_document": map[string]string{"page_id": "budget"}}})
		sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:budget", Payload: body})
		nextFrame(t, sender, "error")
	}
}

func TestDocumentChoiceRetryReturnsSavedReceipt(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	h := &reservingHandler{duplicate: MessageAlreadyAccepted{MessageID: "saved-1", Status: AcceptedStatusSaved}}
	hub.SetChatHandler(h)
	sender := newClient(t, hub, "person")
	_, _, _ = h.ReserveSend(context.Background(), "person", "budget", "client-1")
	sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:budget", Payload: json.RawMessage(`{"session_id":"budget","content":"read","client_message_id":"client-1","document_choice":true,"receipt_id":"retry-2","metadata":{"open_document":{"page_id":"budget","view":"viewing"}}}`)})
	ack := payloadOf(t, nextFrame(t, sender, MessageAcceptedFrameType))
	if ack["status"] != AcceptedStatusSaved || ack["receipt_id"] != "retry-2" || ack["message_id"] != "saved-1" {
		t.Fatal("missing original document receipt")
	}
	select {
	case frame := <-sender.send:
		t.Fatalf("unexpected second answer: %s", frame)
	case <-time.After(35 * time.Millisecond):
	}
}
