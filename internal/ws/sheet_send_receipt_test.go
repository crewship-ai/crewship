package ws

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type sheetSendReceiptHandler struct{ saved bool }

func (h sheetSendReceiptHandler) HandleChatMessage(_ context.Context, user, _, content string, emit func(ChatEvent), _ ...ChatMessageOption) error {
	if h.saved {
		emit(ChatEvent{Type: "user_message", Content: content, Metadata: map[string]any{"author_user_id": user, "message_id": "saved-sheet-message"}})
		emit(ChatEvent{Type: "done"})
		return nil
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
