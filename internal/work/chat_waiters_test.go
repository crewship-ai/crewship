package work

import (
	"context"
	"errors"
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

type fixedDemand struct{ waiting []string }

func (d fixedDemand) ChatsWaiting(agentID string) (int, bool) {
	return len(d.waiting), slices.Contains(d.waiting, agentID)
}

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

	got, err := s.HostChatAdmission(t.Context(), "a1", "chat1")
	if err != nil || got.Open || got.SessionBusy {
		t.Fatalf("admission while the webhook runs = %+v, %v; want closed for capacity", got, err)
	}
	if _, _, err := s.BeginHostChat(t.Context(), hostChatRequest("msg_busy")); !errors.Is(err, ErrNoWork) {
		t.Fatalf("BeginHostChat while the webhook runs: %v, want ErrNoWork (the probe must agree)", err)
	}
	if other, err := s.HostChatAdmission(t.Context(), "a2", "chat2"); err != nil || !other.Open {
		t.Fatalf("another agent's chat = %+v, %v; want open", other, err)
	}

	if err := s.Transition(t.Context(), TransitionRequest{WorkID: c.Item.ID, RunID: c.RunID, Generation: c.Generation, To: StateSucceeded, Reason: "done"}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !w.woke("a1") {
		t.Fatal("settling the webhook attempt did not wake agent a1's mailbox")
	}
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1"); !got.Open {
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
	got, err := s.HostChatAdmission(t.Context(), "a1", "chat1")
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
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1"); got.Open {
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
	if got, _ := s.HostChatAdmission(t.Context(), "a1", "chat1"); !got.Open {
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
	got, err := s.HostChatAdmission(ctx, "a1", "chat1")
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
	if got, err := s.HostChatAdmission(t.Context(), "a1", "chat1"); err != nil || got.Open || !got.AgentBusy {
		t.Fatalf("a1 runs a webhook: %+v, %v; want refused with AgentBusy", got, err)
	}
	r := hostChatRequest("msg_a2")
	r.AgentID, r.ChatID, r.CrewID = "a2", "chat2", ""
	if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HostChatAdmission(t.Context(), "a3", "chat3"); err != nil || got.Open || got.AgentBusy {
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
