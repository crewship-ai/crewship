package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// fakeLedger stands in for the work store's admission check: closed while a
// webhook or scheduled run holds the agent's ledger slot.
type fakeLedger struct {
	open      atomic.Bool
	agentBusy atomic.Bool
	aged      atomic.Bool // closed for the agent's aged background work
	calls     atomic.Int32
	mu        sync.Mutex
	probed    []string
}

func (l *fakeLedger) HostChatAdmission(_ context.Context, _, chatID string, _ []string) (work.ChatAdmission, error) {
	l.calls.Add(1)
	l.mu.Lock()
	l.probed = append(l.probed, chatID)
	l.mu.Unlock()
	if l.aged.Load() {
		return work.ChatAdmission{AgedWork: true, AgentBusy: true}, nil
	}
	open := l.open.Load()
	return work.ChatAdmission{Open: open, AgentBusy: !open && l.agentBusy.Load()}, nil
}

func (l *fakeLedger) wasProbed(chatID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.probed, chatID)
}

var ledgerQueueOptIn = ws.ChatMessageOption{QueueIfBusy: true}

// A webhook or scheduled run holds agent-1 in the ledger (not its run lock).
// A chat send is queued, not saved and refused; when the ledger attempt
// ends, the ledger's wake runs it exactly once in its chat.
func TestLedgerAdmission_LedgerRunHoldsAgentSendQueuedThenRunsAfterRelease(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	ctx := context.Background()

	err := b.HandleChatMessage(ctx, "user-1", queueChat, "while the webhook runs", func(ws.ChatEvent) {}, ledgerQueueOptIn)
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) {
		t.Fatalf("send while the ledger holds the agent: %v, want it queued", err)
	}
	if n := chatUserTurns(conv, queueChat, ""); n != 0 {
		t.Fatalf("%d user turns saved while the ledger held the agent, want 0", n)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started while the ledger held the agent")
	}
	if waits, err := store.WaitsForAgent(ctx, queueChat, "agent-1"); err != nil || !waits {
		t.Fatalf("chat waits for agent-1 = %v (%v), want true", waits, err)
	}
	if agents, forAgent := b.ChatsWaiting("agent-1"); agents != 1 || !forAgent {
		t.Fatalf("ChatsWaiting = %d %v, want background to yield to agent-1's chat", agents, forAgent)
	}

	// The webhook attempt settles: the work store wakes the agent.
	ledger.open.Store(true)
	b.LedgerWaker().WakeAgentMailbox("agent-1")
	waitFor(t, "the queued message to run", func() bool {
		items, _ := store.List(ctx, queueChat)
		return chatUserTurns(conv, queueChat, "while the webhook runs") == 1 && len(items) == 0
	})
	waitFor(t, "the agent to be free", func() bool { return !b.AgentRunLock().InFlight("agent-1") })
	if got := ctr.starts.Load(); got != 1 {
		t.Fatalf("%d runs started, want 1", got)
	}
	// The turn frees its agent first and drops the chat's wait right after.
	waitFor(t, "the started chat to stop holding background back", func() bool {
		agents, _ := b.ChatsWaiting("agent-1")
		return agents == 0
	})
}

