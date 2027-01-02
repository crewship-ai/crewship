package orchestrator

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/provider"
)

// inventoryEmitter keeps container.snapshot entries with the run ID the real
// journal would take from the context.
type inventoryEmitter struct {
	mu      sync.Mutex
	entries []JournalEntry
	runIDs  []string
	written func() // runs before Emit returns, when set
}

func (e *inventoryEmitter) Emit(ctx context.Context, entry JournalEntry) (string, error) {
	if entry.Type == "container.snapshot" {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.entries = append(e.entries, entry)
		e.runIDs = append(e.runIDs, journal.RunIDFromContext(ctx))
		if e.written != nil {
			e.written()
		}
	}
	return "id", nil
}

func (e *inventoryEmitter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.entries)
}

// inventoryRig runs agents whose package listing stops until release is closed.
type inventoryRig struct {
	o         *Orchestrator
	container *covContainer
	journal   *inventoryEmitter
	probes    atomic.Int32
	started   chan struct{}
	release   chan struct{}
}

func newInventoryRig(t *testing.T) *inventoryRig {
	t.Helper()
	r := &inventoryRig{journal: &inventoryEmitter{}, started: make(chan struct{}, 8), release: make(chan struct{})}
	c := covNewRunContainer(covRunOpts{})
	base := c.route
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if !strings.Contains(covScript(cfg), "dpkg-query") {
			return base(cfg)
		}
		r.probes.Add(1)
		// Like an attached docker exec: the stream ignores the context.
		pr, pw := io.Pipe()
		go func() {
			<-r.release
			_, _ = pw.Write([]byte("git\t2.43.0-1\n"))
			_ = pw.Close()
		}()
		r.started <- struct{}{}
		return &provider.ExecResult{ExecID: "inventory", Reader: pr}, nil
	}
	r.container = c
	r.o = New(c, newLockedMemState(), covQuietLogger())
	r.o.SetJournal(r.journal)
	return r
}

func (r *inventoryRig) run(t *testing.T, agent string, after <-chan struct{}) {
	t.Helper()
	req := covRunReq()
	req.AgentID, req.RunID, req.ChatID = agent, "run-"+agent, "chat-"+agent
	req.InventoryAfter = after
	done := make(chan error, 1)
	go func() { done <- r.o.RunAgent(journal.WithRunID(context.Background(), req.RunID), req, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunAgent waited for the inventory")
	}
}

// runWithoutInventory is a run whose process may have started before it failed.
func (r *inventoryRig) runWithoutInventory(t *testing.T, agent string) {
	t.Helper()
	base := r.container.route
	r.container.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "claude") {
			return nil, fmt.Errorf("attach lost")
		}
		return base(cfg)
	}
	defer func() { r.container.route = base }()
	req := covRunReq()
	req.AgentID, req.RunID = agent, "run-"+agent
	if err := r.o.RunAgent(context.Background(), req, nil); err == nil {
		t.Error("the run was meant to fail")
	}
}

// changePackages makes the next inventory find a state it has not recorded.
func (r *inventoryRig) changePackages() {
	r.o.snapshotHashMu.Lock()
	defer r.o.snapshotHashMu.Unlock()
	clear(r.o.snapshotHashCache)
}

func (r *inventoryRig) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the inventory never started")
	}
}

func (r *inventoryRig) holds() int {
	r.o.mu.RLock()
	defer r.o.mu.RUnlock()
	return r.o.crews["crew1"].holds
}

func closedChan() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func TestDeferredInventoryFollowsSettledRun(t *testing.T) {
	r := newInventoryRig(t)
	settled := make(chan struct{})
	r.run(t, "a1", settled)
	if r.probes.Load() != 0 {
		t.Fatal("the inventory started before the caller settled the run")
	}
	close(settled)
	r.waitStarted(t)
	if r.holds() != 1 {
		t.Fatalf("container holds during the inventory = %d, want 1", r.holds())
	}
	close(r.release)
	r.o.snapshotWg.Wait()
	if r.holds() != 0 {
		t.Fatalf("container holds after the inventory = %d, want 0", r.holds())
	}
	if r.journal.count() != 1 {
		t.Fatalf("entries = %d, want 1", r.journal.count())
	}
	e := r.journal.entries[0]
	if e.AgentID != "a1" || r.journal.runIDs[0] != "run-a1" || e.Payload["run_id"] != "run-a1" || e.Refs["chat_id"] != "chat-a1" {
		t.Fatalf("entry does not name its run: %+v, context run %q", e, r.journal.runIDs[0])
	}

	r.run(t, "a2", closedChan())
	r.o.snapshotWg.Wait()
	if r.probes.Load() != 2 || r.journal.count() != 1 {
		t.Fatalf("unchanged packages: %d probes, %d entries, want 2 and 1", r.probes.Load(), r.journal.count())
	}
}

