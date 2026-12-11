package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

// Chat sends that wait for an execution slot.
//
// A chat turn is admitted to the ledger only when it starts (BeginHostChat).
// Before that the chat bridge keeps a message the ledger cannot take yet in
// its per-chat queue and its agent mailbox. Two hooks connect the two:
//
//   - AgentWaker: every attempt that ends or is reconciled tells the waker its
//     agent may be free, so a waiting chat starts when a webhook, schedule,
//     craft or mooring run ends, not only when another chat does.
//   - ChatDemand: background claims yield to chats that wait. With a server
//     cap of 1 the chat reserve is 0, and a steady stream of webhooks would
//     otherwise take the single slot every time it frees.
//
// Both are process-wide, like ConfigureServerTotal: every Store a handler
// builds with NewStore sees them. Nil hooks (tests, CLI tools) change nothing.

// AgentWaker is told that agentID may have a free execution slot. It is
// called right after a ledger transaction committed, on the committing
// goroutine, so it must not block or touch the database; the chat bridge's
// LedgerWaker hands the wake to a goroutine.
type AgentWaker interface {
	WakeAgentMailbox(agentID string)
}

// ChatDemand reports chats of this process waiting for an execution slot.
// Claim calls it inside its writer transaction, once per background
// candidate, so it must answer from memory: no database access, no waiting.
type ChatDemand interface {
	// ChatsWaiting returns how many agents have a chat waiting for a server
	// or crew place (not for their own agent to finish other work), and
	// whether a chat of agentID waits for any reason.
	ChatsWaiting(agentID string) (serverAgents int, forAgent bool)
}

type agentWakerHolder struct{ w AgentWaker }
type chatDemandHolder struct{ d ChatDemand }

var (
	agentWaker atomic.Pointer[agentWakerHolder]
	chatDemand atomic.Pointer[chatDemandHolder]
)

// SetAgentWaker installs w (nil removes it). Call it at wiring time.
func SetAgentWaker(w AgentWaker) {
	if w == nil {
		agentWaker.Store(nil)
		return
	}
	agentWaker.Store(&agentWakerHolder{w: w})
}

// SetChatDemand installs d (nil removes it). Call it at wiring time.
func SetChatDemand(d ChatDemand) {
	if d == nil {
		chatDemand.Store(nil)
		return
	}
	chatDemand.Store(&chatDemandHolder{d: d})
}

// wakeAgents tells the waker each agent may be free. Called only after the
// transaction that released the slot committed, so the woken chat sees it.
func wakeAgents(agents ...string) {
	h := agentWaker.Load()
	if h == nil {
		return
	}
	seen := make(map[string]bool, len(agents))
	for _, a := range agents {
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		h.w.WakeAgentMailbox(a)
	}
}

// commitAndWake commits tx and, once it is durable, wakes the agents whose
// slot it may have released.
func commitAndWake(tx *sql.Tx, agents ...string) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	wakeAgents(agents...)
	return nil
}

// backgroundYieldsToChat reports whether a background candidate must leave
// its slot to a waiting chat: the chat waits for this agent, or taking the
// slot would leave the server no room for every agent whose chat waits for
// a server or crew place. A chat that waits only because its own agent is
// busy does not hold back other agents' work on a server with free places.
// A chat wait is short (it starts as soon as the slot frees), so background
// is delayed, never refused.
func backgroundYieldsToChat(it *Item, lim Limits, live liveCounts) bool {
	h := chatDemand.Load()
	if h == nil || it.Class != ClassBackground {
		return false
	}
	serverAgents, forAgent := h.d.ChatsWaiting(it.AgentID)
	if forAgent {
		return true
	}
	return serverAgents > 0 && live.total+1+serverAgents > lim.ServerTotal
}

// ChatAdmission is the ledger's answer for a chat turn that has not started.
type ChatAdmission struct {
	// Open: BeginHostChat would admit a turn of this chat right now.
	Open bool
	// SessionBusy: the chat's previous turn still occupies the session
	// (running, or awaiting reconciliation). Capacity is not the reason.
	SessionBusy bool
	// AgentBusy: the agent's own run limit refuses the turn (it runs other
	// work). False with Open false means a server or crew place is missing.
	AgentBusy bool
}

// HostChatAdmission reports, without writing, whether a chat turn for agentID
// in chatID would be admitted now under the same limits BeginHostChat
// applies. The chat bridge asks before it saves the person's message, so a
// turn the ledger cannot take waits in the chat's queue instead of being
// saved and refused. The answer can go stale before BeginHostChat runs;
// BeginHostChat stays the authority.
//
// The probe runs on plain reads, not in a transaction: the pool's
// transactions are BEGIN IMMEDIATE, and a probe before every chat send must
// not queue for SQLite's single writer lock.
func (s *Store) HostChatAdmission(ctx context.Context, agentID, chatID string) (ChatAdmission, error) {
	var crewID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(crew_id,'') FROM agents WHERE id=?`, agentID).Scan(&crewID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ChatAdmission{}, fmt.Errorf("work: read agent crew: %w", err)
	}
	if chatID != "" {
		var n int
		if err := s.db.QueryRowContext(ctx,
			liveSlotsCTE+`SELECT (SELECT COUNT(*) FROM work_items WHERE session_id = ? AND state IN (`+sqlOccupiesSession+`)) + (SELECT COUNT(*) FROM live_slots WHERE session_id=?)`,
			chatID, chatID).Scan(&n); err != nil {
			return ChatAdmission{}, fmt.Errorf("work: count session turns: %w", err)
		}
		if n > 0 {
			return ChatAdmission{SessionBusy: true}, nil
		}
	}
	live, err := s.countLiveTx(ctx, s.db)
	if err != nil {
		return ChatAdmission{}, err
	}
	lim := SerialAgentLimits()
	turn := &Item{Class: ClassChat, AgentID: agentID, CrewID: crewID}
	open, err := s.admitsTx(ctx, s.db, turn, lim, live)
	if err != nil || open {
		return ChatAdmission{Open: open}, err
	}
	// Refused: is it the agent itself, or a server or crew place?
	agentOnly := lim
	agentOnly.ServerTotal = math.MaxInt32
	ownLimit, err := s.admitsTx(ctx, s.db, &Item{Class: ClassChat, AgentID: agentID}, agentOnly, live)
	if err != nil {
		return ChatAdmission{}, err
	}
	return ChatAdmission{AgentBusy: !ownLimit}, nil
}
