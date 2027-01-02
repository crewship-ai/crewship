package ws

import (
	"context"
	"testing"
)

type waitingStub struct {
	confirmationHandler
	asked chan string
}

func (h *waitingStub) StopWaiting(_ context.Context, userID, chatID string) (bool, error) {
	h.asked <- userID + "/" + chatID
	return true, nil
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
			if !readCancelResult(t, c, "stop-1") {
				t.Error("the stop was not confirmed")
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
