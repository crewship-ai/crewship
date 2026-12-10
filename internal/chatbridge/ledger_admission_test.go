package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// fakeLedger stands in for the work store's admission check: closed while a
// webhook or scheduled run holds the agent's ledger slot.
type fakeLedger struct {
	open  atomic.Bool
	calls atomic.Int32
}

func (l *fakeLedger) HostChatAdmission(context.Context, string, string) (work.ChatAdmission, error) {
	l.calls.Add(1)
	return work.ChatAdmission{Open: l.open.Load()}, nil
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
	if agents, _ := b.ChatsWaiting("agent-1"); agents != 0 {
		t.Fatalf("a started chat still holds background back (%d agents)", agents)
	}
}

// A queued message woken while the ledger still holds the agent goes back
// to queued: the chat's queue is not paused and nothing is saved.
func TestLedgerAdmission_QueuedItemHittingCapacityStaysQueuedWithoutPause(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	ctx := context.Background()
	for _, text := range []string{"first", "second"} {
		var queued *ws.MessageQueued
		if err := b.HandleChatMessage(ctx, "user-1", queueChat, text, func(ws.ChatEvent) {}, ledgerQueueOptIn); !errors.As(err, &queued) {
			t.Fatalf("%s: %v, want queued", text, err)
		}
	}
	// An unrelated release of the run lock wakes the mailbox while the
	// ledger slot is still held.
	before := ledger.calls.Load()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("lock")
	}
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the woken item to meet the ledger and go back", func() bool {
		if ledger.calls.Load() < before+2 {
			return false
		}
		items, _ := store.List(ctx, queueChat)
		for _, it := range items {
			if it.State != chatqueue.StateQueued {
				return false
			}
		}
		return len(items) == 2
	})
	items, _ := store.List(ctx, queueChat)
	for _, it := range items {
		if it.State == chatqueue.StatePaused {
			t.Fatalf("ledger capacity paused the chat queue: %+v", items)
		}
	}
	if chatUserTurns(conv, queueChat, "") != 0 || ctr.starts.Load() != 0 {
		t.Fatal("a message was saved or run while the ledger held the agent")
	}
	if waits, err := store.WaitsForAgent(ctx, queueChat, "agent-1"); err != nil || !waits {
		t.Fatalf("chat left the mailbox (%v, %v): nothing would wake it", waits, err)
	}

	ledger.open.Store(true)
	b.LedgerWaker().WakeAgentMailbox("agent-1")
	waitFor(t, "the first message to run", func() bool { return chatUserTurns(conv, queueChat, "first") == 1 })
}

// The wake of one agent's ledger slot also wakes other agents whose chats
// wait for capacity (the freed place may be the server's or the crew's), but
// never an agent still holding its run lock.
func TestLedgerAdmission_WakerSkipsAgentsHoldingTheirLock(t *testing.T) {
	b, store, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	if b.ledgerAdmitsChat(ctx, "agent-2", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	item, err := store.Enqueue(ctx, queueChat, "user-1", "waiting", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.waitInMailbox("agent-2", queueChat)
	if agents, forAgent := b.ChatsWaiting("agent-9"); agents != 1 || forAgent {
		t.Fatalf("ChatsWaiting(agent-9) = %d %v, want 1 other agent waiting", agents, forAgent)
	}
	if err := store.Delete(ctx, queueChat, item.ID); err != nil {
		t.Fatal(err)
	}
	if agents, _ := b.ChatsWaiting("agent-9"); agents != 0 {
		t.Fatalf("a chat that left the mailbox still counts (%d)", agents)
	}
	b.AgentRunLock().TryStart("agent-1")
	defer b.AgentRunLock().End("agent-1")
	b.LedgerWaker().WakeAgentMailbox("agent-1") // must not drain while held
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
