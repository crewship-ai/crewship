package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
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
// Aging (§6) bounds that yield. A background item eligible for longer than
// AgingThreshold no longer yields to chats that wait, and HostChatAdmission
// answers closed for a chat that would take the place such an item needs, so
// the mailbox leaves the place to it instead of racing the claim for it. The
// two checks agree on what "aged" means, and an aged item still yields to a
// chat whose probe already answered open (ChatsStarting): that chat is saving
// its message and preparing its container, and BeginHostChat must not then
// find its place gone.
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
	// ChatsStarting is ChatsWaiting restricted to chats whose admission
	// probe answered open and whose turn has not yet taken its ledger place.
	// An aged background item yields only to these.
	ChatsStarting(agentID string) (serverAgents int, forAgent bool)
	// StartingAgents names the agents ChatsStarting counts: each has a place
	// promised, in its crew too, that the ledger does not show yet.
	StartingAgents() []string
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
// is delayed, never refused. An aged item (agedBackground) yields only to
// chats that are already starting, so a steady stream of chats delays it by
// at most AgingThreshold plus one chat turn.
func backgroundYieldsToChat(it *Item, lim Limits, live liveCounts, aged bool) bool {
	h := chatDemand.Load()
	if h == nil || it.Class != ClassBackground {
		return false
	}
	serverAgents, forAgent := h.d.ChatsWaiting(it.AgentID)
	if aged {
		serverAgents, forAgent = h.d.ChatsStarting(it.AgentID)
	}
	if forAgent {
		return true
	}
	return serverAgents > 0 && live.total+1+serverAgents > lim.ServerTotal
}

// leavesPromisedPlacesTx reports whether a background candidate that fits now
// still fits once every chat that is starting has taken its place. Unlike
// backgroundYieldsToChat it also counts the places of the candidate's crew.
func (s *Store) leavesPromisedPlacesTx(ctx context.Context, tx rowQuerier, it *Item, lim Limits, live liveCounts) (bool, error) {
	h := chatDemand.Load()
	if h == nil || it.Class != ClassBackground {
		return true, nil
	}
	starting := h.d.StartingAgents()
	if len(starting) == 0 {
		return true, nil
	}
	beside, err := startingTurns(ctx, tx, it.AgentID, starting)
	if err != nil || len(beside) == 0 {
		return err == nil, err
	}
	return s.admitsBesideTx(ctx, tx, it, lim, live, beside...)
}

