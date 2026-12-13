package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// F6: FIFO across the chats of one agent. The agent's mailbox is the single
// owner of starts after a release, so a chat's own queue (B4) never races an
// older waiting chat for the agent.

// overlapContainer answers every run successfully and notes when two agent
// runs are inside the runtime at once (a double start).
type overlapContainer struct {
	*recordingContainer
	inside  atomic.Int32
	overlap atomic.Bool
}

func (c *overlapContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		if c.inside.Add(1) > 1 {
			c.overlap.Store(true)
		}
		time.Sleep(2 * time.Millisecond) // widen the window a second start would need
		defer c.inside.Add(-1)
	}
	return c.recordingContainer.Exec(ctx, cfg)
}

// savedOrder lists the user turns of chats in the order they were saved.
// The agent runs one turn at a time and a turn is saved only once it holds
// the agent, so this is the order the turns started in.
func savedOrder(conv *conversation.Store, chats ...string) []string {
	var all []conversation.Message
	for _, chat := range chats {
		msgs, _ := conv.Read(context.Background(), chat, 0, 500)
		for _, m := range msgs {
			if m.Role == conversation.RoleUser {
				all = append(all, m)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Timestamp.Before(all[j].Timestamp) })
	out := make([]string, 0, len(all))
	for _, m := range all {
		out = append(out, m.Content)
	}
	return out
}

func queuesEmpty(store *chatqueue.Store, chats ...string) bool {
	for _, chat := range chats {
		if items, _ := store.List(context.Background(), chat); len(items) != 0 {
			return false
		}
	}
	return true
}

// A chat whose run ends successfully does not overtake an older message of
// another chat with its own next message: chat-m1's second and third
// messages wait behind chat-m2's first, which was sent before them. The
// order is the order of acceptance across all chats of the agent, and every
// message runs exactly once.
func TestAgentMailbox_ChatOwnQueueDoesNotOvertakeOlderChat(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	sends := []struct{ chat, text string }{
		{"chat-m1", "a1"}, {"chat-m2", "b1"}, {"chat-m1", "a2"},
		{"chat-m1", "a3"}, {"chat-m2", "b2"}, {"chat-m3", "c1"},
	}
	want := make([]string, 0, len(sends))
	for _, s := range sends {
		queueSend(t, b, "user-1", s.chat, s.text)
		want = append(want, s.text)
		time.Sleep(3 * time.Millisecond) // distinct acceptance times
	}
	b.AgentRunLock().End("agent-1")
	chats := []string{"chat-m1", "chat-m2", "chat-m3"}
	waitFor(t, "every message to run", func() bool {
		return len(savedOrder(conv, chats...)) == len(sends) && queuesEmpty(store, chats...) && settled(b, chats...)
	})
	if got := savedOrder(conv, chats...); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("messages ran in order %v, want the acceptance order %v", got, want)
	}
	if got := ctr.runs.Load(); got != int32(len(sends)) {
		t.Fatalf("%d runs, want %d", got, len(sends))
	}
	if ctr.overlap.Load() {
		t.Fatal("two runs of the agent overlapped")
	}
}

// Many chats, interleaved releases: the agent is also taken by a routine's
// steps (Acquire/End) and wakes and drains arrive from everywhere at once.
// Every chat message still runs exactly once, never two at a time, and in
// the order the messages were accepted across all chats.
func TestAgentMailbox_ManyChatsInterleavedReleasesKeepAcceptanceOrder(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	lock := b.AgentRunLock()
	if !lock.TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	chats := []string{queueChat, "chat-m1", "chat-m2", "chat-m3"}
	rng := rand.New(rand.NewSource(6))
	var want []string
	for round := range 4 {
		order := append([]string(nil), chats...)
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, chat := range order {
			text := fmt.Sprintf("%s-r%d", chat, round)
			queueSend(t, b, "user-1", chat, text)
			want = append(want, text)
			time.Sleep(2 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	// A routine shares the agent: its steps take releases in between.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 5 {
			if !lock.Acquire(ctx, "agent-1") {
				return
			}
			time.Sleep(3 * time.Millisecond)
			lock.End("agent-1")
			time.Sleep(5 * time.Millisecond)
		}
	}()
	// Wakes and drains from every other component, all the time.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				b.WakeAgentMailbox("agent-1")
				for _, chat := range chats {
					go b.drainQueue(chat)
				}
				b.wakeWaitingMailboxes(ctx)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	lock.End("agent-1")
	// 16 turns one after the other: in the merge queue's race shard they
	// took about 250 ms each, so 5 seconds was not enough.
	waitForWithin(t, 30*time.Second, "every message to run", func() bool {
		return len(savedOrder(conv, chats...)) >= len(want) && queuesEmpty(store, chats...) && settled(b, chats...)
	})
	cancel()
	wg.Wait()
	if got := savedOrder(conv, chats...); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("messages ran in order\n%v\nwant the acceptance order\n%v", got, want)
	}
	for _, chat := range chats {
		for round := range 4 {
			if n := chatUserTurns(conv, chat, fmt.Sprintf("%s-r%d", chat, round)); n != 1 {
				t.Fatalf("%s round %d saved %d times, want once", chat, round, n)
			}
		}
	}
	if got := ctr.runs.Load(); got != int32(len(want)) {
		t.Fatalf("%d runs, want %d", got, len(want))
	}
	if ctr.overlap.Load() {
		t.Fatal("two runs of the agent overlapped")
	}
}