// The mailbox checks capacity before claiming a chat's head. A refusal
// leaves both messages queued, with nothing saved or paused.
func TestLedgerAdmission_QueuedItemHittingCapacityStaysQueuedWithoutPause(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	ctx := context.Background()
	// Hold the lock throughout both sends so their asynchronous enqueue
	// wakes cannot probe the ledger before the release.
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("lock")
	}
	first := queueSend(t, b, "user-1", queueChat, "first")
	second := queueSend(t, b, "user-1", queueChat, "second")
	chatWait := func() ledgerWait {
		b.ledger.mu.Lock()
		defer b.ledger.mu.Unlock()
		return b.ledger.waiting["agent-1"][queueChat]
	}
	before := chatWait()
	if !before.server {
		t.Fatal("the queued chat never registered its capacity wait")
	}

	// MailboxChats returns one candidate per chat. Observe the fresh
	// refusal for this chat after release, regardless of wake coalescing.
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the mailbox to finish a fresh capacity refusal", func() bool {
		now := chatWait()
		return now.seq > before.seq && now.server && !now.starting && mailboxSettled(b, queueChat)
	})
	items, err := store.List(ctx, queueChat)
	if err != nil || len(items) != 2 || items[0].ID != first.ItemID || items[1].ID != second.ItemID ||
		items[0].State != chatqueue.StateQueued || items[1].State != chatqueue.StateQueued ||
		items[0].AgentID != "agent-1" || items[1].AgentID != "agent-1" {
		t.Fatalf("after capacity refusal: %v, %v, want both messages queued in order for agent-1", items, err)
	}
	if chatUserTurns(conv, queueChat, "") != 0 || ctr.starts.Load() != 0 {
		t.Fatal("a message was saved or run while the ledger held the agent")
	}
	if waits, err := store.WaitsForAgent(ctx, queueChat, "agent-1"); err != nil || !waits {
		t.Fatalf("chat left the mailbox (%v, %v): nothing would wake it", waits, err)
	}

	ledger.open.Store(true)
	b.LedgerWaker().WakeAgentMailbox("agent-1")
	waitFor(t, "the first message to finish", func() bool {
		return ctr.starts.Load() == 1 && mailboxSettled(b, queueChat)
	})
	if chatUserTurns(conv, queueChat, "first") != 1 || chatUserTurns(conv, queueChat, "") != 1 {
		t.Fatal("expected only the first message in the transcript after release")
	}
}

// The wake of one agent's ledger slot also wakes other agents whose chats
// wait for capacity (the freed place may be the server's or the crew's), but
// never an agent still holding its run lock.
func TestLedgerAdmission_WakerSkipsAgentsHoldingTheirLock(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)

	// agent-1 holds its run lock; a chat of it waits in its mailbox.
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("agent-1 lock taken")
	}
	defer b.AgentRunLock().End("agent-1")
	held, err := store.Enqueue(ctx, queueChat, "user-1", "waits for agent-1", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.waitInMailbox("agent-1", queueChat)

	// agent-2 is free; its chat waits for a server place.
	const otherChat = "chat-m1"
	if b.ledgerAdmitsChat(ctx, "agent-2", otherChat) {
		t.Fatal("closed ledger admitted")
	}
	if _, err := store.Enqueue(ctx, otherChat, "user-1", "waits for a place", nil, 0); err != nil {
		t.Fatal(err)
	}
	b.waitInMailbox("agent-2", otherChat)
	if agents, forAgent := b.ChatsWaiting("agent-9"); agents != 1 || forAgent {
		t.Fatalf("ChatsWaiting(agent-9) = %d %v, want 1 other agent waiting", agents, forAgent)
	}

	b.LedgerWaker().WakeAgentMailbox("agent-1")
	waitFor(t, "the free agent-2's mailbox to be woken", func() bool { return ledger.wasProbed(otherChat) })
	if ledger.wasProbed(queueChat) {
		t.Fatal("the waker woke agent-1's mailbox while agent-1 held its run lock")
	}
	if it, err := store.Get(ctx, queueChat, held.ID); err != nil || it.State != chatqueue.StateQueued {
		t.Fatalf("agent-1's waiting item = %+v, %v; want it still queued", it, err)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started while agent-1 held its lock and the ledger was closed")
	}
}

