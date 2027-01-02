package work

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

type recordingWaker struct {
	mu     sync.Mutex
	agents []string
}

func (w *recordingWaker) WakeAgentMailbox(agentID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.agents = append(w.agents, agentID)
}

func (w *recordingWaker) woke(agentID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Contains(w.agents, agentID)
}

func installWaker(t *testing.T) *recordingWaker {
	t.Helper()
	w := &recordingWaker{}
	SetAgentWaker(w)
	t.Cleanup(func() { SetAgentWaker(nil) })
	return w
}

type fixedDemand struct{ waiting, starting []string }

func (d fixedDemand) ChatsWaiting(agentID string) (int, bool) {
	return len(d.waiting), slices.Contains(d.waiting, agentID)
}

func (d fixedDemand) ChatsStarting(agentID string) (int, bool) {
	return len(d.starting), slices.Contains(d.starting, agentID)
}

func (d fixedDemand) StartingAgents() []string { return d.starting }

func claimBackground(t *testing.T, s *Store, agent string) *Claimed {
	t.Helper()
	c, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: agent})
	if err != nil {
		t.Fatalf("claim background of %s: %v", agent, err)
	}
	return c
}

// A webhook or scheduled run that holds the agent closes the chat's ledger
// admission, and its settle wakes the agent's mailbox once the slot is free,
// so the chat that waited behind it starts.
func TestHostChatAdmission_WebhookRunHoldsAgentUntilSettled(t *testing.T) {
	s, db, _ := newTestStore(t)
	w := installWaker(t)
	accept(t, s, db, backgroundReq("a1"))
	c := claimBackground(t, s, "a1")

	got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil)
	if err != nil || got.Open || got.SessionBusy {
		t.Fatalf("admission while the webhook runs = %+v, %v; want closed for capacity", got, err)
	}
	if _, _, err := s.BeginHostChat(t.Context(), hostChatRequest("msg_busy")); !errors.Is(err, ErrNoWork) {
		t.Fatalf("BeginHostChat while the webhook runs: %v, want ErrNoWork (the probe must agree)", err)
	}
	if other, err := s.HostChatAdmission(t.Context(), "a2", "chat2", nil); err != nil || !other.Open {
		t.Fatalf("another agent's chat = %+v, %v; want open", other, err)
	}

	if err := s.Transition(t.Context(), TransitionRequest{WorkID: c.Item.ID, RunID: c.RunID, Generation: c.Generation, To: StateSucceeded, Reason: "done"}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !w.woke("a1") {
		t.Fatal("settling the webhook attempt did not wake agent a1's mailbox")
	}
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); !got.Open {
		t.Fatalf("admission after the settle = %+v, want open", got)
	}
}

// A chat whose own previous turn still occupies the session is not a
// capacity refusal.
func TestHostChatAdmission_SessionBusyIsNotCapacity(t *testing.T) {
	s, _, _ := newTestStore(t)
	if _, _, err := s.BeginHostChat(t.Context(), hostChatRequest("msg_one")); err != nil {
		t.Fatal(err)
	}
	got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil)
	if err != nil || got.Open || !got.SessionBusy {
		t.Fatalf("admission with a live turn in the chat = %+v, %v; want session busy", got, err)
	}
}

