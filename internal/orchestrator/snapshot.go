package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/containerstate"
	"github.com/crewship-ai/crewship/internal/provider"
)

// snapshotLock returns the per-container mutex used to serialize concurrent
// recordContainerSnapshot calls for the same containerID. Locks are created
// lazily and never deleted; the map grows by one entry per container the
// orchestrator has ever seen, which is bounded by container lifecycle (one
// entry per crew on a given host).
func (o *Orchestrator) snapshotLock(containerID string) *sync.Mutex {
	o.snapshotInFlightMu.Lock()
	defer o.snapshotInFlightMu.Unlock()
	if m, ok := o.snapshotInFlight[containerID]; ok {
		return m
	}
	m := &sync.Mutex{}
	o.snapshotInFlight[containerID] = m
	return m
}

// snapshotProbeTimeout bounds the four exec calls that capture the
// container's actual installed-package state. Three execs of dpkg-query
// / pip / npm against a healthy container finish in well under a
// second; capping at 30s means a hung probe (broken binary, frozen
// container) can't block the run-completion path indefinitely.
//
// `var` not `const` so a test can override it with a sub-second value
// to exercise the hang-resilience path without adding 30s to the suite.
var snapshotProbeTimeout = 30 * time.Second

// snapshotStopTimeout bounds how long shutdown waits for cancelled inventories.
const snapshotStopTimeout = 2 * time.Second

// inventoryYieldTimeout bounds how long a container teardown waits for an
// inventory to finish the probe it is in.
const inventoryYieldTimeout = 5 * time.Second

// snapshotRun is the run an inventory follows.
type snapshotRun struct {
	endedAt time.Time
	// number is the run's place among the runs started in its container. A
	// higher count after the probe means another run may have changed the
	// packages, during this run or after it.
	number uint64
	// shared is set when another run was in the container at its start.
	shared bool
	// locked, when set, is called once the inventory holds the container's
	// snapshot lock.
	locked func()
}

// containerRuns counts the runs started in one container and those still in it.
type containerRuns struct {
	mu      sync.Mutex
	started uint64
	active  int
}

func (o *Orchestrator) runsIn(containerID string) *containerRuns {
	r, _ := o.containerRuns.LoadOrStore(containerID, new(containerRuns))
	return r.(*containerRuns)
}

// enterContainer registers a run. Call leave once its process can no longer
// change the container.
func (o *Orchestrator) enterContainer(containerID string) (run snapshotRun, leave func()) {
	r := o.runsIn(containerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	run.shared = r.active > 0
	r.started++
	run.number = r.started
	return run, r.stay()
}

// stay counts one more run as active until leave. The caller holds mu.
func (r *containerRuns) stay() (leave func()) {
	r.active++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	})
}

// aloneIn reports whether no other run has been in the container since the
// run started.
func (o *Orchestrator) aloneIn(containerID string, run snapshotRun) bool {
	r := o.runsIn(containerID)
	r.mu.Lock()
	defer r.mu.Unlock()
	return !run.shared && r.started == run.number
}

// deferredInventory is one inventory running after its run. yield asks it to
// stop before the next probe; done is closed once it released the container.
type deferredInventory struct {
	yield context.CancelFunc
	done  chan struct{}
}

// yieldingContainer starts no further probe once yield is done. A probe that
// already runs finishes, so no process stays behind in the container.
type yieldingContainer struct {
	provider.ContainerProvider
	yield context.Context
}

func (c yieldingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if c.yield.Err() != nil {
		return nil, errors.New("container inventory stopped")
	}
	return c.ContainerProvider.Exec(ctx, cfg)
}

// deferContainerSnapshot takes the inventory after the caller of RunAgent has
// settled the run (req.InventoryAfter). The run's admission is released
// meanwhile, so the next turn does not wait either; the container itself stays
// reserved against the reaper and against replacement until the probe ends.
//
// One deadline covers the wait for the container's snapshot lock and the
// probe, so inventories of a container that no longer answers cannot queue up.
func (o *Orchestrator) deferContainerSnapshot(ctx context.Context, req AgentRunRequest, run snapshotRun, use *provider.RuntimeUse) {
	if req.ContainerID == "" || o.container == nil {
		return
	}
	// Under mu with accepting, so no Add can follow the Wait in shutdown.
	o.mu.RLock()
	accepting := o.accepting
	if accepting {
		o.snapshotWg.Add(1)
	}
	o.mu.RUnlock()
	if !accepting {
		return
	}
	// Until this inventory holds the snapshot lock, another run's could find
	// this run's packages first.
	runs := o.runsIn(req.ContainerID)
	runs.mu.Lock()
	leave := runs.stay()
	runs.mu.Unlock()
	run.locked = leave
	releaseCrew := o.RetainCrewContainer(req.CrewID, req.ContainerID)
	held, _ := use.Retain() // nil when the provider has no reservations
	yieldCtx, yield := context.WithCancel(o.snapshotCtx)
	inventory := &deferredInventory{yield: yield, done: make(chan struct{})}
	o.snapshotInFlightMu.Lock()
	o.deferredInventories[inventory] = req.CrewID
	o.snapshotInFlightMu.Unlock()
	go func() {
		defer o.snapshotWg.Done()
		defer leave()
		defer func() {
			yield()
			// The hold first: whoever gets the container next checks it.
			releaseCrew()
			held.Release()
			o.snapshotInFlightMu.Lock()
			delete(o.deferredInventories, inventory)
			o.snapshotInFlightMu.Unlock()
			close(inventory.done)
		}()
		select {
		case <-req.InventoryAfter:
		case <-yieldCtx.Done():
			o.missedInventories.Store(req.ContainerID, true)
			return
		}
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotProbeTimeout)
		defer cancel()
		defer context.AfterFunc(o.snapshotCtx, cancel)()
		o.captureContainerSnapshot(probeCtx, yieldCtx, req, req.ContainerID, run)
	}()
}