// ChatsWaiting answers from memory (Claim calls it under the writer lock):
// a chat that left the mailbox stops counting at the next prune, which the
// waker and the sweeper run.
func TestLedgerAdmission_ChatsWaitingIsPrunedOffTheClaimPath(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.SetChatLedger(&fakeLedger{})
	if b.ledgerAdmitsChat(ctx, "agent-2", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	item, err := store.Enqueue(ctx, queueChat, "user-1", "waiting", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.waitInMailbox("agent-2", queueChat)
	if err := store.Delete(ctx, queueChat, item.ID); err != nil {
		t.Fatal(err)
	}
	if agents, _ := b.ChatsWaiting("agent-9"); agents != 1 {
		t.Fatalf("ChatsWaiting read the queue (%d): it must answer from memory", agents)
	}
	b.wakeWaitingMailboxes(ctx)
	if agents, _ := b.ChatsWaiting("agent-9"); agents != 0 {
		t.Fatalf("a chat that left the mailbox still counts after the sweep (%d)", agents)
	}
}

// A chat whose probe answered open keeps its wait until its turn holds the
// ledger slot: background work must not take the slot while the turn saves
// the message and prepares the container.
func TestLedgerAdmission_OpenProbeKeepsWaitUntilTurnStarts(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	ledger.open.Store(true)
	if !b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("open ledger refused")
	}
	if _, forAgent := b.ChatsWaiting("agent-1"); !forAgent {
		t.Fatal("the wait was dropped on the open probe, before the turn took the slot")
	}
	b.ledgerTurnStarted("agent-1", queueChat)
	if agents, forAgent := b.ChatsWaiting("agent-1"); agents != 0 || forAgent {
		t.Fatalf("ChatsWaiting after the turn started = %d %v, want none", agents, forAgent)
	}
}

// A chat refused because its own agent is busy waits for that agent only:
// it does not count as a server-place waiter against other agents.
func TestLedgerAdmission_AgentBusyWaitDoesNotHoldTheServer(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	ledger.agentBusy.Store(true)
	b.SetChatLedger(ledger)
	if b.ledgerAdmitsChat(context.Background(), "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	if agents, forAgent := b.ChatsWaiting("agent-1"); agents != 0 || !forAgent {
		t.Fatalf("ChatsWaiting(agent-1) = %d %v, want 0 server waiters and agent-1's own wait", agents, forAgent)
	}
	if agents, forAgent := b.ChatsWaiting("agent-5"); agents != 0 || forAgent {
		t.Fatalf("ChatsWaiting(agent-5) = %d %v, want nothing held for an idle agent", agents, forAgent)
	}
}

// The admission check can go stale: the ledger may give the slot away while
// the turn is being saved. The saved message is then kept as not run, never
// left without an answer, and the chat waits in the mailbox.
func TestHandleChatMessage_CapacityAfterSaveKeepsNotRunAndWaits(t *testing.T) {
	resolver := &capResolver{info: baseInfo(), createRunErr: fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec must not be reached")}
	b := testBridgeWithContainer(t, resolver, ctr)
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-busy", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	var notRun *ws.MessageNotRun
	if !errors.As(err, &notRun) || notRun.Code != "agent_busy" || !errors.Is(err, ws.ErrAgentBusy) || !errors.Is(err, ErrChatCapacityUnavailable) {
		t.Fatalf("capacity after save: %v, want a kept not-run agent_busy refusal", err)
	}
	var meta map[string]any
	for _, e := range events {
		if e.Type == "error" {
			meta, _ = e.Metadata.(map[string]any)
		}
	}
	if meta["code"] != ChatCapacityUnavailableCode || meta["status"] != "not_run" || meta["message_id"] == "" {
		t.Fatalf("error event metadata = %#v, want the capacity code and the kept message", meta)
	}
	// The saved message is answered as not run; the durable mailbox marks
	// only the chat's queued items, so with none there is nothing to wake.
}

// notRunNote returns the not-run note written after the person's message.
func notRunNote(t *testing.T, conv *conversation.Store, chatID string) string {
	t.Helper()
	msgs, _ := conv.Read(context.Background(), chatID, 0, 200)
	for _, m := range msgs {
		if strings.HasPrefix(m.ID, "notrun-") {
			return m.Content
		}
	}
	return ""
}

// F11: the agent is free but the server has no run place, and the send did
// not opt into the queue. It is refused as server_capacity, not agent_busy:
// the message is kept as not run with a note that names the server, and
// nothing is queued or run.
func TestLedgerAdmission_ServerFullWithoutOptInRefusesAsServerCapacity(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	b.SetChatLedger(&fakeLedger{})
	ctx := context.Background()

	err := b.HandleChatMessage(ctx, "user-1", queueChat, "server is full", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != ws.ServerCapacityCode || !errors.Is(err, ws.ErrServerCapacity) {
		t.Fatalf("send to a full server: %v, want a kept server_capacity refusal", err)
	}
	if !errors.Is(err, ws.ErrAgentBusy) || !errors.Is(err, ErrAgentBusyElsewhere) {
		t.Fatalf("server_capacity refusal %v must still match the busy sentinels for callers that only retry", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 0 {
		t.Fatalf("a send without the opt-in was queued: %+v", items)
	}
	if chatUserTurns(conv, queueChat, "server is full") != 1 {
		t.Fatal("the refused message must stay saved as not run")
	}
	if note := notRunNote(t, conv, queueChat); note != notRunServerCapacityReason {
		t.Fatalf("not-run note = %q, want the server capacity reason", note)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a refused send started a run")
	}
}

// When the agent's own limit refuses the turn, the refusal stays agent_busy.
func TestLedgerAdmission_AgentBusyWithoutOptInKeepsAgentBusy(t *testing.T) {
	b, _, _, _, conv := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	ledger.agentBusy.Store(true)
	b.SetChatLedger(ledger)

	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "agent is busy", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != "agent_busy" || errors.Is(err, ws.ErrServerCapacity) {
		t.Fatalf("send to a busy agent: %v, want the agent_busy refusal", err)
	}
	if note := notRunNote(t, conv, queueChat); note != notRunAgentBusyReason {
		t.Fatalf("not-run note = %q, want the agent busy reason", note)
	}
}

// An opted-in send to a full server keeps queueing.
func TestLedgerAdmission_ServerFullWithOptInStillQueues(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	b.SetChatLedger(&fakeLedger{})
	ctx := context.Background()
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "please wait", func(ws.ChatEvent) {}, ledgerQueueOptIn)
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) || errors.Is(err, ws.ErrServerCapacity) {
		t.Fatalf("opted-in send to a full server: %v, want it queued", err)
	}
	if items, _ := store.List(ctx, queueChat); len(items) != 1 {
		t.Fatalf("queue = %+v, want the one item", items)
	}
	if chatUserTurns(conv, queueChat, "") != 0 {
		t.Fatal("a queued send was saved")
	}
}

// fullCrewBridge is a bridge whose crew has no run place, with "first"
// queued in queueChat. The mailbox is asleep when it returns.
func fullCrewBridge(t *testing.T) (*Bridge, *chatqueue.Store, *conversation.Store, *fakeLedger, *ws.MessageQueued) {
	t.Helper()
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), successContainer())
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	first := queueSend(t, b, "user-1", queueChat, "first")
	awaitMailboxAsleep(t, b, ledger, 2)
	return b, store, conv, ledger, first
}

// awaitMailboxAsleep waits for the wake that ends each queued send: one that
// is still on its way would find the place a test opens. probes is how often the
// ledger has been asked by then.
func awaitMailboxAsleep(t *testing.T, b *Bridge, ledger *fakeLedger, probes int32) {
	t.Helper()
	waitFor(t, "the mailbox to go back to sleep", func() bool {
		b.mailbox.mu.Lock()
		defer b.mailbox.mu.Unlock()
		return ledger.calls.Load() >= probes && !b.mailbox.waking["agent-1"]
	})
}

func sendOptedIn(t *testing.T, b *Bridge, text string) {
	t.Helper()
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, text, func(ws.ChatEvent) {}, ledgerQueueOptIn)
	var queued *ws.MessageQueued
	if err != nil && !errors.As(err, &queued) {
		t.Fatalf("send %q: %v", text, err)
	}
}

