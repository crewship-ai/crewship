package work

import (
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The external process survives reopening both database clients. Only the
// test driver can observe its exit. Admission and recovery use the real store.
type leaseRuntime struct {
	live    map[string]string
	peak    map[string]int
	effects []string
}

func (r *leaseRuntime) start(c *Claimed) {
	r.live[c.RunID] = c.Item.AgentID
	n := 0
	for _, agent := range r.live {
		if agent == c.Item.AgentID {
			n++
		}
	}
	r.peak[c.Item.AgentID] = max(n, r.peak[c.Item.AgentID])
	r.effects = append(r.effects, "start "+c.RunID)
}
func (r *leaseRuntime) stop(t *testing.T, c *Claimed) RunResult {
	t.Helper()
	if r.live[c.RunID] != c.Item.AgentID {
		t.Fatalf("missing runtime %s", c.RunID)
	}
	delete(r.live, c.RunID)
	r.effects = append(r.effects, "stop "+c.RunID)
	code := 143
	return RunResult{ExitCode: &code}
}

func TestSerialLeaseRecovery(t *testing.T) {
	for _, first := range []string{"background", "chat"} {
		for _, phase := range []string{"planned", "starting", "requested", "confirmed"} {
			// BeginHostChat installs starting in its admission transaction.
			if first == "chat" && phase == "planned" {
				continue
			}
			t.Run(first+"/"+phase, func(t *testing.T) { exerciseSerialLease(t, first, phase) })
		}
	}
}

func exerciseSerialLease(t *testing.T, first, phase string) {
	t.Helper()
	ctx := t.Context()
	// Each scenario owns one migrated file. Both clients and their
	// replacements open that same file with production durability.
	db := testutil.MigratedDBWithFullSync(t)
	path := db.Path()
	clock := newClock()
	open := func() *Store {
		t.Helper()
		db, err := database.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return NewStore(db.DB).WithClock(clock.Now)
	}
	a := NewStore(db.DB).WithClock(clock.Now)
	b := open()
	chat := hostChatRequest("serial-chat")
	bg := accept(t, a, a.db, backgroundReq(chat.AgentID))
	claim := func(s *Store) (*Claimed, error) {
		return s.Claim(ctx, ClaimOptions{LeaseOwner: "worker", WorkID: bg.WorkID})
	}
	begin := func(s *Store) (*Claimed, error) { c, _, err := s.BeginHostChat(ctx, chat); return c, err }
	enter, other := claim, begin
	if first == "chat" {
		enter, other = begin, claim
	}
	old, err := enter(a)
	if err != nil {
		t.Fatal(err)
	}
	blocked := func() {
		t.Helper()
		if got, err := other(b); got != nil || !errors.Is(err, ErrNoWork) {
			t.Fatalf("competing admission %v %v", got, err)
		}
	}
	blocked()
	rt := leaseRuntime{live: map[string]string{}, peak: map[string]int{}}
	launch := func(s *Store, c *Claimed, target string) {
		t.Helper()
		if target == "planned" {
			return
		}
		host := c.RunID == chat.RunID
		locator := "agent-run:" + c.RunID
		if !host {
			if err := s.MarkStarting(ctx, c.Item.ID, c.RunID, c.Generation, locator); err != nil {
				t.Fatal(err)
			}
		}
		if target == "starting" {
			return
		}
		var err error
		if host {
			err = s.HostChatPhase(ctx, c.RunID, "request")
		} else {
			err = s.MarkRuntimeRequested(ctx, c.Item.ID, c.RunID, c.Generation)
		}
		if err != nil {
			t.Fatal(err)
		}
		rt.start(c)
		if target == "requested" {
			return
		}
		if host {
			err = s.HostChatPhase(ctx, c.RunID, "started")
		} else {
			err = s.StartRunning(ctx, c.Item.ID, c.RunID, c.Generation, locator)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	launch(a, old, phase)
	clock.Advance(LeaseDuration + time.Second)
	blocked() // Expiry alone is not proof of process exit.
	// The recovery clock is sampled inside its immediate transaction. Keep
	// that writer until the competing client has reached its admission gate.
	locked, goAhead := make(chan struct{}), make(chan struct{})
	recovering := a.WithClock(func() time.Time { close(locked); <-goAhead; return clock.Now() })
	type recovery struct {
		out RecoveryOutcome
		err error
	}
	done := make(chan recovery, 1)
	go func() { out, err := recovering.RecoverExpiredLeases(ctx); done <- recovery{out, err} }()
	select {
	case <-locked:
	case result := <-done:
		t.Fatalf("early recovery: %+v", result)
	}
	type admission struct {
		c   *Claimed
		err error
	}
	competing := make(chan admission, 1)
	go func() {
		c, err := other(b)
		competing <- admission{c, err}
	}()
	// Client b has no other users. Observe its connection checkout, not just
	// goroutine startup. The deadline only guards against a stalled test.
	deadline := time.Now().Add(5 * time.Second)
	for b.db.Stats().InUse == 0 {
		select {
		case early := <-competing:
			close(goAhead)
			<-done
			t.Fatalf("admission returned before recovery released the writer: %+v", early)
		default:
		}
		if time.Now().After(deadline) {
			close(goAhead)
			<-done
			t.Fatal("second client never acquired a connection")
		}
		runtime.Gosched()
	}
	close(goAhead)
	result, second := <-done, <-competing
	if result.err != nil {
		t.Fatal(result.err)
	}
	startControl := func() *Claimed {
		t.Helper()
		control := accept(t, a, a.db, backgroundReq("other"))
		independent, err := b.Claim(ctx, ClaimOptions{LeaseOwner: "control", WorkID: control.WorkID})
		if err != nil {
			t.Fatal(err)
		}
		launch(b, independent, "confirmed")
		return independent
	}
	if phase == "planned" {
		if !slices.Equal(result.out.Requeued, []string{old.Item.ID}) || len(result.out.Reconciliation) != 0 || second.err != nil {
			t.Fatalf("planned recovery %+v admission %v", result, second.err)
		}
		launch(b, second.c, "confirmed")
		independent := startControl()
		if _, err := claim(a); !errors.Is(err, ErrNoWork) {
			t.Fatalf("reclaim during chat: %v", err)
		}
		exit := rt.stop(t, second.c)
		if err := b.FinishHostChat(ctx, second.c.RunID, HostChatResult{Status: "FAILED", ObservedExit: exit.ExitCode}); err != nil {
			t.Fatal(err)
		}
		gate := make(chan struct{})
		for _, s := range []*Store{a, b} {
			go func() { <-gate; c, err := claim(s); competing <- admission{c, err} }()
		}
		close(gate)
		winner, loser := <-competing, <-competing
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || !errors.Is(loser.err, ErrNoWork) || winner.c.Generation != old.Generation+1 || winner.c.RunID == old.RunID {
			t.Fatalf("reclaim %+v %+v", winner, loser)
		}
		if err := a.MarkStarting(ctx, old.Item.ID, old.RunID, old.Generation, "stale"); !errors.Is(err, ErrStaleGeneration) {
			t.Fatalf("stale start: %v", err)
		}
		launch(a, winner.c, "confirmed")
		if !slices.Equal(rt.effects, []string{"start " + chat.RunID, "start " + independent.RunID, "stop " + chat.RunID, "start " + winner.c.RunID}) {
			t.Fatal(rt.effects)
		}
	} else {
		if !slices.Equal(result.out.Reconciliation, []string{old.Item.ID}) || len(result.out.Requeued) != 0 || !errors.Is(second.err, ErrNoWork) {
			t.Fatalf("unsafe admission %+v after %+v", second, result)
		}
		blocked()
		if err := a.db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := b.db.Close(); err != nil {
			t.Fatal(err)
		}
		a, b = open(), open()
		blocked()
		if err := a.Resolve(ctx, old.Item.ID, old.Generation+1, StateFailed, "test", "wrong generation"); !errors.Is(err, ErrStaleGeneration) {
			t.Fatalf("wrong generation %v", err)
		}
		blocked()
		independent := startControl()
		blocked()
		want := []string{"start " + independent.RunID}
		if phase == "starting" {
			// No process was requested. The reconciler has verified absence.
			if err := a.Resolve(ctx, old.Item.ID, old.Generation, StateFailed, "test", "verified absent"); err != nil {
				t.Fatal(err)
			}
		} else {
			proof := rt.stop(t, old)
			blocked()
			if owned, err := a.RecoverRetainedResult(ctx, old.RunID, proof, false); err != nil || !owned {
				t.Fatalf("exit proof %v %v", owned, err)
			}
			want = []string{"start " + old.RunID, "start " + independent.RunID, "stop " + old.RunID}
		}
		next, err := other(b)
		if err != nil {
			t.Fatal(err)
		}
		launch(b, next, "confirmed")
		if !slices.Equal(rt.effects, append(want, "start "+next.RunID)) {
			t.Fatal(rt.effects)
		}
	}
	if rt.peak[chat.AgentID] != 1 || rt.peak["other"] != 1 {
		t.Fatalf("peak %v effects %v", rt.peak, rt.effects)
	}
}
