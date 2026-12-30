// Package behaviorhook wires the F4.2 behavior evaluator into the
// hooks.EventPostToolCall dispatch path with a per-crew sampling
// frequency. The hook handler is *not* registered as a row in
// hooks_config — F4.2 is a platform feature, not an operator-authored
// hook — but it shares the same BlockedError contract so the existing
// dispatcher's Block semantics work without modification.
//
// Usage from the orchestrator's tool-call site:
//
//	if h := behaviorhook.Get(); h != nil {
//	    sample, err := h.MaybeEvaluate(ctx, ec)
//	    if err == nil && sample != nil {
//	        routeSampledVerdict(sample, ec) // persist + surface per PolicyDecision
//	        if sample.Blocked != nil {
//	            return sample.Blocked // bubbles up; caller treats as a tool-call abort
//	        }
//	    }
//	}
//
// MaybeEvaluate is the sampling gate: it returns nil for most calls (the
// bulk of tool calls are NOT sampled) and only fires the LLM when the
// per-crew counter wraps around the sampling interval. The default sampling
// rate is 1 in DefaultSampleEvery.
//
// A caller that knows the workspace's own cadence — the post-tool-call
// observer, which reads the governance row per observation anyway —
// passes it in via MaybeEvaluateEvery instead, so an operator's edit
// applies to the next tool call rather than the next restart.
//
// Concurrency: Hook is safe for concurrent use. The per-crew counter
// is keyed by crew_id; a sync.Map is good enough for the hot path
// (low cardinality, lock-free reads).
//
// Persistence: this package does NOT write to the DB. The keeper API
// handler in internal/api/keeper_phase2.go (C.9) is the persistence
// layer; this hook is the *trigger*. We deliberately keep the
// evaluator call here synchronous + low-rate so blocking semantics
// (mode=block × strict/guided × DENY) can interrupt the next tool
// call deterministically.
package behaviorhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/crewship-ai/crewship/internal/hooks"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/policy"
)

// DefaultSampleEvery: fire the evaluator every Nth tool call per crew.
// PRD §6 F4.2 specifies "default every 5th call". This is the cadence a
// caller gets when it has no per-workspace setting to hand in; the
// workspace-level override arrives per call via MaybeEvaluateEvery.
//
// Exported so the config layer can render "5 (default)" and pin its own
// governance.DefaultBehaviorSampleEvery against it — two copies of this
// number that can drift is how a setting starts lying about what it does.
const DefaultSampleEvery = 5

// Hook bundles the evaluator + policy resolver + sampling state.
type Hook struct {
	ev          *gatekeeper.BehaviorEvaluator
	policy      *policy.Resolver
	logger      *slog.Logger
	sampleEvery atomic.Int64
	mu          sync.Mutex
	counters    map[string]*atomic.Int64 // crew_id -> tool-call counter
	judged      Judged
}

// Judged names the agent and the crew of a tool call for the model, and says
// whom the call is billed to. An event carries only their IDs.
type Judged func(ctx context.Context, workspaceID, crewID, agentID string) keeper.Judged

// WithJudged sets the lookup. A hook without one judges "an agent" and bills
// the crew. Call it before the hook is installed.
func (h *Hook) WithJudged(f Judged) *Hook {
	h.judged = f
	return h
}

// New constructs a Hook. ev + policyResolver are required; nil-checks
// surface as ErrNotConfigured at MaybeEvaluate time so callers can
// keep using the hook as a soft dependency.
func New(ev *gatekeeper.BehaviorEvaluator, policyResolver *policy.Resolver, logger *slog.Logger) *Hook {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Hook{
		ev:       ev,
		policy:   policyResolver,
		logger:   logger,
		counters: map[string]*atomic.Int64{},
	}
	h.sampleEvery.Store(DefaultSampleEvery)
	return h
}

// SetSampleEvery overrides the INSTANCE-WIDE fallback cadence — the one
// used when a call arrives without a workspace cadence of its own. Pass
// <=0 to disable sampling entirely (the hook becomes a no-op). Useful
// for load tests and for embedded wirings with no governance row.
//
// This is deliberately not the workspace surface: the hook is a
// process-wide singleton shared by every workspace, so a value stored
// here would apply one workspace's policy to all of them. The
// per-workspace cadence is passed per call — see MaybeEvaluateEvery.
func (h *Hook) SetSampleEvery(every int64) {
	if every < 0 {
		every = 0
	}
	h.sampleEvery.Store(every)
}