// B4 alone keeps working: with no other chat waiting, a chat's queue runs
// one message after the other, in its order, through the mailbox.
func TestAgentMailbox_SameChatQueueStillDrains(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx := context.Background()
	if !b.tryMarkRunStart(queueChat) {
		t.Fatal("could not hold the chat")
	}
	for _, text := range []string{"one", "two", "three"} {
		if _, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, text, ws.ChatMessageOption{}); err != nil {
			t.Fatal(err)
		}
	}
	b.markRunEnd(queueChat)
	b.afterQueuedTurn(queueChat, "agent-1", nil)
	waitFor(t, "the chat's queue to drain", func() bool {
		return len(savedOrder(conv, queueChat)) == 3 && queuesEmpty(store, queueChat) && settled(b, queueChat)
	})
	if got := savedOrder(conv, queueChat); fmt.Sprint(got) != "[one two three]" {
		t.Fatalf("chat ran %v, want [one two three]", got)
	}
}

// Restart semantics. A chat whose run ended successfully while its agent was
// then taken elsewhere waits for the agent only: after a restart its queue
// stays queued and continues on its own. A chat that a direct send won the
// agent for no longer waits in the mailbox during that run, so a restart in
// the middle of it pauses the queue behind it, as for any interrupted run.
func TestAgentMailbox_RestartAfterSuccessfulRunKeepsQueueQueued(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx := context.Background()
	if !b.tryMarkRunStart(queueChat) {
		t.Fatal("could not hold the chat")
	}
	q, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "after the reply", ws.ChatMessageOption{})
	if err != nil || q == nil {
		t.Fatalf("enqueue: %+v %v", q, err)
	}
	// The chat's turn ends successfully while it holds the agent; the agent
	// is taken elsewhere the moment it is released.
	b.settleQueueBeforeRelease(queueChat, "agent-1", nil)
	b.markRunEnd(queueChat)
	if it, _ := store.Get(ctx, queueChat, q.ItemID); it.AgentID != "agent-1" || it.State != chatqueue.StateQueued {
		t.Fatalf("after a successful run: %+v, want queued and waiting for agent-1", it)
	}
	b2 := New(b.orch, ctr, b.convStore, b.logWriter, b.resolver, BridgeConfig{}, slog.Default())
	b2.SetChatQueue(store, nil)
	if err := b2.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	if it, _ := store.Get(ctx, queueChat, q.ItemID); it.State != chatqueue.StateQueued {
		t.Fatalf("after restart: %+v, want queued", it)
	}
	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	b2.StartCredentialWaitSweeper(sweepCtx)
	// Wait for the run to settle too, not only for the turn to be saved: the
	// run still writes into the temp dir after the save, and the test's
	// cleanup would race it.
	waitFor(t, "the queued message to run after the restart", func() bool {
		return chatUserTurns(conv, queueChat, "after the reply") == 1 && queuesEmpty(store, queueChat) && settled(b2, queueChat)
	})
}

func TestAgentMailbox_DirectSendThatWinsTheAgentEndsTheChatsMailboxWait(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	probe := &markProbeContainer{countingFailContainer: ctr, store: store, chatID: "chat-m1"}
	b.container = probe
	ctx := context.Background()
	if _, err := store.Enqueue(ctx, "chat-m1", "user-1", "waiting", nil, 0); err != nil {
		t.Fatal(err)
	}
	b.waitInMailbox("agent-1", "chat-m1")
	if waits, _ := store.WaitsForAgent(ctx, "chat-m1", "agent-1"); !waits {
		t.Fatal("the chat does not wait in the mailbox")
	}
	_ = b.HandleChatMessage(ctx, "user-1", "chat-m1", "direct", func(ws.ChatEvent) {})
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.marked) == 0 {
		t.Fatal("the direct send did not reach its container")
	}
	if probe.marked[0] {
		t.Fatal("the chat still waited in the mailbox while its direct send ran: a restart would run the queue behind an interrupted run")
	}
}

