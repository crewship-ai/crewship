package chatbridge

import (
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

func TestNetworkContinuationRetryIsBounded(t *testing.T) {
	b := &Bridge{}
	item := chatqueue.Item{ID: "q1", ChatID: "c1", NetworkContinuation: true}
	for i := 0; i < 20; i++ {
		if !b.retryNetworkContinuation(item, ws.ErrAgentBusy) {
			t.Fatalf("a busy agent must keep the continuation queued (attempt %d)", i+1)
		}
	}
	broken := errors.New("cannot start")
	for i := 0; i < networkContinuationRetryMax; i++ {
		if !b.retryNetworkContinuation(item, broken) {
			t.Fatalf("failure %d returned the continuation to the person too early", i+1)
		}
	}
	if b.retryNetworkContinuation(item, broken) {
		t.Fatal("a continuation that keeps failing must pause the chat instead of retrying forever")
	}
	if len(b.continuationFailures) != 0 {
		t.Fatalf("the failure count must be dropped once the chat pauses: %v", b.continuationFailures)
	}
	other := chatqueue.Item{ID: "q2", ChatID: "c1", NetworkContinuation: true}
	if !b.retryNetworkContinuation(other, broken) {
		t.Fatal("each continuation has its own count")
	}
}