func wantSavedOrder(t *testing.T, b *Bridge, conv *conversation.Store, want ...string) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%v to run", want), func() bool {
		return len(savedOrder(conv, queueChat)) >= len(want) && settled(b, queueChat)
	})
	if got := savedOrder(conv, queueChat); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("messages ran in order %v, want %v", got, want)
	}
}

// A message that waits for a run place keeps its turn: a later message of the
// same chat, sent after a place came free but before the mailbox woke, joins
// the queue behind it instead of running first.
func TestLedgerAdmission_LaterSendDoesNotOvertakeTheChatsOwnQueue(t *testing.T) {
	b, store, conv, ledger, _ := fullCrewBridge(t)
	ledger.open.Store(true)
	sendOptedIn(t, b, "second")
	wantSavedOrder(t, b, conv, "first", "second")
	if !queuesEmpty(store, queueChat) {
		t.Fatal("a message stayed in the queue")
	}
}

// The same once the mailbox has picked the older message up: between its claim
// and its start the chat's slot is free, and the later message must not take it.
func TestLedgerAdmission_LaterSendDoesNotOvertakeAClaimedMessage(t *testing.T) {
	b, store, conv, ledger, _ := fullCrewBridge(t)
	ledger.open.Store(true)
	first, ok, busy, err := b.claimWhileIdle(context.Background(), queueChat)
	if err != nil || !ok || busy {
		t.Fatalf("claim: ok %v, busy %v, %v", ok, busy, err)
	}
	sendOptedIn(t, b, "second")
	b.runQueuedItem(first)
	wantSavedOrder(t, b, conv, "first", "second")
	waitFor(t, "the queue to empty", func() bool { return queuesEmpty(store, queueChat) })
}

