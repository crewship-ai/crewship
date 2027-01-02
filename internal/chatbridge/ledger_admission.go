package chatbridge

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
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
//
// Aging (work.AgingThreshold, contract §6) bounds that yield: a background
// item that waited longer no longer yields to a waiting chat, and the probe
// answers closed (AgedWork) for a chat that would take that item's place, so
// the mailbox and the claim agree on who gets it. A chat lets aged work
// ahead once per wait, so a backlog of aged items alternates with waiting
// chats instead of draining ahead of them. A waiting chat whose probe
// answered open is marked starting; even an aged item yields to it, so the
// place cannot go between the probe and BeginHostChat (F3).

// ChatLedger answers whether a chat turn would be admitted now. The work
// store implements it; nil (tests, no database) admits every turn and leaves
// BeginHostChat as the only check.
type ChatLedger interface {
	HostChatAdmission(ctx context.Context, agentID, chatID string, starting []string) (work.ChatAdmission, error)
}

// ledgerProbeTimeout bounds the read-only admission check.
const ledgerProbeTimeout = 5 * time.Second

// ledgerGate tracks chats that wait for ledger capacity, by agent.
//
// starting holds the agents whose chat turn was told there is a place and has
// not taken it in the ledger yet: saving the message and starting the crew's
// container can take long, and until then every other chat counts the place as
// taken. admit makes the check and the promise one step; it is taken before mu
// and never by a background claim.
type ledgerGate struct {
	admit    sync.Mutex
	mu       sync.Mutex
	ledger   ChatLedger
	waiting  map[string]map[string]ledgerWait
	starting map[string]bool
	seq      uint64 // last ledgerWait.seq handed out
}

// ledgerWait is one waiting chat. server: it waits for a server or crew
// place, not only for its own agent. starting: its last probe answered open
// and its turn has not yet taken the place. agedPassed: an aged background
// item was let ahead of it once in this wait, so the next probe admits it.
// seq changes each time the wait
// is noted, so a prune that read the queue before a newer refusal does not
// drop that newer wait.
type ledgerWait struct {
	server     bool
	crew       bool // the place it waits for is the crew's
	starting   bool
	session    bool // the chat's own previous turn is in the way now, not capacity
	agedPassed bool
	seq        uint64
}

// SetChatLedger wires the ledger admission check (call at startup).
func (b *Bridge) SetChatLedger(l ChatLedger) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	b.ledger.ledger = l
}

// ledgerAdmitsChat reports whether the ledger would admit a turn of chatID
// for agentID now. A chat refused for capacity is noted as waiting, so
// background work yields to it. The note stays when the probe answers open:
// the turn still saves the message and prepares the container before
// BeginHostChat takes the slot, and background must not take it meanwhile.
// ledgerTurnStarted drops it, and so does pruneLedgerWaits once the chat no
// longer waits in the mailbox and has no turn in flight. The note is marked
// starting, so an aged background item does not take the place either; a
// refusal clears the mark. An unreadable ledger admits: BeginHostChat still
// decides, and its refusal is handled after the save.
func (b *Bridge) ledgerAdmitsChat(ctx context.Context, agentID, chatID string) bool {
	return b.ledgerAdmission(ctx, agentID, chatID, true) == ledgerOpen
}

// ledgerVerdict is the bridge's reading of a ledger admission probe.
type ledgerVerdict int

const (
	// ledgerOpen: the turn may start now.
	ledgerOpen ledgerVerdict = iota
	// ledgerAgentBusy: the agent's own place is taken (other work, or its
	// aged background item).
	ledgerAgentBusy
	// ledgerServerFull: the agent is free but the server or its crew has no
	// run place left (max_concurrent_runs, the crew limit). A send that did
	// not opt into the queue is refused as server_capacity rather than
	// agent_busy, so the person learns that waiting for the agent will not
	// help.
	ledgerServerFull
	// ledgerCrewFull: ledgerServerFull where only the crew is full.
	ledgerCrewFull
	// ledgerSessionBusy: the chat's own previous turn still occupies its
	// session (finishing, or waiting for reconciliation). Capacity is not
	// the reason, so the chat is not noted as waiting for a place.
	ledgerSessionBusy
)

// ledgerAdmission is ledgerAdmitsChat that also says why a turn was refused.
//
// canWait says whether the turn can wait in the agent's mailbox when
// refused. Aging (work.AgingThreshold) lets one aged background item take a
// place ahead of a waiting chat, not the whole backlog: a chat whose probe
// already answered AgedWork once in its current wait is admitted on its
// next probe, and is then marked starting, which even aged items yield to.
// A turn that cannot wait (a direct send that did not opt into the queue)
// does not yield to aged work at all; refusing it would only make the
// person retry against the same backlog.
func (b *Bridge) ledgerAdmission(ctx context.Context, agentID, chatID string, canWait bool) ledgerVerdict {
	b.ledger.admit.Lock()
	defer b.ledger.admit.Unlock()
	return b.ledgerAdmissionLocked(ctx, agentID, chatID, canWait)
}