// YieldCrewInventories ends the inventories that still reserve the crew's
// container after their runs, so an explicit restart or removal is not refused
// because of them. It waits for the probe in progress, within
// inventoryYieldTimeout; the provider then decides whether the container is
// free. The next run takes a new inventory.
func (o *Orchestrator) YieldCrewInventories(ctx context.Context, crewID string) {
	ctx, cancel := context.WithTimeout(ctx, inventoryYieldTimeout)
	defer cancel()
	var stopping []*deferredInventory
	o.snapshotInFlightMu.Lock()
	for inventory, crew := range o.deferredInventories {
		if crew == crewID {
			inventory.yield()
			stopping = append(stopping, inventory)
		}
	}
	o.snapshotInFlightMu.Unlock()
	for _, inventory := range stopping {
		select {
		case <-inventory.done:
		case <-ctx.Done():
			return
		}
	}
}

// stopDeferredSnapshots cancels inventories still running and waits briefly
// for them, so none writes into a journal that is being closed. A dropped one
// is not lost state: the dedup cache is in memory, so the first inventory
// after the restart is written again.
func (o *Orchestrator) stopDeferredSnapshots() {
	if o.snapshotCancel == nil {
		return
	}
	o.snapshotCancel()
	done := make(chan struct{})
	go func() { o.snapshotWg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(snapshotStopTimeout):
		o.logger.Warn("container inventories did not stop in time", "timeout", snapshotStopTimeout)
	}
}

// recordContainerSnapshot probes the container's actual installed package
// state (apt + pip + npm + os-release) and emits a container.snapshot
// journal entry — but only when the resulting hash differs from the last
// snapshot for the same container. This makes the journal a real "what
// changed" log instead of a noisy heartbeat: on a quiet session that
// installed nothing, no entry is written.
//
// Best-effort: every failure is swallowed (debug-logged). Failing the
// probe must never block agent run completion — a missing snapshot is
// strictly less bad than a successful run that crewshipd reports as
// failed because the post-hook panicked.
//
// An entry names the run (agent, mission, chat, trace) only when no other run
// was in the container from that run's start to the end of the probe.
// Otherwise the state may be the other run's work, and the entry describes the
// container alone. The same holds after a run without a completed inventory:
// its packages are found only now. Both are known only since the server
// started.
func (o *Orchestrator) recordContainerSnapshot(ctx context.Context, req AgentRunRequest, containerID string, run snapshotRun) {
	// Decouple from the request ctx so a user cancelling chat right at
	// run-end doesn't cancel the snapshot probe (snapshot survives the
	// "I clicked Stop" case).
	o.captureContainerSnapshot(context.WithoutCancel(ctx), context.Background(), req, containerID, run)
}