// The older message may try to start while the later one holds the chat's slot to
// queue itself. It is refused and goes back to its place, and both then run
// without another wake, once and in order.
func TestLedgerAdmission_ClaimedMessageThatMeetsTheLaterOneKeepsItsPlace(t *testing.T) {
	b, store, conv, ledger, _ := fullCrewBridge(t)
	host := &overtakenHost{}
	b.SetChatQueue(store, host)
	ledger.open.Store(true)
	first, ok, _, err := b.claimWhileIdle(context.Background(), queueChat)
	if err != nil || !ok {
		t.Fatalf("claim: ok %v, %v", ok, err)
	}
	refused := false
	meet := func() {
		if !b.runInFlight(queueChat) {
			t.Error("the later message does not hold the chat's slot")
		}
		b.runQueuedItem(first)
		it, err := store.Get(context.Background(), queueChat, first.ID)
		refused = err == nil && it.State == chatqueue.StateQueued
	}
	host.during.Store(&meet)
	sendOptedIn(t, b, "second")
	if !refused {
		t.Fatal("the older message did not go back to the queue")
	}
	wantSavedOrder(t, b, conv, "first", "second")
	waitFor(t, "the queue to empty", func() bool { return queuesEmpty(store, queueChat) })
	if b.claimedItemWaits(queueChat) {
		t.Fatal("a claimed item is still noted")
	}
}

// The later message does not hang on an older one that will never run.
func TestLedgerAdmission_LaterSendDoesNotWaitForAMessageThatCannotStart(t *testing.T) {
	ctx := context.Background()
	for name, hold := range map[string]func(*testing.T, *Bridge, *chatqueue.Store, string){
		"removed": func(t *testing.T, b *Bridge, _ *chatqueue.Store, id string) {
			if err := b.RemoveQueued(ctx, queueChat, id, "user-1"); err != nil {
				t.Fatal(err)
			}
		},
		"paused": func(t *testing.T, _ *Bridge, store *chatqueue.Store, _ string) {
			if _, err := store.PauseChat(ctx, queueChat); err != nil {
				t.Fatal(err)
			}
		},
		"left behind as starting": func(t *testing.T, _ *Bridge, store *chatqueue.Store, _ string) {
			if _, ok, err := store.ClaimNext(ctx, queueChat); err != nil || !ok {
				t.Fatalf("claim: %v, %v", ok, err)
			}
		},
		"held by a credential wait": func(t *testing.T, _ *Bridge, store *chatqueue.Store, _ string) {
			if err := store.AddWait(ctx, chatqueue.Wait{ChatID: queueChat, MessageID: "m0", UserID: "user-1", AgentID: "agent-1"}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, store, conv, ledger, first := fullCrewBridge(t)
			hold(t, b, store, first.ItemID)
			ledger.open.Store(true)
			sendOptedIn(t, b, "second")
			wantSavedOrder(t, b, conv, "second")
		})
	}
}