// ledgerAdmissionLocked is ledgerAdmission for a caller that holds admit, so it
// can take the place it is told of (holdPlaceLocked) before anyone else asks.
func (b *Bridge) ledgerAdmissionLocked(ctx context.Context, agentID, chatID string, canWait bool) ledgerVerdict {
	b.ledger.mu.Lock()
	l := b.ledger.ledger
	starting := slices.Collect(maps.Keys(b.ledger.starting))
	b.ledger.mu.Unlock()
	if l == nil || agentID == "" {
		return ledgerOpen
	}
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerProbeTimeout)
	defer cancel()
	got, err := l.HostChatAdmission(probeCtx, agentID, chatID, starting)
	if err != nil {
		b.logger.Warn("chat ledger admission check failed; trying the start", "agent_id", agentID, "chat_id", chatID, "error", err)
		return ledgerOpen
	}
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	w, noted := b.ledger.waiting[agentID][chatID]
	if got.AgedWork && (!canWait || (noted && w.agedPassed)) {
		got = work.ChatAdmission{Open: true}
	}
	if got.Open {
		if noted {
			w.starting, w.session = true, false
			b.ledger.waiting[agentID][chatID] = w
		}
		return ledgerOpen
	}
	if got.SessionBusy {
		if noted {
			w.starting, w.session = false, true
			b.ledger.waiting[agentID][chatID] = w
		}
		return ledgerSessionBusy
	}
	if b.ledger.waiting == nil {
		b.ledger.waiting = map[string]map[string]ledgerWait{}
	}
	if b.ledger.waiting[agentID] == nil {
		b.ledger.waiting[agentID] = map[string]ledgerWait{}
	}
	b.ledger.seq++
	b.ledger.waiting[agentID][chatID] = ledgerWait{
		server:     !got.AgentBusy,
		crew:       got.CrewFull,
		agedPassed: got.AgedWork || (noted && w.agedPassed),
		seq:        b.ledger.seq,
	}
	if got.AgentBusy {
		return ledgerAgentBusy
	}
	if got.CrewFull {
		return ledgerCrewFull
	}
	return ledgerServerFull
}

// holdPlaceLocked keeps the place agentID's turn was admitted to until the turn
// takes it in the ledger or ends (releasePlace). The caller holds admit and the
// agent's run lock, so an agent has at most one.
func (b *Bridge) holdPlaceLocked(agentID string) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	if b.ledger.starting == nil {
		b.ledger.starting = map[string]bool{}
	}
	b.ledger.starting[agentID] = true
}

// releasePlace ends holdPlaceLocked: the turn's run is in the ledger, or the
// turn ended without one. Chats that were told to wait meanwhile look again,
// since no run of this turn may ever end to wake them.
func (b *Bridge) releasePlace(agentID string) {
	// After any check that still counted the place has noted its wait.
	b.ledger.admit.Lock()
	b.ledger.mu.Lock()
	held := b.ledger.starting[agentID]
	delete(b.ledger.starting, agentID)
	waiting := len(b.ledger.waiting) > 0
	b.ledger.mu.Unlock()
	b.ledger.admit.Unlock()
	if held && waiting {
		b.LedgerWaker().WakeAgentMailbox("")
	}
}

// capacityWait names the place chatID's queue waits for: "crew_capacity",
// "server_capacity", or "" when it does not wait for one.
func (b *Bridge) capacityWait(chatID string) string {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	for _, chats := range b.ledger.waiting {
		if w, ok := chats[chatID]; ok && w.server && !w.starting && !w.session {
			if w.crew {
				return heldCrewCapacity
			}
			return ws.ServerCapacityCode
		}
	}
	return ""
}

// heldCrewCapacity is the queue's held_reason while it waits for its crew.
const heldCrewCapacity = "crew_capacity"

