package ws

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A waiting message can start between the look for a run and the withdrawal of
// the messages that still wait. Stop then ends that run too and answers with
// its end, whether or not another message was withdrawn.
func TestStopEndsARunThatStartedWhileWaitingMessagesWereWithdrawn(t *testing.T) {
	for name, withdrew := range map[string]bool{"another message withdrawn": true, "nothing withdrawn": false} {
		for _, runErr := range []error{ErrRunCancelled, nil} {
			cancelled := runErr != nil
			t.Run(name+map[bool]string{true: ", run stopped", false: ", run ended by itself"}[cancelled], func(t *testing.T) {
				hub := newRunningHub(t)
				ctx, stop := NewRunStop(t.Context())
				var release func(error)
				hub.SetDeferredChatStopper(func(userID, chatID string) bool {
					var ok bool
					if release, ok = hub.RegisterStoppableRun(userID, chatID, stop); !ok {
						t.Error("run not registered")
					}
					return withdrew
				})
				hub.SetDetachedChatStopper(func(context.Context, string, string) (bool, string) {
					t.Error("looked for a turn of an earlier process although a run is here")
					return false, ""
				})
				c := newClient(t, hub, "u1")
				requestCancel(c, "s1", "stop-1")
				if !StopRequested(ctx) {
					t.Error("the run that had just started was not stopped")
				}
				select {
				case b := <-c.send:
					if !strings.Contains(string(b), `"cancel_accepted"`) {
						t.Fatalf("answered before the run ended: %s", b)
					}
				case <-time.After(time.Second):
					t.Fatal("no answer")
				}
				release(runErr)
				if got := readCancelResult(t, c, "stop-1"); got != cancelled {
					t.Fatalf("cancel result = %v, want %v", got, cancelled)
				}
			})
		}
	}
}

// A client that ends only its own run does not reach another one this way.
func TestOriginOnlyStopLeavesWaitingMessagesAlone(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetDeferredChatStopper(func(string, string) bool {
		t.Error("withdrew messages")
		return true
	})
	c := newClient(t, hub, "u1")
	c.handleCancelMessage(ClientMessage{Type: "cancel_message", Payload: []byte(`{"session_id":"s1","request_id":"stop-1","origin_only":true}`)})
	if readCancelResult(t, c, "stop-1") {
		t.Fatal("reported a stop")
	}
}