// ErrNotConfigured is returned when MaybeEvaluate is called on a Hook
// whose dependencies (evaluator or policy resolver) were nil at
// construction. The caller should treat this as "skip behavior
// monitoring" rather than "abort the tool call".
var ErrNotConfigured = errors.New("behaviorhook: evaluator or policy resolver not configured")

// Sample is the outcome of one SAMPLED evaluation — everything the caller
// needs to route the verdict, not just the block signal.
//
// Before #2575 the hook answered (*BlockedError, fired) and nothing else, so
// the only verdict the sampled path could act on was a block-mode DENY. WARN
// and ESCALATE — verdicts the evaluator produced, with a PolicyDecision that
// said "inbox item" or "journal" — were returned and discarded: no inbox row,
// no notification, no journal entry. The watchdog sampled traffic and then
// dropped most of what it learned.
//
// Verdict is nil when the evaluator itself failed (fail-soft: nothing was
// learned, so there is nothing to route); Blocked is non-nil exactly when
// block mode flags the verdict. It is journaled and stops no tool call.
type Sample struct {
	// Verdict is the evaluator's full result — decision, reason, risk, and the
	// pre-computed PolicyDecision that says where the verdict belongs
	// (journal-only, inbox, or blocking inbox). Nil on an evaluator error.
	Verdict *gatekeeper.BehaviorReviewResult
	// Blocked is what block mode flags: DENY in block mode at any level, or ESCALATE in block mode × strict/guided, or the
	// fail-closed policy-resolve error.
	Blocked *hooks.BlockedError
}

// MaybeEvaluate is the sampling gate. Returns a nil Sample for the common
// case (this call was not sampled). A non-nil Sample means the evaluator ran
// (or the policy resolve failed closed): route Verdict to the journal/inbox
// per its PolicyDecision, and journal a non-nil Blocked.
//
// The block path returns a *hooks.BlockedError so the orchestrator
// can reuse its existing errors.As(*hooks.BlockedError) detection
// without a parallel error type — keeps the "what does the agent see"
// surface uniform across operator-authored hooks and platform hooks.
func (h *Hook) MaybeEvaluate(ctx context.Context, ec hooks.EventContext) (*Sample, error) {
	return h.MaybeEvaluateEvery(ctx, ec, 0)
}

