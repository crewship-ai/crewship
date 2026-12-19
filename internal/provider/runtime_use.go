package provider

import (
	"context"
	"errors"
	"slices"
	"sync"
)

var ErrRuntimeUseReleased = errors.New("runtime use reservation has been released")
var ErrRuntimeUseBusy = errors.New("runtime admission is waiting for an exclusive lifecycle change")
var ErrRuntimeUsesInvalidated = errors.New("revoked runtime users have not released their reservations")

type manualRuntimeStartKey struct{}

// WithManualRuntimeStart allows an idle replacement, but reports occupancy
// to the operator immediately. Agent runs still wait for work to drain.
func WithManualRuntimeStart(ctx context.Context) context.Context {
	return context.WithValue(ctx, manualRuntimeStartKey{}, true)
}

func ManualRuntimeStart(ctx context.Context) bool {
	manual, _ := ctx.Value(manualRuntimeStartKey{}).(bool)
	return manual
}

type runtimeUseNoWaitKey struct{}

// WithRuntimeUseNoWait prevents a synchronous child from waiting behind an
// activation that needs its parent to finish. It does not bypass the gate.
func WithRuntimeUseNoWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, runtimeUseNoWaitKey{}, true)
}

func RuntimeUseNoWait(ctx context.Context) bool {
	noWait, _ := ctx.Value(runtimeUseNoWaitKey{}).(bool)
	return noWait
}

// RuntimeUseGate separates concurrent users from exclusive lifecycle changes.
// Its zero value is usable. A queued writer closes admission to new users;
// cancellation releases the queue position. This is resource lifetime, not an
// authorization grant or proof that a recovered runtime is empty.
type RuntimeUseGate struct {
	mu             sync.Mutex
	readers        int
	writer         bool
	waitingWriters int
	invalidated    bool
	changed        chan struct{}
}

func (g *RuntimeUseGate) signalLocked() <-chan struct{} {
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.changed
}
func (g *RuntimeUseGate) notifyLocked() {
	if g.changed != nil {
		close(g.changed)
	}
	g.changed = make(chan struct{})
}

func (g *RuntimeUseGate) Use(ctx context.Context) (func(), error) { return g.UseNotify(ctx, nil) }

// UseNotify reports a blocked reader once, outside the gate mutex.
func (g *RuntimeUseGate) UseNotify(ctx context.Context, onWait func()) (func(), error) {
	g.mu.Lock()
	for {
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return nil, err
		}
		if g.invalidated {
			g.mu.Unlock()
			return nil, ErrRuntimeUsesInvalidated
		}
		if !g.writer && g.waitingWriters == 0 {
			g.readers++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					defer g.mu.Unlock()
					g.readers--
					if g.readers == 0 {
						g.invalidated = false
					}
					g.notifyLocked()
				})
			}, nil
		}
		if RuntimeUseNoWait(ctx) || ManualRuntimeStart(ctx) {
			g.mu.Unlock()
			return nil, ErrRuntimeUseBusy
		}
		changed := g.signalLocked()
		g.mu.Unlock()
		if onWait != nil {
			onWait()
			onWait = nil
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
}

// InvalidateUses prevents new work from reusing a revoked runtime while an
// old reservation can still issue commands against its container ID.
func (g *RuntimeUseGate) InvalidateUses() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.invalidated = g.readers != 0
	g.notifyLocked()
}

// CheckInvalidatedUses also protects callers already queued for setup when
// revocation invalidated their reservations.
func (g *RuntimeUseGate) CheckInvalidatedUses() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.invalidated {
		return ErrRuntimeUsesInvalidated
	}
	return nil
}

func (g *RuntimeUseGate) Exclusive(ctx context.Context) (func(), error) {
	g.mu.Lock()
	g.waitingWriters++
	g.notifyLocked()
	for {
		if err := ctx.Err(); err != nil {
			g.waitingWriters--
			g.notifyLocked()
			g.mu.Unlock()
			return nil, err
		}
		if !g.writer && g.readers == 0 {
			g.waitingWriters--
			g.writer = true
			g.mu.Unlock()
			return g.releaseWriter(), nil
		}
		changed := g.signalLocked()
		g.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		g.mu.Lock()
	}
}

