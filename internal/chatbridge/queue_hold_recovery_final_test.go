package chatbridge

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// holdChatQueue sets the queue hold for one test.
func holdChatQueue(t *testing.T, held *bool) {
	t.Helper()
	prev := chatQueueHeld
	chatQueueHeld = func() bool { return *held }
	t.Cleanup(func() { chatQueueHeld = prev })
}

// While the queue hold of a restored instance is on, a message waiting for a
// credential is neither started nor refused: it stays waiting, and runs once
// the hold is resumed.
func TestCredentialWait_QueueHoldKeepsWaiting(t *testing.T) {
	held := true
	holdChatQueue(t, &held)
	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, ctr, _ := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("swept %d waits under the queue hold", n)
	}
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 1 || waits[0].State != "waiting" {
		t.Fatalf("wait under the hold: %+v", waits)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a held wait ran")
	}
	held = false
	if n := b.SweepCredentialWaits(ctx); n != 1 {
		t.Fatalf("swept %d after the hold was resumed, want 1", n)
	}
	waitFor(t, "the released wait to run and settle", func() bool {
		waits, _ := store.ChatWaits(ctx, queueChat)
		return len(waits) == 0 && !b.runInFlight(queueChat)
	})
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want 1", got)
	}
}

// A wait whose sender's authority no longer holds is not refused while the
// queue hold is on: the decision waits for the hold to be resumed.
func TestCredentialWait_QueueHoldDefersRefusal(t *testing.T) {
	held := true
	holdChatQueue(t, &held)
	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, _, _ := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	resolver.revoke("user-1")
	b.SweepCredentialWaits(ctx)
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 1 {
		t.Fatalf("held wait refused: %+v", waits)
	}
}
