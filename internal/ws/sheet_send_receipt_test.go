package ws

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type sheetSendReceiptHandler struct {
	saved, stale bool
	started      chan struct{}
}

func (h sheetSendReceiptHandler) HandleChatMessage(_ context.Context, user, _, content string, emit func(ChatEvent), _ ...ChatMessageOption) error {
	if h.saved {
		emit(ChatEvent{Type: "user_message", Content: content, Metadata: map[string]any{"author_user_id": user, "message_id": "saved-sheet-message"}})
		emit(ChatEvent{Type: "done"})
		return nil
	}
	if h.stale {
		if h.started != nil {
			close(h.started)
		}
		emit(ChatEvent{Type: "error", Content: "Allow again", Metadata: map[string]any{"reason": "consent_stale"}})
	}
	return errors.New("synthetic refusal before save")
}

func TestSheetSendReceiptIsPrivateAndFollowsDurableAppend(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved bool
	}{{"saved", true}, {"refused", false}} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newRunningHub(t)
			hub.SetChannelAuthorizer(allowAllAuthorizer{})
			hub.SetChatHandler(sheetSendReceiptHandler{saved: tc.saved})
			sender, other := newClient(t, hub, "sender"), newClient(t, hub, "other")
			const channel = "session:s1"
			sender.subscribe(channel)
			other.subscribe(channel)
			body, err := json.Marshal(sendMessagePayload{
				ChatID: "s1", Content: "Edit my Sheet", ReceiptID: "sent-original",
				Metadata: map[string]any{"artifact_refs": []map[string]string{{"page_id": "sheet", "version": "1"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: channel, Payload: body})
			deadline := time.After(2 * time.Second)
			sawReceipt, done := false, false
			for !done {
				select {
				case raw := <-sender.send:
					var frame ServerMessage
					if err := json.Unmarshal(raw, &frame); err != nil {
						t.Fatal(err)
					}
					switch frame.Type {
					case "sheet_send_accepted":
						fields := frame.Payload.(map[string]any)
						if frame.Seq != 0 || frame.Channel != channel || fields["receipt_id"] != "sent-original" {
							t.Fatalf("invalid receipt: %s", raw)
						}
						sawReceipt = true
					case "chat_event":
						event, _ := frame.Payload.(map[string]any)
						done = event["type"] == "done"
					}
				case <-deadline:
					t.Fatal("send did not finish")
				}
			}
			if sawReceipt != tc.saved {
				t.Fatalf("receipt = %v for saved=%v", sawReceipt, tc.saved)
			}
			for {
				select {
				case raw := <-other.send:
					var frame ServerMessage
					if json.Unmarshal(raw, &frame) == nil && frame.Type == "sheet_send_accepted" {
						t.Fatal("sender receipt reached another subscriber")
					}
				default:
					return
				}
			}
		})
	}
}

func TestSheetStaleConsentSurvivesFullQueueWithoutStartingARun(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	started := make(chan struct{})
	hub.SetChatHandler(sheetSendReceiptHandler{stale: true, started: started})
	sender, other := newClient(t, hub, "sender"), newClient(t, hub, "other")
	const channel = "session:s1"
	sender.subscribe(channel)
	other.subscribe(channel)
	body, err := json.Marshal(sendMessagePayload{
		ChatID: "s1", Content: "Edit my Sheet", ReceiptID: "original-receipt",
		Metadata: map[string]any{"artifact_refs": []map[string]string{{"page_id": "sheet", "version": "1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cap(sender.send); i++ {
		sender.send <- []byte("queued")
	}
	sender.handleSendMessage(ClientMessage{Type: "send_message", Channel: channel, Payload: body})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("send did not reach the consent check")
	}
	// Keep the queue saturated while the producer attempts to deliver the
	// refusal. A non-blocking send would drop it here.
	time.Sleep(25 * time.Millisecond)
	for i := 0; i < cap(sender.send); i++ {
		if got := string(<-sender.send); got != "queued" {
			t.Fatalf("queued frame changed: %s", got)
		}
	}
	select {
	case raw := <-sender.send:
		var frame struct {
			Type    string `json:"type"`
			Channel string `json:"channel"`
			Seq     int64  `json:"seq"`
			Payload struct {
				Type     string            `json:"type"`
				Metadata map[string]string `json:"metadata"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil || frame.Type != "chat_event" ||
			frame.Channel != channel || frame.Seq != 0 || frame.Payload.Type != "error" ||
			frame.Payload.Metadata["reason"] != "consent_stale" || frame.Payload.Metadata["receipt_id"] != "original-receipt" {
			t.Fatalf("invalid private refusal: %s (%v)", raw, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no private refusal")
	}
	select {
	case raw := <-sender.send:
		t.Fatalf("unexpected extra sender event: %s", raw)
	case raw := <-other.send:
		t.Fatalf("private refusal started or reached the shared stream: %s", raw)
	case <-time.After(50 * time.Millisecond):
	}
}