// MaybeEvaluateEvery is MaybeEvaluate with the sampling cadence supplied
// by the caller — the per-workspace setting (#1001 M3).
//
// The cadence is a PARAMETER, not state on the Hook, for two reasons:
//
//   - The Hook is a process-wide singleton shared by every workspace, so
//     any cadence stored on it is one workspace's policy applied to all.
//   - A value captured at construction is a value that needs a restart.
//     That is #1556 exactly — the aux provider copied by value into the
//     executors at boot — one subsystem over. The one production caller
//     already reads the governance row per observation (it must, to know
//     the watchdog is on at all), so passing the cadence out of that same
//     read costs nothing and cannot go stale.
//
// every <= 0 means "the caller has no workspace cadence": the hook's own
// instance-wide fallback applies (DefaultSampleEvery unless SetSampleEvery
// changed it, and a fallback of <=0 still disables the hook).
//
// The returned error is ErrNotConfigured when the hook's dependencies are
// missing — kept as an error (rather than a Sample field) because it
// describes the HOOK, not the sample, and the caller's correct reaction is
// to skip monitoring entirely rather than to route anything.
func (h *Hook) MaybeEvaluateEvery(ctx context.Context, ec hooks.EventContext, every int64) (*Sample, error) {
	if h.ev == nil || h.policy == nil {
		return nil, ErrNotConfigured
	}
	if every <= 0 {
		every = h.sampleEvery.Load()
	}
	if every <= 0 {
		return nil, nil
	}

	counter := h.counterFor(ec.CrewID)
	count := counter.Add(1)
	if count%every != 0 {
		return nil, nil
	}

	// Resolve policy (cached per crew for cacheTTL by the resolver).
	p, err := h.policy.Resolve(ctx, ec.CrewID)
	if err != nil {
		// #1047: fail CLOSED. The resolved policy decides whether this
		// monitor blocks (block mode) — skipping the sample on a resolve
		// error silently disables a block-mode crew's safety gate, the exact
		// fail-open the HTTP behavior handler now rejects with 503. A
		// resolve error here is rare (the resolver caches per crew for
		// cacheTTL, so this only fires on a cold-cache DB hiccup) and the
		// path is already sampled 1-in-N, so blocking the interrupted step
		// with a clear governance message is the conservative choice, not an
		// availability hazard. The agent retries once the resolver recovers.
		h.logger.Error("behaviorhook: policy resolve failed; blocking sample (fail-closed)",
			"crew_id", ec.CrewID, "error", err)
		return &Sample{
			Blocked: &hooks.BlockedError{
				HookID: "behavior_monitor",
				Event:  hooks.EventPostToolCall,
				Result: hooks.Result{
					Outcome: hooks.OutcomeBlock,
					Message: "F4.2 behavior monitor: policy temporarily unavailable; deferring this action (retry shortly)",
				},
			},
		}, nil
	}

	judged := keeper.Judged{AgentName: "an agent", CrewName: "a crew"}
	if h.judged != nil {
		judged = h.judged(ctx, ec.WorkspaceID, ec.CrewID, ec.AgentID)
	}
	res, err := h.ev.Evaluate(ctx, gatekeeper.BehaviorReviewRequest{
		WorkspaceID:     ec.WorkspaceID,
		CrewID:          ec.CrewID,
		AgentID:         judged.AgentID,
		AgentName:       judged.AgentName,
		CrewName:        judged.CrewName,
		BehaviorMode:    p.BehaviorMode,
		AutonomyLevel:   p.AutonomyLevel,
		ToolName:        ec.ToolName,
		ToolArgsSnippet: payloadSnippet(ec.Payload),
	})
	if err != nil {
		// Fail-soft, and nothing to route: the evaluator produced no verdict,
		// so inventing one (an inbox item saying "error") would be noise the
		// operator cannot act on beyond what this log line already says.
		h.logger.Warn("behaviorhook: evaluator error; treating as non-blocking",
			"crew_id", ec.CrewID, "agent_id", ec.AgentID, "tool", ec.ToolName, "error", err)
		return &Sample{}, nil
	}

	if !res.ShouldBlock {
		// Still a real verdict with a PolicyDecision to honour — WARN and
		// ESCALATE land here, and they are exactly the verdicts #2575 found
		// being dropped. The caller routes them; this hook only interrupts.
		return &Sample{Verdict: &res}, nil
	}

	be := &hooks.BlockedError{
		HookID: "behavior_monitor",
		Event:  hooks.EventPostToolCall,
		Result: hooks.Result{
			Outcome: hooks.OutcomeBlock,
			Message: fmt.Sprintf("F4.2 behavior monitor: %s", res.Reason),
		},
	}
	return &Sample{Verdict: &res, Blocked: be}, nil
}

// counterFor returns the per-crew counter, creating it lazily under
// the package mutex. Counter increments are lock-free via
// atomic.Int64; only the initial map insert is serialised.
func (h *Hook) counterFor(crewID string) *atomic.Int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.counters[crewID]; ok {
		return c
	}
	c := new(atomic.Int64)
	h.counters[crewID] = c
	return c
}

// payloadSnippet renders the EventContext.Payload as a short JSON
// fragment for the prompt. Bounded by truncateSnippet in the
// evaluator's BehaviorInput renderer, so we just need to produce
// something serialisable here.
func payloadSnippet(p map[string]any) string {
	if len(p) == 0 {
		return ""
	}
	// Avoid encoding/json here to keep this package dependency-free
	// of heavy serialisation paths — a flat key=val rendering is enough
	// for the LLM to spot anti-patterns (the prompt only needs a
	// fingerprint of the args, not a parseable round-trip).
	out := "{"
	first := true
	for k, v := range p {
		if !first {
			out += ", "
		}
		out += fmt.Sprintf("%q: %v", k, v)
		first = false
		if len(out) > 480 {
			break
		}
	}
	out += "}"
	return out
}

// ---------- Global singleton (parallels hooks.SetSubagentHandler) ---

var (
	globalMu sync.RWMutex
	global   *Hook
)

// Set installs the process-wide Hook. Called once during server
// startup; subsequent calls overwrite (test-friendly).
func Set(h *Hook) {
	globalMu.Lock()
	global = h
	globalMu.Unlock()
}

// Get returns the installed Hook or nil if none is configured. Callers
// in the orchestrator hot path check for nil before invoking.
func Get() *Hook {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return global
}
