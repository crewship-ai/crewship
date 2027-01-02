package chatbridge

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

func shortAskGrace(t *testing.T) {
	t.Helper()
	prev := askFollowupGrace
	askFollowupGrace = 20 * time.Millisecond
	t.Cleanup(func() { askFollowupGrace = prev })
}

// An answer from any surface (here: the Inbox, so no card sends it) becomes
// the answerer's next user message exactly once, however often it is handed
// over and however many sweeps run.
func TestAskFollowup_InboxAnswerRunsOnce(t *testing.T) {
	shortAskGrace(t)
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	want := AskAnswerMessage("Who should call the 12 SME loans?", "Tomáš Krejčí")
	for range 3 {
		if err := b.AskAnswered(ctx, queueChat, "esc-1", "user-2", "user-2", "Who should call the 12 SME loans? ", " Tomáš Krejčí", nil, false); err != nil {
			t.Fatal(err)
		}
	}
	resolver.mu.Lock()
	resolver.users = nil
	resolver.mu.Unlock()
	waitFor(t, "the answer to run", func() bool { return userTurns(t, conv, want) == 1 && !b.runInFlight(queueChat) })
	for range 3 {
		b.SweepAskFollowups(ctx)
	}
	time.Sleep(100 * time.Millisecond)
	if n := userTurns(t, conv, want); n != 1 {
		t.Fatalf("%d user turns of the answer, want 1", n)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want 1", got)
	}
	resolver.mu.Lock()
	users := append([]string(nil), resolver.users...)
	resolver.mu.Unlock()
	if len(users) == 0 || users[0] != "user-2" {
		t.Fatalf("follow-up ran as %v, want the answerer user-2", users)
	}
	if state, _ := store.AskFollowupState(ctx, "esc-1"); state != chatqueue.AskFollowupQueued {
		t.Fatalf("follow-up state %q", state)
	}
}

// When the chat card sends the answer itself, the server does not send it
// again.
func TestAskFollowup_SkippedWhenCardSentIt(t *testing.T) {
	// The card sends within the grace; a grace a loaded test runner can
	// overrun would let the server's sweep claim the answer first.
	prev := askFollowupGrace
	askFollowupGrace = 300 * time.Millisecond
	t.Cleanup(func() { askFollowupGrace = prev })
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	want := AskAnswerMessage("Pick one", "A")
	if err := b.AskAnswered(ctx, queueChat, "esc-2", "user-1", "user-1", "Pick one", "A", nil, false); err != nil {
		t.Fatal(err)
	}
	// The card's own send, right after the save.
	_ = b.HandleChatMessage(ctx, "user-1", queueChat, want, func(ws.ChatEvent) {})
	waitFor(t, "the card's send to mark the answer delivered", func() bool {
		state, _ := store.AskFollowupState(ctx, "esc-2")
		return state == chatqueue.AskFollowupDelivered && !b.runInFlight(queueChat)
	})
	// Past the grace, the server's own sweep finds nothing left to send.
	time.Sleep(askFollowupGrace + 50*time.Millisecond)
	b.SweepAskFollowups(ctx)
	time.Sleep(100 * time.Millisecond)
	if n := userTurns(t, conv, want); n != 1 {
		t.Fatalf("%d user turns of the answer, want the card's one", n)
	}
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs, want the card's one", got)
	}
	if state, _ := store.AskFollowupState(ctx, "esc-2"); state != chatqueue.AskFollowupDelivered {
		t.Fatalf("follow-up state %q, want delivered", state)
	}
}

// An answer that arrives while the agent is still answering waits in the
// queue and starts when that run ends.
func TestAskFollowup_WaitsForRunningTurn(t *testing.T) {
	shortAskGrace(t)
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	if err := b.AskAnswered(ctx, queueChat, "esc-3", "user-1", "user-1", "Q", "yes", nil, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the answer to be queued", func() bool {
		items, _ := store.List(ctx, queueChat)
		return len(items) == 1 && items[0].Content == "Q — yes"
	})
	if ctr.starts.Load() != 0 {
		t.Fatal("ran during the live run")
	}
	b.markRunEnd(queueChat)
	b.afterQueuedTurn(queueChat, "agent-1", nil)
	waitFor(t, "the answer to run", func() bool { return userTurns(t, conv, "Q — yes") == 1 })
}