// An older message removed after the later one joined the queue does not
// leave the later one behind.
func TestLedgerAdmission_RemovingTheOlderMessageLetsTheLaterOneRun(t *testing.T) {
	b, _, conv, ledger, first := fullCrewBridge(t)
	queueSend(t, b, "user-1", queueChat, "second")
	if err := b.RemoveQueued(context.Background(), queueChat, first.ItemID, "user-1"); err != nil {
		t.Fatal(err)
	}
	ledger.open.Store(true)
	b.WakeAgentMailbox("agent-1") // the place's release
	wantSavedOrder(t, b, conv, "second")
}

// "Send now" on the later message still puts it first.
func TestLedgerAdmission_SendNowStillJumpsTheChatsOwnQueue(t *testing.T) {
	b, _, conv, ledger, _ := fullCrewBridge(t)
	second := queueSend(t, b, "user-1", queueChat, "second")
	awaitMailboxAsleep(t, b, ledger, 3)
	ledger.open.Store(true)
	if started, err := b.SendQueuedNow(context.Background(), queueChat, second.ItemID, "user-1"); err != nil || !started {
		t.Fatalf("send now: started %v, %v", started, err)
	}
	wantSavedOrder(t, b, conv, "second", "first")
}

// openThenFullLedger answers open to the first probe and "server full" after.
type openThenFullLedger struct{ calls atomic.Int32 }

func (l *openThenFullLedger) HostChatAdmission(context.Context, string, string, []string) (work.ChatAdmission, error) {
	return work.ChatAdmission{Open: l.calls.Add(1) == 1}, nil
}

// The ledger gave the place away after the probe: CreateRun is refused, and
// a fresh probe that finds the server full names server_capacity in the
// kept message, its note and the error event.
func TestHandleChatMessage_ServerFullAfterSaveKeepsNotRunAsServerCapacity(t *testing.T) {
	info := baseInfo()
	// A human turn: admitted through the ledger (usesHostChatAdmission).
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "sess-full", WorkspaceID: info.WorkspaceID, AgentID: info.AgentID, MemberID: "m-user-1", MemberRevision: 1, ChatRevision: 1, ChatGeneration: "g"}
	resolver := &capResolver{info: info, createRunErr: fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec must not be reached")}
	b := testBridgeWithContainer(t, resolver, ctr)
	ledger := &openThenFullLedger{}
	b.SetChatLedger(ledger)
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-full", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	var notRun *ws.MessageNotRun
	if !errors.As(err, &notRun) || notRun.Code != ws.ServerCapacityCode || !errors.Is(err, ws.ErrServerCapacity) || !errors.Is(err, ErrChatCapacityUnavailable) {
		t.Fatalf("server full after save: %v, want a kept server_capacity refusal", err)
	}
	if ledger.calls.Load() != 2 {
		t.Fatalf("%d ledger probes, want the admission probe and one after the refusal", ledger.calls.Load())
	}
	var meta map[string]any
	for _, e := range events {
		if e.Type == "error" {
			meta, _ = e.Metadata.(map[string]any)
		}
	}
	if meta["code"] != ws.ServerCapacityCode || meta["not_run_reason"] != ws.ServerCapacityCode || meta["status"] != "not_run" {
		t.Fatalf("error event metadata = %#v, want the server_capacity code and the kept message", meta)
	}
}