// FinishHostChat and lease recovery release a slot too: both wake the agent.
func TestSlotRelease_FinishHostChatAndRecoveryWakeAgent(t *testing.T) {
	s, _, clock := newTestStore(t)
	w := installWaker(t)
	if _, _, err := s.BeginHostChat(t.Context(), hostChatRequest("msg_one")); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishHostChat(t.Context(), "msg_one", HostChatResult{Status: "FAILED"}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !w.woke("a1") {
		t.Fatal("FinishHostChat did not wake agent a1")
	}

	w2 := installWaker(t)
	r := hostChatRequest("msg_two")
	r.AgentID, r.ChatID = "a2", "chat2"
	if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	clock.Advance(LeaseDuration + time.Minute)
	out, err := s.RecoverExpiredLeases(t.Context())
	if err != nil || len(out.Requeued)+len(out.Reconciliation) == 0 {
		t.Fatalf("recovery: %+v %v", out, err)
	}
	if !w2.woke("a2") {
		t.Fatal("lease recovery did not wake agent a2")
	}
}

// Cap 1 has no chat reserve: a running background item refuses every chat.
// A chat that waits makes the next background claim yield, so a stream of
// webhooks cannot take the single slot each time it frees.
func TestClaim_CapOneBackgroundYieldsToWaitingChat(t *testing.T) {
	s, db, _ := newTestStore(t)
	ConfigureServerTotal(1)
	t.Cleanup(func() { ConfigureServerTotal(0) })
	t.Cleanup(func() { SetChatDemand(nil) })

	accept(t, s, db, backgroundReq("a2"))
	c := claimBackground(t, s, "a2")
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); got.Open {
		t.Fatal("cap 1: a chat of another agent was admitted beside a running background item")
	}

	// The chat now waits; the webhook ends and two more arrive.
	SetChatDemand(fixedDemand{waiting: []string{"a1"}})
	if err := s.Transition(t.Context(), TransitionRequest{WorkID: c.Item.ID, RunID: c.RunID, Generation: c.Generation, To: StateSucceeded, Reason: "done"}); err != nil {
		t.Fatal(err)
	}
	accept(t, s, db, backgroundReq("a2"))
	accept(t, s, db, backgroundReq("a1"))
	if got, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("background claim while a chat waits for the only slot = %+v, %v; want ErrNoWork", got, err)
	}
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); !got.Open {
		t.Fatalf("waiting chat admission = %+v, want open", got)
	}

	// Once nobody waits, background runs again.
	SetChatDemand(fixedDemand{})
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); err != nil {
		t.Fatalf("background claim after the chat started: %v", err)
	}
}

// With room for both, a waiting chat only holds back its own agent's
// background work.
func TestClaim_WaitingChatHoldsOnlyItsAgentWhenRoomRemains(t *testing.T) {
	s, db, _ := newTestStore(t)
	t.Cleanup(func() { SetChatDemand(nil) })
	SetChatDemand(fixedDemand{waiting: []string{"a1"}})
	accept(t, s, db, backgroundReq("a1"))
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: "a1"}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a1 background while a1's chat waits: %v, want ErrNoWork", err)
	}
	accept(t, s, db, backgroundReq("a2"))
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: "a2"}); err != nil {
		t.Fatalf("a2 background with server room: %v", err)
	}
}

// The admission probe runs before every chat send: it must answer while
// another writer holds SQLite's single writer lock, not queue behind it.
func TestHostChatAdmission_DoesNotTakeTheWriterLock(t *testing.T) {
	s, db, _ := newTestStore(t)
	writer, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(t.Context(), `UPDATE work_items SET updated_at = updated_at WHERE 0`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	started := time.Now()
	got, err := s.HostChatAdmission(ctx, "a1", "chat1", nil)
	if err != nil || !got.Open {
		t.Fatalf("probe while a writer holds the lock = %+v, %v; want an open answer", got, err)
	}
	if d := time.Since(started); d > time.Second {
		t.Fatalf("probe waited %v for the writer lock", d)
	}
}

// A refusal says whether the agent itself is busy or a server place is
// missing: the chat bridge counts only the second against other agents.
func TestHostChatAdmission_ReportsAgentBusyApartFromServerFull(t *testing.T) {
	s, db, _ := newTestStore(t)
	ConfigureServerTotal(2)
	t.Cleanup(func() { ConfigureServerTotal(0) })
	accept(t, s, db, backgroundReq("a1"))
	claimBackground(t, s, "a1")
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); err != nil || got.Open || !got.AgentBusy {
		t.Fatalf("a1 runs a webhook: %+v, %v; want refused with AgentBusy", got, err)
	}
	r := hostChatRequest("msg_a2")
	r.AgentID, r.ChatID, r.CrewID = "a2", "chat2", ""
	if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HostChatAdmission(t.Context(), "a3", "chat3", nil); err != nil || got.Open || got.AgentBusy {
		t.Fatalf("idle a3 on a full server: %+v, %v; want refused for a server place", got, err)
	}
}

