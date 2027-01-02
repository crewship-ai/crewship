package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

func chatUserTurns(conv *conversation.Store, chatID, content string) int {
	msgs, _ := conv.Read(context.Background(), chatID, 0, 200)
	n := 0
	for _, m := range msgs {
		if m.Role == conversation.RoleUser && (content == "" || m.Content == content) {
			n++
		}
	}
	return n
}

// optIn is a send from a client that understands message_queued (Chat v5
// queue_if_busy). Only such sends enter the mailbox.
var optIn = ws.ChatMessageOption{QueueIfBusy: true}

// T-F01 (serial mailbox): while the agent runs elsewhere, opted-in sends from
// five different chats of that agent are accepted into each chat's durable
// queue instead of being refused. Once the agent is free each one runs in its
// own chat, and nothing is saved or run while the agent is busy.
func TestAgentMailbox_BusyAgentQueuesSendsFromManyChats(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		err := b.HandleChatMessage(ctx, "user-1", chat, "question "+chat, func(ws.ChatEvent) {}, optIn)
		var queued *ws.MessageQueued
		if !errors.As(err, &queued) || queued.ItemID == "" || queued.Position != 1 {
			t.Fatalf("%s busy send: %v, want it queued", chat, err)
		}
		if errors.Is(err, ws.ErrAgentBusy) {
			t.Fatalf("%s busy send reported agent_busy", chat)
		}
	}
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		items, _ := store.List(ctx, chat)
		if len(items) != 1 || items[0].Content != "question "+chat || items[0].State != chatqueue.StateQueued {
			t.Fatalf("%s queue: %+v", chat, items)
		}
		if chatUserTurns(conv, chat, "") != 0 {
			t.Fatalf("%s: a queued message was saved while the agent was busy", chat)
		}
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started while the agent was busy")
	}
	b.AgentRunLock().End("agent-1")
	for i := 1; i <= 5; i++ {
		chat := fmt.Sprintf("chat-m%d", i)
		waitFor(t, chat+" to run its own message", func() bool {
			items, _ := store.List(ctx, chat)
			return chatUserTurns(conv, chat, "question "+chat) == 1 && len(items) == 0
		})
		if chatUserTurns(conv, chat, "") != 1 {
			t.Fatalf("%s holds another chat's message", chat)
		}
	}
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if got := ctr.starts.Load(); got != 5 {
		t.Fatalf("%d runs started, want 5", got)
	}
}

// A test can finish a run before checking its effects or exit early via
// Fatal. Use Once.Do because the callback itself can call Fatal (Goexit).
func finishBeforeCleanup(t *testing.T, fn func()) func() {
	t.Helper()
	var once sync.Once
	finish := func() { once.Do(fn) }
	t.Cleanup(finish)
	return finish
}

func mailboxSettled(b *Bridge, chats ...string) bool {
	if !settled(b, chats...) {
		return false
	}
	b.mailbox.mu.Lock()
	defer b.mailbox.mu.Unlock()
	return !b.mailbox.waking["agent-1"]
}

// End starts the mailbox asynchronously. An idle lock alone can mean the
// worker has not started yet. Count only starts since the agent was held,
// since a restarted bridge can share the previous process's counter.
func holdFailingMailbox(t *testing.T, b *Bridge, ctr *countingFailContainer, chats ...string) func() {
	t.Helper()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	before := ctr.starts.Load()
	return finishBeforeCleanup(t, func() {
		t.Helper()
		if got := ctr.starts.Load(); got != before {
			t.Errorf("starts while held: %d, want %d", got, before)
		}
		b.AgentRunLock().End("agent-1")
		waitFor(t, "one failed run per waiting chat and mailbox settlement", func() bool {
			return int(ctr.starts.Load()-before) >= len(chats) && mailboxSettled(b, chats...)
		})
		if got := int(ctr.starts.Load() - before); got != len(chats) {
			t.Fatalf("started %d runs, want one per waiting chat (%d)", got, len(chats))
		}
	})
}

