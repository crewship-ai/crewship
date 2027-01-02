package chatbridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// onePlaceLedger is a crew with room for one agent and no run in the ledger:
// only a turn that is still starting can fill it.
type onePlaceLedger struct{}

func (onePlaceLedger) HostChatAdmission(_ context.Context, agentID, _ string, starting []string) (work.ChatAdmission, error) {
	for _, other := range starting {
		if other != agentID {
			return work.ChatAdmission{CrewFull: true}, nil
		}
	}
	return work.ChatAdmission{Open: true}, nil
}

// Two people write to two agents of a crew with one place while its container
// starts. Both used to be told there was a place, and the one whose run was
// recorded second was saved and refused. Now it waits, and it starts by itself
// even when the first turn ends without ever having had a run.
func TestLedgerPlace_ASecondAgentWaitsWhileTheFirstIsStarting(t *testing.T) {
	for name, end := range map[string]func(c *blockingContainer, stop context.CancelFunc){
		"the container fails":  func(c *blockingContainer, _ context.CancelFunc) { close(c.proceed) },
		"the first is stopped": func(_ *blockingContainer, stop context.CancelFunc) { stop() },
	} {
		t.Run(name, func(t *testing.T) {
			c := &blockingContainer{entered: make(chan struct{}), proceed: make(chan struct{}), err: errors.New("no container")}
			b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
			b.SetChatLedger(onePlaceLedger{})
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			first := make(chan error, 1)
			go func() {
				first <- b.HandleChatMessage(ctx, "user-1", "chat-m1", "A1", func(ws.ChatEvent) {}, ledgerQueueOptIn)
			}()
			select {
			case <-c.entered:
			case <-time.After(independentAgentWait):
				t.Fatal("the first turn never reached the container")
			}
			if agents, forAgent := b.ChatsStarting("agent-1"); agents != 1 || !forAgent {
				t.Errorf("ChatsStarting = %d %v, want background work to leave the promised place", agents, forAgent)
			}
			if got := b.StartingAgents(); len(got) != 1 || got[0] != "agent-1" {
				t.Errorf("StartingAgents = %v, want agent-1", got)
			}

			second := make(chan error, 1)
			go func() {
				second <- b.HandleChatMessage(context.Background(), "user-1", "chat-b", "B1", func(ws.ChatEvent) {}, ledgerQueueOptIn)
			}()
			var err error
			select {
			case err = <-second:
			case <-time.After(independentAgentWait):
				end(c, stop)
				t.Fatal("the second agent is starting too although the crew has one place")
			}
			var queued *ws.MessageQueued
			if !errors.As(err, &queued) {
				t.Fatalf("send while the last place is being taken: %v, want it queued", err)
			}
			if n := chatUserTurns(conv, "chat-b", ""); n != 0 {
				t.Fatalf("%d messages saved although the send waits", n)
			}
			if state, err := b.ChatQueue(t.Context(), "chat-b"); err != nil || len(state.Items) != 1 || state.Items[0].State != chatqueue.StateQueued || state.HeldReason != heldCrewCapacity {
				t.Fatalf("queue = %+v, %v; want one message waiting for the crew", state, err)
			}

			end(c, stop)
			waitForWithin(t, independentAgentWait, "the waiting message to start by itself", func() bool {
				return chatUserTurns(conv, "chat-b", "B1") == 1
			})
			if err := <-first; err == nil {
				t.Error("the first turn reported success")
			}
			if name != "the container fails" {
				close(c.proceed)
			}
			waitForWithin(t, independentAgentWait, "both agents to be free", func() bool {
				return settled(b, "chat-m1", "chat-b") && !b.AgentRunLock().InFlight("agent-2")
			})
			if items, err := q.List(t.Context(), "chat-b"); err != nil || len(items) != 0 {
				t.Errorf("left in the queue: %+v, %v", items, err)
			}
			if agents, _ := b.ChatsStarting("agent-9"); agents != 0 {
				t.Errorf("%d places still promised after both turns ended", agents)
			}
		})
	}
}

// From the moment the run is recorded the ledger itself counts it.
func TestLedgerPlace_ARecordedRunGivesThePromiseBack(t *testing.T) {
	c := &gatedPair{recordingContainer: successContainer(), entered: make(chan struct{}), release: make(chan struct{})}
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	c.conv = conv
	b.SetChatLedger(onePlaceLedger{})
	done := make(chan error, 1)
	go func() {
		done <- b.HandleChatMessage(context.Background(), "user-1", "chat-m1", "A1", func(ws.ChatEvent) {}, ledgerQueueOptIn)
	}()
	select {
	case <-c.entered:
	case <-time.After(independentAgentWait):
		t.Fatal("the agent never started")
	}
	if agents, forAgent := b.ChatsStarting("agent-1"); agents != 0 || forAgent {
		t.Errorf("ChatsStarting = %d %v while the run is recorded, want the place counted once", agents, forAgent)
	}
	close(c.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