func TestDeferredInventoryDoesNotNameARunOvertakenByAnother(t *testing.T) {
	r := newInventoryRig(t)
	r.run(t, "a1", closedChan())
	r.waitStarted(t)
	r.run(t, "a2", closedChan()) // ends while a1's inventory still reads
	close(r.release)
	r.o.snapshotWg.Wait()
	if r.journal.count() != 1 {
		t.Fatalf("entries = %d, want the changed state once", r.journal.count())
	}
	e := r.journal.entries[0]
	_, hasRun := e.Payload["run_id"]
	_, hasChat := e.Refs["chat_id"]
	if e.AgentID != "" || e.MissionID != "" || r.journal.runIDs[0] != "" || hasRun || hasChat {
		t.Fatalf("state read after a newer run started is attributed: %+v, context run %q", e, r.journal.runIDs[0])
	}
	if e.CrewID != "crew1" || e.Refs["container_id"] != covRunReq().ContainerID {
		t.Fatalf("entry lost its container: %+v", e)
	}
}

func TestInventoryWithoutChannelEndsBeforeRunAgentReturns(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	r.run(t, "a1", nil)
	if r.journal.count() != 1 {
		t.Fatalf("entries when RunAgent returned = %d, want 1", r.journal.count())
	}
}

func TestDeferredInventorySkipsStrictContentPrivacy(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	req := covRunReq().WithStrictContentPrivacy()
	req.InventoryAfter = closedChan()
	_ = r.o.RunAgent(t.Context(), req, nil)
	r.o.snapshotWg.Wait()
	if r.probes.Load() != 0 || r.journal.count() != 0 {
		t.Fatalf("private run was inventoried: %d probes, %d entries", r.probes.Load(), r.journal.count())
	}
}

func TestStopAcceptingEndsDeferredInventories(t *testing.T) {
	r := newInventoryRig(t)
	defer close(r.release)
	r.run(t, "a1", closedChan())
	r.waitStarted(t)                    // reading a stream that never ends
	r.run(t, "a2", closedChan())        // queued behind it
	r.run(t, "a3", make(chan struct{})) // its caller never settles
	start := time.Now()
	r.o.StopAccepting()
	if took := time.Since(start); took >= snapshotStopTimeout {
		t.Fatalf("shutdown waited %s", took)
	}
	if r.holds() != 0 || r.journal.count() != 0 {
		t.Fatalf("after shutdown: %d holds, %d entries, want none", r.holds(), r.journal.count())
	}
}

// Missing sources of a cut-off inventory must not read as removed packages.
func TestInventoryCutOffByDeadlineIsNotRecorded(t *testing.T) {
	orig := snapshotProbeTimeout
	snapshotProbeTimeout = 100 * time.Millisecond
	defer func() { snapshotProbeTimeout = orig }()
	r := newInventoryRig(t)
	defer close(r.release)
	r.run(t, "a1", nil) // os-release answers, the package listing hangs
	if r.probes.Load() != 1 || r.journal.count() != 0 {
		t.Fatalf("%d probes, %d entries, want 1 and 0", r.probes.Load(), r.journal.count())
	}
}

// The bookkeeping between the end of the process and the end of RunAgent takes
// time. A run admitted meanwhile is newer than the one that ended.
func TestInventoryDoesNotNameARunOvertakenDuringItsBookkeeping(t *testing.T) {
	for _, deferred := range []bool{true, false} {
		t.Run(fmt.Sprintf("deferred=%v", deferred), func(t *testing.T) {
			r := newInventoryRig(t)
			close(r.release)
			req := covRunReq()
			req.AgentID, req.RunID, req.ChatID = "a1", "run-a1", "chat-a1"
			if deferred {
				req.InventoryAfter = closedChan()
			}
			req.OnExecTerminal = func(int) {
				r.run(t, "a2", make(chan struct{})) // its own inventory never starts
			}
			if err := r.o.RunAgent(journal.WithRunID(context.Background(), req.RunID), req, nil); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); r.journal.count() == 0 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			r.o.StopAccepting()
			if r.journal.count() != 1 {
				t.Fatalf("entries = %d, want 1", r.journal.count())
			}
			if e := r.journal.entries[0]; e.AgentID != "" || e.Payload["run_id"] != nil {
				t.Fatalf("state after a2 is attributed to %q, run %v", e.AgentID, e.Payload["run_id"])
			}
		})
	}
}