// Within one chat the mailbox keeps the order the person sent in.
func TestAgentMailbox_KeepsChatOrder(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	release := holdFailingMailbox(t, b, ctr, "chat-m1")
	for _, text := range []string{"first", "second", "third"} {
		var queued *ws.MessageQueued
		if err := b.HandleChatMessage(ctx, "user-1", "chat-m1", text, func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
			t.Fatalf("%s: %v", text, err)
		}
	}
	items, err := store.List(ctx, "chat-m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Content != "first" || items[1].Content != "second" || items[2].Content != "third" {
		t.Fatalf("queue order: %+v", items)
	}
	if ctr.starts.Load() != 0 || chatUserTurns(conv, "chat-m1", "") != 0 {
		t.Fatal("a queued turn started before release")
	}

	// The fixture fails the first run. Only the head should reach the
	// transcript, leaving both successors paused in their original order.
	release()
	if chatUserTurns(conv, "chat-m1", "first") != 1 || chatUserTurns(conv, "chat-m1", "") != 1 {
		t.Fatal("expected only the first turn in the transcript after release")
	}
	rest, err := store.List(ctx, "chat-m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 2 || rest[0].ID != items[1].ID || rest[1].ID != items[2].ID ||
		rest[0].State != chatqueue.StatePaused || rest[1].State != chatqueue.StatePaused {
		t.Fatalf("remaining queue: %+v, want second and third paused in order", rest)
	}
}

// A group chat's busy send that mentions the agent is queued, not dropped.
func TestAgentMailbox_GroupChatBusySendIsQueued(t *testing.T) {
	info := queueChatInfo()
	info.Visibility = "group"
	b, store, _, _, conv := queueBridge(t, info)
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "@test-agent hello", func(ws.ChatEvent) {}, optIn)
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) {
		t.Fatalf("group busy send: %v, want it queued", err)
	}
	items, _ := store.List(ctx, queueChat)
	if len(items) != 1 || items[0].Content != "@test-agent hello" {
		t.Fatalf("group queue: %+v", items)
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the group message to run", func() bool { return chatUserTurns(conv, queueChat, "@test-agent hello") == 1 })
}

// A full queue keeps today's explicit refusal: the private chat keeps the
// message as not run with agent_busy.
func TestAgentMailbox_FullQueueRefuses(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	for i := 0; i < chatqueue.MaxQueuedPerChat; i++ {
		if _, err := store.Enqueue(ctx, queueChat, "user-1", fmt.Sprintf("old %d", i), nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "one more", func(ws.ChatEvent) {}, optIn)
	var queued *ws.MessageQueued
	var kept *ws.MessageNotRun
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) || !errors.As(err, &kept) || kept.Code != "agent_busy" {
		t.Fatalf("full queue: %v, want the agent_busy refusal that keeps the message", err)
	}
}

// Sends that are checked again on run (metadata) keep today's refusal.
func TestAgentMailbox_MetadataSendKeepsRefusal(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "x", func(ws.ChatEvent) {}, ws.ChatMessageOption{QueueIfBusy: true, Metadata: map[string]any{"page": "p"}})
	var queued *ws.MessageQueued
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) {
		t.Fatalf("metadata send: %v, want agent_busy", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 0 {
		t.Fatalf("metadata send queued: %+v", items)
	}
}

// queueWhileBusy sends text in chatID while the agent is held elsewhere and
// expects it queued in the mailbox.
func queueWhileBusy(t *testing.T, b *Bridge, chatID, text string) {
	t.Helper()
	var queued *ws.MessageQueued
	if err := b.HandleChatMessage(context.Background(), "user-1", chatID, text, func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
		t.Fatalf("%s %q: %v, want it queued", chatID, text, err)
	}
}

func resolvedChats(r *queueResolver) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.chats...)
}

func resetResolved(r *queueResolver) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users, r.chats = nil, nil
}