// An answer someone else gave for the chat's owner (a MANAGER in the Inbox)
// never runs on the owner's authority: it is queued without a receipt and
// waits for the owner's own "Send now".
func TestAskFollowup_AnswerForTheOwnerWaitsForTheOwner(t *testing.T) {
	shortAskGrace(t)
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	want := AskAnswerMessage("Pick one", "A (answered by Mara Manager)")
	if err := b.AskAnswered(ctx, queueChat, "esc-mgr", "user-1", "mgr-1", "Pick one", "A (answered by Mara Manager)", nil, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the follow-up to be held for the owner", func() bool {
		items, _ := store.List(ctx, queueChat)
		return len(items) == 1 && items[0].NotRunReason == chatqueue.NotRunAuthorityRequired && !b.runInFlight(queueChat)
	})
	items, _ := store.List(ctx, queueChat)
	if items[0].State != chatqueue.StatePaused || items[0].UserID != "user-1" || items[0].Content != want {
		t.Fatalf("held follow-up: %+v", items[0])
	}
	if ctr.starts.Load() != 0 || userTurns(t, conv, want) != 0 {
		t.Fatal("an answer given for the owner ran as the owner")
	}
}

// An answer the author gave with a limited (scoped) token lends no authority:
// the follow-up is queued without a receipt and waits for the author's own
// "Send now", as an answer given for the owner does.
func TestAskFollowup_ScopedAnswerWaitsForTheAuthor(t *testing.T) {
	shortAskGrace(t)
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	want := AskAnswerMessage("Pick one", "A")
	if err := b.AskAnswered(ctx, queueChat, "esc-scoped", "user-1", "user-1", "Pick one", "A", nil, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the follow-up to be held for the author", func() bool {
		items, _ := store.List(ctx, queueChat)
		return len(items) == 1 && items[0].NotRunReason == chatqueue.NotRunAuthorityRequired && !b.runInFlight(queueChat)
	})
	items, _ := store.List(ctx, queueChat)
	if items[0].State != chatqueue.StatePaused || items[0].UserID != "user-1" || items[0].Content != want {
		t.Fatalf("held follow-up: %+v", items[0])
	}
	if ctr.starts.Load() != 0 || userTurns(t, conv, want) != 0 {
		t.Fatal("an answer given with a scoped token ran on the author's authority")
	}
}

// A person's Allow starts the agent's next turn at once, and only one however
// it is delivered: directly, by the sweep after a restart, or by both.
func TestContentAllowed_RunsOnce(t *testing.T) {
	const text = "Let Flora add content to a page? — Allow: Novak garden"
	for name, direct := range map[string]int{"direct": 3, "only the sweep": 0} {
		t.Run(name, func(t *testing.T) {
			shortAskGrace(t)
			b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
			ctx := context.Background()
			f := chatqueue.AskFollowup{EscalationID: "acr_1", ChatID: queueChat, UserID: "user-2", Content: text, Authority: b.ContentAuthority(ctx, queueChat, "user-2", nil)}
			if f.Authority == "" {
				t.Fatal("no authority to continue on")
			}
			// As the permission's own transaction records it.
			if added, err := store.AddAskFollowup(ctx, f); err != nil || !added {
				t.Fatal(added, err)
			}
			for range direct {
				b.ContentAllowed(ctx, f)
			}
			time.Sleep(2 * askFollowupGrace)
			for range 2 {
				b.SweepAskFollowups(ctx)
			}
			waitFor(t, "the agent to continue", func() bool { return userTurns(t, conv, text) == 1 && !b.runInFlight(queueChat) })
			b.SweepAskFollowups(ctx)
			time.Sleep(50 * time.Millisecond)
			if turns, runs := userTurns(t, conv, text), ctr.starts.Load(); turns != 1 || runs != 1 {
				t.Fatalf("%d turns, %d runs", turns, runs)
			}
		})
	}
}
