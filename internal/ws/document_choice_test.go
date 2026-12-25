package ws

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A stale tab still believes the chat is free. The first tab is already running.
func TestDocumentChoiceBusySkipsQueue(t *testing.T) {
	for _, full := range []bool{false, true} {
		hub := newRunningHub(t)
		hub.SetChannelAuthorizer(allowAllAuthorizer{})
		handler := &queueStubHandler{queued: &MessageQueued{ItemID: "queued", Position: 1}}
		if full {
			handler.queued.Position = 100
		}
		hub.SetChatHandler(handler)
		sender := newClient(t, hub, "person")
		hub.cancelMu.Lock()
		hub.cancelFns["person:budget"] = func() {}
		hub.cancelMu.Unlock()
		sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: "session:budget", Payload: json.RawMessage(`{"session_id":"budget","content":"read","queue_if_busy":true,"document_choice":true,"receipt_id":"chosen-1","metadata":{"open_document":{"page_id":"budget","view":"viewing"}}}`)})
		f := nextFrame(t, sender, "document_send_refused")
		if f.Payload.(map[string]any)["receipt_id"] != "chosen-1" {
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
			if saved {
				nextFrame(t, c, "chat_event")
			}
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