// A direct send that arrives while a release is being handed to the
// mailbox does not overtake the chat that waited: the release is reserved
// for the mailbox's pick, so the direct send is queued behind it (F6).
func TestAgentMailbox_DirectSendDuringHandOffDoesNotOvertake(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	lock := b.AgentRunLock()
	if !lock.TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	queueSend(t, b, "user-1", "chat-m1", "waited")
	time.Sleep(3 * time.Millisecond)
	lock.End("agent-1")
	err := b.HandleChatMessage(context.Background(), "user-1", "chat-m2", "direct", func(ws.ChatEvent) {}, ws.ChatMessageOption{QueueIfBusy: true})
	var queued *ws.MessageQueued
	if err != nil && !errors.As(err, &queued) {
		t.Fatalf("direct send during the hand-off: %v", err)
	}
	chats := []string{"chat-m1", "chat-m2"}
	waitFor(t, "both messages to run", func() bool {
		return len(savedOrder(conv, chats...)) == 2 && queuesEmpty(store, chats...) && settled(b, chats...)
	})
	if got := savedOrder(conv, chats...); fmt.Sprint(got) != fmt.Sprint([]string{"waited", "direct"}) {
		t.Fatalf("messages ran in order %v, want the waiting chat first", got)
	}
}

// blockClaim makes the bridge's next claim stop after it claimed, while it
// still holds the chat's run slot, until the returned release is called. reached is closed once
// the claim waits there.
func blockClaim(t *testing.T, b *Bridge) (reached <-chan struct{}, release func()) {
	t.Helper()
	hit, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.claimHook = func(string) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(hit)
			<-gate
		}
	}
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return hit, release
}

// A turn of the chat cannot start while a drain claims the chat's next
// message. With a check of the slot before the claim, a turn could start in
// between, save its own message (which lets the next one be claimed) and
// fail: its pause sets only queued messages to paused, so the message
// claimed meanwhile ran behind the failure (merge queue,
// TestAgentMailbox_ConcurrentWakesKeepChatFIFO).
func TestAgentMailbox_NoTurnStartsWhileAClaimRuns(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	if _, err := store.Enqueue(ctx, "chat-m1", "user-1", "next", nil, 0); err != nil {
		t.Fatal(err)
	}
	reached, release := blockClaim(t, b)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, _, busy, err := b.claimWhileIdle(ctx, "chat-m1"); busy || err != nil {
			t.Errorf("claim of an idle chat: busy=%v err=%v", busy, err)
		}
	}()
	<-reached
	if b.tryMarkRunStart("chat-m1") {
		t.Fatal("a turn of the chat started while a claim was in progress")
	}
	release()
	<-done
	if b.runInFlight("chat-m1") {
		t.Fatal("the claim left the chat's run slot held")
	}
	// A claim while a turn holds the slot takes nothing.
	if _, err := store.Enqueue(ctx, "chat-m2", "user-1", "other", nil, 0); err != nil {
		t.Fatal(err)
	}
	if !b.tryMarkRunStart("chat-m2") {
		t.Fatal("could not start the chat's turn")
	}
	defer b.markRunEnd("chat-m2")
	if _, ok, busy, err := b.claimWhileIdle(ctx, "chat-m2"); ok || !busy || err != nil {
		t.Fatalf("claim during the turn: ok=%v busy=%v err=%v, want busy and nothing claimed", ok, busy, err)
	}
}

// A message queued while a drain holds the chat's slot for a claim that
// finds nothing still runs: the send saw the chat busy and left the drain
// to the slot's holder, and the claim drains again once it frees the slot.
func TestAgentMailbox_MessageQueuedDuringAnEmptyClaimRuns(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	reached, release := blockClaim(t, b)
	go b.drainQueue(queueChat)
	<-reached
	queueSend(t, b, "user-1", queueChat, "during the claim")
	release()
	waitFor(t, "the message queued during the claim to run", func() bool {
		return chatUserTurns(conv, queueChat, "during the claim") == 1 && queuesEmpty(store, queueChat) && settled(b, queueChat)
	})
}

// A claimed message that meets its chat's slot held by another drain's
// empty claim goes back to queued and still runs: its send saw the chat
// busy, and the claim drains the chat once it frees the slot.
func TestAgentMailbox_MessageReleasedDuringAnEmptyClaimRuns(t *testing.T) {
	ctr := &overlapContainer{recordingContainer: successContainer()}
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx := context.Background()
	if !b.tryMarkRunStart(queueChat) {
		t.Fatal("could not hold the chat")
	}
	queueSend(t, b, "user-1", queueChat, "released")
	b.markRunEnd(queueChat)
	item, ok, err := store.ClaimNext(ctx, queueChat)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	reached, release := blockClaim(t, b)
	go b.drainQueue(queueChat)
	<-reached
	go b.runQueuedItem(item)
	waitFor(t, "the claimed message to go back to queued", func() bool {
		it, err := store.Get(ctx, queueChat, item.ID)
		return err == nil && it.State == chatqueue.StateQueued
	})
	release()
	waitFor(t, "the released message to run", func() bool {
		return chatUserTurns(conv, queueChat, "released") == 1 && queuesEmpty(store, queueChat) && settled(b, queueChat)
	})
}