// capacityRefusal is a full server or a full crew: its error and the note kept
// with the message.
func capacityRefusal(verdict ledgerVerdict) (error, string) {
	if verdict == ledgerCrewFull {
		return fmt.Errorf("%w: %w", ws.ErrCrewCapacity, ws.ErrServerCapacity), notRunCrewCapacityReason
	}
	return ws.ErrServerCapacity, notRunServerCapacityReason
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

// pruneLedgerWaits drops the chats that no longer wait in their agent's
// mailbox (the queue drained, the message was deleted, or it was refused).
// The mailbox is durable (chatqueue agent_id), so this reads the queue, and
// it runs off the ledger's hot paths: on the waker's goroutine and on each
// sweep, never inside a claim. An unreadable queue keeps the chat counted.
//
// A chat whose turn is in flight is kept: a turn that won its agent ends
// its mailbox wait (ClearAgentWait) before BeginHostChat takes the ledger
// place, and its wait must hold the place until then. ledgerTurnStarted
// drops it when the turn takes the place or ends.
func (b *Bridge) pruneLedgerWaits(ctx context.Context) {
	snap := b.ledgerWaitSnapshot()
	if len(snap) == 0 {
		return
	}
	var gone []ledgerWaitRef
	if b.queue == nil {
		gone = snap
	} else {
		ctx, cancel := context.WithTimeout(ctx, ledgerProbeTimeout)
		defer cancel()
		for _, p := range snap {
			waits, err := b.queue.WaitsForAgent(ctx, p.chatID, p.agentID)
			if err == nil && !waits {
				waits, err = b.queue.WaitsForPlace(ctx, p.chatID, "")
			}
			if err == nil && !waits {
				gone = append(gone, p)
			}
		}
	}
	b.forgetLedgerWaits(gone)
}

// ledgerWaitRef names one noted wait as it was when read.
type ledgerWaitRef struct {
	agentID, chatID string
	seq             uint64
}

func (b *Bridge) ledgerWaitSnapshot() []ledgerWaitRef {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	var refs []ledgerWaitRef
	for agentID, chats := range b.ledger.waiting {
		for chatID, w := range chats {
			refs = append(refs, ledgerWaitRef{agentID, chatID, w.seq})
		}
	}
	return refs
}

// forgetLedgerWaits drops the given waits unless one was noted again since
// it was read, or its chat's turn has started meanwhile.
func (b *Bridge) forgetLedgerWaits(refs []ledgerWaitRef) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	for _, p := range refs {
		if w, ok := b.ledger.waiting[p.agentID][p.chatID]; !ok || w.seq != p.seq {
			continue
		}
		if b.runInFlight(p.chatID) {
			continue
		}
		b.forgetLedgerWaitLocked(p.agentID, p.chatID)
	}
}

// ledgerWaitingAgents returns the agents with a chat waiting for ledger
// capacity, from memory.
func (b *Bridge) ledgerWaitingAgents() []string {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	agents := make([]string, 0, len(b.ledger.waiting))
	for agentID := range b.ledger.waiting {
		agents = append(agents, agentID)
	}
	return agents
}

// ChatsWaiting implements work.ChatDemand. It reads only the in-memory gate:
// Claim calls it while it holds SQLite's writer lock.
func (b *Bridge) ChatsWaiting(agentID string) (serverAgents int, forAgent bool) {
	return b.countLedgerWaits(agentID, false)
}

// ChatsStarting implements work.ChatDemand: ChatsWaiting for the chats whose
// probe answered open and whose turn has not taken its place yet.
func (b *Bridge) ChatsStarting(agentID string) (serverAgents int, forAgent bool) {
	return b.countLedgerWaits(agentID, true)
}

// StartingAgents implements work.ChatDemand.
func (b *Bridge) StartingAgents() []string {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	agents := make([]string, 0, len(b.ledger.starting))
	for a := range b.ledger.starting {
		agents = append(agents, a)
	}
	for a, chats := range b.ledger.waiting {
		if b.ledger.starting[a] {
			continue
		}
		for _, w := range chats {
			if w.starting {
				agents = append(agents, a)
				break
			}
		}
	}
	return agents
}

func (b *Bridge) countLedgerWaits(agentID string, startingOnly bool) (serverAgents int, forAgent bool) {
	b.ledger.mu.Lock()
	defer b.ledger.mu.Unlock()
	for a, chats := range b.ledger.waiting {
		counted := false
		for _, w := range chats {
			if startingOnly && !w.starting {
				continue
			}
			if a == agentID {
				forAgent = true
			}
			if w.server && !counted {
				serverAgents++
				counted = true
			}
		}
		if !counted && b.ledger.starting[a] {
			serverAgents++
		}
	}
	// A turn that did not have to wait still needs the place it was promised.
	for a := range b.ledger.starting {
		if _, noted := b.ledger.waiting[a]; !noted {
			serverAgents++
		}
		forAgent = forAgent || a == agentID
	}
	return serverAgents, forAgent
}

// LedgerWaker is the work.AgentWaker the server installs: a ledger attempt
// of agentID ended or was reconciled.
func (b *Bridge) LedgerWaker() work.AgentWaker { return ledgerWaker{b: b} }

type ledgerWaker struct{ b *Bridge }

// WakeAgentMailbox wakes agentID's mailbox and, since the freed place may be
// the server's or the crew's, every other agent whose chat waits for ledger
// capacity. The ledger calls it right after a commit, so the work, which
// reads the queue, runs on its own goroutine. An agent still holding its run
// lock is skipped: its release wakes the mailbox itself.
func (w ledgerWaker) WakeAgentMailbox(agentID string) {
	go w.wake(agentID)
}

func (w ledgerWaker) wake(agentID string) {
	w.b.pruneLedgerWaits(context.Background())
	w.b.pokePlaceWaits()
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