func firstSeen(chats []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range chats {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// Fair order across chats (audit risk 6): when the agent frees, the chat
// whose message was queued first starts first, one item per release, not in
// the order the chats happen to reach the agent.
func TestAgentMailbox_ReleaseStartsOldestChatFirst(t *testing.T) {
	b, _, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	for _, chat := range []string{"chat-m3", "chat-m1", "chat-m2"} {
		queueWhileBusy(t, b, chat, "question "+chat)
		time.Sleep(5 * time.Millisecond) // distinct queue times
	}
	resetResolved(resolver)
	b.AgentRunLock().End("agent-1")
	for _, chat := range []string{"chat-m3", "chat-m1", "chat-m2"} {
		waitFor(t, chat+" to run", func() bool { return chatUserTurns(conv, chat, "question "+chat) == 1 })
	}
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if got := firstSeen(resolvedChats(resolver)); len(got) != 3 || got[0] != "chat-m3" || got[1] != "chat-m1" || got[2] != "chat-m2" {
		t.Fatalf("chats started in order %v, want [chat-m3 chat-m1 chat-m2]", got)
	}
	if got := ctr.starts.Load(); got != 3 {
		t.Fatalf("%d runs, want 3", got)
	}
}

// Wakes while the agent is still busy start nothing and resolve nothing: no
// loser decrypts credentials or refreshes MCP tokens for a run it cannot
// get.
func TestAgentMailbox_WakesWhileBusyResolveNothing(t *testing.T) {
	b, store, resolver, ctr, _ := queueBridge(t, queueChatInfo())
	release := holdFailingMailbox(t, b, ctr, "chat-m1", "chat-m2", "chat-m3")
	for _, chat := range []string{"chat-m1", "chat-m2", "chat-m3"} {
		queueWhileBusy(t, b, chat, "q")
	}
	resetResolved(resolver)
	for range 10 {
		b.WakeAgentMailbox("agent-1")
	}
	b.wakeWaitingMailboxes(context.Background())
	time.Sleep(100 * time.Millisecond)
	if got := resolvedChats(resolver); len(got) != 0 || ctr.starts.Load() != 0 {
		t.Fatalf("wakes while busy resolved %v and started %d runs", got, ctr.starts.Load())
	}
	for _, chat := range []string{"chat-m1", "chat-m2", "chat-m3"} {
		if items, _ := store.List(context.Background(), chat); len(items) != 1 || items[0].State != chatqueue.StateQueued || items[0].AgentID != "agent-1" {
			t.Fatalf("%s: %+v, want one queued item waiting for agent-1", chat, items)
		}
	}
	release()
}

// releaseHookHost is a queue host whose server-run registration release
// runs a hook once: the moment after the send returned and before the queue
// settles the item.
type releaseHookHost struct {
	once sync.Once
	hook func()
}

func (h *releaseHookHost) BeginSessionRun(string) ws.SessionRun { return nopSessionRun{} }
func (h *releaseHookHost) RegisterServerRun(string, string, context.CancelFunc) (func(error), bool) {
	return func(error) { h.once.Do(h.hook) }, true
}
func (h *releaseHookHost) ServerRunContext() context.Context            { return context.Background() }
func (h *releaseHookHost) BroadcastChannel(string, string, string, any) {}

// Audit risk 4a: a queued item that lost the agent is still "starting" when
// the agent ends, so the agent's own wake finds nothing to start. Returning
// the item to the queue must wake the mailbox again, or the message waits
// until someone sends another.
func TestAgentMailbox_ReleaseWhileItemStartingDoesNotStrand(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	host := &releaseHookHost{hook: func() {
		// The agent ends while the lost item is still starting; its wake
		// runs to the end and finds nothing to start.
		b.AgentRunLock().End("agent-1")
		time.Sleep(100 * time.Millisecond)
	}}
	b.SetChatQueue(store, host)
	b.AgentRunLock().TryStart("agent-1")
	queueWhileBusy(t, b, "chat-m1", "stranded?")
	// The item is claimed and handed to the run while the agent is still
	// busy (the agent was taken between a wake's check and the item's
	// start), so it loses the agent.
	item, ok, err := store.ClaimNext(context.Background(), "chat-m1")
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	b.runQueuedItem(item)
	waitFor(t, "the item to run after the agent freed", func() bool { return chatUserTurns(conv, "chat-m1", "stranded?") == 1 })
}

// Audit risk 4b: many simultaneous wakes and drains never start two items
// of one chat, so the chat keeps the order it was written in.
func TestAgentMailbox_ConcurrentWakesKeepChatFIFO(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	for _, text := range []string{"first", "second", "third"} {
		queueWhileBusy(t, b, "chat-m1", text)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 12 {
		wg.Add(2)
		go func() { defer wg.Done(); <-start; b.WakeAgentMailbox("agent-1") }()
		go func() { defer wg.Done(); <-start; b.drainQueue("chat-m1") }()
	}
	b.AgentRunLock().End("agent-1")
	close(start)
	wg.Wait()
	waitFor(t, "the chat to settle", func() bool {
		items, _ := store.List(ctx, "chat-m1")
		for _, it := range items {
			if it.State == chatqueue.StateStarting {
				return false
			}
		}
		return chatUserTurns(conv, "chat-m1", "") >= 1 && !b.runInFlight("chat-m1") && !b.AgentRunLock().InFlight("agent-1")
	})
	// The test environment fails every run, and a failed run pauses the
	// rest of its chat: so exactly the first message ran.
	if chatUserTurns(conv, "chat-m1", "first") != 1 || chatUserTurns(conv, "chat-m1", "") != 1 {
		msgs, _ := conv.Read(ctx, "chat-m1", 0, 50)
		t.Fatalf("transcript %+v, want only the first message", msgs)
	}
	items, _ := store.List(ctx, "chat-m1")
	if len(items) != 2 || items[0].Content != "second" || items[1].Content != "third" {
		t.Fatalf("rest of the queue: %+v", items)
	}
}

// Durable mailbox: messages that waited for their agent when the server
// stopped stay queued and start on their own after the restart, without
// "Send now".
func TestAgentMailbox_RestartStartsWaitingChats(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	b.AgentRunLock().TryStart("agent-1")
	queueWhileBusy(t, b, "chat-m1", "before restart 1")
	queueWhileBusy(t, b, "chat-m2", "before restart 2")
	// A new process: new bridge (and run lock), same database.
	b2 := New(b.orch, ctr, b.convStore, b.logWriter, b.resolver, BridgeConfig{}, slog.Default())
	b2.SetChatQueue(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := b2.RecoverQueueAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"chat-m1", "chat-m2"} {
		if items, _ := store.List(ctx, chat); len(items) != 1 || items[0].State != chatqueue.StateQueued {
			t.Fatalf("%s after restart: %+v, want queued", chat, items)
		}
	}
	b2.StartCredentialWaitSweeper(ctx)
	waitFor(t, "both waiting chats to run", func() bool {
		return chatUserTurns(conv, "chat-m1", "before restart 1") == 1 && chatUserTurns(conv, "chat-m2", "before restart 2") == 1
	})
}

// Audit risk 7: a queued message whose agent lost its model credential is
// kept waiting for the credential. The items behind it in its chat stay
// queued (not paused) and say why; another chat's item is not held by it.
// Once the credential is back, the kept message runs first.
func TestAgentMailbox_CredentialRemovedWhileQueuedHoldsOnlyItsChat(t *testing.T) {
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := t.Context()
	waitCount := func(chatID string) int {
		t.Helper()
		waits, err := store.ChatWaits(ctx, chatID)
		if err != nil {
			t.Fatalf("%s credential waits: %v", chatID, err)
		}
		return len(waits)
	}
	queueItems := func(chatID string) []chatqueue.Item {
		t.Helper()
		items, err := store.List(ctx, chatID)
		if err != nil {
			t.Fatalf("%s queue: %v", chatID, err)
		}
		return items
	}
	userTurns := func(chatID string) []string {
		t.Helper()
		msgs, err := conv.Read(ctx, chatID, 0, 200)
		if err != nil {
			t.Fatalf("%s transcript: %v", chatID, err)
		}
		var turns []string
		for _, m := range msgs {
			if m.Role == conversation.RoleUser {
				turns = append(turns, m.Content)
			}
		}
		return turns
	}

	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	queueWhileBusy(t, b, "chat-m1", "a")
	queueWhileBusy(t, b, "chat-m1", "b")
	queueWhileBusy(t, b, "chat-m2", "c")
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = nil })
	b.AgentRunLock().End("agent-1")
	// AddWait precedes the transcript append and dequeueSaved. Wait for the
	// mailbox to finish both handoffs before inspecting the durable queues.
	waitFor(t, "both credential waits and mailbox settlement", func() bool {
		return waitCount("chat-m1") == 1 && waitCount("chat-m2") == 1 &&
			mailboxSettled(b, "chat-m1", "chat-m2")
	})
	items := queueItems("chat-m1")
	if len(items) != 1 || items[0].Content != "b" || items[0].State != chatqueue.StateQueued {
		t.Fatalf("chat-m1 queue: %+v, want b still queued", items)
	}
	if items := queueItems("chat-m2"); len(items) != 0 {
		t.Fatalf("chat-m2 queue: %+v, want its item handled", items)
	}
	state, err := b.ChatQueue(ctx, "chat-m1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Paused || state.HeldReason != notRunCredentialCode {
		t.Fatalf("queue state: %+v, want held for the credential, not paused", state)
	}
	if got := userTurns("chat-m1"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("chat-m1 user turns %v, want only a while b is queued", got)
	}
	if got := userTurns("chat-m2"); len(got) != 1 || got[0] != "c" {
		t.Fatalf("chat-m2 user turns %v, want only c", got)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("an item ran while the credential was missing")
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
	waitFor(t, "the kept messages to run", func() bool {
		// Both waits are of one agent: the one that loses the agent to the
		// other goes back to waiting for a later sweep.
		b.SweepCredentialWaits(ctx)
		return waitCount("chat-m1") == 0 && waitCount("chat-m2") == 0 && ctr.starts.Load() >= 2
	})
	waitFor(t, "both chats to settle", func() bool {
		items := queueItems("chat-m1")
		return (len(items) == 0 || items[0].State != chatqueue.StateStarting) &&
			mailboxSettled(b, "chat-m1", "chat-m2")
	})
	// "a" ran before "b": "b" is either still waiting its turn (here paused,
	// because the test environment fails a's run) or ran after a.
	order := userTurns("chat-m1")
	if len(order) == 0 || order[0] != "a" {
		t.Fatalf("chat-m1 user turns %v, want a first", order)
	}
}

// A send without the opt-in (CLI `crewship run`, older UIs, REST) keeps the
// agent_busy refusal it relies on (#2416): the message is kept as not run and
// nothing is queued, so it never runs later without an audience.
func TestAgentMailbox_NoOptInKeepsAgentBusy(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "legacy send", func(ws.ChatEvent) {})
	var queued *ws.MessageQueued
	var kept *ws.MessageNotRun
	if errors.As(err, &queued) || !errors.Is(err, ws.ErrAgentBusy) || !errors.As(err, &kept) || kept.Code != "agent_busy" {
		t.Fatalf("legacy busy send: %v, want the agent_busy refusal that keeps the message", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 0 {
		t.Fatalf("a send without the opt-in was queued: %+v", items)
	}
	b.AgentRunLock().End("agent-1")
	if chatUserTurns(conv, queueChat, "legacy send") != 1 {
		t.Fatal("the refused message must stay saved as not run")
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a refused send started a run")
	}
}

// chats/start sends through ws.Hub.SubmitChatMessage. An opted-in first send
// to a busy agent is answered as queued (a success with the item id), never
// as a failure the caller would retry into a second queue item.
func TestAgentMailbox_SubmitThroughHubAnswersQueued(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	release := holdFailingMailbox(t, b, ctr, queueChat)
	hub := ws.NewHub(slog.Default(), b, ws.NopValidatorForTests, ws.NopSessionsForTests)
	res, err := hub.SubmitChatMessage(ctx, "user-1", queueChat, "first question", ws.ChatMessageOption{QueueIfBusy: true})
	if err != nil || !res.Queued || res.QueuedItemID == "" || res.MessageID != "" {
		t.Fatalf("submit to a busy agent: res=%+v err=%v, want queued", res, err)
	}
	items, _ := store.List(ctx, queueChat)
	if len(items) != 1 || items[0].ID != res.QueuedItemID {
		t.Fatalf("queue: %+v, want the answered item", items)
	}
	release()
}

// markProbeContainer records, when a run reaches its container, whether any
// item of the probed chat still waits for its agent in the mailbox.
type markProbeContainer struct {
	*countingFailContainer
	store  *chatqueue.Store
	chatID string
	mu     sync.Mutex
	marked []bool
}

func (c *markProbeContainer) EnsureCrewRuntime(ctx context.Context, cfg provider.CrewConfig) (string, error) {
	waits, _ := c.store.WaitsForAgent(context.Background(), c.chatID, "agent-1")
	c.mu.Lock()
	c.marked = append(c.marked, waits)
	c.mu.Unlock()
	return c.countingFailContainer.EnsureCrewRuntime(ctx, cfg)
}

// A mailbox item that wins its agent ends its chat's mailbox wait before it
// is saved. The items behind it then wait for the chat's own run (B4), and
// a restart after the save pauses them instead of running the saved item a
// second time (T-F01: one message, not two).
func TestAgentMailbox_WinningItemClearsChatMarksBeforeTheRun(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	probe := &markProbeContainer{countingFailContainer: ctr, store: store, chatID: "chat-m1"}
	b.container = probe
	b.AgentRunLock().TryStart("agent-1")
	queueWhileBusy(t, b, "chat-m1", "first")
	queueWhileBusy(t, b, "chat-m1", "second")
	if waits, _ := store.WaitsForAgent(context.Background(), "chat-m1", "agent-1"); !waits {
		t.Fatal("the busy agent's chat is not in the mailbox")
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the first message to run", func() bool { return chatUserTurns(conv, "chat-m1", "first") == 1 })
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if waits, _ := store.WaitsForAgent(context.Background(), "chat-m1", "agent-1"); waits {
		items, _ := store.List(context.Background(), "chat-m1")
		t.Fatalf("the chat's remaining items still wait for the agent it won: %+v", items)
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.marked) == 0 {
		t.Fatal("no run reached its container")
	}
	if probe.marked[0] {
		t.Fatal("the chat still waited in the mailbox while its first item ran: a restart would run the saved item again")
	}
}