// Chats waiting only for their own busy agents do not hold back an idle
// agent's background work while the server has free places
// (docs/guides/orchestration.mdx: background yields only on a full server).
func TestClaim_AgentBusyChatWaitersDoNotHoldBackOtherAgents(t *testing.T) {
	s, db, _ := newTestStore(t)
	t.Cleanup(func() { SetChatDemand(nil) })
	for _, a := range []string{"a1", "a2", "a3", "a4"} {
		r := hostChatRequest("msg_" + a)
		r.AgentID, r.ChatID, r.CrewID = a, "chat_"+a, ""
		if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
			t.Fatalf("chat of %s: %v", a, err)
		}
	}
	// Each busy agent has a second chat waiting, refused by its own limit:
	// none of them counts as waiting for a server place.
	SetChatDemand(agentBusyDemand{agents: []string{"a1", "a2", "a3", "a4"}})
	accept(t, s, db, backgroundReq("a5"))
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: "a5"}); err != nil {
		t.Fatalf("idle a5 background with 4 of 8 places free: %v", err)
	}
}

// agentBusyDemand: chats wait for their own busy agents, none for a place.
type agentBusyDemand struct{ agents []string }

func (d agentBusyDemand) ChatsWaiting(agentID string) (int, bool) {
	return 0, slices.Contains(d.agents, agentID)
}

func (d agentBusyDemand) ChatsStarting(string) (int, bool) { return 0, false }

func (d agentBusyDemand) StartingAgents() []string { return nil }

// Aging (§6) between chat and background work: a steady stream of chats on
// one agent keeps its webhook item waiting only until the item is older than
// AgingThreshold. Before that every free slot goes to the next chat; after
// it the chat probe leaves the slot to the item and the claim no longer
// yields, so the item runs within the bound plus one chat turn.
func TestClaim_AgedBackgroundRunsDespiteSteadyChatStream(t *testing.T) {
	s, db, clock := newTestStore(t)
	t.Cleanup(func() { SetChatDemand(nil) })
	const turn = 10 * time.Second

	accept(t, s, db, backgroundReq("a1"))
	queuedAt := clock.Now()
	run := 0
	begin := func() string {
		t.Helper()
		run++
		r := hostChatRequest(fmt.Sprintf("msg_%02d", run))
		if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
			t.Fatalf("chat turn %d: %v", run, err)
		}
		return r.RunID
	}
	current := begin()
	// Another chat of a1 always waits behind the running one.
	SetChatDemand(fixedDemand{waiting: []string{"a1"}})

	for {
		if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); !errors.Is(err, ErrNoWork) {
			t.Fatalf("background claim while chat turn %d runs: %v, want ErrNoWork", run, err)
		}
		clock.Advance(turn)
		zero := 0
		if err := s.FinishHostChat(t.Context(), current, HostChatResult{Status: "COMPLETED", ObservedExit: &zero, Result: RunResult{ExitCode: &zero}}); err != nil {
			t.Fatalf("finish turn %d: %v", run, err)
		}
		// The slot is free: the waiting chat probes first, as the mailbox
		// does on the release's wake.
		got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil)
		if err != nil {
			t.Fatal(err)
		}
		waited := clock.Now().Sub(queuedAt)
		if waited < AgingThreshold {
			if !got.Open {
				t.Fatalf("after %v the chat was refused (%+v): chat goes first before aging", waited, got)
			}
			if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); !errors.Is(err, ErrNoWork) {
				t.Fatalf("after %v background took the slot from the waiting chat: %v", waited, err)
			}
			current = begin()
			continue
		}
		if got.Open || !got.AgedWork || !got.AgentBusy {
			t.Fatalf("after %v the probe = %+v, want closed for a1's aged work", waited, got)
		}
		c, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()})
		if err != nil {
			t.Fatalf("aged background claim after %v: %v", waited, err)
		}
		if c.Item.Class != ClassBackground || waited > AgingThreshold+turn {
			t.Fatalf("claimed %s after %v, want the background item within %v", c.Item.Class, waited, AgingThreshold+turn)
		}
		return
	}
}

// An aged item still yields to a chat whose probe already answered open: it
// is saving its message, and BeginHostChat must find its place (F3).
func TestClaim_AgedBackgroundYieldsToStartingChat(t *testing.T) {
	s, db, clock := newTestStore(t)
	t.Cleanup(func() { SetChatDemand(nil) })
	accept(t, s, db, backgroundReq("a1"))
	clock.Advance(AgingThreshold + time.Second)

	SetChatDemand(fixedDemand{waiting: []string{"a1"}, starting: []string{"a1"}})
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("aged claim beside a starting chat: %v, want ErrNoWork", err)
	}
	SetChatDemand(fixedDemand{waiting: []string{"a1"}})
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); err != nil {
		t.Fatalf("aged claim beside a chat that only waits: %v", err)
	}
}

