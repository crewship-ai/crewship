package chatbridge

import (
	"context"
	"sync"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// Serial mailbox (study STUDY-AGENT-FORK-PARALLELISM §6.2, phase 1, T-F01).
//
// An agent runs one live exec at a time (AgentRunLock). A person who writes
// in another chat of that agent meanwhile does not get a second slot: the
// send is accepted into that chat's durable queue (B4, chatqueue) and the
// queue rows are marked as waiting for the agent (agent_id). Each time the
// agent becomes free, exactly one waiting item starts: the head of the chat
// whose oldest waiting item was queued first. One chat starts one item at a
// time (chatqueue.ClaimNext refuses while the chat has a starting item), so
// each chat keeps the order it was written in.
//
// The mark is durable. After a restart the marked items stay queued, and
// the sweeper's mailbox wake starts them once their agent is free.

// mailboxCandidates bounds how many waiting chats one wake looks at to find
// one that can start.
const mailboxCandidates = 8

// agentMailbox serialises the hand-off of a free agent to its waiting chats
// within this process: one waker per agent at a time, and a wake that
// arrives meanwhile makes that waker look again instead of being lost.
type agentMailbox struct {
	mu     sync.Mutex
	waking map[string]bool
	again  map[string]bool
	// pending: agents with chats marked as waiting, as far as this process
	// knows. A hint for AgentRunLock's hand-off only (SetMailboxWaiting);
	// the durable marks stay the truth.
	pending map[string]bool
}

// setPending records whether chats wait for agentID.
func (m *agentMailbox) setPending(agentID string, waiting bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !waiting {
		delete(m.pending, agentID)
		return
	}
	if m.pending == nil {
		m.pending = map[string]bool{}
	}
	m.pending[agentID] = true
}

// isPending reports the hint for agentID.
func (m *agentMailbox) isPending(agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending[agentID]
}

// begin makes the caller agentID's waker; false when another waker runs, in
// which case that waker looks again before it stops.
func (m *agentMailbox) begin(agentID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.waking == nil {
		m.waking, m.again = map[string]bool{}, map[string]bool{}
	}
	if m.waking[agentID] {
		m.again[agentID] = true
		return false
	}
	m.waking[agentID] = true
	return true
}

// next reports whether the waker should look again: it started an item (the
// agent may be free again by now), or a wake arrived meanwhile. Otherwise it
// ends the waker's turn, atomically with begin's check, so no wake is lost.
func (m *agentMailbox) next(agentID string, started bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if started || m.again[agentID] {
		delete(m.again, agentID)
		return true
	}
	delete(m.waking, agentID)
	return false
}

// waitInMailbox marks chatID's queue as waiting for agentID.
func (b *Bridge) waitInMailbox(agentID, chatID string) {
	if b.queue == nil || agentID == "" || chatID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	if err := b.queue.MarkAgentWait(ctx, chatID, agentID); err != nil {
		b.logger.Warn("cannot mark a chat as waiting for its agent", "chat_id", chatID, "agent_id", agentID, "error", err)
		return
	}
	b.mailbox.setPending(agentID, true)
}

// WakeAgentMailbox tells the mailbox that agentID may have become free. Any
// component may call it from any goroutine: it never blocks, and a wake
// while the agent is still busy, or while another wake is handing it over,
// costs nothing and loses nothing.
func (b *Bridge) WakeAgentMailbox(agentID string) {
	if b.queue == nil || agentID == "" {
		return
	}
	go b.wakeAgentMailbox(agentID)
}

// wakeAgentMailbox hands a free agent to its waiting chats, one item at a
// time, oldest first, until the agent is busy or nothing waits. It runs the
// started item on the calling goroutine (AgentRunLock calls it on its own).
func (b *Bridge) wakeAgentMailbox(agentID string) {
	if b.queue == nil || agentID == "" || !b.mailbox.begin(agentID) {
		return
	}
	for {
		started := false
		if !b.agentRunLock.InFlight(agentID) {
			if item, ok := b.claimMailboxItem(agentID); ok {
				// An item that went back to waiting does not count as
				// started: the agent's next release wakes the mailbox.
				started = b.runClaimedItem(item) == ""
			}
		}
		if !b.mailbox.next(agentID, started) {
			// A release reserved for the mailbox that it did not use goes
			// back to the agent's Acquire callers.
			b.agentRunLock.Unreserve(agentID)
			return
		}
	}
}

// claimMailboxItem claims the next item of the agent's oldest waiting chat
// that can start now.
func (b *Bridge) claimMailboxItem(agentID string) (chatqueue.Item, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
	defer cancel()
	chats, err := b.queue.MailboxChats(ctx, agentID, mailboxCandidates)
	if err != nil {
		b.logger.Warn("cannot list the agent's waiting chats", "agent_id", agentID, "error", err)
		return chatqueue.Item{}, false
	}
	if len(chats) == 0 {
		b.mailbox.setPending(agentID, false)
	}
	for _, chatID := range chats {
		// A chat the work ledger cannot admit now (a webhook, schedule or
		// other ledger run holds the agent or the server's places) is not
		// claimed: the ledger wakes the mailbox when that attempt ends.
		if b.runInFlight(chatID) || !b.ledgerAdmitsChat(ctx, agentID, chatID) {
			continue
		}
		item, ok, err := b.queue.ClaimNext(ctx, chatID)
		if err != nil {
			b.logger.Warn("cannot claim a waiting chat message", "chat_id", chatID, "error", err)
			continue
		}
		if ok {
			return item, true
		}
	}
	return chatqueue.Item{}, false
}

// wakeWaitingMailboxes wakes every agent some queued item waits for: after a
// restart, and on each sweep as a backstop for a wake that never came. It
// also drops ledger waits of chats that left the mailbox, so a stale wait
// does not keep background work yielding.
func (b *Bridge) wakeWaitingMailboxes(ctx context.Context) {
	if b.queue == nil {
		return
	}
	b.pruneLedgerWaits(ctx)
	agents, err := b.queue.MailboxAgents(ctx)
	if err != nil {
		b.logger.Warn("cannot list agents with waiting chats", "error", err)
		return
	}
	for _, agentID := range agents {
		b.mailbox.setPending(agentID, true)
		if !b.agentRunLock.InFlight(agentID) {
			b.WakeAgentMailbox(agentID)
		}
	}
}
