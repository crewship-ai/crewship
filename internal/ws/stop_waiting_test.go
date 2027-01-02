package ws

import (
	"context"
	"encoding/json"
	"testing"
)

type waitingStub struct {
	confirmationHandler
	asked chan string
}

func (h *waitingStub) StopWaiting(_ context.Context, userID, chatID string) (string, error) {
	h.asked <- userID + "/" + chatID
	return StopPaused, nil
}

// With no run in the chat, Stop takes back what the person has waiting there.
// A turn left by an earlier process comes first.
func TestStopWithoutARunTakesBackWaitingMessages(t *testing.T) {
	for name, detached := range map[string]bool{"nothing runs": false, "a turn of an earlier process": true} {
		t.Run(name, func(t *testing.T) {
			hub := newRunningHub(t)
			h := &waitingStub{asked: make(chan string, 1)}
			hub.chatHandler = h
			hub.SetDetachedChatStopper(func(context.Context, string, string) (bool, string) { return detached, "" })
			c := newClient(t, hub, "u1")
			requestCancel(c, "s1", "stop-1")
			var got struct {
				Payload struct {
					Cancelled bool   `json:"cancelled"`
					RequestID string `json:"request_id"`
					Waiting   string `json:"waiting_message"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(<-c.send, &got); err != nil || !got.Payload.Cancelled || got.Payload.RequestID != "stop-1" {
				t.Errorf("the stop was not confirmed: %+v, %v", got, err)
			}
			if want := map[bool]string{false: StopPaused}[detached]; got.Payload.Waiting != want {
				t.Errorf("waiting_message = %q, want %q", got.Payload.Waiting, want)
			}
			select {
			case got := <-h.asked:
				if detached || got != "u1/s1" {
					t.Errorf("asked for %s", got)
				}
			default:
				if !detached {
					t.Error("the waiting message was left to start")
				}
			}
		})
	}
}
