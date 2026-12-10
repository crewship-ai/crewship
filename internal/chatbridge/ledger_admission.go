package chatbridge

import (
	"context"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/work"
)

// Ledger admission of chat turns (audit risk 2).
//
// AgentRunLock is not the only thing that keeps an agent busy. A webhook,
// schedule, craft or mooring run holds the agent's slot in the work ledger
// without taking the lock, and BeginHostChat then refuses the chat turn with
// 429 chat_capacity_unavailable. A send that only learnt that at CreateRun
// had already saved the person's message, so it stayed in the transcript
// with no reply and, for a queued message, paused the whole chat queue.
//
// The bridge therefore asks the ledger before it saves the turn. A turn the
// ledger cannot take now is handled exactly like an agent busy elsewhere:
// it waits in the chat's queue and the agent's mailbox, and the ledger wakes
// the mailbox when the holding attempt ends (work.AgentWaker). While a chat
// waits for capacity, background claims yield to it (work.ChatDemand), so a
// server with max_concurrent_runs=1, whose chat reserve is 0, cannot starve
// chat with a stream of webhooks.

// ChatLedger answers whether a chat turn would be admitted now. The work
// store implements it; nil (tests, no database) admits every turn and leaves
// BeginHostChat as the only check.
type ChatLedger interface {
	HostChatAdmission(ctx context.Context, agentID, chatID string) (work.ChatAdmission, error)
}

// ledgerProbeTimeout bounds the read-only admission check.
const ledgerProbeTimeout = 5 * time.Second

// ledgerGate tracks chats that wait for ledger capacity, by agent.
type ledgerGate struct {
	mu      sync.Mutex
	ledger  ChatLedger
	waiting map[string]map[string]struct{}
}

// SetChatLedger wires the ledger admission check (call at startup).
func (b *Bridge) SetChatLedger(l ChatLedger) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	b.ledger.ledger = l
}

// ledgerAdmitsChat reports whether the ledger would admit a turn of chatID
// for agentID now. A chat refused for capacity is noted as waiting, so
// background work yields to it. An unreadable ledger admits: BeginHostChat
// still decides, and its refusal is handled after the save.
func (b *Bridge) ledgerAdmitsChat(ctx context.Context, agentID, chatID string) bool {
	b.ledger.mu.Lock()
	l := b.ledger.ledger
	b.ledger.mu.Unlock()
	if l == nil || agentID == "" {
		return true
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerProbeTimeout)
	defer cancel()
	got, err := l.HostChatAdmission(probeCtx, agentID, chatID)
	if err != nil {
		b.logger.Warn("chat ledger admission check failed; trying the start", "agent_id", agentID, "chat_id", chatID, "error", err)
		return true
	}
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	if got.Open {
		b.forgetLedgerWaitLocked(agentID, chatID)
		return true
	}
	if !got.SessionBusy {
		if b.ledger.waiting == nil {
			b.ledger.waiting = map[string]map[string]struct{}{}
		}
		if b.ledger.waiting[agentID] == nil {
			b.ledger.waiting[agentID] = map[string]struct{}{}
		}
		b.ledger.waiting[agentID][chatID] = struct{}{}
	}
	return false
}

// ledgerTurnStarted forgets chatID's capacity wait once its turn holds a
// ledger attempt.
func (b *Bridge) ledgerTurnStarted(agentID, chatID string) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	b.forgetLedgerWaitLocked(agentID, chatID)
}

func (b *Bridge) forgetLedgerWaitLocked(agentID, chatID string) {
	chats := b.ledger.waiting[agentID]
	if chats == nil {
		return
	}
	delete(chats, chatID)
	if len(chats) == 0 {
		delete(b.ledger.waiting, agentID)
	}
}

// ledgerWaitingAgents returns the agents with a chat waiting for ledger
// capacity. A chat no longer waiting in its agent's mailbox (its queue
// drained, the message was deleted, or it was refused) stops counting. The
// mailbox is durable (chatqueue agent_id), so the check reads the queue
// outside the gate's lock; an unreadable queue keeps the chat counted.
func (b *Bridge) ledgerWaitingAgents() []string {
	type pair struct{ agentID, chatID string }
	b.ledger.mu.Lock()
	var pairs []pair
	for agentID, chats := range b.ledger.waiting {
		for chatID := range chats {
			pairs = append(pairs, pair{agentID, chatID})
		}
	}
	b.ledger.mu.Unlock()
	if len(pairs) == 0 {
		return nil
	}
	var gone []pair
	if b.queue == nil {
		gone = pairs
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), ledgerProbeTimeout)
		defer cancel()
		for _, p := range pairs {
			if waits, err := b.queue.WaitsForAgent(ctx, p.chatID, p.agentID); err == nil && !waits {
				gone = append(gone, p)
			}
		}
	}
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	for _, p := range gone {
		b.forgetLedgerWaitLocked(p.agentID, p.chatID)
	}
	agents := make([]string, 0, len(b.ledger.waiting))
	for agentID := range b.ledger.waiting {
		agents = append(agents, agentID)
	}
	return agents
}

// ChatsWaiting implements work.ChatDemand.
func (b *Bridge) ChatsWaiting(agentID string) (agents int, forAgent bool) {
	for _, a := range b.ledgerWaitingAgents() {
		agents++
		if a == agentID {
			forAgent = true
		}
	}
	return agents, forAgent
}

// LedgerWaker is the work.AgentWaker the server installs: a ledger attempt
// of agentID ended or was reconciled.
func (b *Bridge) LedgerWaker() work.AgentWaker { return ledgerWaker{b: b} }

type ledgerWaker struct{ b *Bridge }

// WakeAgentMailbox wakes agentID's mailbox and, since the freed place may be
// the server's or the crew's, every other agent whose chat waits for ledger
// capacity. An agent still holding its run lock is skipped: its release
// wakes the mailbox itself.
func (w ledgerWaker) WakeAgentMailbox(agentID string) {
	agents := append([]string{agentID}, w.b.ledgerWaitingAgents()...)
	seen := make(map[string]bool, len(agents))
	for _, a := range agents {
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		if w.b.agentRunLock.InFlight(a) {
			continue
		}
		w.b.WakeAgentMailbox(a)
	}
}

// usesHostChatAdmission reports whether this turn's run is admitted through
// the work ledger (BeginHostChat): a human turn not started by a dispatcher.
func usesHostChatAdmission(ctx context.Context, info *ChatInfo) bool {
	return info.HumanAuthority != nil && runauthority.OriginIDFromContext(ctx) == ""
}
