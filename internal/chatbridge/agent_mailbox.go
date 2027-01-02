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
// The mailbox is the single owner of starts after a release (F6). A chat
// whose turn ended successfully hands the rest of its queue to the mailbox
// before it releases the agent (settleQueueBeforeRelease), and every later
// drain of a chat whose agent is known goes through it too (drainQueueFor),
// so across the agent's chats messages start in the order they were
// accepted, and no chat's own queue races an older waiting chat.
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
	// picked: queued items the waker is starting right now. They are the
	// mailbox's own choice, so the order check that turns away every
	// other start of a queued item (olderChatWaits) lets them through.
	picked map[string]bool
}

func (m *agentMailbox) pick(itemID string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !on {
		delete(m.picked, itemID)
		return
	}
	if m.picked == nil {
		m.picked = map[string]bool{}
	}
	m.picked[itemID] = true
}

func (m *agentMailbox) isPicked(itemID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.picked[itemID]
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
	b.pokePlaceWaits() // the agent is free, maybe with a place
	if b.queue == nil || agentID == "" || !b.mailbox.begin(agentID) {
		return
	}
	// later: chats whose item went back to queued for a delayed retry of
	// its own; this turn of the waker passes them over instead of claiming
	// the same item again at once, and their retry wakes the mailbox.
	var later map[string]bool
	for {
		started := false
		// A release reserved for waiting Acquire callers (an assignment
		// between two chats) is not the mailbox's: their End wakes it.
		if b.agentRunLock.FreeForMailbox(agentID) {
			if item, ok := b.claimMailboxItem(agentID, later); ok {
				// An item that went back to waiting does not count as
				// started: the agent's next release wakes the mailbox.
				b.mailbox.pick(item.ID, true)
				waitsFor, retryLater := b.runClaimedItem(item)
				b.mailbox.pick(item.ID, false)
				if retryLater {
					if later == nil {
						later = map[string]bool{}
					}
					later[item.ChatID] = true
				}
				started = waitsFor == ""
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
// that can start now, passing over the chats in skip.
func (b *Bridge) claimMailboxItem(agentID string, skip map[string]bool) (chatqueue.Item, bool) {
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
		if skip[chatID] {
			continue
		}
		// A chat whose run slot is held while its agent is free is between
		// two steps of its own turn: one that just released the agent and
		// settled its queue here, or one about to take the agent. Passing
		// it over would let a younger chat overtake its older message, so
		// the wake stops; the turn wakes the mailbox again once it frees
		// the slot (HandleChatMessage), a claim of the chat's queue that
		// claimed nothing drains the chat, which wakes the mailbox.
		if b.runInFlightOrDrainOwed(chatID) {
			break
		}
		// A chat the work ledger cannot admit now (a webhook, schedule or
		// other ledger run holds the agent or the server's places) is not
		// claimed: the ledger wakes the mailbox when that attempt ends.
		if !b.ledgerAdmitsChat(ctx, agentID, chatID) {
			continue
		}
		// The slot is checked again with the claim (claimWhileIdle): a
		// turn that took it since does not let an item start behind it.
		item, ok, busy, err := b.claimWhileIdle(ctx, chatID)
		if busy {
			break
		}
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

// olderChatWaits reports whether a queued item of chatID that the mailbox
// did not pick must leave the agent to an older waiting chat. Any other
// start of a queued item (a drain of the chat's own queue, Send now, a
// retry) would otherwise overtake chats that have waited longer for the
// agent. A failed check lets the item go on: order is a promise of the
// mailbox, not a reason to strand a message.
func (b *Bridge) olderChatWaits(ctx context.Context, agentID, chatID, itemID string) bool {
	if b.queue == nil || itemID == "" || b.mailbox.isPicked(itemID) {
		return false
	}
	older, err := b.queue.OlderChatWaits(ctx, agentID, chatID)
	if err != nil {
		b.logger.Warn("cannot check the agent's mailbox order", "chat_id", chatID, "agent_id", agentID, "error", err)
		return false
	}
	return older
}

// ownQueueWaits reports whether chatID already has a message that waits in
// agentID's mailbox and can start, or that was claimed and is about to. The
// caller holds the chat's run slot, so no claim runs meanwhile. A failed check lets the send go on, like
// olderChatWaits.
func (b *Bridge) ownQueueWaits(ctx context.Context, agentID, chatID string) bool {
	if b.queue == nil {
		return false
	}
	if b.claimedItemWaits(chatID) {
		return true
	}
	waits, err := b.queue.ChatWaitsForAgent(ctx, agentID, chatID)
	if err != nil {
		b.logger.Warn("cannot check the chat's own queue", "chat_id", chatID, "agent_id", agentID, "error", err)
		return false
	}
	return waits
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