func TestYieldCrewInventoriesReleasesTheContainer(t *testing.T) {
	r := newInventoryRig(t)
	r.run(t, "a1", closedChan())
	r.waitStarted(t)
	r.run(t, "a2", make(chan struct{})) // still waits for its caller

	r.o.YieldCrewInventories(t.Context(), "another-crew")
	if r.holds() != 2 {
		t.Fatalf("holds = %d after another crew's teardown, want 2", r.holds())
	}
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	r.o.YieldCrewInventories(short, "crew1")
	if r.holds() != 1 {
		t.Fatalf("holds = %d, want only the probe in progress", r.holds())
	}
	execs := len(r.container.snapshotCalls())
	close(r.release)
	r.o.YieldCrewInventories(t.Context(), "crew1")
	if r.holds() != 0 || r.journal.count() != 0 {
		t.Fatalf("after the teardown: %d holds, %d entries, want none", r.holds(), r.journal.count())
	}
	if got := len(r.container.snapshotCalls()); got != execs {
		t.Fatalf("%d more probes started after the teardown asked to stop", got-execs)
	}
}

// replyHook starts another run while a1's reply is being journaled.
type replyHook struct {
	*inventoryEmitter
	once sync.Once
	hook func()
}

func (e *replyHook) Emit(ctx context.Context, entry JournalEntry) (string, error) {
	if entry.Type == "chat.agent_response" && entry.AgentID == "a1" {
		e.once.Do(e.hook)
	}
	return e.inventoryEmitter.Emit(ctx, entry)
}

func TestInventoryDoesNotNameARunOvertakenWhileItsReplyIsJournaled(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	inventory := r.container.route
	agent := covNewRunContainer(covRunOpts{stream: `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n"}).route
	r.container.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(covScript(cfg), "dpkg-query") {
			return inventory(cfg)
		}
		return agent(cfg)
	}
	overtaken := false
	r.o.SetJournal(&replyHook{inventoryEmitter: r.journal, hook: func() {
		overtaken = true
		r.run(t, "a2", make(chan struct{})) // its own inventory never starts
	}})
	r.run(t, "a1", nil)
	r.o.StopAccepting()
	if !overtaken || r.journal.count() != 1 {
		t.Fatalf("overtaken %v, entries %d, want true and 1", overtaken, r.journal.count())
	}
	if e := r.journal.entries[0]; e.AgentID != "" || e.Payload["run_id"] != nil {
		t.Fatalf("state after a2 is attributed to %q, run %v", e.AgentID, e.Payload["run_id"])
	}
}

// A dropped inventory leaves its run's packages to the next one, which must not
// credit them to its own run. Once the state is known, runs are named again.
func TestInventoryAfterADroppedOneNamesNoRun(t *testing.T) {
	for name, drop := range map[string]func(*testing.T, *inventoryRig){
		"refused teardown": func(t *testing.T, r *inventoryRig) {
			r.run(t, "a1", make(chan struct{}))
			r.o.YieldCrewInventories(t.Context(), "crew1")
			close(r.release)
		},
		"deadline": func(t *testing.T, r *inventoryRig) {
			orig := snapshotProbeTimeout
			snapshotProbeTimeout = 100 * time.Millisecond
			r.run(t, "a1", nil)
			snapshotProbeTimeout = orig
			close(r.release)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInventoryRig(t)
			drop(t, r)
			r.run(t, "a2", nil)
			if r.journal.count() != 1 {
				t.Fatalf("entries = %d, want 1", r.journal.count())
			}
			if e := r.journal.entries[0]; e.AgentID != "" || e.Payload["run_id"] != nil {
				t.Fatalf("a1's packages are attributed to %q, run %v", e.AgentID, e.Payload["run_id"])
			}
			r.o.snapshotHashMu.Lock()
			clear(r.o.snapshotHashCache) // as if a3 changed the packages
			r.o.snapshotHashMu.Unlock()
			r.run(t, "a3", nil)
			if r.journal.count() != 2 || r.journal.entries[1].AgentID != "a3" {
				t.Fatalf("a3's change is not attributed to it: %+v", r.journal.entries)
			}
		})
	}
}

type stoppableContainer struct {
	*covContainer
	stop func(context.Context, string)
}

func (c *stoppableContainer) SetOptionalRuntimeUseStopper(fn func(context.Context, string)) {
	c.stop = fn
}

func TestNewLetsTeardownStopInventories(t *testing.T) {
	c := &stoppableContainer{covContainer: covNewRunContainer(covRunOpts{})}
	r := newInventoryRig(t)
	r.o = New(c, newLockedMemState(), covQuietLogger())
	if c.stop == nil {
		t.Fatal("the provider cannot ask for inventories to stop")
	}
	r.run(t, "a1", make(chan struct{}))
	c.stop(t.Context(), "crew1")
	if r.holds() != 0 {
		t.Fatalf("holds = %d after the provider asked to stop, want 0", r.holds())
	}
}

// Two runs shared the container, so the packages can be the work of either,
// whichever started or ended first.
func TestInventoryNamesNoRunThatSharedTheContainer(t *testing.T) {
	for _, first := range []string{"outer", "inner"} {
		t.Run(first+" run inventoried first", func(t *testing.T) {
			r := newInventoryRig(t)
			close(r.release)
			inventory := r.container.route
			agent := covNewRunContainer(covRunOpts{stream: `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n"}).route
			r.container.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if strings.Contains(covScript(cfg), "dpkg-query") {
					return inventory(cfg)
				}
				return agent(cfg)
			}
			innerAfter := make(chan struct{})
			if first == "inner" {
				innerAfter = nil
			}
			req := covRunReq()
			req.AgentID, req.RunID, req.ChatID = "outer", "run-outer", "chat-outer"
			var once sync.Once
			overlapped := false
			err := r.o.RunAgent(journal.WithRunID(context.Background(), req.RunID), req, func(AgentEvent) {
				once.Do(func() { overlapped = true; r.run(t, "inner", innerAfter) }) // the outer run still writes
			})
			if err != nil {
				t.Fatal(err)
			}
			r.o.StopAccepting()
			if !overlapped || r.journal.count() != 1 {
				t.Fatalf("overlapped %v, entries %d, want true and 1", overlapped, r.journal.count())
			}
			if e := r.journal.entries[0]; e.AgentID != "" || e.Payload["run_id"] != nil {
				t.Fatalf("shared work is attributed to %q, run %v", e.AgentID, e.Payload["run_id"])
			}
		})
	}
}