// Aged work nobody claims (a paused queue, a kind without a dispatcher) does
// not hold chats back: the probe defers only to kinds polled recently.
func TestHostChatAdmission_IgnoresAgedWorkNoDispatcherPolls(t *testing.T) {
	s, db, clock := newTestStore(t)
	accept(t, s, db, backgroundReq("a1"))
	clock.Advance(AgingThreshold + time.Second)
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); err != nil || !got.Open {
		t.Fatalf("aged item nobody polls for: %+v, %v; want the chat open", got, err)
	}
	other := []Kind{{Source: SourceManual, DomainKind: "workflow"}}
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), Kinds: other}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("claim of another kind: %v", err)
	}
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); !got.Open {
		t.Fatalf("aged webhook item while only another kind is polled: %+v, want open", got)
	}
	clock.Advance(claimPollFresh + time.Second)
	// A webhook dispatcher polls (it yields here to a starting chat).
	SetChatDemand(fixedDemand{starting: []string{"a1"}})
	t.Cleanup(func() { SetChatDemand(nil) })
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits()}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("aged claim beside a starting chat: %v, want ErrNoWork", err)
	}
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); got.Open || !got.AgedWork {
		t.Fatalf("aged item a dispatcher polls for: %+v, want closed (AgedWork)", got)
	}
	clock.Advance(claimPollFresh + time.Second)
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); !got.Open {
		t.Fatalf("aged item whose dispatcher stopped polling: %+v, want open", got)
	}
}

// The aged item of another agent holds a chat back only when the chat would
// take the server place the item needs.
func TestHostChatAdmission_AgedWorkOfAnotherAgentOnlyWhenPlaceIsShared(t *testing.T) {
	s, db, clock := newTestStore(t)
	accept(t, s, db, backgroundReq("a2"))
	clock.Advance(AgingThreshold + time.Second)
	if _, err := s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: "a9"}); !errors.Is(err, ErrNoWork) {
		t.Fatalf("poll: %v", err)
	}
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); err != nil || !got.Open {
		t.Fatalf("room for both: %+v, %v; want open", got, err)
	}
	ConfigureServerTotal(1)
	t.Cleanup(func() { ConfigureServerTotal(0) })
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); err != nil || got.Open || !got.AgedWork || got.AgentBusy {
		t.Fatalf("cap 1: %+v, %v; want closed for a server place (AgedWork, not AgentBusy)", got, err)
	}
}

// A free agent of a full crew is told apart from a full server, and the busy
// agent itself stays a busy agent.
func TestHostChatAdmission_AFullCrewIsNotAFullServer(t *testing.T) {
	s, db, _ := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('ws1','test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug,container_memory_mb) VALUES('small','ws1','Small','small',2048)`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a1','ws1','small','One','one'),('a2','ws1','small','Two','two')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	req := backgroundReq("a1")
	req.CrewID = "small"
	accept(t, s, db, req)
	claimBackground(t, s, "a1")
	if got, err := s.HostChatAdmission(t.Context(), "a2", "chat2", nil); err != nil || got.Open || got.AgentBusy || !got.CrewFull {
		t.Errorf("free agent of a full crew = %+v, %v; want CrewFull", got, err)
	}
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1", nil); err != nil || got.Open || !got.AgentBusy || got.CrewFull {
		t.Errorf("the busy agent = %+v, %v; want AgentBusy", got, err)
	}
	if _, err := db.Exec(`UPDATE crews SET container_memory_mb=4096 WHERE id='small'`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HostChatAdmission(t.Context(), "a2", "chat2", nil); err != nil || !got.Open {
		t.Errorf("after more memory = %+v, %v; want open", got, err)
	}
}

