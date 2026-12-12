package chatbridge

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

type agingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *agingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *agingClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// agingStore is a real work store whose claims consult b as their
// work.ChatDemand, the way cmd_start wires the server, with one webhook item
// of agent-1 waiting behind the chats.
func agingStore(t *testing.T, b *Bridge) (*work.Store, *agingClock) {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	clock := &agingClock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	s := work.NewStore(db).WithClock(clock.now)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcceptTx(context.Background(), tx, work.AcceptRequest{
		WorkspaceID: "ws-1", Source: work.SourceWebhook, Class: work.ClassBackground, AgentID: "agent-1",
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("accept webhook work: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	work.SetChatDemand(b)
	t.Cleanup(func() { work.SetChatDemand(nil) })
	return s, clock
}

func claimWebhook(s *work.Store) error {
	_, err := s.Claim(context.Background(), work.ClaimOptions{LeaseOwner: "test", Limits: work.SerialAgentLimits()})
	return err
}

// A steady stream of chats keeps agent-1's mailbox non-empty. Before the
// webhook item ages, its claim yields to the waiting chat; once it is older
// than work.AgingThreshold the probe answers AgedWork, the chat waits in the
// mailbox, and the claim no longer yields to it.
func TestLedgerAdmission_AgedBackgroundRunsDespiteWaitingChat(t *testing.T) {
	b, store, _, ctr, conv := queueBridge(t, queueChatInfo())
	ledger := &fakeLedger{}
	ledger.agentBusy.Store(true) // agent-1 runs the previous chat turn
	b.SetChatLedger(ledger)
	s, clock := agingStore(t, b)
	ctx := context.Background()

	var queued *ws.MessageQueued
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "next in the stream", func(ws.ChatEvent) {}, ledgerQueueOptIn); !errors.As(err, &queued) {
		t.Fatalf("send while agent-1 is busy: %v, want queued", err)
	}
	// The send probes once and schedules an asynchronous enqueue wake.
	// Finish that wake while the agent is busy. Two wakes seeing AgedWork
	// would deliberately give the second turn back to the waiting chat.
	waitForProbe := func(after int32) {
		t.Helper()
		waitFor(t, "the mailbox to finish its ledger probe", func() bool {
			b.mailbox.mu.Lock()
			defer b.mailbox.mu.Unlock()
			return ledger.calls.Load() > after && !b.mailbox.waking["agent-1"]
		})
	}
	waitForProbe(1)
	if err := claimWebhook(s); !errors.Is(err, work.ErrNoWork) {
		t.Fatalf("young webhook claim while a chat waits for agent-1: %v, want ErrNoWork (chat first)", err)
	}

	// The item has now waited past the aging bound, and the ledger answers
	// the mailbox's probe with AgedWork: the chat keeps waiting.
	clock.advance(work.AgingThreshold + time.Second)
	ledger.aged.Store(true)
	before := ledger.calls.Load()
	b.LedgerWaker().WakeAgentMailbox("agent-1")
	waitForProbe(before)
	if waits, err := store.WaitsForAgent(ctx, queueChat, "agent-1"); err != nil || !waits {
		t.Fatalf("chat waits for agent-1 = %v (%v), want it still waiting behind the aged work", waits, err)
	}
	if ctr.starts.Load() != 0 || chatUserTurns(conv, queueChat, "") != 0 {
		t.Fatal("the chat started although the probe left the slot to aged work")
	}
	if err := claimWebhook(s); err != nil {
		t.Fatalf("aged webhook claim with a chat waiting: %v, want it claimed", err)
	}
}

// A waiting chat whose probe answered open is starting: even aged work
// yields to it until its turn holds the ledger place, so the place cannot go
// between the probe and BeginHostChat (F3).
func TestLedgerAdmission_AgedBackgroundYieldsToStartingChat(t *testing.T) {
	b, _, _, _, _ := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	ledger := &fakeLedger{}
	b.SetChatLedger(ledger)
	s, clock := agingStore(t, b)
	clock.advance(work.AgingThreshold + time.Second)

	if b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("closed ledger admitted")
	}
	if _, forAgent := b.ChatsStarting("agent-1"); forAgent {
		t.Fatal("a refused chat counts as starting")
	}
	ledger.open.Store(true)
	if !b.ledgerAdmitsChat(ctx, "agent-1", queueChat) {
		t.Fatal("open ledger refused")
	}
	if _, forAgent := b.ChatsStarting("agent-1"); !forAgent {
		t.Fatal("the open probe did not mark the waiting chat as starting")
	}
	if err := claimWebhook(s); !errors.Is(err, work.ErrNoWork) {
		t.Fatalf("aged claim while the chat starts: %v, want ErrNoWork", err)
	}
	b.ledgerTurnStarted("agent-1", queueChat)
	if err := claimWebhook(s); err != nil {
		t.Fatalf("aged claim after the turn took its place: %v", err)
	}
}