// TryExclusive is for optional idle work, which must not jump an activation
// already queued or wait for live users to complete.
func (g *RuntimeUseGate) TryExclusive() (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writer || g.readers != 0 || g.waitingWriters != 0 {
		return nil, false
	}
	g.writer = true
	return g.releaseWriter(), true
}
func (g *RuntimeUseGate) releaseWriter() func() {
	var once sync.Once
	return func() { once.Do(func() { g.mu.Lock(); g.writer = false; g.notifyLocked(); g.mu.Unlock() }) }
}

type runtimeUseRefs struct {
	mu                  sync.Mutex
	refs                int
	crewID, containerID string
	release             func()
	network             *CrewRuntimeNetwork
}

// CrewRuntimeNetwork is the effective sidecar policy read while a runtime
// reservation is held. Deferred allowlist edits keep returning the old policy
// until the idle reconciler confirms that it applied the new one.
type CrewRuntimeNetwork struct {
	Mode                  string
	AllowedDomains        []string
	AllowPrivateEndpoints bool
}

func (n CrewRuntimeNetwork) ApplyTo(cfg *CrewConfig) {
	cfg.NetworkMode = n.Mode
	cfg.AllowedDomains = n.AllowedDomains
	cfg.AllowPrivateEndpoints = n.AllowPrivateEndpoints
}

// RuntimeUse pins one concrete runtime. Each retained handle is independently
// releasable; a detached invocation can outlive its caller without unlocking
// the runtime. Never copy a handle by value. It does not authorize execution.
type RuntimeUse struct {
	mu       sync.Mutex
	released bool
	state    *runtimeUseRefs
}

func NewRuntimeUse(crewID, containerID string, release func()) *RuntimeUse {
	return NewRuntimeUseWithNetwork(crewID, containerID, release, nil)
}

func NewRuntimeUseWithNetwork(crewID, containerID string, release func(), network *CrewRuntimeNetwork) *RuntimeUse {
	if network != nil {
		copy := *network
		copy.AllowedDomains = slices.Clone(network.AllowedDomains)
		network = &copy
	}
	return &RuntimeUse{state: &runtimeUseRefs{refs: 1, crewID: crewID, containerID: containerID, release: release, network: network}}
}

func (u *RuntimeUse) Network() (CrewRuntimeNetwork, bool) {
	if u == nil || u.state == nil || u.state.network == nil {
		return CrewRuntimeNetwork{}, false
	}
	n := *u.state.network
	n.AllowedDomains = slices.Clone(n.AllowedDomains)
	return n, true
}
func (u *RuntimeUse) ContainerID() string {
	if u == nil || u.state == nil {
		return ""
	}
	return u.state.containerID
}
func (u *RuntimeUse) Matches(crewID, containerID string) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return !u.released && u.state != nil && crewID != "" && containerID != "" && u.state.crewID == crewID && u.state.containerID == containerID
}
func (u *RuntimeUse) Retain() (*RuntimeUse, error) {
	if u == nil {
		return nil, ErrRuntimeUseReleased
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.released || u.state == nil {
		return nil, ErrRuntimeUseReleased
	}
	u.state.mu.Lock()
	u.state.refs++
	u.state.mu.Unlock()
	return &RuntimeUse{state: u.state}, nil
}
func (u *RuntimeUse) Release() {
	if u == nil {
		return
	}
	u.mu.Lock()
	if u.released || u.state == nil {
		u.mu.Unlock()
		return
	}
	u.released = true
	state := u.state
	state.mu.Lock()
	state.refs--
	last := state.refs == 0
	state.mu.Unlock()
	u.mu.Unlock()
	if last && state.release != nil {
		state.release()
	}
}

// CrewRuntimeUseProvider supports runtime acquisition whose lifetime spans
// preparation and execution. A bare EnsureCrewRuntime call supplies no such
// reservation and must not authorize automatic replacement of active work.
type CrewRuntimeUseProvider interface {
	AcquireCrewRuntimeUse(context.Context, CrewConfig) (*RuntimeUse, error)
	RetainCrewRuntimeUse(context.Context, string, string) (*RuntimeUse, error)
}

// CrewIdleStopper atomically excludes new runtime users while checking/stopping
// an idle container. Explicit operator force-stop is a separate operation.
type CrewIdleStopper interface {
	StopUnusedCrewRuntime(context.Context, string, string) (bool, error)
}