// A turn that won its agent ends its mailbox wait (ClearAgentWait) before it
// takes the ledger place. A prune in that window must keep the chat's
// starting wait, or background work takes the place and BeginHostChat
// refuses the turn.
func TestLedgerAdmission_PruneKeepsWaitOfChatWhoseTurnIsStarting(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	ledger.open.Store(true)
	if !b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("open ledger refused")
	}
	// The turn holds the chat's run slot; the queue no longer lists the chat
	// as waiting for the agent (nothing queued for it).
	if !b.tryMarkRunStart(queueChat) {
		t.Fatal("chat slot taken")
	}
	if waits, err := store.WaitsForAgent(ctx, queueChat, "agent-1"); err != nil || waits {
		t.Fatalf("WaitsForAgent = %v %v, want false", waits, err)
	}
	b.pruneLedgerWaits(ctx)
	if _, forAgent := b.ChatsStarting("agent-1"); !forAgent {
		t.Fatal("prune dropped the starting wait of a chat whose turn is in flight")
	}
	b.markRunEnd(queueChat)
	b.pruneLedgerWaits(ctx)
	if agents, forAgent := b.ChatsWaiting("agent-1"); agents != 0 || forAgent {
		t.Fatalf("ChatsWaiting after the turn ended = %d %v, want none", agents, forAgent)
	}
}

// A wait noted again after prune read the queue is not dropped by that
// prune's stale answer.
func TestLedgerAdmission_PruneKeepsWaitRecreatedAfterItsRead(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.SetChatLedger(&fakeLedger{})
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	snap := b.ledgerWaitSnapshot()
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	b.forgetLedgerWaits(snap)
	if _, forAgent := b.ChatsWaiting("agent-1"); !forAgent {
		t.Fatal("a stale prune dropped a wait noted after its read")
	}
}

// sessionBusyLedger answers that the chat's previous turn still holds its
// session (finishing, or awaiting reconciliation).
type sessionBusyLedger struct{}

func (sessionBusyLedger) HostChatAdmission(context.Context, string, string, []string) (work.ChatAdmission, error) {
	return work.ChatAdmission{SessionBusy: true}, nil
}

// A chat whose previous turn still holds its session is not a busy agent:
// an opted-in send is not queued silently, and the refusal names the
// session (as BeginHostChat's did before the pre-save probe), not
// agent_busy. The chat is not noted as waiting for a ledger place.
func TestLedgerAdmission_SessionBusyIsRefusedAsSessionNotQueued(t *testing.T) {
	info := baseInfo()
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "sess-rec", WorkspaceID: info.WorkspaceID, AgentID: info.AgentID, MemberID: "m-user-1", MemberRevision: 1, ChatRevision: 1, ChatGeneration: "g"}
	resolver := &capResolver{info: info, createRunErr: fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec must not be reached")}
	b := testBridgeWithContainer(t, resolver, ctr)
	b.SetChatLedger(sessionBusyLedger{})
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-rec", "hi", func(e ws.ChatEvent) { events = append(events, e) }, ledgerQueueOptIn)
	var queued *ws.MessageQueued
	if errors.As(err, &queued) {
		t.Fatal("a send to a chat whose session is recovering was queued silently")
	}
	var notRun *ws.MessageNotRun
	if !errors.As(err, &notRun) || notRun.Code != notRunSessionBusyCode || !errors.Is(err, ErrChatSessionBusy) {
		t.Fatalf("session busy: %v, want a kept %s refusal", err, notRunSessionBusyCode)
	}
	if errors.Is(err, ws.ErrAgentBusy) || errors.Is(err, ErrChatCapacityUnavailable) {
		t.Fatalf("session busy refusal %v must not read as a busy agent or a capacity wait", err)
	}
	var errEvent ws.ChatEvent
	for _, e := range events {
		if e.Type == "error" {
			errEvent = e
		}
	}
	meta, _ := errEvent.Metadata.(map[string]any)
	if errEvent.Content != chatSessionBusyNotice || meta["code"] != ChatCapacityUnavailableCode || meta["status"] != "not_run" {
		t.Fatalf("error event = %q %#v, want the session notice", errEvent.Content, meta)
	}
	if agents, forAgent := b.ChatsWaiting(info.AgentID); agents != 0 || forAgent {
		t.Fatalf("ChatsWaiting = %d %v: a session wait must not hold ledger places", agents, forAgent)
	}
}

