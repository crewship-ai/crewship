package ws

import (
	"context"
	"testing"
	"time"
)

// After a server restart no in-memory run answers a chat stop. The hub then
// asks the server to stop the turn the restart left behind, for the caller,
// and confirms what that stop achieved.
func TestCancelWithoutLiveRunStopsDetachedTurn(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		t.Run(map[bool]string{true: "stopped", false: "nothing-to-stop"}[stopped], func(t *testing.T) {
			hub := newRunningHub(t)
			calls := make(chan [2]string, 1)
			hub.SetDetachedChatStopper(func(ctx context.Context, userID, chatID string) (bool, string) {
				if _, ok := ctx.Deadline(); !ok {
					t.Error("detached stop runs without a deadline")
				}
				calls <- [2]string{userID, chatID}
				return stopped, ""
			})
			c := newClient(t, hub, "u1")
			requestCancel(c, "s1", "stop-1")
			if got := readCancelResult(t, c, "stop-1"); got != stopped {
				t.Fatalf("cancel result=%v, want %v", got, stopped)
			}
			select {
			case call := <-calls:
				if call != [2]string{"u1", "s1"} {
					t.Fatalf("stopper called with %v", call)
				}
			case <-time.After(time.Second):
				t.Fatal("stopper not called")
			}
		})
	}
}