// A run that takes no inventory leaves its packages to the next one.
func TestInventoryAfterARunWithoutOneNamesNoRun(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	req := covRunReq()
	_, leave := r.o.enterContainer(req.ContainerID)
	leave()
	r.run(t, "a1", nil)
	if r.journal.count() != 1 || r.journal.entries[0].AgentID != "a1" {
		t.Fatalf("a run alone in the container is not named: %+v", r.journal.entries)
	}
	r.runWithoutInventory(t, "a2")
	r.changePackages()
	r.run(t, "a3", nil)
	if r.journal.count() != 2 || r.journal.entries[1].AgentID != "" {
		t.Fatalf("a2's packages are attributed: %+v", r.journal.entries[1:])
	}
}

// a2 ends without an inventory while a1's is being written. Finishing a1's must
// not forget that a2's packages are still unrecorded.
func TestInventoryKeepsARunMissedWhileItIsWritten(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	r.journal.written = func() { r.runWithoutInventory(t, "a2") }
	r.run(t, "a1", nil)
	r.journal.written = nil
	r.changePackages()
	r.run(t, "a3", nil)
	if r.journal.count() != 2 || r.journal.entries[1].AgentID != "" || r.journal.entries[1].Payload["run_id"] != nil {
		t.Fatalf("a2's packages are attributed: %+v", r.journal.entries)
	}
	// a3's inventory settled the matter, so the next run is named again.
	r.changePackages()
	r.run(t, "a4", nil)
	if r.journal.count() != 3 || r.journal.entries[2].AgentID != "a4" {
		t.Fatalf("a run alone in the container is not named: %+v", r.journal.entries[2:])
	}
}

// a2 runs and is inventoried before a1's reply is saved, so a1's packages are
// first found by a2's inventory.
func TestInventoryNamesNoRunWhileAnEarlierOneWaits(t *testing.T) {
	r := newInventoryRig(t)
	close(r.release)
	settled := make(chan struct{})
	r.run(t, "a1", settled)
	r.run(t, "a2", nil)
	close(settled)
	r.o.snapshotWg.Wait()
	if r.journal.count() != 1 || r.journal.entries[0].AgentID != "" || r.journal.entries[0].Payload["run_id"] != nil {
		t.Fatalf("a1's packages are attributed: %+v", r.journal.entries)
	}
}

// Between the saved reply and its turn at the container, an inventory can still
// be overtaken, so its run stays counted until it holds the lock. It is not
// counted during the probe: a run that starts then can be told apart.
func TestDeferredInventoryCountsItsRunUntilItHoldsTheLock(t *testing.T) {
	r := newInventoryRig(t)
	id := covRunReq().ContainerID
	active := func() int {
		runs := r.o.runsIn(id)
		runs.mu.Lock()
		defer runs.mu.Unlock()
		return runs.active
	}
	lock := r.o.snapshotLock(id)
	lock.Lock()
	r.run(t, "a1", closedChan())
	for range 50 {
		if active() != 1 {
			lock.Unlock()
			t.Fatal("a run could start unnoticed and be inventoried first")
		}
		time.Sleep(time.Millisecond)
	}
	lock.Unlock()
	r.waitStarted(t)
	if n := active(); n != 0 {
		t.Fatalf("runs counted during the probe = %d, want 0", n)
	}
	close(r.release)
	r.o.snapshotWg.Wait()
}