// A queued item whose session is still busy waits in the mailbox: the
// ledger wakes it when the holding attempt ends or is reconciled.
func TestLedgerAdmission_SessionBusyQueuedItemWaits(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	b.SetChatLedger(sessionBusyLedger{})
	if v := b.ledgerAdmission(context.Background(), "agent-1", queueChat, true); v != ledgerSessionBusy {
		t.Fatalf("verdict = %v, want ledgerSessionBusy", v)
	}
	if b.ledgerAdmitsChat(context.Background(), "agent-1", queueChat) {
		t.Fatal("the mailbox probe admitted a chat whose session is busy")
	}
}

// Aging lets one aged background item ahead of a waiting chat, not the whole
// backlog: the chat's next probe admits it and marks it starting.
func TestLedgerAdmission_AgedWorkPassesAWaitingChatOnce(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	ledger.aged.Store(true)
	b.SetChatLedger(ledger)
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("the first probe admitted ahead of aged work")
	}
	if _, forAgent := b.ChatsStarting("agent-1"); forAgent {
		t.Fatal("a chat that let aged work ahead counts as starting")
	}
	if !b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("the chat yielded to aged work a second time in the same wait")
	}
	if _, forAgent := b.ChatsStarting("agent-1"); !forAgent {
		t.Fatal("the admitted chat is not starting, so the next aged item would take its place")
	}
	// A new wait (after the turn) lets one aged item ahead again.
	b.ledgerTurnStarted("agent-1", queueChat)
	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("a new wait did not let aged work ahead once")
	}
}

// A direct send that cannot wait in the mailbox is not refused for aged
// background work (it would be told server_capacity and retry against the
// same backlog).
func TestLedgerAdmission_AgedWorkDoesNotRefuseASendThatCannotWait(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	ledger.aged.Store(true)
	b.SetChatLedger(ledger)
	if v := b.ledgerAdmission(context.Background(), "agent-1", queueChat, false); v != ledgerOpen {
		t.Fatalf("verdict = %v, want ledgerOpen for a send that cannot wait", v)
	}
}

type fullCrewLedger struct{}

func (fullCrewLedger) HostChatAdmission(context.Context, string, string, []string) (work.ChatAdmission, error) {
	return work.ChatAdmission{CrewFull: true}, nil
}

// A full crew used to be reported as a full server, so nobody knew that more
// memory for the crew, or waiting for a colleague of the agent, would help.
func TestLedgerAdmission_AFullCrewIsNamed(t *testing.T) {
	b, store, _, _, conv := queueBridge(t, queueChatInfo())
	b.SetChatLedger(fullCrewLedger{})
	ctx := context.Background()
	err := b.HandleChatMessage(ctx, "user-1", queueChat, "crew is full", func(ws.ChatEvent) {})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != ws.ServerCapacityCode || !errors.Is(err, ws.ErrCrewCapacity) || !errors.Is(err, ws.ErrServerCapacity) || !errors.Is(err, ws.ErrAgentBusy) {
		t.Fatalf("send to a full crew: %v", err)
	}
	if note := notRunNote(t, conv, queueChat); note != notRunCrewCapacityReason {
		t.Errorf("not-run note = %q", note)
	}
	err = b.HandleChatMessage(ctx, "user-1", queueChat, "please wait", func(ws.ChatEvent) {}, ledgerQueueOptIn)
	var queued *ws.MessageQueued
	if items, _ := store.List(ctx, queueChat); !errors.As(err, &queued) || len(items) != 1 {
		t.Fatalf("opted-in send: %v, %d queued", err, len(items))
	}
	if state, err := b.ChatQueue(ctx, queueChat); err != nil || state.HeldReason != heldCrewCapacity {
		t.Errorf("queue held_reason = %q, %v", state.HeldReason, err)
	}
	b.SetChatLedger(&fakeLedger{})
	b.ledgerAdmitsChat(ctx, "agent-1", queueChat)
	if state, _ := b.ChatQueue(ctx, queueChat); state.HeldReason != ws.ServerCapacityCode {
		t.Errorf("full server: held_reason = %q", state.HeldReason)
	}
}