// A place promised to a turn that is still starting is not promised again, and
// it is counted once after that turn took it.
func TestHostChatAdmission_CountsChatsThatAreStarting(t *testing.T) {
	s, db, _ := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('ws1','test','test')`,
		`INSERT INTO users(id,email) VALUES('u1','u1@example.test')`,
		`INSERT INTO crews(id,workspace_id,name,slug,container_memory_mb) VALUES('pair','ws1','Pair','pair',4096),('other','ws1','Other','other',4096)`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a1','ws1','pair','One','one'),('a2','ws1','pair','Two','two'),('a3','ws1','pair','Three','three'),('b1','ws1','other','Else','else')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(agent string, starting ...string) ChatAdmission {
		t.Helper()
		got, err := s.HostChatAdmission(t.Context(), agent, "chat-"+agent, starting)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := probe("a3", "a1"); !got.Open {
		t.Errorf("one of two places promised = %+v, want open", got)
	}
	if got := probe("a3", "a1", "a2"); got.Open || !got.CrewFull || got.AgentBusy {
		t.Errorf("both places promised = %+v, want CrewFull", got)
	}
	if got := probe("a3", "a1", "b1", "a3", "gone"); !got.Open {
		t.Errorf("another crew's, the agent's own and a deleted agent's turn = %+v, want open", got)
	}
	if _, _, err := s.BeginHostChat(t.Context(), HostChatRequest{RunID: "run-1", WorkspaceID: "ws1", AgentID: "a1", CrewID: "pair", ChatID: "chat-a1", UserID: "u1", TriggerMessageID: "m1"}); err != nil {
		t.Fatal(err)
	}
	if got := probe("a3", "a1"); !got.Open {
		t.Errorf("a turn that took its promised place = %+v, want it counted once", got)
	}
	if got := probe("a3", "a1", "a2"); got.Open || !got.CrewFull {
		t.Errorf("one place taken, one promised = %+v, want CrewFull", got)
	}
	ConfigureServerTotal(1)
	t.Cleanup(func() { ConfigureServerTotal(0) })
	if got := probe("b1", "a2"); got.Open || got.CrewFull || got.AgentBusy {
		t.Errorf("the server's only place = %+v, want a full server", got)
	}
}

// A starting chat's place in its crew is taken for background work too, aged or
// not, while the server still has room. Another crew's work is not held back,
// and the place counts once after the chat's run is recorded.
func TestClaim_BackgroundLeavesTheCrewPlaceOfAStartingChat(t *testing.T) {
	s, db, clock := newTestStore(t)
	t.Cleanup(func() { SetChatDemand(nil) })
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('ws1','test','test')`,
		`INSERT INTO users(id,email) VALUES('u1','u1@example.test')`,
		`INSERT INTO crews(id,workspace_id,name,slug,container_memory_mb) VALUES('pair','ws1','Pair','pair',4096),('other','ws1','Other','other',4096)`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('a1','ws1','pair','One','one'),('a2','ws1','pair','Two','two'),('a3','ws1','pair','Three','three'),('b1','ws1','other','Else','else')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(agent, crew string) {
		t.Helper()
		req := backgroundReq(agent)
		req.CrewID = crew
		accept(t, s, db, req)
	}
	claim := func(agent string) (*Claimed, error) {
		return s.Claim(t.Context(), ClaimOptions{LeaseOwner: "test", Limits: SerialAgentLimits(), AgentID: agent})
	}
	queue("a1", "pair")
	queue("a3", "pair")
	queue("b1", "other")
	clock.Advance(AgingThreshold / 2) // a3's item ages within a1's lease
	first := claimBackground(t, s, "a1")

	SetChatDemand(fixedDemand{starting: []string{"a2"}})
	for _, age := range []time.Duration{0, AgingThreshold/2 + time.Second} {
		clock.Advance(age)
		if got, err := claim("a3"); !errors.Is(err, ErrNoWork) {
			t.Fatalf("background took the crew place of a starting chat (age %v): %+v, %v", age, got, err)
		}
	}
	if _, err := claim("b1"); err != nil {
		t.Errorf("another crew's background work: %v, want it to run", err)
	}

	if _, _, err := s.BeginHostChat(t.Context(), HostChatRequest{RunID: "run-1", WorkspaceID: "ws1", AgentID: "a2", CrewID: "pair", ChatID: "chat-a2", UserID: "u1", TriggerMessageID: "m1"}); err != nil {
		t.Fatalf("the promised place is gone: %v", err)
	}
	if err := s.Transition(t.Context(), TransitionRequest{WorkID: first.Item.ID, RunID: first.RunID, Generation: first.Generation, To: StateSucceeded, Reason: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := claim("a3"); err != nil {
		t.Errorf("one of two places is free although the chat is still named as starting: %v", err)
	}
}