// ChatAdmission is the ledger's answer for a chat turn that has not started.
type ChatAdmission struct {
	// Open: BeginHostChat would admit a turn of this chat right now.
	Open bool
	// SessionBusy: the chat's previous turn still occupies the session
	// (running, or awaiting reconciliation). Capacity is not the reason.
	SessionBusy bool
	// AgentBusy: the agent's own run limit refuses the turn (it runs other
	// work), or the agent's place belongs to its aged background item. False
	// with Open false means a server or crew place is missing.
	AgentBusy bool
	// AgedWork: the turn would fit, but it would take the place of a
	// background item that has waited longer than AgingThreshold. The chat
	// waits; the item's claim no longer yields to it, and the attempt's end
	// wakes the mailbox again.
	AgedWork bool
	// CrewFull: the server has a place, but the agent's crew already runs as
	// many agents as it can at once.
	CrewFull bool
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
//
// starting are the other agents whose chat turn has a place promised but not
// taken yet: it still saves its message and prepares its container. Each counts
// as if it ran, so one free place is not promised to two chats.
func (s *Store) HostChatAdmission(ctx context.Context, agentID, chatID string, starting []string) (ChatAdmission, error) {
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
	// Read before the live runs: a turn that takes its place in between is
	// counted twice, never missed.
	beside, err := startingTurns(ctx, s.db, agentID, starting)
	if err != nil {
		return ChatAdmission{}, err
	}
	live, err := s.countLiveTx(ctx, s.db)
	if err != nil {
		return ChatAdmission{}, err
	}
	lim := SerialAgentLimits()
	turn := &Item{Class: ClassChat, AgentID: agentID, CrewID: crewID}
	open, err := s.admitsBesideTx(ctx, s.db, turn, lim, live, beside...)
	if err != nil {
		return ChatAdmission{}, err
	}
	if open {
		aged, err := s.agedBackgroundBehindTx(ctx, s.db, turn, lim, live, beside)
		if err != nil || aged == nil {
			return ChatAdmission{Open: err == nil}, err
		}
		return ChatAdmission{AgedWork: true, AgentBusy: aged.AgentID == agentID}, nil
	}
	// Refused: is it the agent itself, or a server or crew place?
	agentOnly := lim
	agentOnly.ServerTotal = math.MaxInt32
	ownLimit, err := s.admitsTx(ctx, s.db, &Item{Class: ClassChat, AgentID: agentID}, agentOnly, live)
	if err != nil {
		return ChatAdmission{}, err
	}
	if !ownLimit || crewID == "" {
		return ChatAdmission{AgentBusy: !ownLimit}, nil
	}
	// The same turn without its crew: admitted means the crew alone refused.
	crewFull, err := s.admitsBesideTx(ctx, s.db, &Item{Class: ClassChat, AgentID: agentID}, lim, live, beside...)
	if err != nil {
		return ChatAdmission{}, err
	}
	return ChatAdmission{CrewFull: crewFull}, nil
}

// startingTurns returns the turns of the other starting agents that hold no
// chat place in the ledger yet.
func startingTurns(ctx context.Context, q rowQuerier, agentID string, starting []string) ([]*Item, error) {
	var turns []*Item
	for _, other := range starting {
		if other == "" || other == agentID {
			continue
		}
		turn := &Item{Class: ClassChat, AgentID: other}
		err := q.QueryRowContext(ctx, liveSlotsCTE+`SELECT COALESCE(crew_id,'') FROM agents WHERE id=?
			AND NOT EXISTS (SELECT 1 FROM live_slots WHERE live_slots.agent_id=agents.id AND class='chat')`, other).Scan(&turn.CrewID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("work: read starting agent: %w", err)
		}
		turns = append(turns, turn)
	}
	return turns, nil
}

// agedBackground reports whether it is background work that has been
// eligible for longer than AgingThreshold (scanCandidatesTx sorts the same
// rows first).
func agedBackground(it *Item, now time.Time) bool {
	return it.Class == ClassBackground && !it.EligibleAt.After(now.Add(-AgingThreshold))
}

// agedCandidates bounds how many aged background items one chat probe
// examines.
const agedCandidates = 16

// agedBackgroundBehindTx returns an aged background item that could start now
// but could not once turn takes its place, or nil. It is the mailbox's half of
// aging: Claim no longer lets such an item yield to waiting chats, so the chat
// probe must not hand the same place to a chat. Only items a dispatcher of
// this process polled for recently count (claimPolledRecently): work nobody
// claims, a paused queue or an unwired kind, must not hold chats back.
func (s *Store) agedBackgroundBehindTx(ctx context.Context, q rowsQuerier, turn *Item, lim Limits, live liveCounts, beside []*Item) (*Item, error) {
	now := s.now().UTC()
	rows, err := q.QueryContext(ctx, `SELECT `+itemColumns+` FROM work_items
		WHERE state IN ('queued','retry_wait') AND class = 'background' AND eligible_at <= ?
		ORDER BY agent_id = ? DESC, priority DESC, eligible_at ASC, created_at ASC, id ASC LIMIT ?`,
		tsformat.Format(now.Add(-AgingThreshold)), turn.AgentID, agedCandidates)
	if err != nil {
		return nil, fmt.Errorf("work: scan aged background: %w", err)
	}
	var aged []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if s.claimPolledRecently(it, now) {
			aged = append(aged, it)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, it := range aged {
		fits, err := s.admitsBesideTx(ctx, q, it, lim, live, beside...)
		if err != nil {
			return nil, err
		}
		if !fits {
			continue
		}
		besideChat, err := s.admitsBesideTx(ctx, q, it, lim, live, append(beside[:len(beside):len(beside)], turn)...)
		if err != nil {
			return nil, err
		}
		if !besideChat {
			return it, nil
		}
	}
	return nil, nil
}

// claimPollFresh is how recently a dispatcher must have polled for a work
// kind for its aged items to hold chats back. Dispatchers poll every 2 s.
const claimPollFresh = 30 * time.Second

type claimPollKey struct {
	db   *sql.DB
	kind Kind
}

// claimPolls records, per database and work kind, when a Claim last ran.
// The zero Kind stands for a claim without a kind filter.
var claimPolls sync.Map // claimPollKey -> time.Time

func (s *Store) noteClaimPoll(kinds []Kind, now time.Time) {
	if len(kinds) == 0 {
		claimPolls.Store(claimPollKey{db: s.db}, now)
		return
	}
	for _, k := range kinds {
		claimPolls.Store(claimPollKey{db: s.db, kind: k}, now)
	}
}

func (s *Store) claimPolledRecently(it *Item, now time.Time) bool {
	for _, k := range []Kind{{}, {Source: it.Source, DomainKind: it.DomainKind}} {
		if v, ok := claimPolls.Load(claimPollKey{db: s.db, kind: k}); ok && now.Sub(v.(time.Time)) <= claimPollFresh {
			return true
		}
	}
	return false
}