func (o *Orchestrator) captureContainerSnapshot(ctx, yield context.Context, req AgentRunRequest, containerID string, run snapshotRun) {
	if containerID == "" || o.container == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			o.logger.Debug("container snapshot probe panicked", "container_id", containerID, "panic", r)
		}
	}()

	// Serialize concurrent snapshot attempts on the same container.
	// Without this, N goroutines that all hit run-completion at the same
	// instant each pass the cache check before any of them stores a hash,
	// and every goroutine emits a duplicate container.snapshot entry.
	// The per-container lock means the first goroutine probes/emits/stores
	// while the rest queue, then short-circuit on the cached hash.
	// Different containers don't block each other.
	lock := o.snapshotLock(containerID)
	lock.Lock()
	defer lock.Unlock()
	if run.locked != nil {
		run.locked()
	}

	// Taken before the probe: a run that ends without an inventory from here on
	// sets it again, and this inventory must not clear that.
	_, missed := o.missedInventories.LoadAndDelete(containerID)
	known := false // the journal has the state this inventory read
	defer func() {
		if !known {
			o.missedInventories.Store(containerID, true)
		}
	}()

	// A hard upper bound, so a hung dpkg-query / npm ls can't wedge run
	// completion.
	probeCtx, cancel := context.WithTimeout(ctx, snapshotProbeTimeout)
	defer cancel()

	snap, err := containerstate.Capture(probeCtx, yieldingContainer{o.container, yield}, containerID)
	if err != nil {
		o.logger.Debug("container snapshot capture failed", "container_id", containerID, "error", err)
		return
	}
	if err := errors.Join(probeCtx.Err(), yield.Err()); err != nil {
		// The sources cut off by the deadline, a teardown or shutdown are
		// missing, not empty; recording them would report every package as
		// removed.
		o.logger.Debug("container snapshot incomplete", "container_id", containerID, "error", err)
		return
	}
	capturedAt := time.Now().UTC()
	attributed := !missed && o.aloneIn(containerID, run)

	hash := snap.Hash()
	// Atomic claim under the lock: skip if (a) an identical snapshot was
	// already emitted, or (b) another goroutine is already in-flight
	// emitting THIS SAME hash. A goroutine with a *different* hash from
	// the in-flight one falls through and emits — different hashes
	// represent real state changes that must not be silently dropped.
	// The fall-through caller does NOT overwrite the in-flight caller's
	// pending entry; only an empty slot is claimed, so the original
	// dedup contract for the original hash stays intact.
	o.snapshotHashMu.Lock()
	if prev, seen := o.snapshotHashCache[containerID]; seen && prev == hash {
		o.snapshotHashMu.Unlock()
		known = true
		return
	}
	existing, hasPending := o.snapshotPending[containerID]
	if hasPending && existing == hash {
		o.snapshotHashMu.Unlock()
		return
	}
	claimed := !hasPending
	if claimed {
		o.snapshotPending[containerID] = hash
	}
	o.snapshotHashMu.Unlock()
	defer func() {
		// Release only OUR pending claim. If we didn't claim (a
		// different-hash emit was already in-flight), don't touch
		// snapshotPending at all — the original owner's defer will
		// clean it up. The hash is published via snapshotHashCache
		// only on a successful emit (see below), so a failure here
		// leaves no entry and the next caller retries — preserving
		// the existing "failed-emit doesn't poison the dedup cache"
		// invariant.
		if !claimed {
			return
		}
		o.snapshotHashMu.Lock()
		if o.snapshotPending[containerID] == hash {
			delete(o.snapshotPending, containerID)
		}
		o.snapshotHashMu.Unlock()
	}()

	payload := map[string]any{
		"hash": hash,
		"apt":  snap.APT,
		"pip":  snap.Pip,
		"npm":  snap.Npm,
		"os":   snap.OS,
		"errs": snap.Errs,
		"counts": map[string]int{
			"apt": len(snap.APT),
			"pip": len(snap.Pip),
			"npm": len(snap.Npm),
		},
		"captured_at": capturedAt.Format(time.RFC3339Nano),
	}
	summary := fmt.Sprintf("crew %s container snapshot: %d apt + %d pip + %d npm",
		req.CrewSlug, len(snap.APT), len(snap.Pip), len(snap.Npm))

	// Emit with the same uncancelled bounded ctx as the probe — a caller
	// cancelling chat at end-of-run must not stop the journal write
	// either, otherwise the next agent run finds a stale prev-hash and
	// re-attempts the same emit.
	emitCtx, emitCancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotProbeTimeout)
	defer emitCancel()

	entry := JournalEntry{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		Type:        "container.snapshot",
		Severity:    "info",
		ActorType:   "system",
		ActorID:     containerID,
		Summary:     summary,
		Payload:     payload,
		Refs:        map[string]any{"container_id": containerID},
	}
	if attributed {
		entry.AgentID, entry.MissionID = req.AgentID, req.MissionID
		entry.Refs["chat_id"] = req.ChatID
		payload["run_id"] = req.RunID
		payload["run_ended_at"] = run.endedAt.Format(time.RFC3339Nano)
	} else {
		// The journal fills run, mission and span from the context.
		var cancelDetached context.CancelFunc
		emitCtx, cancelDetached = context.WithTimeout(context.Background(), snapshotProbeTimeout)
		defer cancelDetached()
	}
	if _, err := o.getJournal().Emit(emitCtx, entry); err != nil {
		// Don't poison the dedup cache: leaving prev (or absence) intact
		// means the next run with the same state retries the emit. A
		// successful write is the only signal that this snapshot really
		// reached the journal.
		o.logger.Debug("container snapshot emit failed",
			"container_id", containerID, "error", err)
		return
	}

	known = true
	// Emit succeeded — now safe to record the hash so subsequent runs
	// with identical state can short-circuit.
	o.snapshotHashMu.Lock()
	o.snapshotHashCache[containerID] = hash
	o.snapshotHashMu.Unlock()
}
