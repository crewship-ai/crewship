package chatbridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A replayed credential wait whose run outlasts the pre-run deadline still
// ends the wait: it settles with a fresh deadline, so the row never stays
// "starting" (held in the list, and sent again after a restart).
func TestCredentialWait_LongRunStillEndsTheWait(t *testing.T) {
	prev := credentialWaitPrepTimeout
	credentialWaitPrepTimeout = time.Nanosecond
	t.Cleanup(func() { credentialWaitPrepTimeout = prev })

	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, ctr, _ := queueBridge(t, info)
	ctx := context.Background()
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
		t.Fatalf("send without a credential: %v", err)
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
	if n := b.SweepCredentialWaits(ctx); n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	waitFor(t, "the replayed wait to end", func() bool {
		waits, _ := store.ChatWaits(ctx, queueChat)
		return len(waits) == 0 && !b.runInFlight(queueChat)
	})
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want 1", got)
	}
}
