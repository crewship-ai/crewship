package orchestrator

// Run-time execution paths extracted from orchestrator.go for readability.
// All public function signatures are unchanged; this is a pure file move.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/phasetime"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/scrubber"
	"github.com/crewship-ai/crewship/internal/telemetry"
	"github.com/crewship-ai/crewship/internal/textblock"
	"github.com/crewship-ai/crewship/internal/tokenutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// preflightExecTimeout bounds short single container execs around a run: the
// stale-sidecar stop (execSidecarStop), the MCP launch diagnostics probe, and
// the stop, cleanup and terminal-status steps in RunAgent and detached_hold.
// The merged preflight script has its own preflightBatchTimeout, and the
// sidecar health probe (checkSidecar) is bounded only by its caller's ctx.
// These execs are expected to be near-instant; without a per-op deadline a
// hung container exec on any one of them would pin the run goroutine (and its
// runSem slot) for the full request timeout (default 30m).
// M2 in the 2026-06 audit — cheap, so applied here alongside the P1 cap.
const preflightExecTimeout = 30 * time.Second

// ErrDetachedStillRunning is RunAgent's explicit NONTERMINAL outcome: the
// exec's stream ended, the monitoring budget (or the run's context) ran out,
// and ExecInspect still reports the process alive. The run is left at
// `running`; nothing about it is finished, succeeded or failed.
//
// Until #2626 this case returned nil, and every caller read that nil as
// "completed" — the webhook vertical promoted it to a succeeded work item
// and released capacity while the CLI was still working.
var ErrDetachedStillRunning = errors.New("orchestrator: exec detached and still running")

// ErrDetachedExecStopped is terminal: the process was stopped, but its exit result is unknown.
var ErrDetachedExecStopped = errors.New("orchestrator: detached exec stopped after the monitoring budget")

// ErrExecutionStopConfirmed requires run-scoped runtime termination evidence.
// A cancelled observer context or a requested status update is insufficient.
var ErrExecutionStopConfirmed = errors.New("run execution stop confirmed")

// explicitStopCaused reports whether ctx ended because of the chat's explicit
// stop request for this run, and not also because of an agent stop. Only then
// may a cancellation be confirmed to the requester; a base-context shutdown
// or an agent-initiated stop ends the run for a different reason.
func (o *Orchestrator) explicitStopCaused(ctx context.Context, runID string) bool {
	return ws.StopRequested(ctx) && !o.agentStopRequested(runID)
}

// awaitExecTerminalWithLogger inspects an exec whose stream has ended and, when the
// process is still alive, keeps inspecting until it terminates (#2626).
//
// The synchronous path already trusted ExecInspect's answer for exit codes;
// a stream that ends while the exec lives (a detached session) is not a
// terminal outcome, so the honest move is to keep asking until the process
// ends, which resolves the run with the real exit code and no duplicate
// execution. Only when the run's own time limit (limit is closed), a configured
// budget or the context runs out first does this give up and leave `running`
// true for the caller to stop the process.
//
// The runtime can lose the exec's record while the process works on. alive
// then answers in its place; nil means nobody can. Once the process was seen
// alive, only its proven absence ends the wait, not a question left unanswered.
func (o *Orchestrator) awaitExecTerminalWithLogger(ctx context.Context, limit <-chan struct{}, execID string, logger *slog.Logger, alive func() (bool, error)) (running bool, exitCode int, inspErr error) {
	recordLost := false
	look := func() (bool, int, error) {
		live, code, err := o.container.ExecInspect(ctx, execID)
		if err == nil || alive == nil || ctx.Err() != nil {
			return live, code, err
		}
		here, probeErr := alive()
		if probeErr == nil && !here || probeErr != nil && !recordLost {
			return false, 0, err
		}
		if !recordLost {
			recordLost = true
			logger.Warn("the exec's record is lost while its process is alive; watching the process", "exec_id", execID, "error", err)
		}
		return true, 0, nil
	}
	running, exitCode, inspErr = look()
	if inspErr != nil || !running {
		return running, exitCode, inspErr
	}
	var budget <-chan time.Time
	if o.detachedWaitBudget > 0 || limit == nil {
		timer := time.NewTimer(o.monitoringBudget())
		defer timer.Stop()
		budget = timer.C
	}
	interval := o.detachedPollInterval
	if interval <= 0 {
		interval = defaultDetachedPollInterval
	}
	logger.Debug("exec stream ended while the process is alive; monitoring until it terminates",
		"exec_id", execID)
	for {
		wait := interval
		if recordLost {
			wait *= 5 // each look is an exec of its own
		}
		select {
		case <-ctx.Done():
			return true, exitCode, nil
		case <-limit:
			return true, exitCode, nil
		case <-budget:
			return true, exitCode, nil
		case <-time.After(wait):
		}
		running, exitCode, inspErr = look()
		if inspErr != nil || !running {
			return running, exitCode, inspErr
		}
	}
}

// monitoringBudget bounds a wait that no time limit of a run bounds.
func (o *Orchestrator) monitoringBudget() time.Duration {
	if o.detachedWaitBudget > 0 {
		return o.detachedWaitBudget
	}
	return defaultDetachedWaitBudget
}

// privateExecTerminalCode is the post-stream check for the private direct
// exec. A cancelled observer must still supply provider termination proof
// before its caller can release custody.
func (o *Orchestrator) privateExecTerminalCode(ctx context.Context, limit <-chan struct{}, execID string, logger *slog.Logger) (int, error) {
	if execID == "" {
		return 0, ErrPrivateRunUnqualified
	}
	running, code, err := o.awaitExecTerminalWithLogger(ctx, limit, execID, logger, nil)
	if err != nil || running {
		return 0, ErrPrivateRunUnqualified
	}
	return code, nil
}

func (o *Orchestrator) RunAgentForAssignment(ctx context.Context, req AgentRunRequest, handler EventHandler) error {
	req.SkipConvHistory = true
	// A delegated/peer sub-agent runs against the DELEGATING chat's id (see
	// api/assignments_run.go, api/query_handler.go) — it is not a turn of that
	// chat, it is work happening underneath one. Publishing its raw events on
	// `session:{ChatID}` would interleave a sub-agent's output with the primary
	// agent's reply and render as one confused turn. The delegation surfaces
	// (peer_query_running / assignment events) are how those runs are reported.
	req.SuppressSessionStream = true
	req.RecordToolSpans = true
	return o.RunAgent(ctx, req, handler)
}

// SetConversationStore sets the conversation store for reading session history.
func (o *Orchestrator) SetConversationStore(store *conversation.Store) {
	o.convStore = store
}

// runAgent executes an agent run inside its crew's container, streaming events
// to handler. Callers use RunAgent (session_stream.go), which wraps this with
// the session-channel publication every entry point shares.
func (o *Orchestrator) runAgent(ctx context.Context, req AgentRunRequest, handler EventHandler) (err error) {
	// Logged once as "agent launch timings" right before the CLI exec.
	spans := phasetime.New()
	ctx = phasetime.With(ctx, spans)
	o.mu.RLock()
	if !o.accepting {
		o.mu.RUnlock()
		return fmt.Errorf("orchestrator not accepting new runs")
	}
	o.mu.RUnlock()

	// #974 S5: AND the per-crew private-endpoint opt-in with the instance-level
	// ceiling here, at the single point every downstream consumer reads the
	// flag from (the sidecar network policy and the host-side allowlist
	// pre-check both read req.AllowPrivateEndpoints). Default-off instance cap
	// means a workspace admin who flips the per-crew flag cannot self-grant
	// private egress on a shared/cloud host — the operator must also set
	// CREWSHIP_ALLOW_PRIVATE_ENDPOINTS. Normalizing once (rather than at each
	// read site) keeps a future third consumer safe by construction.
	if req.strictContentPrivacy {
		req = req.WithStrictContentPrivacy()
		// The private runtime confirms process existence through OnExecStarted.
		// No generic event callback receives text, tool inputs or CLI metadata.
		handler = nil
	}
	defer func() { err = privateRunError(req, err) }()
	req.AllowPrivateEndpoints = effectiveAllowPrivateEndpoints(req.AllowPrivateEndpoints)
	// Credentials-v2 rollout flags, host-only (see SetCredentialDeliveryFlags).
	o.mu.RLock()
	req.credDeliveryV2, req.mcpGatewayV1 = o.credDeliveryV2, o.mcpGatewayV1
	o.mu.RUnlock()

	// E0 run identity. Normalised HERE, once, ahead of everything that derives
	// a runtime name from it — the RunState key, the tmux session and its six
	// /tmp files, the scratch dir. Doing it at the read sites instead would
	// leave the next one to remember, which is the defect this whole change is
	// undoing for the agent slug.
	if err := o.ensureRunID(&req); err != nil {
		return fmt.Errorf("run agent: %w", err)
	}
	if err := o.brokerGitHubTokens(&req); err != nil {
		return err
	}

	if err := o.configureHostOutput(&req); err != nil {
		return err
	}
	if req.strictContentPrivacy && (req.HostOutputDir != "" || req.DurableOutputDir != "" || req.managedLaunch != nil) {
		// These transports are already unsupported by the private command
		// builder. Refuse before tracked state or admission resources are read.
		return ErrPrivateRunUnqualified
	}
	ctx, finishTrackedRun, trackErr := o.trackAgentRun(ctx, &req)
	if trackErr != nil {
		return trackErr
	}
	defer func() {
		if errors.Is(err, context.Canceled) && o.agentStopRequested(req.RunID) {
			neverStarted := errors.Is(err, provider.ErrExecNotStarted)
			err = fmt.Errorf("%w: %v", ErrAgentStopped, err)
			if neverStarted {
				err = errors.Join(err, provider.ErrExecNotStarted) // the owner of the work needs this proof
			}
		}
		if errors.Is(err, ErrAgentStopped) && o.StopLeftCommands(req.RunID) {
			err = errors.Join(err, ErrStoppedCommandMayFinish)
		}
		finishTrackedRun()
	}()

	// Open the outermost OTel span for this agent invocation. Every
	// downstream LLM call, tool execution, and sub-agent fan-out becomes
	// a child of this span via context propagation. We capture the
	// returned error in the deferred cleanup so RecordError stamps the
	// span status without every error return having to know about
	// telemetry. Added FIRST so its End() runs LAST in LIFO order —
	// after the post_agent_stop hook and refreshActivity defers below,
	// so those operations stay inside the trace.
	//
	// Panic recovery is part of the same defer: on panic the named err
	// stays nil so RecordError would close the span with default-OK
	// status, hiding the crash from anyone reading the trace tree.
	// We synthesize an error from recover(), stamp the span, then
	// re-panic so the runtime's panic machinery still surfaces the
	// crash to the caller — we only borrow the goroutine for one
	// extra observation frame before letting it unwind.
	ctx, span := telemetry.StartAgentSpan(ctx, req.AgentID, req.AgentRole, req.CrewID, req.MissionID)
	defer func() {
		if r := recover(); r != nil {
			if req.strictContentPrivacy {
				// Never format, wrap, attach or rethrow the original value.
				// Re-panicking can also expose the original recovered panic
				// through Go's panic-chain printing. Remaining defers still
				// release resources; callers receive an uncertain outcome.
				err = ErrPrivateRunUnqualified
				telemetry.RecordError(span, err)
				span.End()
				return
			}
			// telemetry.RecoverPanic stamps span + re-panics with a
			// *PanicWithStack wrapper so the original crash stack is
			// preserved across nested defers. Inner recover sites
			// (runStep, runDSL) populated the wrapper; this outer
			// one just reuses the captured stack.
			telemetry.RecoverPanic(span, r)
		}
		telemetry.RecordError(span, privateRunError(req, err))
		span.End()
	}()

	if err := validateManagedOpenCodeCredential(req); err != nil {
		return err
	}
	if err := ExpiredLoginRefusal(req.CLIAdapter, req.LLMProvider, req.LLMModel, req.Credentials, req.ExpiredLogins); err != nil {
		return err
	}

	// journalUserMessage scrubs the message against this run's credential
	// values and the built-in patterns, then bounds it to
	// journalUserMessageMaxChars. Its one remaining consumer is the
	// approval-gate review text (#2228) — the context a human needs to decide
	// a gated run. The chat.user_message entry below no longer takes a preview
	// from it (#2229): an approvals_queue row is ordinary, erasable data,
	// while the journal is hash-chained, append-only and skipped by the
	// erasure cascade, so the same bounded preview is affordable in one and
	// not in the other. Guarded on UserMessage being non-empty: a run with
	// nothing to scrub (e.g. ApprovalMode == "none", or any call site that
	// never had a chat message) has nothing for a human to review, so
	// userPreview/userTruncated stay zero-valued and Review below stays nil
	// rather than a map holding an empty preview.
	var userPreview string
	var userTruncated bool

	// Record that the run was triggered by a user message. Lands in the
	// Timeline as the "what kicked this off" marker — without it, a
	// viewer scrolling through exec.command + network.egress cannot see
	// that a human started this rather than a schedule, or reach the
	// conversation it came from. Best-effort: a journal hiccup never
	// aborts the run.
	if req.UserMessage != "" {
		// Kept inside the guard rather than hoisted above it: an empty
		// message must leave Review nil, not {"user_prompt": ""} (#2250).
		userPreview, userTruncated = journalUserMessage(req)

		// The entry records a MEASUREMENT of the message, never the message
		// (#2229). #2212 had bounded the payload to 240 chars and put it
		// through the scrubber, which bounded the exposure without closing it:
		// the scrubber is defence in depth and explicitly not a boundary, so a
		// token nobody registered matches no pattern, and one pasted at the
		// start of a message sits well inside the first 240 characters.
		//
		// The move exec.command made applies here too. The message itself
		// already lives in the chat store, which IS erasable, and this entry
		// already carries chat_id — so the copy was duplicating erasable data
		// into the one table the GDPR erasure cascade deliberately skips
		// (internal/api/admin_gdpr.go), where nothing can redact it afterwards.
		//
		// What the Timeline loses is the preview; what it keeps is who said how
		// much to whom, and the chat_id to read it in the place it can still be
		// deleted from.
		msgChars := utf8.RuneCountInString(req.UserMessage)
		_, _ = o.journalForRun(req).Emit(ctx, JournalEntry{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			MissionID:   req.MissionID,
			Type:        "chat.user_message",
			Severity:    "info",
			ActorType:   "user",
			ActorID:     req.AgentID, // best available; agents-context call sites rarely carry user_id
			Summary:     fmt.Sprintf("user → %s: %s", req.AgentSlug, userMessageSizeLabel(msgChars)),
			Payload: map[string]any{
				"chat_id":    req.ChatID,
				"agent_slug": req.AgentSlug,
				// Counted in runes, because the field is named chars — len()
				// reported two to three times the character count for a
				// non-ASCII message. There is deliberately no digest beside
				// it: for a short message a digest is a verifier for exactly
				// the pasted token this entry exists to keep out of the table.
				// chat_id is the safe reference instead.
				"length_chars": msgChars,
			},
			Refs: map[string]any{"chat_id": req.ChatID},
		})
	}

	// Synchronous child queries must refuse already occupied capacity before
	// approval or hooks can block behind their waiting parent. This is only
	// an early probe: release immediately so human approval holds no slots,
	// then acquire authoritatively again at the runtime boundary below.
	if req.NoAdmissionWait {
		releaseAgent, admissionErr := o.acquireAgentAdmissionMode(ctx, req.AgentID, true)
		if admissionErr != nil {
			return fmt.Errorf("check agent admission: %w", admissionErr)
		}
		releaseServer, admissionErr := o.acquireServerAdmission(ctx, true)
		if admissionErr == nil {
			releaseServer()
		}
		releaseAgent()
		if admissionErr != nil {
			return fmt.Errorf("check server admission: %w", admissionErr)
		}
	}

	// Harbor Master: gate the run before we spend containers/tokens on
	// something a human should approve. ApprovalMode comes off the
	// request — ModeNone short-circuits with Approved, ModeSync blocks
	// here until a human decides, ModeAsync enqueues and returns
	// Pending. Rules hit only fire when ApprovalMode != "none".
	approvalMode := req.ApprovalMode
	if approvalMode == "" {
		approvalMode = "none"
	}
	// Built only when there is an actual user message to show a human —
	// left nil otherwise so harbormaster.Gate's `len(in.Review) > 0` check
	// (gate.go) omits the "review" key from the enqueued payload entirely,
	// rather than storing {"user_prompt": "", "user_prompt_truncated":
	// false} on every gated run regardless of ApprovalMode.
	var review map[string]any
	if req.UserMessage != "" && !req.strictContentPrivacy {
		review = map[string]any{
			"user_prompt":           userPreview,
			"user_prompt_truncated": userTruncated,
		}
	}
	gateDecision, gateErr := o.getApprovalGate().Check(ctx, ApprovalCheckInput{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		Tool:        "agent_run",
		MissionID:   req.MissionID,
		Correlation: approvalRunCorrelation(ctx, req),
		// Args is the reward-fingerprint key (harbormaster.HashArgs hashes
		// it verbatim, key AND value) as well as the rule-evaluator input,
		// so it may only carry values that are the same across repeated,
		// unrelated invocations of this agent. agent_slug/agent_role
		// qualify; the user's message does not — two runs of the same
		// agent differing only in wording used to hash into disjoint
		// cohorts, so gate auto-tuning could never reach quorum for
		// agent_run (#2234).
		Args: map[string]any{
			"agent_slug": req.AgentSlug,
			"agent_role": req.AgentRole,
		},
		// Review carries context for a human deciding the approval —
		// scrubbed and bounded by the same journalUserMessage helper the
		// chat.user_message journal entry uses above (#2228) — without
		// feeding it into the reward fingerprint. It is not hashed and
		// does not affect cohorting. nil when there was no user message.
		Review: review,
		Mode:   approvalMode,
		UserID: req.AgentID,
	})
	if gateErr != nil {
		return fmt.Errorf("approval gate: %w", gateErr)
	}
	// If the gate enqueued an approval (Required && !Approved → Pending,
	// or Denied with an existing request row), fire the
	// on_approval_requested hook so integrations can notify a human
	// (Slack, PagerDuty, etc.) without waiting for the journal poller.
	// Fire on any gated decision — denied and pending both mean "a
	// human needs to know about this", approved means the rule matched
	// and a prior approval auto-satisfied it.
	if gateDecision.Required {
		_ = o.getHooks().Dispatch(ctx, "on_approval_requested", HookEventContext{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			MissionID:   req.MissionID,
			ToolName:    "agent_run",
			Severity:    "notice",
			Payload: map[string]any{
				"request_id": gateDecision.RequestID,
				"reason":     gateDecision.Reason,
				"approved":   gateDecision.Approved,
				"denied":     gateDecision.Denied,
				"pending":    gateDecision.Pending,
				"agent_slug": req.AgentSlug,
			},
		})
	}
	// Async is a nonblocking review. Only the gate's actual effective
	// mode can permit Pending to continue: configuration may be auto-tuned.
	// Missing mode stays conservative for legacy/custom adapters.
	if gateDecision.Denied {
		return fmt.Errorf("run denied by approval: %s", gateDecision.Reason)
	}
	if gateDecision.Required && !gateDecision.Approved && !(gateDecision.Pending && gateDecision.EffectiveMode == "async") {
		state := "pending"
		if gateDecision.Pending {
			state = "pending"
		}
		return fmt.Errorf("run requires approval (%s): request_id=%s reason=%s",
			state, gateDecision.RequestID, gateDecision.Reason)
	}

	// Hooks: fire pre_agent_start. Blocking hooks can abort the run;
	// non-blocking hooks run in goroutines and don't affect latency.
	// Explicit policy refusal and an inability to evaluate hook policy both
	// abort this gate, but they are different operator incidents. The hooks
	// package exposes the former through a structural marker so orchestrator
	// stays decoupled from its concrete error types.
	if hookErr := o.getHooks().Dispatch(ctx, "pre_agent_start", HookEventContext{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		MissionID:   req.MissionID,
		ToolName:    "agent_run",
		Severity:    "info",
		Payload: map[string]any{
			"agent_slug": req.AgentSlug,
			"chat_id":    req.ChatID,
		},
	}); hookErr != nil {
		var blocked interface{ HookBlocked() bool }
		if errors.As(hookErr, &blocked) && blocked.HookBlocked() {
			return fmt.Errorf("pre_agent_start hook blocked: %w", hookErr)
		}
		return fmt.Errorf("pre_agent_start hook dispatch failed: %w", hookErr)
	}

	// #2626 admission: an agent whose previous run ended detached with an
	// unconfirmed stop still has a process that may be alive. Starting this
	// run would be two CLIs for one agent — the exact shape the dispatcher's
	// supersede rule exists to prevent — so the request is refused until the
	// hold's watcher confirms the runtime is gone. This is the load-bearing
	// half of "a stop attempt is not a stop confirmation".
	if heldRun, held := o.detachedHoldRunID(req.AgentID); held {
		return fmt.Errorf("%w: run %s", ErrAgentDetachedBusy, heldRun)
	}
	if err := o.admitAfterRecoveredStarts(ctx, req.AgentID); err != nil {
		return err
	}

	// P1 (HIGH, 2026-06 audit): bound concurrent agent-run exec fan-outs.
	// Acquire a runSem token before any container.Exec (sidecar start, the
	// mkdir/setup pass, and the heavy agent CLI exec). Deliberately AFTER the
	// approval gate and pre_agent_start hook so a ModeSync run waiting on a
	// human — or a hook-blocked run — never sits on a slot, and AFTER the
	// `accepting` drain check so a draining orchestrator rejects without
	// consuming one. The acquire honours ctx cancellation, so a stopped or
	// timed-out caller backs out of a full pool instead of deadlocking.
	// Enforce the current serial adapter profile at the common runtime
	// boundary, including producers not yet migrated to the work ledger.
	// Wait for the agent BEFORE consuming server execution capacity.
	releaseAgent, slotErr := o.acquireAgentAdmissionMode(ctx, req.AgentID, req.NoAdmissionWait)
	if slotErr != nil {
		return fmt.Errorf("acquire agent admission: %w", slotErr)
	}
	releaseServer, slotErr := o.acquireServerAdmission(ctx, req.NoAdmissionWait)
	if slotErr != nil {
		releaseAgent()
		return fmt.Errorf("acquire run slot: %w", slotErr)
	}
	// A detached hold owns capacity AND the concrete runtime until confirmed
	// termination. Retain an existing handle instead of reacquiring a reader:
	// a queued activation may be waiting for the caller's own reservation.
	runtimeUse, useErr := o.retainRuntimeUse(ctx, req)
	if useErr != nil {
		releaseServer()
		releaseAgent()
		return fmt.Errorf("reserve run runtime: %w", useErr)
	}
	if network, ok := runtimeUse.Network(); ok {
		req.runtimeNetworkKnown = true
		req.NetworkMode = network.Mode
		req.AllowedDomains = network.AllowedDomains
		req.AllowPrivateEndpoints = effectiveAllowPrivateEndpoints(network.AllowPrivateEndpoints)
	}
	spans.Mark("admission")
	inventory, leaveContainer := o.enterContainer(req.ContainerID)
	launched, inventoried := false, false
	releaseRunSlot := func() {
		if launched && !inventoried {
			o.missedInventories.Store(req.ContainerID, true)
		}
		leaveContainer()
		runtimeUse.Release()
		releaseServer()
		releaseAgent()
	}
	// slotTransferredToHold is set when a detached exec whose stop could not
	// be confirmed hands the slot to a detached hold (#2626): the watcher
	// owns the release from there, because capacity must stay occupied for
	// as long as the process that consumes it may still be alive.
	slotTransferredToHold := false
	defer func() {
		if !slotTransferredToHold {
			releaseRunSlot()
		}
	}()

	// Capacity waiting is not admission. A previously admitted run may have
	// published a detached hold while this request waited; registration and
	// this final admission check use the same mutex. Concurrent runs already
	// admitted before that transition retain independent run-keyed holds.
	if heldRun, held := o.detachedHoldRunID(req.AgentID); held {
		return fmt.Errorf("%w: run %s", ErrAgentDetachedBusy, heldRun)
	}

	// Always fire post_agent_stop on return so logging and cleanup
	// hooks observe every run regardless of exit path.
	defer func() {
		_ = o.getHooks().Dispatch(context.Background(), "post_agent_stop", HookEventContext{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			MissionID:   req.MissionID,
			ToolName:    "agent_run",
			Payload:     map[string]any{"agent_slug": req.AgentSlug, "chat_id": req.ChatID},
		})
	}()

	if req.ContainerID != "" {
		o.refreshActivity(req.CrewID, req.ContainerID, req.TTLHours)
		defer o.refreshActivity(req.CrewID, req.ContainerID, req.TTLHours)
		// #1662: the two refreshes bracket the run but say nothing about the
		// middle of it. A run that outlives the crew's TTL — a long agent
		// task, a queued mission step — was reapable while its own CLI was
		// still exec'ing in the container. The hold covers the gap.
		defer o.RetainCrewContainer(req.CrewID, req.ContainerID)()
	}

	// E0: keyed by RunID, not ChatID. ChatID is not per-run on three dispatch
	// paths — the agent webhook used one constant chat id per agent while
	// allowing 8 concurrent runs of it, and the peer-query and assignment
	// paths reuse the CALLER's chat id — so two live runs of one agent shared
	// this row and each terminal status overwrote the other's. RunState keeps
	// ChatID as its own field, so nothing is lost by the change.
	if err := o.qualifyHostOutput(ctx, &req); err != nil {
		return err
	}
	req.runtimeImageID = o.observeRunImage(ctx, req.ContainerID)
	if err := o.admitManagedLaunch(ctx, &req, runtimeUse); err != nil {
		return err
	}
	spans.Mark("runtime_checks")
	defer o.trackStopAdapter(req.RunID, req.CLIAdapter)()
	runState := RunState{
		MemoryRevision: req.MemoryRevision,
		MemoryAllowed:  req.MemoryEnabled && !req.withoutMemory && !req.strictContentPrivacy,
		ManagedLaunch:  req.managedLaunch,
		WorkspaceID:    req.WorkspaceID,
		CrewID:         req.CrewID,
		MissionID:      req.MissionID,
		RuntimeImageID: req.runtimeImageID,
		ID:             req.RunID,
		AgentID:        req.AgentID,
		AgentSlug:      req.AgentSlug,
		ChatID:         req.ChatID,
		Status:         "running",
		StartedAt:      time.Now(),
		ContainerID:    req.ContainerID,
	}
	if req.DurableOutputDir != "" {
		directory, err := durableRunDirectory(req)
		if err != nil {
			return err
		}
		if req.TimeoutSecs <= 0 {
			return fmt.Errorf("durable execution requires an explicit positive timeout")
		}
		req.durableDeadline = time.Now().Add(time.Duration(req.TimeoutSecs) * time.Second)
		runState.Output = &RunOutputState{Version: 1, Directory: path.Join(directory, "output"), Deadline: req.durableDeadline, Adapter: req.CLIAdapter}
	}
	if req.HostOutputDir != "" {
		if req.DurableOutputDir != "" || !filepath.IsAbs(req.HostOutputDir) || filepath.Clean(req.HostOutputDir) != req.HostOutputDir {
			return fmt.Errorf("host capture requires one absolute host-owned directory")
		}
		deadlineSecs := req.TimeoutSecs
		if deadlineSecs <= 0 {
			deadlineSecs = 1800
		}
		req.durableDeadline = time.Now().Add(time.Duration(deadlineSecs) * time.Second)
		runState.Output = &RunOutputState{Version: 2, Directory: filepath.Join(req.HostOutputDir, req.RunID, "output"), Deadline: req.durableDeadline, Adapter: req.CLIAdapter, Secrets: ProveRunSecrets(req)}
	}

	cred := o.selectCredential(req.Credentials)
	if cred != nil {
		runState.CredentialID = cred.ID
	}

	stateBytes, _ := json.Marshal(runState)
	if err := o.state.Set(ctx, "agent_runs", runState.ID, stateBytes); err != nil {
		if req.managedLaunch != nil {
			return fmt.Errorf("managed launch: durable run identity persistence failed: %w", err)
		}
		o.loggerForRun(req).Error("failed to persist run state", "error", err)
		if runState.Output != nil {
			return fmt.Errorf("persist durable execution before launch: %w", err)
		}
		// The record is tried again right before the start, see noteStarting.
		// Until then a stop needs one more than ever.
		ws.OnStopRequest(ctx, func() (bool, error) {
			// The record may exist by now and name the process about to
			// start, so it is completed, never replaced.
			err := o.changeRunRecord(runState.ID, func(raw []byte) ([]byte, error) {
				run := runState
				if raw != nil {
					run = RunState{}
					if err := json.Unmarshal(raw, &run); err != nil {
						return nil, err
					}
				}
				run.StopRequest = &RunStopRequest{Origin: ChatStopOrigin, At: time.Now().UTC()}
				return json.Marshal(run)
			})
			if err == nil {
				o.stopRequests.request(runState.ID)
			}
			return err == nil, err
		})
	}

	spans.Mark("run_state")
	prompt := &promptTimings{}
	if err := o.assembleSystemPrompt(withPromptTimings(ctx, prompt), &req); err != nil {
		if req.managedLaunch != nil {
			o.failRun(ctx, req, runState.ID, "error")
		}
		return err
	}

	spans.Mark("prompt")
	env, err := o.ensureSidecar(ctx, &req, cred, runState.ID)
	if err != nil {
		return err
	}
	env = appendGeminiAgentTokenAlias(env, req)
	env = githubBrokerEnv(env, req.Credentials)
	spans.Mark("sidecar")

	// Log auth mode for debugging
	for _, e := range env {
		if strings.HasPrefix(e, "CLAUDE_CODE_OAUTH_TOKEN=") {
			o.loggerForRun(req).Info("agent auth mode: OAuth (CONNECT tunnel)", "agent_id", req.AgentID)
		}
		if strings.HasPrefix(e, "ANTHROPIC_BASE_URL=") {
			o.loggerForRun(req).Info("agent auth mode: API key (reverse proxy)", "agent_id", req.AgentID)
		}
	}

	o.loadClaudeAttachmentBlocks(ctx, &req)
	cmd := BuildCLICommand(req)
	spans.Mark("attachments")

	// Post-run secret cleanup (secret lifecycle hardening): every run rewrites
	// its credential files below, so nothing needs them to outlive the run —
	// remove /secrets/<slug> on the way out. Refcounted so an overlapping run
	// of the same agent is never yanked out from under; skipped when the CLI
	// exec is still alive at return (detached tmux session keeps its secrets —
	// the hold is intentionally kept so no later run removes them either).
	// The retain MUST precede the credential write below: taken any later, a
	// finishing run of the same agent could hit count→0 and rm the files this
	// run just wrote (TOCTOU window #1, see secrets_cleanup.go).
	// keeperEnabled decides whether SECRET credentials reach the agent as
	// files. Read once under RLock (the setter at orchestrator.go
	// SetKeeperEnabled races otherwise) and thread it through both the
	// file-mounted-creds accounting and the credential write below so the
	// hold/cleanup bookkeeping matches what actually lands on disk.
	o.mu.RLock()
	keeperEnabled := o.keeperEnabled
	o.mu.RUnlock()

	// The token this run will present, minted HERE so the run-end notification
	// registered below can use it. ensureSidecar mints the identical value for
	// the agent's env — same inputs, same derivation — but it runs later, and a
	// defer cannot reach a value that does not exist yet.
	o.mu.RLock()
	runEndToken := agentRunAuthToken(
		agentRunKey(o.ipcToken, req.WorkspaceID, req.CrewID, o.loggerForRun(req)),
		req.WorkspaceID, req.AgentID, req.RunID, o.loggerForRun(req))
	o.mu.RUnlock()

	fileCreds := hasFileMountedCreds(req.Credentials, keeperEnabled)
	agentExecStillRunning := false
	if fileCreds {
		o.retainAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID)
		defer func() {
			if agentExecStillRunning {
				return
			}
			if o.releaseAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID) {
				o.cleanupAgentSecretsWithLogger(req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req))
			}
		}()
	}

	// E0: this run's HOME is created fresh in the preflight and removed here.
	// Being EPHEMERAL is the point, not a side effect — it is what makes the
	// per-run split safe to have. A per-run HOME that survived would turn one
	// leaked directory per run into permanent growth on the /crew volume, and
	// would keep this run's CLI login file (rendered with a real access token)
	// on disk indefinitely. The shared .memory inside it is a SYMLINK, so this
	// removes the link, never the agent's memory — the test pins that.
	//
	// Gated on agentExecStillRunning for the same reason the secrets cleanup
	// is: under the detached-tmux path the CLI outlives RunAgent and is still
	// reading its own $HOME. Skipping the cleanup fails safe (the directory
	// survives until the container stops); removing it under a live CLI would
	// not.
	//
	// No refcount, unlike secrets: a run id names one attempt, so this
	// directory has exactly one owner by construction.
	//
	// The retain is what lets a refreshed provider login reach this run while
	// it is executing (DeliverProviderLogin fans out across live run homes);
	// without it the refresher would have no address for a per-run HOME.
	retainRunHome(req.ContainerID, req.AgentSlug, req.RunID)
	defer func() {
		if agentExecStillRunning {
			// The CLI outlived this call and is still working — the normal
			// detached-tmux path, not an anomaly. Its HOME still exists, its
			// token still authenticates (no run-end notification goes out on
			// this path either), so the registry entry STAYS: a run that can
			// still act must still be reachable by a credential refresh, or
			// its OAuth goes stale mid-flight and the failure looks like a
			// provider outage.
			//
			// The detached watcher owns eventual cleanup after confirmation.
			return
		}
		// Release and cleanup move together on purpose. Releasing without
		// ending — the shape this had first — left a run whose token still
		// worked but that no refresh could reach: authenticating with a
		// credential nothing was allowed to update.
		releaseRunHome(req.ContainerID, req.AgentSlug, req.RunID)
		o.cleanupRunHomeWithLogger(req.ContainerID, req.AgentSlug, req.RunID, runEndToken, o.loggerForRun(req))
	}()

	transferHostHold := func(execID string, restop bool) {
		agentExecStillRunning = true
		crewRelease := o.RetainCrewContainer(req.CrewID, req.ContainerID)
		hold := &detachedHold{runID: req.RunID, containerID: req.ContainerID, agentSlug: req.AgentSlug, execID: execID, req: req, startedAt: runState.StartedAt, restop: restop,
			release: func() { crewRelease(); releaseRunSlot() },
			finalize: func() {
				releaseRunHome(req.ContainerID, req.AgentSlug, req.RunID)
				o.cleanupRunHomeWithLogger(req.ContainerID, req.AgentSlug, req.RunID, runEndToken, o.loggerForRun(req))
				if fileCreds && o.releaseAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID) {
					o.cleanupAgentSecretsWithLogger(req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req))
				}
			},
		}
		if holdErr := o.registerDetachedHold(hold, o.detachedPollInterval); holdErr != nil {
			// Duplicate registration already owns this identity. Never release
			// possibly live capacity merely because bookkeeping could not register.
			o.loggerForRun(req).Error("protected host hold registration failed; retaining resources", "run_id", req.RunID, "error", holdErr)
		}
		slotTransferredToHold = true
	}
	// A private direct exec has no tmux identity. Until the actual provider
	// confirms termination, every return (including panic unwinding) must
	// retain its original admission, runtime, HOME and credentials.
	privateExecMayLive := false
	privateExecID := ""
	defer func() {
		if privateExecMayLive && !slotTransferredToHold {
			transferHostHold(privateExecID, false)
		}
	}()
	env, workDir, err := o.preparePreflightDirs(ctx, req, env, fileCreds, keeperEnabled, runState.ID)
	if err != nil {
		return err
	}
	spans.Mark("preflight")

	execCfg, err := o.buildExecCommand(ctx, req, cmd, env, workDir)
	if err != nil {
		if req.managedLaunch != nil {
			o.failRun(ctx, req, runState.ID, "error")
		}
		return err
	}

	o.noteRunCommand(req.RunID, execCfg.Cmd)

	timeout := RunLimit(req.TimeoutSecs)
	execCtx, cancel := context.WithTimeoutCause(ctx, timeout, errAgentDeadline)
	defer cancel()
	o.recordRunEnd(execCtx, req)

	cIDShort := shortID(req.ContainerID)

	// The run's credential values, collected once. They feed three sinks: the
	// streamed-output scrubber (wrapScrubHandler below), the end-of-stream
	// capture (streamOutput) and — from here on — every exec.command journal
	// emit. Collected here rather than beside the handler wrap because the
	// start emit fires first and needs them.
	secretValues := collectSecretValues(req)
	// journalCmd is the only argv form allowed to leave this function: the
	// prompt-bearing elements are gone, what remains is scrubbed and capped.
	// See journal_exec_command.go for why removal rather than scrubbing.
	journalCmd := journalArgv(cmd, req, secretValues)

	// The process log takes the same form. It is a softer sink than the
	// journal — operator-only, rotated, not hash-chained — but it is still a
	// place the whole prompt should not be copied to on every run (#2215),
	// and the sanitised argv keeps the flags and the command shape an operator
	// is actually reading it for.
	spans.Mark("exec_setup")
	spans.Log(o.loggerForRun(req), "agent launch timings", append([]any{"agent_id", req.AgentID, "run_id", req.RunID, "container_id", cIDShort}, prompt.attrs()...)...)
	o.loggerForRun(req).Info("exec agent", "agent_id", req.AgentID, "container_id", cIDShort, "cmd", journalCmd.argv)

	// Crow's Nest: emit the command start so the live terminal UI can
	// open a new block before any output streams. Payload carries the
	// argv for the UI and the container ID + agent scope; full stdout
	// is streamed separately by the existing handler pipeline.
	execStart := time.Now()
	j := o.journalForRun(req)
	_, _ = j.Emit(ctx, JournalEntry{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		MissionID:   req.MissionID,
		Type:        "exec.command",
		Severity:    "info",
		ActorType:   "agent",
		ActorID:     req.AgentID,
		Summary:     fmt.Sprintf("%s runs %s", req.AgentSlug, truncateCmd(journalCmd.argv, 120)),
		Payload:     execCommandPayload(req, journalCmd, "start", nil),
		Refs:        map[string]any{"chat_id": req.ChatID, "container_id": req.ContainerID},
	})
	// Flip agent to busy for the Watch Roster. The presence sweeper
	// reverts to offline after idle timeout if the agent crashes before
	// the matching "online" emit at end-of-run fires.
	// Flip the Watch Roster to busy AND emit the agent.status_change
	// journal entry on transition. Tracker implementation
	// (server/presence_adapter.go) owns both writes so the row and
	// the journal stay in lock-step — previously only the journal
	// entry fired and /crows-nest always showed an empty roster.
	_ = o.getPresence().Track(ctx, PresenceInput{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		MissionID:   req.MissionID,
		Status:      "busy",
		Details:     map[string]any{"current_chat_id": req.ChatID},
	})

	// The creation boundary. The gate is asked here, after every preparation
	// and immediately before the exec is created, and its answer is the only
	// authoritative statement of whether a process was requested: the
	// exec.command entry above is queued telemetry whose persistence and
	// failure are both invisible to this line. A refusal creates nothing.
	if req.managedLaunch != nil {
		// Re-read stored authority after preflight, then attest immediately
		// before the durable creation gate. A changed build requires a new run.
		fresh, err := o.currentManagedDescriptor(execCtx, req)
		if err == nil && (fresh == nil || fresh.ImageID != req.managedLaunch.ImageID || fresh.RevisionID != req.managedLaunch.RevisionID || fresh.LockSHA256 != req.managedLaunch.LockSHA256 || fresh.Artifact != req.managedLaunch.Artifact || fresh.Version != req.managedLaunch.Version || fresh.Binary != req.managedLaunch.Binary) {
			err = fmt.Errorf("managed launch: build authority changed during preflight")
		}
		if err == nil {
			err = o.attestManagedLaunch(execCtx, req.ContainerID, *req.managedLaunch)
		}
		if err != nil {
			o.failRun(ctx, req, runState.ID, "error")
			refused := fmt.Errorf("%w: %w", ErrExecRefused, err)
			_, _ = j.Emit(ctx, JournalEntry{WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID, MissionID: req.MissionID,
				Type: "exec.command", Severity: "warn", ActorType: "agent", ActorID: req.AgentID,
				Summary: fmt.Sprintf("%s managed exec refused before creation", req.AgentSlug),
				Payload: execCommandPayload(req, journalCmd, "end", map[string]any{"error": refused.Error(), "refused": true, "duration_ms": time.Since(execStart).Milliseconds()})})
			o.markAgentOnline(ctx, req, map[string]any{"reason": "exec_refused"})
			return refused
		}
	}
	if err := o.qualifyMooringDocumentExec(execCtx, req, execCfg, runEndToken); err != nil {
		return ErrPrivateRunUnqualified
	}
	if req.ExecGate != nil {
		if gateErr := req.ExecGate(ctx); gateErr != nil {
			refused := fmt.Errorf("%w: %w", ErrExecRefused, gateErr)
			o.loggerForRun(req).Warn("exec creation refused at the gate; no process was created",
				"agent_id", req.AgentID, "run_id", req.RunID, "error", gateErr)
			o.failRun(ctx, req, runState.ID, "error")
			_, _ = j.Emit(ctx, JournalEntry{
				WorkspaceID: req.WorkspaceID,
				CrewID:      req.CrewID,
				AgentID:     req.AgentID,
				MissionID:   req.MissionID,
				Type:        "exec.command",
				Severity:    "warn",
				ActorType:   "agent",
				ActorID:     req.AgentID,
				Summary:     fmt.Sprintf("%s exec REFUSED before creation: %v", req.AgentSlug, gateErr),
				Payload: execCommandPayload(req, journalCmd, "end", map[string]any{
					"error":       refused.Error(),
					"refused":     true,
					"duration_ms": time.Since(execStart).Milliseconds(),
				}),
			})
			o.markAgentOnline(ctx, req, map[string]any{"reason": "exec_refused"})
			return refused
		}
	}
	o.logCodexContainerBoundary(req)
	privateExecMayLive = req.strictContentPrivacy
	launched = true // from here on the agent may change packages
	var result *provider.ExecResult
	if req.HostOutputDir != "" {
		result, err = o.startHostExec(execCtx, req, runState, execCfg, secretValues)
	} else {
		execCfg.BeforeStart = func(execID string) error { return o.noteStarting(runState, execID) }
		result, err = o.container.Exec(execCtx, execCfg)
		if err == nil && result != nil {
			o.noteStarted(req, result.ExecID)
		}
	}
	if result != nil {
		privateExecID = result.ExecID
	}
	if errors.Is(err, provider.ErrExecNotStarted) {
		privateExecMayLive, launched = false, false
		return o.endUnstartedRun(ctx, req, runState.ID, journalCmd, execStart, err)
	}
	if err != nil {
		if req.strictContentPrivacy {
			return ErrPrivateRunUnqualified
		}
		var unknown *provider.ExecStartUnknownError
		if errors.As(err, &unknown) {
			agentExecStillRunning, slotTransferredToHold = true, true
			hold := &detachedHold{runID: req.RunID, containerID: req.ContainerID, agentSlug: req.AgentSlug, execID: unknown.ExecID, req: req, startUnknown: true, release: releaseRunSlot, startedAt: execStart, finalize: func() {
				releaseRunHome(req.ContainerID, req.AgentSlug, req.RunID)
				o.cleanupRunHomeWithLogger(req.ContainerID, req.AgentSlug, req.RunID, runEndToken, o.loggerForRun(req))
				if fileCreds && o.releaseAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID) {
					o.cleanupAgentSecretsWithLogger(req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req))
				}
			}}
			return o.holdUnknownStart(ctx, req, hold, err)
		}
		if req.HostOutputDir != "" && errors.Is(err, ErrHostCaptureUnconfirmed) {
			// A cancellation may have cut off the start, not prevented it.
			mustEnd := ctx.Err() != nil && !o.leaving.Load() && !callerLeft(ctx) && !o.explicitStopCaused(ctx, req.RunID)
			if mustEnd {
				o.noteStopRecorded(req.RunID, mustEndOrigin(ctx))
			}
			transferHostHold("", mustEnd)
			return err
		}
		o.loggerForRun(req).Error("exec agent failed", "error", err, "agent_id", req.AgentID)
		o.failRun(ctx, req, runState.ID, "error")
		// Emit the terminal exec.command event for the failure path
		// too so Crow's Nest doesn't show a hanging "running" block
		// when Docker exec create/attach fails before the command runs.
		_, _ = j.Emit(ctx, JournalEntry{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			MissionID:   req.MissionID,
			Type:        "exec.command",
			Severity:    "error",
			ActorType:   "agent",
			ActorID:     req.AgentID,
			Summary:     fmt.Sprintf("%s exec FAILED: %v", req.AgentSlug, err),
			Payload: execCommandPayload(req, journalCmd, "end", map[string]any{
				"error":       err.Error(),
				"duration_ms": time.Since(execStart).Milliseconds(),
			}),
		})
		return fmt.Errorf("exec agent: %w", err)
	}

	// B7 (§10.3 Tier 2, #2356): the exec that just started is this run's
	// live process — the one a hard stop needs to find again by pid. Fired
	// unconditionally (not gated on OnExecStarted's own error handling; it
	// has none — see its doc) and BEFORE streamOutput below starts
	// draining, so a hard stop requested in the same instant the exec
	// begins still has an exec id to look up.
	if req.OnExecStarted != nil {
		req.OnExecStarted(result.ExecID)
	}

	// Journal tap: accumulate the agent's reply for the end-of-run
	// chat.agent_response journal entry. CRITICAL (CodeRabbit): this tap sits
	// AFTER the scrubber (stream → scrub → journalTap → user) so the buffer
	// only ever sees REDACTED text — a split/encoded secret stripped from the
	// live stream can no longer land verbatim in the persisted journal entry.
	// Capped buffer (8 KB) keeps memory bounded for chatty replies while still
	// preserving the typical "thinking + final answer" payload size.
	const responseCap = 8 * 1024
	var responseBuf strings.Builder
	var responseBlocks textblock.Joiner
	journalTap := EventHandler(func(event AgentEvent) {
		separator := textSeparator(&responseBlocks, event)
		if !req.strictContentPrivacy && event.Type == "text" && responseBuf.Len() < responseCap {
			remaining := responseCap - responseBuf.Len()
			text := separator + event.Content
			if len(text) <= remaining {
				responseBuf.WriteString(text)
			} else {
				responseBuf.WriteString(text[:remaining])
			}
		}
		// handler may be nil (no live consumer); the scrubber still runs so the
		// journal buffer above receives REDACTED text.
		if handler != nil {
			handler(event)
		}
	})
	// Wrap handler with credential scrubbing to prevent secret leakage
	// in agent output (prompt injection defense). SC1: feed the stateful
	// stream scrubber the run's credential values (collected above, before the
	// first journal emit) so split/encoded secrets are caught across streamed
	// deltas, and flush the buffered tail once the stream ends.
	scrubHandler, flushScrub := o.wrapScrubHandler(journalTap, secretValues)
	// loggedModel guards the one-shot resolved-model log so a multi-init
	// stream (sub-agents, restarts) doesn't re-log on every system event.
	var loggedModel bool
	// loggedDecodeError keeps the partial-decode warning to one per run. A
	// mistyped field repeats on every line of a stream, and a warning that
	// repeats stops being read.
	var loggedDecodeError bool
	// emittedSessionInit is the session-init entry's own one-shot guard. Kept
	// separate from loggedModel: a run can see an init without a model, and a
	// model without an init.
	var emittedSessionInit bool
	// guard stops a background run that keeps repeating one call (loop_guard.go).
	guard := &loopGuard{}
	// inBand records a run-level failure the agent CLI reports inside its own
	// event stream while still exiting 0 — a refusal, an internal CLI error, an
	// exhausted quota. Every adapter parses that signal already; this is the
	// one place that reads it, so the terminal status below can stop treating
	// "exit 0" as "it worked". Tool-level failures are deliberately excluded —
	// see inband_failure.go for the run-vs-tool boundary.
	var inBand inBandFailure
	var documentInitDiagnostic mooringDocumentInitDiagnostic
	var nativeInitDiagnostic nativeCraftInitDiagnostic
	defer nativeInitDiagnostic.report(o.logger, req)
	var nativeToolDiagnostic nativeCraftToolDiagnostic
	defer nativeToolDiagnostic.report(o.logger, req)
	var documentToolDiagnostic mooringDocumentToolDiagnostic
	defer documentToolDiagnostic.report(o.logger, req)
	usageModel := req.LLMModel
	tappedHandler := EventHandler(func(event AgentEvent) {
		inBand.observe(event)
		documentInitDiagnostic.observe(o.logger, req, event)
		nativeInitDiagnostic.observe(o.logger, req, event)
		nativeToolDiagnostic.observe(req, event)
		documentToolDiagnostic.observe(req, event)
		if !req.strictContentPrivacy && event.Type == "system" {
			if meta, ok := event.Metadata.(map[string]any); ok {
				if model, ok := meta["model"].(string); ok && model != "" {
					usageModel = model
				}
			}
		}
		event.subscriptionUsage = o.recordSubscriptionUsage(execCtx, req, runState.ID, usageModel, event)
		// A line that decoded partially kept whatever matched and dropped the
		// rest; the parser records which field it could not read. Say so once
		// per run: the dropped field is data the CLI sent us and nothing else
		// reports its loss, which is how a shape change stays invisible until
		// somebody notices a surface has gone quiet (#1954).
		if !req.strictContentPrivacy && !loggedDecodeError {
			if m, ok := event.Metadata.(map[string]interface{}); ok {
				if note, _ := m["decode_error"].(string); note != "" {
					loggedDecodeError = true
					o.loggerForRun(req).Warn("stream line only partly decoded — a field the CLI sent was dropped",
						"agent_id", req.AgentID,
						"adapter", req.CLIAdapter,
						"decode_error", note,
					)
				}
			}
		}
		// Surface the model the run ACTUALLY resolved to. adapter_claude.go
		// stamps meta["model"] on the session-init system event — that's
		// ground truth for what the API served (the subscription may serve
		// a lower tier than the requested --model). Compare against the
		// requested override and WARN loudly on a family fallback.
		if !req.strictContentPrivacy && event.Type == "system" {
			if m, ok := event.Metadata.(map[string]interface{}); ok {
				if !loggedModel {
					if actual, ok := m["model"].(string); ok && actual != "" {
						loggedModel = true
						version, _ := m["claude_code_version"].(string)
						keySource, _ := m["apiKeySource"].(string)
						logResolvedModel(o.loggerForRun(req), req.AgentID, req.LLMModel, actual, version, keySource)
					}
				}
				// Persist the session's provenance so a --mcp-config entry the
				// CLI silently skipped is visible in the feed rather than only
				// in a log line nobody tails. See session_init_signal.go for
				// what may and may not be copied out of this map.
				//
				// Keyed on the init subtype and its own one-shot guard, NOT on
				// the resolved-model branch above: an init that reports a
				// skipped server and no model must still raise the alert, and
				// a later api_retry envelope must not be mistaken for a
				// session opening.
				if !emittedSessionInit {
					if subtype, _ := m["subtype"].(string); subtype == "init" {
						emittedSessionInit = true
						o.emitSessionInitSignal(ctx, req, m)
					}
				}
			}
		}
		// PR-C F4.2: invoke the sampled behavior monitor on every
		// tool_call event. The hook's MaybeEvaluate is the sampling
		// gate — most calls return (nil, false) without firing the
		// LLM. When sampled, the evaluator runs against the configured
		// Behavior aux slot and returns a BlockedError on a DENY in
		// block mode + strict/guided. We dispatch via the narrow
		// PostToolCallObserver setter so this package stays decoupled
		// from internal/keeper/* (a nil observer is the test/dev
		// default and a no-op on the hot path).
		//
		// The call runs in a goroutine because:
		//   (a) the underlying LLM call is up to ~8s on Haiku
		//       (PRD §6 F3 default timeout) and we must not block
		//       the agent's tool-call → tool-result loop on it;
		//   (b) BlockedError handling for past tool calls is a
		//       journal/inbox write, not a synchronous interrupt —
		//       MVP scope per PRD §6 F4.2 "warn mode never blocks";
		//   (c) the platform hook is sampled, not per-call, so a
		//       goroutine per sampled call is bounded by the sample
		//       rate (default every 5th).
		if event.Type == "tool_call" {
			o.dispatchToolCallObservers(req, event)
			// cancel only ends the observer. The process is stopped, and its end
			// proven, after the stream returns.
			if m, ok := event.Metadata.(map[string]interface{}); ok && !req.InteractiveChat {
				name, _ := m["tool_name"].(string)
				if guard.observe(name, m["input"]) {
					loggedTool := name
					if req.strictContentPrivacy {
						loggedTool = "[private tool]"
						// A fixed host-side counter signal, without the tool,
						// provider diagnostic or any child-selected fields.
						o.logger.Warn("loop guard tripped — aborting private run", "run_id", req.RunID)
					}
					o.loggerForRun(req).Warn("loop guard tripped — aborting run",
						"agent_id", req.AgentID,
						"agent_slug", req.AgentSlug,
						"tool", loggedTool,
						"threshold", loopGuardThreshold,
					)
					cancel()
				}
			}
		}
		if scrubHandler != nil {
			scrubHandler(event)
		}
	})
	rawOutput, outputErr := o.streamOutput(execCtx, result, req, tappedHandler, secretValues)
	var streamErr *RunOutputError
	if errors.As(outputErr, &streamErr) && streamErr.DeadlineSource == RunDeadlineAgent {
		streamErr.Limit = timeout
	}
	// Drain the stream scrubber's overlap buffer now the stream has ended,
	// so any secret straddling the final chunk (or short output held back
	// entirely) is scrubbed and the redacted tail still reaches the user.
	flushScrub()
	if response := strings.TrimSpace(responseBuf.String()); response != "" && req.HostOutputDir == "" && !req.strictContentPrivacy {
		responseSummary := response
		if len(responseSummary) > 240 {
			responseSummary = responseSummary[:240] + "…"
		}
		// Emit fires regardless of cancellation, so the entry lands even on a
		// stop. WithoutCancel keeps what the context says about the run (its
		// ids and the chat it belongs to). The truncation
		// happens at the buffer level upstream, so length_chars is the
		// true reply size while `content` is the captured prefix.
		emitCtx, cancelEmit := context.WithTimeout(context.WithoutCancel(ctx), endOfStreamEmitTimeout)
		defer cancelEmit()
		_, _ = o.journalForRun(req).Emit(emitCtx, JournalEntry{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			MissionID:   req.MissionID,
			Type:        "chat.agent_response",
			Severity:    "info",
			ActorType:   "agent",
			ActorID:     req.AgentID,
			Summary:     fmt.Sprintf("%s → user: %s", req.AgentSlug, responseSummary),
			Payload: map[string]any{
				"chat_id":      req.ChatID,
				"agent_slug":   req.AgentSlug,
				"content":      response,
				"length_chars": responseBuf.Len(),
				"truncated":    responseBuf.Len() >= responseCap,
			},
			Refs: map[string]any{"chat_id": req.ChatID},
		})
	}

	// A cancelled step and the run's own limit end the agent as surely as a
	// person's stop does. A server that goes down leaves it at work for the next
	// one, and so does a caller that only lost its connection.
	var hostEnd *RunOutputError // why this run ends although nobody asked for it
	if req.HostOutputDir != "" && ctx.Err() == nil && !guard.Tripped() {
		if hostEnd = o.endedByHelper(ctx, runState, result.ExecID, timeout); hostEnd == nil && errors.Is(context.Cause(execCtx), errAgentDeadline) {
			hostEnd = agentLimitError(timeout)
		}
	}
	hostStop := req.HostOutputDir != "" && o.explicitStopCaused(ctx, req.RunID)
	if hostStop || hostEnd != nil || req.HostOutputDir != "" && ctx.Err() != nil && !o.leaving.Load() && !callerLeft(ctx) {
		if !hostStop && hostEnd == nil {
			// The limit is in the run's record already. A server that goes down
			// before the end is confirmed leaves the rest to the next one.
			o.noteStopRecorded(req.RunID, mustEndOrigin(ctx))
		}
		overdue := !hostStop && hostEnd == nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
		stopCtx, stopCancel := context.WithTimeout(context.Background(), o.protectedStopWait)
		protectedRun := runState
		protectedRun.ExecID = result.ExecID
		snapshot, stopErr := o.confirmProtectedRunStop(stopCtx, RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: req.managedLaunch != nil}, protectedRun, hostStop && hostEnd == nil)
		stopCancel()
		// The capture itself may say that the helper cut the agent off. Its
		// code then tells nothing more.
		if stopErr == nil && (snapshot.Result.ExitCode == 143 || snapshot.Result.ExitCode == 137 || hostEnd != nil && snapshot.Result.Reason != "exited") {
			if req.OnExecTerminal != nil {
				req.OnExecTerminal(snapshot.Result.ExitCode)
			}
			if req.CapturedExit != nil {
				req.CapturedExit(snapshot.Result.CompletedAt)
			}
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), preflightExecTimeout)
			defer cleanCancel()
			status, summary, reason := "cancelled", "explicit stop confirmed", "explicit_stop_confirmed"
			end := map[string]any{"cancelled": true, "exit_code": snapshot.Result.ExitCode}
			switch {
			case hostStop:
			case hostEnd != nil && hostEnd.Reason != RunOutputDeadline:
				status, summary, reason = "error", hostEnd.Error(), hostEnd.Reason
				end = map[string]any{"reason": reason, "exit_code": snapshot.Result.ExitCode}
			case hostEnd != nil, overdue:
				status, summary, reason = "error", "execution deadline exceeded", RunOutputDeadline
				end = map[string]any{"reason": RunOutputDeadline, "exit_code": snapshot.Result.ExitCode}
			default:
				summary, reason = "CANCELLED", "cancelled"
				end["reason"] = RunOutputCanceled
			}
			o.failRun(cleanCtx, req, runState.ID, status)
			o.emitExecEnd(cleanCtx, req, result.ExecID, journalCmd, "warn", fmt.Sprintf("%s: %s", req.AgentSlug, summary), execStart, end)
			o.markAgentOnline(cleanCtx, req, map[string]any{"reason": reason})
			o.noteRunGone(req.RunID)
			o.awaitStoppedRoutines(req.RunID)
			var left error
			if o.StopLeftCommands(req.RunID) {
				left = ErrStoppedCommandMayFinish
			}
			if hostEnd != nil && !hostStop {
				hostEnd.FinishedAt = time.Now().UTC()
				hostEnd.ExitCode = &snapshot.Result.ExitCode
				return errors.Join(hostEnd, left)
			}
			if overdue {
				limitErr := &RunOutputError{Reason: RunOutputDeadline, DeadlineSource: RunDeadlineParent, FinishedAt: time.Now().UTC(), ExitCode: &snapshot.Result.ExitCode}
				if until, ok := ctx.Deadline(); ok {
					limitErr.Limit = until.Sub(runState.StartedAt).Round(time.Second)
				}
				return errors.Join(fmt.Errorf("%w: %w", limitErr, ctx.Err()), left)
			}
			if !hostStop {
				return fmt.Errorf("run cancelled: %w", errors.Join(ctx.Err(), left))
			}
			return errors.Join(context.Canceled, ErrExecutionStopConfirmed, left)
		}
		// A late success, an unrelated failure or missing protected terminal
		// evidence belongs to recovery; it is never a cancellation receipt.
		if hostStop {
			transferHostHold(result.ExecID, false)
			if stopErr != nil {
				// As text only: what it wraps must not change what this end means.
				return fmt.Errorf("%w: explicit stop outcome requires recovery: %v", ErrHostCaptureUnconfirmed, stopErr)
			}
			return fmt.Errorf("%w: explicit stop outcome requires recovery", ErrHostCaptureUnconfirmed)
		}
		transferHostHold(result.ExecID, stopErr != nil)
		if stopErr != nil {
			o.loggerForRun(req).Error("the agent of an ended run could not be stopped; holding it and trying again",
				"agent_id", req.AgentID, "run_id", req.RunID, "exec_id", result.ExecID, "error", stopErr)
			return fmt.Errorf("%w: %w: %w", ErrHostCaptureUnconfirmed, ErrStopNotConfirmed, stopErr)
		}
		return fmt.Errorf("%w: the agent ended before the stop reached it", ErrHostCaptureUnconfirmed)
	}
	if req.HostOutputDir != "" && (ctx.Err() != nil || execCtx.Err() != nil) {
		if guard.Tripped() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), preflightExecTimeout)
			_, _ = o.StopRunAt(stopCtx, RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: req.managedLaunch != nil})
			stopCancel()
		}
		transferHostHold(result.ExecID, false)
		if outputErr != nil {
			return errors.Join(ErrHostCaptureUnconfirmed, outputErr)
		}
		return fmt.Errorf("%w: controller observer ended", ErrHostCaptureUnconfirmed)
	}
	if req.strictContentPrivacy && (ctx.Err() != nil || execCtx.Err() != nil) {
		return ErrPrivateRunUnqualified
	}
	var running bool
	var exitCode int
	var inspErr error
	if req.strictContentPrivacy {
		// Only inspection of this exact direct exec can release private
		// custody. A cancellation racing the context check above can interrupt the
		// inspection, but cannot let uninitialized results stand for proof.
		exitCode, inspErr = o.privateExecTerminalCode(ctx, execCtx.Done(), result.ExecID, o.loggerForRun(req))
		if inspErr != nil {
			return inspErr
		}
		privateExecMayLive = false
	} else if req.HostOutputDir == "" && ctx.Err() == nil && !guard.Tripped() {
		running, exitCode, inspErr = o.awaitExecTerminalWithLogger(ctx, execCtx.Done(), result.ExecID, o.loggerForRun(req), func() (bool, error) {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), preflightExecTimeout)
			defer probeCancel()
			return o.RunIsAliveAt(probeCtx, RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: req.managedLaunch != nil})
		})
	}

	// A Stop can arrive while the legacy exec is being inspected after EOF.
	// Check cancellation after that wait so it still takes the exact-stop path.
	// A cancelled observer alone does not prove its execution stopped.
	// The loop guard ended only the observer, so its run takes the same path, and
	// so does a run that is still working when its own time limit has passed.
	limitReached := running && ctx.Err() == nil && !guard.Tripped() && errors.Is(context.Cause(execCtx), errAgentDeadline)
	if req.HostOutputDir == "" && (ctx.Err() != nil || guard.Tripped() || limitReached) && !req.strictContentPrivacy {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), preflightExecTimeout)
		defer cleanCancel()
		location := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: req.managedLaunch != nil}
		if o.explicitStopCaused(ctx, req.RunID) {
			o.recordStopRequest(req.RunID, ChatStopOrigin)
			// The note of the request itself may still be on its way. Without it
			// the stop would neither end nor look for what the run detached.
			o.stopRequests.request(req.RunID)
		}
		stopped, stoppedExit, stopErr := o.confirmLegacyRunStop(cleanCtx, location, result.ExecID)
		var endedByRuntime bool
		if errors.Is(stopErr, ErrStopRefused) {
			if _, stopErr = o.endRefusedRun(req, location, result.ExecID); stopErr == nil {
				// The runtime dropped the exec's record with its exit code.
				stopped, endedByRuntime, stoppedExit = true, true, -1
			}
			// The runtime may have used up the time the bookkeeping below needs.
			var endCancel context.CancelFunc
			cleanCtx, endCancel = context.WithTimeout(context.Background(), preflightExecTimeout)
			defer endCancel()
		}
		if stopErr != nil || !stopped {
			agentExecStillRunning = true
			// Only the attempt that a stop itself caused has a result to note. When
			// the server is going down, the attempt was not that stop's, and one
			// that is accepted right now belongs to the next server: a result
			// written over it would keep that server from finishing it.
			if errors.Is(context.Cause(ctx), ws.ErrExplicitStopRequested) || !ws.StopRequested(ctx) && o.agentStopRequested(req.RunID) {
				o.noteStopState(req.RunID, stopStateOf(stopErr))
			}
			o.updateRunStatusForRun(context.Background(), req, runState.ID, "running")
			heldReq := req
			hold := &detachedHold{runID: req.RunID, containerID: req.ContainerID, agentSlug: req.AgentSlug, execID: result.ExecID, req: heldReq, requireExecTerminal: true, loopDetected: guard.Tripped() && ctx.Err() == nil, limitReached: limitReached, release: releaseRunSlot, startedAt: execStart, finalize: func() {
				releaseRunHome(req.ContainerID, req.AgentSlug, req.RunID)
				o.cleanupRunHomeWithLogger(req.ContainerID, req.AgentSlug, req.RunID, runEndToken, o.loggerForRun(req))
				if fileCreds && o.releaseAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID) {
					o.cleanupAgentSecretsWithLogger(req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req))
				}
			}}
			if err := o.registerDetachedHold(hold, o.detachedPollInterval); err != nil {
				o.loggerForRun(req).Error("cancel stop hold registration failed; retaining ownership", "run_id", req.RunID, "error", err)
			}
			slotTransferredToHold = true
			if limitReached {
				return fmt.Errorf("%w: the time limit did not confirm exact execution stop: %w", ErrDetachedStillRunning, errors.Join(stopErr, agentLimitError(timeout)))
			}
			return fmt.Errorf("%w: cancellation did not confirm exact execution stop: %w", ErrDetachedStillRunning, stopErr)
		}
		if guard.Tripped() && ctx.Err() == nil {
			if req.OnExecTerminal != nil {
				req.OnExecTerminal(stoppedExit)
			}
			o.failRun(cleanCtx, req, runState.ID, "error")
			o.loggerForRun(req).Warn("run aborted by loop guard", "agent_id", req.AgentID, "exec_id", result.ExecID)
			o.emitExecEnd(cleanCtx, req, result.ExecID, journalCmd, "warn",
				fmt.Sprintf("%s: ABORTED — stuck loop (same tool call ×%d)", req.AgentSlug, loopGuardThreshold),
				execStart, map[string]any{"reason": "loop_detected", "exit_code": stoppedExit})
			o.markAgentOnline(cleanCtx, req, map[string]any{"reason": "loop_detected"})
			o.noteRunGone(req.RunID)
			o.awaitStoppedRoutines(req.RunID)
			loopErr := fmt.Errorf("run aborted: agent repeated the same tool call %d times (stuck loop)", loopGuardThreshold)
			if o.StopLeftCommands(req.RunID) {
				return errors.Join(loopErr, ErrStoppedCommandMayFinish)
			}
			return loopErr
		}
		// The end of the process is proven here. After a person's stop the code
		// may still say nothing: a CLI may close its turn and exit cleanly, Codex
		// always exits with 1, and Podman reports -1 for an exec whose client has let go of it. An end
		// that no delivered signal preceded stays what it was.
		askedToStop := o.explicitStopCaused(ctx, req.RunID) || o.agentStopRequested(req.RunID)
		endedByStop := askedToStop && o.stopDelivered(req.RunID)
		// A person's stop that arrived while the limit was ending the run is
		// still a stop. Without one, a run the limit ended has timed out, also
		// when its CLI answered the signal with a clean exit.
		endedByLimit := limitReached && !askedToStop &&
			(o.stopDelivered(req.RunID) || endedByRuntime || isStopExit(stoppedExit, o.stopInterrupted(req.RunID)))
		if endedByLimit {
			streamErr = agentLimitError(timeout)
			outputErr = streamErr
		}
		if endedByStop || endedByLimit || endedByRuntime || isStopExit(stoppedExit, o.stopInterrupted(req.RunID)) {
			stoppedAt := time.Now().UTC()
			if req.OnExecTerminal != nil {
				req.OnExecTerminal(stoppedExit)
			}
			if req.ObservedEnd != nil {
				req.ObservedEnd(stoppedAt.Format(time.RFC3339Nano))
			}
			if streamErr != nil && streamErr.Reason == RunOutputDeadline && (endedByLimit || !limitReached) {
				streamErr.FinishedAt = stoppedAt
				streamErr.ExitCode = &stoppedExit
				o.failRun(cleanCtx, req, runState.ID, "error")
				o.emitExecEnd(cleanCtx, req, result.ExecID, journalCmd, "warn",
					fmt.Sprintf("%s: execution deadline exceeded", req.AgentSlug), execStart,
					map[string]any{"reason": streamErr.Reason, "exit_code": stoppedExit})
				o.markAgentOnline(cleanCtx, req, map[string]any{"reason": streamErr.Reason})
				if endedByLimit {
					o.noteRunGone(req.RunID)
					if o.StopLeftCommands(req.RunID) {
						return errors.Join(outputErr, ErrStoppedCommandMayFinish)
					}
				}
				return outputErr
			}
			if req.RequireCompleteChatOutput && req.CapturedExit != nil {
				req.CapturedExit(stoppedAt.Format(time.RFC3339Nano))
			}
			o.failRun(cleanCtx, req, runState.ID, "cancelled")
			o.loggerForRun(req).Info("run cancelled", "agent_id", req.AgentID, "exec_id", result.ExecID)
			// Close the Crow's Nest exec.command block and flip the Watch
			// Roster off busy on cancellation too — otherwise stopped
			// runs leave the live terminal hanging and presence stuck on
			// "busy" until the 5-min idle sweeper corrects it. Uses
			// cleanCtx so journal writes complete even after ctx expired.
			o.emitExecEnd(cleanCtx, req, result.ExecID, journalCmd, "warn",
				fmt.Sprintf("%s: CANCELLED (%dms)", req.AgentSlug, time.Since(execStart).Milliseconds()),
				execStart, map[string]any{"cancelled": true, "reason": RunOutputCanceled})
			o.markAgentOnline(cleanCtx, req, map[string]any{"reason": "cancelled"})
			// The run is cancelled either way, but only the chat's explicit
			// stop request may receive a confirmation: a hub or server
			// shutdown, or a concurrent agent stop, ended it for another
			// reason.
			o.noteRunGone(req.RunID)
			o.awaitStoppedRoutines(req.RunID)
			var left error
			if o.StopLeftCommands(req.RunID) {
				left = ErrStoppedCommandMayFinish
			}
			if o.explicitStopCaused(ctx, req.RunID) {
				return fmt.Errorf("run cancelled: %w", errors.Join(ctx.Err(), ErrExecutionStopConfirmed, left))
			}
			if ctx.Err() == nil {
				return errors.Join(ErrAgentStopped, left) // stopped while the limit was ending it
			}
			return fmt.Errorf("run cancelled: %w", errors.Join(ctx.Err(), left))
		}
		// Exact termination is known, but its exit is not a stop signal.
		// Continue the original success/failure/in-band classification; do
		// not overwrite a natural result merely because the observer ended.
		if req.ObservedTerminalAfterStop != nil {
			req.ObservedTerminalAfterStop()
		}
		terminalCtx, terminalCancel := context.WithTimeout(context.WithoutCancel(ctx), preflightExecTimeout)
		defer terminalCancel()
		ctx = terminalCtx
		running, exitCode, inspErr = false, stoppedExit, nil
	}

	if req.HostOutputDir != "" {
		snapshot, snapshotErr := o.ReadRetainedRunResult(ctx, RunState{ID: runState.ID, ContainerID: runState.ContainerID, ExecID: result.ExecID, Output: runState.Output})
		if snapshotErr != nil || !snapshot.Complete || snapshot.Result.Reason != "exited" {
			transferHostHold(result.ExecID, false)
			return fmt.Errorf("%w: protected terminal output requires reconciliation", ErrHostCaptureUnconfirmed)
		}
		analysisRun := runState
		analysisRun.ExecID = result.ExecID
		analysis, analysisErr := o.AnalyzeRetainedRun(ctx, analysisRun)
		if analysisErr != nil || analysis.Unknown {
			transferHostHold(result.ExecID, false)
			return fmt.Errorf("%w: protected CLI terminal semantics require reconciliation", ErrHostCaptureUnconfirmed)
		}
		if req.CapturedExit != nil && snapshot.Result.CompletedAt != "" {
			req.CapturedExit(snapshot.Result.CompletedAt)
		}
		exitCode = snapshot.Result.ExitCode
	}
	if inspErr != nil {
		// ExecInspect itself failed — daemon unreachable, exec id already
		// reaped, whatever — so `running` and `exitCode` above are their zero
		// values, NOT a real answer. Letting that stand in for one is exactly
		// the class of bug this package has shipped twice already: the
		// sidecar health probe once reported an unreachable daemon as a
		// failed (healthy) sidecar, and imagePresentLocally once reported it
		// as a missing image. Here the zero values point the other way and
		// are worse: exitCode==0 with running==false falls straight into the
		// "completed" branch below, so an inspection that could not run
		// would be reported as a run that SUCCEEDED — a failure invisible to
		// everyone, since nothing about it looks wrong downstream.
		//
		// This function's own sibling, execExitStatus (memory.go), already
		// codifies the doctrine for this exact call: an inspect error is an
		// UNKNOWN outcome, and UNKNOWN degrades to failure, never to
		// success, because a false failure costs a retry while a false
		// success costs never knowing the run failed at all. Failing OPEN
		// here — guessing `running=true` and coasting the run at "running"
		// forever — would be a different flavor of the same invisible
		// failure: nothing would ever re-inspect it, and the agent would
		// stay marked busy indefinitely. So: fail CLOSED. Mark the run
		// "error" (there is no third "unknown" terminal state in the
		// RunState/audit enum — see runAuditActions — and "error" is the
		// fail-safe member of the two that exist), log the reason, emit a
		// distinct Crow's Nest entry so the exec.command block does not read
		// as a clean or even a normal failed run, and return a typed error
		// so callers can tell "the agent failed" apart from "we don't know
		// what the agent did".
		visibleInspectErr := privateRunError(req, inspErr)
		o.loggerForRun(req).Error("exec inspect failed; run outcome unknown, failing closed",
			"agent_id", req.AgentID, "exec_id", result.ExecID, "error", visibleInspectErr)
		o.failRun(ctx, req, runState.ID, "error")
		o.emitExecEnd(ctx, req, result.ExecID, journalCmd, "warn",
			fmt.Sprintf("%s: outcome UNKNOWN — exec inspect failed: %v", req.AgentSlug, visibleInspectErr),
			execStart, map[string]any{"outcome": "unknown", "inspect_error": visibleInspectErr.Error()})
		o.markAgentOnline(ctx, req, map[string]any{"reason": "exec_inspect_failed"})
		return fmt.Errorf("exec inspect failed, run outcome unknown: %w", inspErr)
	}
	finishedAt := time.Now().UTC()
	if !running && req.HostOutputDir == "" && req.ObservedEnd != nil {
		req.ObservedEnd(finishedAt.Format(time.RFC3339Nano))
	}
	o.loggerForRun(req).Info("exec finished", "run_id", req.RunID, "agent_id", req.AgentID, "running", running, "exit_code", exitCode)

	// Crow's Nest: closing exec.command entry with exit code + duration
	// so the live terminal UI can mark the block done and the dashboard
	// can tally success/failure rates. Severity switches to warn when
	// the command exited non-zero — the default warn+ filter surfaces
	// failures without consumers having to parse payload.
	endSeverity := "info"
	if exitCode != 0 || inBand.failed() || outputErr != nil {
		endSeverity = "warn"
	}
	endPayload := map[string]any{"exit_code": exitCode, "running": running}
	if outputErr != nil {
		endPayload["run_record_incomplete"] = true
	}
	if streamErr != nil {
		endPayload["reason"] = streamErr.Reason
	}
	if inBand.failed() {
		// An exit-0 run the agent itself called failed must not read as a clean
		// exec in Crow's Nest just because the process was polite about it.
		endPayload["in_band_error"] = true
		if !req.strictContentPrivacy {
			// Persist terminal diagnostics separately from the bounded raw-output
			// prefix: a long run's final result is outside that prefix.
			diagnosticScrub := scrubber.New()
			diagnosticScrub.AddSecretValues(secretValues...)
			endPayload["error_subtype"] = diagnosticScrub.Scrub(inBand.subtype)
			endPayload["num_turns"] = inBand.turns
			if cause := inBand.Err(); cause != nil {
				endPayload["error_message"] = diagnosticScrub.Scrub(cause.Error())
			}
		}
	}
	if running {
		// The exec outlived the monitoring budget (or the run's context
		// ended) while still alive. This is NOT a terminal outcome, and
		// returning nil here — the pre-#2626 contract — let every caller
		// record COMPLETED/exit 0 for a process that was still working,
		// which the webhook vertical then promoted to a succeeded work
		// item and released capacity on. The typed error is the explicit
		// nonterminal outcome: the run stays at `running`, and the caller
		// decides what supervision it can offer. The CLI exec may still
		// read its credential files — keep the secrets hold so neither
		// this deferred cleanup nor a later run's removes /secrets/<slug>.
		//
		// TERMINAL EVENTS ARE EMITTED NOWHERE IN THIS BRANCH (#2626
		// review): no exec.command end, no markAgentOnline — a live
		// process has no exit code to journal and an agent whose CLI is
		// still working is not "available". Both happen only after the
		// runtime's end is CONFIRMED: here by a confirmed stop, or later
		// by the detached hold's watcher.
		agentExecStillRunning = true
		o.updateRunStatusForRun(ctx, req, runState.ID, "running")
		// Terminate the wedged exec INSIDE this ownership boundary (#2626
		// review): every caller releases its own locks and slots when
		// RunAgent returns, so a stop attempted after the return races the
		// next run acquiring them. Best-effort and bounded.
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
		stopped, stopErr := o.stopDetachedRun(stopCtx, RunLocation{
			ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID, Managed: req.managedLaunch != nil,
		})
		stopCancel()
		switch {
		case stopErr != nil:
			o.loggerForRun(req).Error("detached exec outlived its monitoring budget and could not be stopped; holding the agent and its capacity until the runtime is confirmed gone",
				"agent_id", req.AgentID, "run_id", req.RunID, "exec_id", result.ExecID, "error", stopErr)
		case !stopped:
			o.loggerForRun(req).Error("detached exec outlived its monitoring budget and ignored the stop signal; holding the agent and its capacity until the runtime is confirmed gone",
				"agent_id", req.AgentID, "run_id", req.RunID, "exec_id", result.ExecID)
		default:
			agentExecStillRunning = false // normal defers now revoke and clean credentials
			terminalCtx, terminalCancel := context.WithTimeout(context.Background(), preflightExecTimeout)
			defer terminalCancel()
			o.updateRunStatusForRun(terminalCtx, req, runState.ID, "error") // confirmed end, unknown exit result
			if live, code, err := o.container.ExecInspect(terminalCtx, result.ExecID); err == nil && !live && req.OnExecTerminal != nil {
				req.OnExecTerminal(code) // without it a chat turn waits for a recovery
			}
			// A stop that ANSWERED "gone" is a confirmed end: emit the
			// terminal journal entry and return the agent to online now,
			// then release normally. No live process remains.
			end := map[string]any{"detached": true, "stopped": true}
			if streamErr != nil {
				end["reason"] = streamErr.Reason
			}
			o.emitExecEnd(terminalCtx, req, result.ExecID, journalCmd, "warn",
				fmt.Sprintf("%s: detached exec stopped after the monitoring budget (%s)", req.AgentSlug, o.monitoringBudget()),
				execStart, end)
			o.markAgentOnline(terminalCtx, req, map[string]any{"reason": "detached_exec_stopped"})
			if streamErr != nil && streamErr.Reason == RunOutputDeadline {
				streamErr.FinishedAt = time.Now().UTC()
				return outputErr
			}
		}
		if stopErr != nil || !stopped {
			// Unconfirmed end (#2626 review): a stop attempt is not a stop
			// confirmation. The run slot is handed to a hold instead of
			// being released — capacity stays occupied because the process
			// may still occupy it — and the agent's admission is refused
			// until the hold's watcher confirms the runtime gone. Its
			// alert deadline never releases unconfirmed ownership.
			if err := o.registerDetachedHold(&detachedHold{
				runID:       req.RunID,
				containerID: req.ContainerID,
				agentSlug:   req.AgentSlug,
				execID:      result.ExecID,
				req:         req,
				release:     releaseRunSlot,
				finalize: func() {
					releaseRunHome(req.ContainerID, req.AgentSlug, req.RunID)
					o.cleanupRunHomeWithLogger(req.ContainerID, req.AgentSlug, req.RunID, runEndToken, o.loggerForRun(req))
					if fileCreds && o.releaseAgentSecrets(req.ContainerID, req.AgentSlug, req.RunID) {
						o.cleanupAgentSecretsWithLogger(req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req))
					}
				},
				startedAt: execStart,
			}, o.detachedPollInterval); err != nil {
				o.loggerForRun(req).Error("could not register a detached hold; releasing the slot as the lesser failure",
					"agent_id", req.AgentID, "run_id", req.RunID, "error", err)
			} else {
				slotTransferredToHold = true
			}
		}
		if stopErr == nil && stopped {
			return fmt.Errorf("%w: exec %s", ErrDetachedExecStopped, result.ExecID)
		}
		err := fmt.Errorf("%w: exec %s still running after %s", ErrDetachedStillRunning, result.ExecID, o.monitoringBudget())
		if outputErr != nil {
			return errors.Join(err, outputErr)
		}
		return err
	}

	if req.OnExecTerminal != nil {
		req.OnExecTerminal(exitCode)
	}

	o.emitExecEnd(ctx, req, result.ExecID, journalCmd, endSeverity,
		fmt.Sprintf("%s: exit %d (%dms)", req.AgentSlug, exitCode, time.Since(execStart).Milliseconds()),
		execStart, endPayload)
	// Flip agent back to online for the Watch Roster now that the run
	// is done. If the agent stays in-session, the presence sweeper
	// still tracks idleness separately.
	o.markAgentOnline(ctx, req, nil)

	status := "completed"
	var execErr error
	if inBandErr := inBand.Err(); inBandErr != nil {
		// A terminal CLI event names the cause even when the process also
		// exits non-zero (Claude's turn cap exits 1). Prefer its typed error
		// over a generic adapter exit so callers retain the failure class.
		status = "error"
		execErr = inBandErr
	} else if o.agentStopRequested(req.RunID) && (exitCode == 143 || exitCode == 137 || (exitCode != 0 && o.stopDelivered(req.RunID))) {
		// An agent stop is a separate request (POST /agents/{id}/stop); it
		// never confirms a chat cancellation someone else asked for.
		status = "cancelled"
		execErr = ErrAgentStopped
	} else if (streamErr != nil && streamErr.Reason == RunOutputDeadline) || (exitCode == 0 && outputErr != nil) {
		status = "error"
		if streamErr != nil {
			streamErr.FinishedAt = finishedAt
			streamErr.ExitCode = &exitCode
		}
		execErr = outputErr
	} else if exitCode != 0 {
		status = "error"
		o.loggerForRun(req).Warn("agent exited with error", "agent_id", req.AgentID, "exit_code", exitCode)
		// Typed error (not just a rendered sentence) so a caller like
		// chatbridge's classifyAdapterExecError can tell "the binary is
		// missing" (exit 127, "No such file or directory") apart from "the
		// binary ran and crashed" apart from "no diagnostic text at all" —
		// see AdapterExecError's doc comment. The container's own captured
		// output goes through the run's secret scrubber first: it is raw
		// docker-exec stdout+stderr that never passed through
		// wrapScrubHandler (that wrapper only sees parsed AgentEvents, and a
		// missing-binary shell error never produces one), so it is the one
		// piece of container output in this function that reaches a
		// user-facing surface (chat metadata) unscrubbed otherwise.
		var binary string
		if len(cmd) > 0 {
			binary = cmd[0]
		}
		outScrub := scrubber.New()
		if len(secretValues) > 0 {
			outScrub.AddSecretValues(secretValues...)
		}
		scrubbedOutput := outScrub.Scrub(strings.TrimSpace(rawOutput))
		adapterErr := newAdapterExecError(req.CLIAdapter, binary, exitCode, scrubbedOutput)
		adapterErr.ContainerGone = o.containerGoneAfterExit(ctx, req.ContainerID, exitCode)
		if adapterErr.ContainerGone {
			adapterErr.StopReason = provider.CrewStopReason(req.CrewID, runState.StartedAt)
		}
		execErr = adapterErr
		if outputErr != nil {
			execErr = errors.Join(adapterErr, outputErr)
		}
	}
	o.failRun(ctx, req, runState.ID, status)

	// Capture the container's actual installed-package state — apt + pip
	// + npm + os-release. The journal is the source of truth for "what
	// happened in this crew" and devcontainer.json is just declared
	// intent; agents that ran apt-get / pip install during the session
	// drift those two apart, and a quiet session writes no entry thanks
	// to hash-based dedup. Best-effort: failures are swallowed inside
	// recordContainerSnapshot so a probe error never breaks the run.
	if !req.strictContentPrivacy {
		inventoried = true
		inventory.endedAt = finishedAt
		if req.InventoryAfter != nil {
			o.deferContainerSnapshot(ctx, req, inventory, runtimeUse)
		} else {
			o.recordContainerSnapshot(ctx, req, req.ContainerID, inventory)
		}
	}

	return execErr
}

// assembleSystemPrompt builds the final system prompt and the volatile
// per-turn session context for a run — conversation history, lead/peer crew
// context, episodic recall, memory, language preference, and the nudge/cost
// blocks. It mutates req.SystemPrompt (the stable, prompt-cacheable prefix)
// and req.UserMessage (volatile context prepended). Pure extraction from
// RunAgent; the only error is an invalid agent slug.
func (o *Orchestrator) assembleSystemPrompt(ctx context.Context, req *AgentRunRequest) error {
	// volatile accumulates the per-turn-DYNAMIC context (conversation history,
	// episodic recall, memory nudge, cost awareness). It is prepended to the
	// USER message at the end of assembly rather than folded into the system
	// prompt, so the system prompt stays byte-stable within a day and
	// Anthropic prompt-cache reuse survives across turns (cache read = 0.1×
	// input). Everything that changes message-to-message goes here; the stable
	// preamble → persona → skills → memory-files prefix stays in SystemPrompt.
	var volatile strings.Builder

	// Inject conversation history for context continuity.
	// Uses token-budget allocation: 60% conversation, 40% memory (of remaining budget).
	baseTokens := tokenutil.EstimateTokens(req.SystemPrompt)
	remaining := tokenutil.MaxSystemPromptTokens - baseTokens
	if remaining < 2000 {
		remaining = 2000 // minimum fallback
	}
	convTokenBudget := remaining * tokenutil.ConversationBudgetPct / 100
	memTokenBudget := remaining * tokenutil.MemoryBudgetPct / 100

	var contextReport *ContextReport
	if o.convStore != nil && req.ChatID != "" && !req.SkipConvHistory {
		historyStart := time.Now()
		history, compaction := o.buildConversationContextWithStats(ctx, req.ChatID, convTokenBudget)
		promptTimingsFrom(ctx).historyDone(historyStart, compaction.SummarizeTime)
		o.emitCompactionEvent(ctx, *req, compaction)
		if history != "" {
			volatile.WriteString(history)
		}
		report := newContextReport(compaction, convTokenBudget)
		contextReport = &report
	}

	// Validate slug BEFORE using it in path construction (memory context, output dirs)
	if !validSlugRe.MatchString(req.AgentSlug) || req.AgentSlug != path.Base(req.AgentSlug) {
		return fmt.Errorf("invalid agent slug: %q", req.AgentSlug)
	}

	// Assemble the final system prompt in a single strings.Builder pass.
	// The previous `systemPrompt = systemPrompt + "\n\n" + section` chain was
	// O(n²) — each step copied the full accumulated prompt, which is 5–15 kB
	// in realistic workloads.
	var promptBuf strings.Builder
	promptBuf.Grow(len(req.SystemPrompt) + 8192) // headroom for up to 4 contexts
	promptBuf.WriteString(req.SystemPrompt)

	// Inject lead crew context into system prompt (before memory, after conversation history)
	if req.AgentRole == "LEAD" && (len(req.CrewMembers) > 0 || len(req.ConnectedCrews) > 0) {
		if leadCtx := BuildLeadContext(req.CrewMembers, req.ConnectedCrews, o.rosterFence(req.AgentID)); leadCtx != "" {
			promptBuf.WriteString("\n\n")
			promptBuf.WriteString(leadCtx)
		}
	}

	// Inject peer communication context for non-LEAD agents in a crew
	if req.AgentRole != "LEAD" && len(req.CrewMembers) > 0 {
		if peerCtx := BuildPeerContext(req.CrewMembers, req.AgentSlug, o.rosterFence(req.AgentID)); peerCtx != "" {
			promptBuf.WriteString("\n\n")
			promptBuf.WriteString(peerCtx)
		}
	}

	if req.MissionID != "" {
		promptBuf.WriteString("\n\n[ISSUE EXECUTION]\nThis issue uses durable orchestration. After delegating, end this turn with WORK_CREATED; do not poll /results or wait in a background process. The engine tracks workers and schedules a separate Lead review when they finish. This replaces the general polling advice above.\n[END ISSUE EXECUTION]\n")
		promptBuf.WriteString(AssignmentOutcomeInstructions)
	}

	// Episodic recall: ask the memory layer for past high-value events
	// similar to the current user prompt. Regular agents see only their
	// own history; LEAD sees crew-shared entries too (the scope rule is
	// inside the recaller). The injection is best-effort
	// — a recall failure logs and continues so a flaky Ollama embed
	// service never blocks a run. Budget is 2 KB of the 8 KB headroom
	// reserved in promptBuf.Grow above.
	if recaller := o.getEpisodicRecall(); recaller != nil && req.UserMessage != "" && !req.strictContentPrivacy && !req.withoutMemory {
		recallStart := time.Now()
		recallCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		rendered, err := recaller.Recall(recallCtx, EpisodicRecallInput{
			WorkspaceID: req.WorkspaceID,
			CrewID:      req.CrewID,
			AgentID:     req.AgentID,
			Role:        req.AgentRole,
			Query:       req.UserMessage,
			MaxChars:    2000,
		})
		cancel()
		promptTimingsFrom(ctx).recallDone(recallStart)
		if err != nil {
			// "Ollama unreachable" is the common dev-mode case (no embedder
			// running). It's expected, not a bug, but with N parallel agent
			// runs the per-recall DEBUG line floods the log on every chat
			// turn. Log at INFO at most once per episodicUnreachableLogInterval
			// so a single outage doesn't spam, but a *new* outage after
			// recovery still surfaces.
			if strings.Contains(err.Error(), "ollama unreachable") {
				now := time.Now().UnixNano()
				last := o.episodicUnreachableLastLogged.Load()
				if last == 0 || time.Duration(now-last) >= episodicUnreachableLogInterval {
					if o.episodicUnreachableLastLogged.CompareAndSwap(last, now) {
						o.loggerForRun(*req).Info("episodic recall backend unreachable; continuing without recall", "err", err)
					}
				}
			} else {
				o.loggerForRun(*req).Debug("episodic recall failed; continuing without", "err", err, "agent", req.AgentSlug)
			}
		} else {
			// Any successful recall (even an empty result for queries with
			// no matches) means the backend is healthy again; reset the
			// dedup so a *future* outage logs anew.
			o.episodicUnreachableLastLogged.Store(0)
			if rendered != "" {
				// Query-dependent → changes every turn. Belongs in the
				// volatile session context (user turn), not the cached prefix.
				if volatile.Len() > 0 {
					volatile.WriteString("\n\n")
				}
				volatile.WriteString(rendered)
			}
		}
	}

	// Inject agent memory context into system prompt (after conversation history)
	if req.MemoryEnabled {
		req.memoryOnRequest = o.savesMemoryOnRequest(ctx, *req)
		if memoryCtx := o.buildMemoryContext(ctx, *req, tokenutil.CharsForTokens(memTokenBudget)); memoryCtx != "" {
			promptBuf.WriteString("\n\n")
			promptBuf.WriteString(memoryCtx)
		}
		// A disabled run must not be nudged to write memory, nor one told to
		// write only on request. Like the cost block, the nudge belongs in the
		// volatile user turn.
		if nudge := o.buildNudgeBlock(ctx, *req); nudge != "" && !req.memoryOnRequest {
			if volatile.Len() > 0 {
				volatile.WriteString("\n")
			}
			volatile.WriteString(nudge)
		}
	}

	o.mu.RLock()
	crewshipTools := o.sidecarEnabled && !req.SkipSidecar
	o.mu.RUnlock()
	if crewshipTools {
		promptBuf.WriteString(codexToolSearchNote(*req))
	}

	// The workspace preference controls conversation, independently of product copy.
	promptBuf.WriteString("\n\n[LANGUAGE]\n")
	promptBuf.WriteString(ReplyLanguageInstruction(req.PreferredLanguage))
	promptBuf.WriteString("\n[END LANGUAGE]")

	req.SystemPrompt = promptBuf.String()

	if cost := o.buildCostAwarenessBlock(ctx, *req); cost != "" {
		if volatile.Len() > 0 {
			volatile.WriteString("\n")
		}
		volatile.WriteString(cost)
	}

	if line := chatFilesLine(req.ChatFileCount); line != "" {
		if volatile.Len() > 0 {
			volatile.WriteString("\n")
		}
		volatile.WriteString(line)
	}
	if line := strings.TrimSpace(req.OpenDocumentLine); line != "" {
		if volatile.Len() > 0 {
			volatile.WriteString("\n")
		}
		volatile.WriteString(line)
	}

	// Prepend the volatile context to the USER message, framed so the model
	// reads it as background rather than as the operator's instruction. Keeping
	// it out of SystemPrompt is the whole point — see the volatile declaration.
	req.UserMessage = prependSessionContext(volatile.String(), req.UserMessage)

	if contextReport != nil && req.OnContextReport != nil {
		contextReport.PromptTokens = tokenutil.EstimateTokens(req.SystemPrompt) + tokenutil.EstimateTokens(req.UserMessage)
		contextReport.Model = req.LLMModel
		contextReport.WindowTokens = modelContextWindow(req.LLMModel)
		contextReport.SummaryPersistable = !req.strictContentPrivacy
		req.OnContextReport(*contextReport)
	}

	o.loggerForRun(*req).Info("system prompt assembled",
		"agent", req.AgentSlug,
		"est_tokens", tokenutil.EstimateTokens(req.SystemPrompt),
		"session_context_bytes", volatile.Len(),
	)

	return nil
}

// ensureSidecar resolves the local-model endpoint, brings the per-crew
// sidecar up (start, healthy reuse, or policy-change restart under the #1220
// lifecycle lock) and returns the agent exec environment — the sidecar env
// with per-agent tokens when the sidecar is on, the plain credential env
// otherwise. cred is the credential selected for the non-sidecar BuildEnvVars
// fallback; runID is the run-state row failRun marks on fatal errors. It
// mutates req's local-model fields. Pure extraction from RunAgent.
func (o *Orchestrator) ensureSidecar(ctx context.Context, req *AgentRunRequest, cred *Credential, runID string) ([]string, error) {
	o.mu.RLock()
	sidecarConfigured := o.sidecarEnabled
	sidecarEnabled := sidecarConfigured && !req.SkipSidecar
	keeperEnabled := o.keeperEnabled
	ipcBaseURL := o.ipcBaseURL
	ipcToken := o.ipcToken
	localModelBaseURL := o.localModelBaseURL
	o.mu.RUnlock()
	if bedrockRun(*req) && !sidecarConfigured {
		return nil, fmt.Errorf("Amazon Bedrock requires the credential-injecting sidecar; direct credential delivery is disabled")
	}

	// #955: the local-model endpoint is now resolved from the vault
	// (ENDPOINT_URL credential, per-agent → workspace default) and arrives on
	// req.LocalModelBaseURL via the chat resolver. The server-global
	// CREWSHIP_LOCAL_MODEL_BASE_URL (#944) survives only as a deprecated
	// fallback for operators who haven't migrated to a credential yet — used
	// only when no credential resolved a URL.
	effective, usedEnvFallback := effectiveLocalModelBaseURL(req.LocalModelBaseURL, localModelBaseURL)
	req.LocalModelBaseURL = effective
	if usedEnvFallback {
		// The deprecated env fallback carries only a bare URL — no credential
		// resolved, so any auth material would be stale. Drop it (#961).
		req.LocalModelAPIKey = ""
		req.LocalModelHeaders = nil
		o.warnLocalModelEnvFallbackOnce()
	}

	if !sidecarEnabled && !req.SkipSidecar {
		// Visible signal that the sidecar is OFF at runtime — pre-fix the
		// orchestrator silently skipped startSidecar and the operator only
		// noticed at first MCP tool call (ECONNREFUSED on 9119). With the
		// config-side auto-enable in place this branch is reserved for
		// CREWSHIP_SIDECAR_ENABLED=false; surface it so operators don't
		// chase phantom "memory tools broken" reports.
		o.loggerForRun(*req).Warn("sidecar disabled — MCP memory tools and expose-port will be unreachable from agent",
			"agent_id", req.AgentID, "container_id", req.ContainerID)
	}

	// Credentials v2: every writer of credential material to the agent side
	// asks the write gate (credential_write_gate.go). A dry run of all of them
	// collects the gate's refusals here, before the sidecar starts: an
	// enforced refusal of the run's own credential fails the run naming the
	// credential; the rest is logged (unenforced refusals are delivered with
	// delivery_v2 off, refused MCP credentials are withheld from their server).
	viaSidecar := sidecarEnabled || (bedrockRun(*req) && req.SkipSidecar)
	refusals := credentialWriteRefusals(*req, viaSidecar, keeperEnabled, cred)
	for _, r := range refusals {
		o.loggerForRun(*req).Warn("credential write refused by credential delivery",
			"agent_id", req.AgentID, "credential_id", r.CredentialID, "env_var", r.EnvVar,
			"sink", string(r.Sink), "consumer", string(r.Consumer), "adapter", req.CLIAdapter,
			"reason", r.Decision.Reason, "enforced", r.Enforced)
	}
	if err := credentialWriteRefusedError(refusals, req.SkipSidecar && !viaSidecar); err != nil {
		o.failRun(ctx, *req, runID, "error")
		return nil, err
	}
	// The MCP writers and the sidecar read the servers from here on, with
	// every credential the gate refuses already removed.
	req.MCPServers = gatedMCPServers(*req)

	// A peer query reuses the running crew sidecar; it must never restart
	// that process while its parent waits for the answer. The sidecar resolves
	// the exact peer account from host authority when it was not boot-loaded.
	if req.SkipSidecar && len(o.ipcRoot) != 0 {
		h := checkSidecar(ctx, o.container, req.ContainerID)
		if !o.matchesIPC(h) || h.Stale {
			return nil, fmt.Errorf("peer sidecar managed IPC identity unavailable")
		}
	}
	if bedrockRun(*req) && req.SkipSidecar {
		health := checkSidecar(ctx, o.container, req.ContainerID)
		if !o.matchesIPC(health) || health.Stale || health.ConfigFingerprint == "" || req.RunID == "" || req.CrewID == "" || ipcBaseURL == "" || ipcToken == "" {
			return nil, fmt.Errorf("Amazon Bedrock peer query requires a healthy current crew sidecar and host authority")
		}
		mode := strings.ToLower(strings.TrimSpace(req.NetworkMode))
		if mode == "" {
			mode = "free"
		}
		if mode != health.NetworkMode {
			return nil, fmt.Errorf("Bedrock peer network policy differs from running crew sidecar")
		}
		req.sidecarActive = true
		req.sidecarHealthy = true
		req.sidecarMemoryUnavailable = health.memoryUnavailable()
		env := BuildEnvVarsSidecar(*req, keeperEnabled)
		key := internaltoken.DeriveLLMRouteKey(ipcToken, req.WorkspaceID, req.CrewID)
		env = bindLLMRouteToken(env, internaltoken.DeriveLLMRunRouteToken(key, req.AgentID, req.RunID), health.ConfigFingerprint)
		runKey := agentRunKey(ipcToken, req.WorkspaceID, req.CrewID, o.loggerForRun(*req))
		env = append(env, "CREWSHIP_AGENT_TOKEN="+agentRunAuthToken(runKey, req.WorkspaceID, req.AgentID, req.RunID, o.loggerForRun(*req)))
		return injectMCPCredentialEnvVars(*req, env, keeperEnabled, o.loggerForRun(*req)), nil
	}
	var env []string
	req.sidecarActive = sidecarEnabled
	if sidecarEnabled {
		agentTok := agentAuthToken(ipcToken, req.WorkspaceID, req.AgentID, o.loggerForRun(*req))
		internalAPIToken := sidecarIPCToken(ipcToken, req.WorkspaceID, req.CrewID, o.loggerForRun(*req))
		// E0: the crew-scoped key the sidecar validates per-RUN tokens with,
		// and this run's own token derived from it. The key goes to the
		// sidecar (UID 1002); only the derived token enters the agent's
		// environment (UID 1001), exactly like the LLM route key/token pair.
		runKey := agentRunKey(ipcToken, req.WorkspaceID, req.CrewID, o.loggerForRun(*req))
		runToken := agentRunAuthToken(runKey, req.WorkspaceID, req.AgentID, req.RunID, o.loggerForRun(*req))
		routeKey := internaltoken.DeriveLLMRouteKey(ipcToken, req.WorkspaceID, req.CrewID)
		llmRouteToken := internaltoken.DeriveLLMRunRouteToken(routeKey, req.AgentID, req.RunID)
		sidecarCredentials := o.crewGitHubCredentials(req.ContainerID, req.AgentID, req.Credentials)
		configFingerprint := o.mcpGatewaySidecarFingerprint(ipcToken,
			gridcraftSidecarFingerprint(ipcToken, sidecarCredentials, o.gridCraftEnabled), *req, true)
		if credentialIsolationFailedOpen(configFingerprint, req.Credentials) {
			o.warnCredentialIsolationFailOpenOnce(req.AgentID)
		}
		env = BuildEnvVarsSidecar(*req, keeperEnabled)
		bindNetworkDenialProof(env, internaltoken.NetworkDenialProof(runKey, req.WorkspaceID, req.AgentID, req.RunID))
		// #812: hand THIS agent its own per-agent bearer token. The agent
		// presents it (Authorization: Bearer $CREWSHIP_AGENT_TOKEN) on sidecar
		// calls — escalate/query curls and the memory MCP config — so the
		// shared per-crew sidecar can resolve the ACTING agent's identity from
		// the token instead of a spoofable `from`/slug. Fail-closed empty when
		// internal auth is unconfigured; the sidecar then falls back to the
		// #796 membership-validated behaviour.
		// E0: prefer the per-RUN token. It resolves to the same agent, and
		// additionally to THIS attempt — which is what lets the sidecar
		// attribute a memory write or an escalation to the run that made it,
		// and lets a finished run's credential stop working. The v1 token is
		// still the fallback for a container whose sidecar predates the run
		// key (a mid-upgrade crew), where a v2 token would verify against
		// nothing and the run would lose its sidecar entirely.
		switch {
		case runToken != "":
			env = append(env, "CREWSHIP_AGENT_TOKEN="+runToken)
		case agentTok != "":
			env = append(env, "CREWSHIP_AGENT_TOKEN="+agentTok)
		}
		if llmRouteToken != "" {
			env = bindLLMRouteToken(env, llmRouteToken, configFingerprint)
		}
		// Surface the credential-isolation gap: any plaintext credential that
		// lands in the agent env (readable by the agent process). Actionable
		// exposures (SECRET with Keeper off) warn so an operator can close them;
		// structurally un-isolatable ones (OAuth / CLI tokens) stay at debug.
		for _, exp := range AgentEnvCredentialExposures(*req, keeperEnabled) {
			if exp.Actionable {
				o.loggerForRun(*req).Warn("credential plaintext exposed in agent environment",
					"agent_id", req.AgentID, "env_var", exp.EnvVarName, "type", exp.Type, "reason", exp.Reason)
			} else {
				o.loggerForRun(*req).Debug("credential present in agent environment (not isolatable)",
					"agent_id", req.AgentID, "env_var", exp.EnvVarName, "type", exp.Type, "reason", exp.Reason)
			}
		}
		// Minimal env-builder signal at debug level. The previous Info
		// log dumped every credential's EnvVarName + Type + value_len,
		// which leaks auth metadata into production logs. Keep just a
		// boolean for whether the Claude OAuth env was produced; the
		// credential-injection root cause is being tracked separately.
		hasOAuthEnv := false
		for _, e := range env {
			if strings.HasPrefix(e, "CLAUDE_CODE_OAUTH_TOKEN=") {
				hasOAuthEnv = true
				break
			}
		}
		o.loggerForRun(*req).Debug("env builder",
			"agent_id", req.AgentID,
			"has_oauth_env", hasOAuthEnv,
			"env_count", len(env),
		)
		o.loggerForRun(*req).Info("sidecar proxy starting", "agent_id", req.AgentID)
		memoryCfg := crewServiceMemory(*req)
		// Every agent needs IPC for usage accounting and credential reaping,
		// including a lone non-lead without peers. Role-specific handlers still
		// authorize assignment requests independently.
		// The token handed to the sidecar is crew-bound (#1159; workspace-bound
		// when the run has no crew), never the raw master internal token —
		// see sidecarIPCToken.
		var ipcCfg *SidecarIPCConfig
		if ipcBaseURL != "" {
			ipcCfg = &SidecarIPCConfig{
				InstallationRoot: o.ipcRoot,
				// The relay authorizes a crew token only. Every container
				// run has a crew (a crewless scheduled run uses its
				// "scheduler-<workspace>" stand-in); without one the sidecar
				// keeps its direct dial rather than a relay that answers 407.
				EgressRelay:         len(o.ipcRoot) != 0 && req.CrewID != "",
				GridCraftEnabled:    o.gridCraftEnabled,
				CraftSheetEnabled:   o.craftSheetEnabled,
				GridCraftMCPEnabled: o.gridCraftMCPPilot != nil,
				BaseURL:             ipcBaseURL,
				Token:               internalAPIToken,
				AgentID:             req.AgentID,
				AgentSlug:           req.AgentSlug,
				CrewID:              req.CrewID,
				WorkspaceID:         req.WorkspaceID,
				ChatID:              req.ChatID,
				ContainerID:         req.ContainerID,
				// #812: the boot agent's own per-agent token. req.CrewMembers
				// excludes self, so the boot agent's identity would otherwise be
				// missing from the sidecar's token→identity roster.
				AgentToken: agentAuthToken(ipcToken, req.WorkspaceID, req.AgentID, o.loggerForRun(*req)),
				// E0: the validation key, plus the boot run's own context so
				// the sidecar knows one run from the moment it starts without
				// needing a control message for it.
				AgentRunKey: runKey,
				RunID:       req.RunID,
				RunChatID:   req.ChatID,
			}
		}
		var routeAuth *SidecarRouteAuth
		if routeKey != "" {
			routeAuth = &SidecarRouteAuth{Key: routeKey}
		}
		// Convert crew members to sidecar format for target validation.
		// #812: mint each member's per-agent token so the sidecar's roster can
		// map an inbound bearer token to the ACTING crew member.
		var sidecarMembers []SidecarCrewMember
		for _, m := range req.CrewMembers {
			sidecarMembers = append(sidecarMembers, SidecarCrewMember{
				SkipMemoryPrep: !m.MemoryEnabled,
				ID:             m.ID,
				Slug:           m.Slug,
				Name:           m.Name,
				RoleTitle:      m.RoleTitle,
				ChatID:         m.ChatID,
				AuthToken:      agentAuthToken(ipcToken, req.WorkspaceID, m.ID, o.loggerForRun(*req)),
			})
		}
		// Build network policy for sidecar.
		// Normalize and validate: only "free" and "restricted" are accepted.
		desiredMode := strings.TrimSpace(strings.ToLower(req.NetworkMode))
		if desiredMode == "" {
			desiredMode = "free"
		}
		var networkPolicy *SidecarNetworkPolicy
		var desiredDomains []string
		switch desiredMode {
		case "free":
			networkPolicy = &SidecarNetworkPolicy{Mode: "free"}
		case "restricted":
			// Auto-add API domains for stdio MCP servers so their HTTP
			// calls can pass through the sidecar proxy.
			extras := mcpStdioDomains(req.MCPServers)
			// #944: allow the endpoint this run's model traffic actually
			// reaches — empty unless the run resolves one. On the routed path
			// the host is needed for the SIDECAR's allowlist check, not the
			// agent's: the agent only ever dials 127.0.0.1, which NO_PROXY
			// covers, but the sidecar dials the real upstream and is fenced by
			// this list.
			extras = append(extras, proxiedEndpointDomains(*req)...)
			// Both of the above are resolved PER AGENT while the sidecar is
			// shared by the whole crew, so the set is unioned across the
			// members that have run in this container — otherwise each member's
			// exec computes a hash the others' sidecar cannot match and
			// restarts it (see crewDesiredDomains).
			domains := o.crewDesiredDomains(req.ContainerID, req.AgentID, req.AllowedDomains, extras)
			desiredDomains = domains
			networkPolicy = &SidecarNetworkPolicy{
				Mode:                  "restricted",
				AllowedDomains:        domains,
				AllowPrivateEndpoints: req.AllowPrivateEndpoints,
			}
		default:
			o.loggerForRun(*req).Error("unknown network mode, refusing to start sidecar", "mode", req.NetworkMode)
			o.failRun(ctx, *req, runID, "error")
			return nil, fmt.Errorf("unknown network mode: %s", req.NetworkMode)
		}
		// Settle the sidecar: reuse a healthy one, restart it when the network
		// policy or credential set changed, start one when there is none.
		// Multiple agents in the same crew share one container — only the first
		// starts the sidecar. The whole sequence (and the #1220 lifecycle lock
		// that serializes it) lives in settleSidecar, which the crew-level
		// EnsureCrewSidecar also drives: routine `script` steps exec into this
		// same container carrying the same proxy env, and two implementations of
		// "make sure the sidecar is up" is exactly how these paths drift apart.
		if _, err := o.settleSidecar(ctx, sidecarSettleSpec{
			logger:             o.loggerForRun(*req),
			containerID:        req.ContainerID,
			logID:              req.AgentID,
			desiredMode:        desiredMode,
			desiredDomains:     desiredDomains,
			networkPolicy:      networkPolicy,
			configFingerprint:  configFingerprint,
			restartFingerprint: configFingerprint,
			runID:              req.RunID,
			creds:              sidecarCredentials,
			githubBroker:       brokersAnyGitHub(sidecarCredentials),
			memoryCfg:          memoryCfg,
			ipcCfg:             ipcCfg,
			routeAuth:          routeAuth,
			members:            sidecarMembers,
			mcpServers:         req.MCPServers,
			mcpGatewayV1:       req.mcpGatewayV1,
			onStale: func(runningHash string) {
				o.emitStaleSidecarSignal(ctx, *req, runningHash)
			},
			onReuse: func(health *sidecarHealth) {
				req.sidecarMemoryUnavailable = health.memoryUnavailable()
				// The reused sidecar serves THIS agent's memory tier via the
				// per-agent MCP path (CRE-137) — make sure the tier's dirs
				// exist with the shared 1001:1002 perms even though
				// startSidecar (which normally preps them) won't run. Also
				// re-normalizes ownership of files written since the last
				// prep, keeping the agent(1001)/sidecar(1002) dual-writer
				// arrangement healthy.
				if req.MemoryEnabled && memoryCfg != nil {
					prepMemoryDirs(ctx, o.container, req.ContainerID,
						memoryPrepPaths(memoryCfg, nil), o.loggerForRun(*req))
				}
			},
		}); err != nil {
			o.loggerForRun(*req).Error("failed to start sidecar", "error", err, "agent_id", req.AgentID)
			o.failRun(ctx, *req, runID, "error")
			return nil, fmt.Errorf("start sidecar: %w", err)
		}
		// settleSidecar only returns nil for a sidecar it saw answer /health
		// (reused healthy, or started and waited ready), so the MCP writers
		// need not ask again. See AgentRunRequest.sidecarHealthy.
		req.sidecarHealthy = true
		credCount := 0
		for _, c := range req.Credentials {
			if credTypeToProvider(c) != "" {
				credCount++
			}
		}
		o.loggerForRun(*req).Info("sidecar ready", "agent_id", req.AgentID, "credentials", credCount)

	} else {
		env = BuildEnvVars(*req, cred, keeperEnabled)
		// #1754: a worker sub-agent skips STARTING a sidecar (the crew's is
		// already listening on 127.0.0.1:9119 in this same container) and used
		// to be given no per-agent token either — so every call it made to that
		// sidecar arrived anonymous. /assign now resolves the acting agent from
		// exactly this token, and an anonymous call is refused, which would
		// leave sub-agent delegation unlocked in the prompt and shut in
		// practice.
		//
		// It hands the run its OWN identity, not extra reach: the token is
		// HMAC(master, workspace‖agent), the same value the sidecar's roster
		// already holds for this agent, and every route that consumes it
		// resolves the caller's own tier/attribution. Empty when internal auth
		// is unconfigured, exactly as in the sidecar branch above.
		//
		// E0: per-RUN, for the same reasons as the sidecar branch. This path
		// matters MORE, not less: SkipSidecar is how delegated sub-agents run,
		// so it is the path that most reliably produces two concurrent runs
		// inside one container.
		subRunKey := agentRunKey(ipcToken, req.WorkspaceID, req.CrewID, o.loggerForRun(*req))
		subRunTok := agentRunAuthToken(subRunKey, req.WorkspaceID, req.AgentID, req.RunID, o.loggerForRun(*req))
		agentTok := agentAuthToken(ipcToken, req.WorkspaceID, req.AgentID, o.loggerForRun(*req))
		switch {
		case subRunTok != "":
			env = append(env, "CREWSHIP_AGENT_TOKEN="+subRunTok)
		case agentTok != "":
			env = append(env, "CREWSHIP_AGENT_TOKEN="+agentTok)
		}
	}

	// Explicit MCP references are an intentional env channel on both adapter
	// and worker execs, under the same policy and Keeper state as native files.
	env = injectMCPCredentialEnvVars(*req, env, keeperEnabled, o.loggerForRun(*req))

	return env, nil
}

// preparePreflightDirs runs the pre-exec container setup: scratch/output/
// crew/secrets directory creation, manifest pre-create, memory dirs and the
// one-time memory migration, credential-file writes, Claude config, MCP
// config, MCP OAuth tokens, and CLI system-prompt files. fileCreds is the
// caller's hasFileMountedCreds result (the caller holds the matching secrets
// retain); keeperEnabled gates SECRET file delivery (see buildCredFileScript);
// runID is the run-state row failRun marks on fatal errors. Returns the
// augmented env and the exec working directory. Pure extraction from RunAgent.
//
// #1646: every write below is QUEUED on a preflightBatch and delivered as one
// exec (see preflight_batch.go) instead of one exec per step. Only two things
// still cost a round-trip of their own here — the root-only manifest
// pre-create, and the read probes deeper in the MCP/skills paths whose output
// decides what gets written. The steps stay individually named, and the three
// fail-loud paths (agent dirs, credential files, MCP config) are checked
// against the flush result rather than against a per-step exec error.
func (o *Orchestrator) preparePreflightDirs(ctx context.Context, req AgentRunRequest, env []string, fileCreds bool, keeperEnabled bool, runID string) ([]string, string, error) {
	// E0: scratch is per-RUN, not per-agent. Verified before changing it that
	// this path has no reader anywhere: `scratchDir` is referenced exactly
	// twice in the tree (here and the mkdir below), no other Go code, CLI
	// command, API handler or frontend route names /workspace/<slug>, and the
	// backup/restore paths deal with the /workspace volume as a whole. So
	// deepening it costs nothing.
	//
	// It also buys nothing yet, and that is worth saying plainly: the system
	// prompt (exec.go's FILESYSTEM block) advertises scratch as "/workspace/",
	// unscoped, so agents write to the volume root and never into this
	// directory at all. Naming the run dir to the model is a prompt change
	// with real behavioural blast radius (it is the same block that teaches
	// HOME, output and secrets), so it is left for the E0 design decision that
	// owns HOME and /output rather than smuggled in here.
	scratchDir := path.Join("/workspace", req.AgentSlug, req.RunID)
	// outputDir is the agent's SHARED output tree and stays exactly where it
	// was: four read surfaces parse /output/<slug>/... and chat attachments
	// are written into it by the server for the agent to read back.
	outputDir := path.Join("/output", req.AgentSlug)
	// runOutputDir is this run's subdirectory of that tree, and it is the CWD.
	// Making it the working directory (rather than merely an available
	// destination) is what gives the file watcher a run id to attribute a
	// write to — an agent that writes a relative path lands in its own run's
	// directory without having to be told to. The shared tree above is still
	// its parent, so nothing that lists /output/<slug> recursively loses
	// sight of the file. See run_paths.go.
	runOutputDir := agentRunOutputDir(req.AgentSlug, req.RunID)
	workDir := runOutputDir

	// The agent's DURABLE directory. No longer HOME (E0 — see run_paths.go):
	// HOME is per run now, and this is what stays. .memory lives here, shared
	// across every run of this agent on purpose, and every out-of-package
	// reader of it (the backup collector, the memory index, the credential
	// reconciler) keeps naming exactly this path.
	crewAgentDir := agentSharedDir(req.AgentSlug)
	crewSharedDir := "/crew/shared"

	// This run's own credential directory. Its HOME is created by
	// runHomeSetupScript below, which derives the path itself.
	secretsAgentDir := agentSecretsDir(req.AgentSlug, req.RunID)
	secretsSharedDir := "/secrets/shared"

	// The merged preflight script. Every write from here on is queued on it;
	// it is flushed once at the bottom (and implicitly by any read probe that
	// needs earlier writes to have landed first).
	batch := newPreflightBatch(o.container, req.ContainerID, "1001:1001", o.loggerForRun(req))

	// Create scratch, output, per-agent crew, and secrets directories.
	// outputDir is the agent's shared tree AND runOutputDir is this run's
	// subdirectory of it: both, because the shared one is what the Files panel
	// and chat attachments address, and the per-run one is where this run's
	// own artifacts go.
	batch.add(preflightStepAgentDirs, "", shellJoin("mkdir", "-p",
		scratchDir, outputDir, runOutputDir, crewAgentDir, crewSharedDir, secretsAgentDir, secretsSharedDir))

	// This run's HOME, with the agent's shared .memory symlinked into it.
	// Queued right after the dirs above because everything that follows —
	// the Claude config, the MCP config and its OAuth token files, the CLI
	// system-prompt files, the login file — writes inside it.
	batch.add(preflightStepRunHome, "", runHomeSetupScript(req.AgentSlug, req.RunID))

	// #5339: a run without a human gets its host-minted artifact capability
	// registered with the crew sidecar here, before the agent process exists,
	// so nothing in the container can register one first.
	if req.ArtifactRunCapability != "" && req.sidecarActive {
		if script := sidecarRunCapabilityScript(agentRunTokenFromEnv(env), req.ArtifactRunCapability); script != "" {
			batch.add(preflightStepRunCapability, "", script)
		}
	}

	if req.sidecarActive || req.SkipSidecar {
		if script := o.sidecarInboxGrantScript(req, env); script != "" {
			batch.add(preflightStepInboxGrant, "", script)
		}
	}

	// Pre-create /crew/manifest.json as the agent. See crewManifestPrecreateScript.
	// It rides the merged script as the same user (1001:1001) instead of
	// costing an exec of its own. Nothing in preflight reads the manifest and
	// no stepFailed gate names this step. When it is the only failed step the
	// flush below logs it at Debug, as its own exec did, and not as a warning.
	batch.add(preflightStepCrewManifest, "", crewManifestPrecreateScript(crewManifestPath))

	// Create .memory/ directories for persistent agent memory (in crew HOME).
	// The MemoryEnabled / CrewID conditions are resolved HERE, in Go, so the
	// merged script carries only the steps this request needs — a script full
	// of shell `if`s would be both harder to test and harder to read in a log.
	if req.MemoryEnabled {
		memoryDir := path.Join(crewAgentDir, ".memory")
		memoryDailyDir := path.Join(memoryDir, "daily")
		memorySnapshotsDir := path.Join(memoryDir, ".snapshots")
		batch.add(preflightStepMemoryDirs, "",
			shellJoin("mkdir", "-p", memoryDir, memoryDailyDir, memorySnapshotsDir))

		// Create crew shared memory dirs for lead agents (if in a crew)
		if req.CrewID != "" {
			// Container path: this mkdir runs inside the container.
			crewMemDir := memory.ContainerCrewMemoryRoot
			crewMemDailyDir := path.Join(crewMemDir, "daily")
			crewMemTopicsDir := path.Join(crewMemDir, "topics")
			batch.add(preflightStepCrewMemoryDirs, "",
				shellJoin("mkdir", "-p", crewMemDir, crewMemDailyDir, crewMemTopicsDir))
		}

		// One-time migration: copy memory from old location (/output/{slug}/.memory/)
		// to new location (/crew/agents/{slug}/.memory/) if not already migrated
		oldMemoryDir := path.Join(outputDir, ".memory")
		batch.add(preflightStepMemoryMigrate, "", fmt.Sprintf(
			`if [ -d %[1]s ] && [ -z "$(ls -A %[2]s 2>/dev/null)" ]; then cp -a %[1]s/. %[2]s/ 2>/dev/null; fi; true`,
			oldMemoryDir, memoryDir,
		))
	}

	// Write credential files into the per-agent secrets directory (written as
	// UID 1001, mode 0400/0600 — see writeCredentialFiles). Held under the
	// per-key secrets lock so a lagging cleanup rm from a previous run can
	// never delete these files right after they land (TOCTOU window #2, see
	// secrets_cleanup.go).
	//
	// #1646 widened that lock: the credential write is now a step in the
	// merged script, so the moment the files actually land is the FLUSH, not
	// this call. The lock therefore has to span both, or the window it exists
	// to close reopens. It is released immediately after the flush below, and
	// the deferred release covers the fail-loud returns in between.
	//
	// The run read its credentials when it was accepted. One deleted, revoked
	// or withheld by narrowed approved hosts since then has already been
	// removed from running containers, so writing it now would put it back for
	// the container's whole life. The
	// delivery hold is taken FIRST and the check asked under it: a removal
	// that commits after the check waits on the hold, and so runs after the
	// writes below have landed (credential_delivery_guard.go). The hold spans
	// the flush, like the secrets lock, because that is when the files land.
	releaseDelivery, err := HoldCredentialDelivery(ctx, deliveredCredentialIDs(req))
	if err != nil {
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("wait to deliver credentials for %s: %w", req.AgentSlug, err)
	}
	defer releaseDelivery()
	if check := o.credentialLiveness(); check != nil {
		if ids := deliveredCredentialIDs(req); len(ids) > 0 {
			live, err := check(ctx, req.AgentID, ids)
			if err != nil {
				// Unknown is not live: write nothing rather than a value that
				// may have been removed.
				o.loggerForRun(req).Error("could not confirm the run's credentials are still live", "error", err, "agent_id", req.AgentID)
				o.failRun(ctx, req, runID, "error")
				return nil, "", fmt.Errorf("confirm credentials for %s are still live: %w", req.AgentSlug, err)
			}
			var dropped []string
			req, dropped = withoutRemovedCredentials(req, live)
			if len(dropped) > 0 {
				o.loggerForRun(req).Info("credentials removed while the run was starting are not delivered",
					"agent_id", req.AgentID, "credential_ids", dropped)
			}
		}
	}
	unlockSecrets := func() {}
	if fileCreds {
		lk := o.agentSecretsLock(req.ContainerID, req.AgentSlug, req.RunID)
		lk.Lock()
		var once sync.Once
		unlockSecrets = func() { once.Do(lk.Unlock) }
		defer unlockSecrets()
	}
	// Credentials v2: only what the write gate allows reaches /secrets.
	fileCredentials := gatedSecretFileCredentials(req, keeperEnabled)
	credWriteErr := writeCredentialFiles(ctx, batch, req.ContainerID, req.AgentSlug, fileCredentials, secretsAgentDir, secretsSharedDir, keeperEnabled, o.loggerForRun(req))
	if credWriteErr != nil {
		// Same fail-loud posture as the mkdir preflight above: a run that
		// carries file-mounted credentials must not start without them.
		if fileCreds {
			o.loggerForRun(req).Error("failed to write credential files; run carries file-mounted credentials", "error", credWriteErr, "agent_id", req.AgentID)
			o.failRun(ctx, req, runID, "error")
			return nil, "", fmt.Errorf("write credential files for %s: %w — "+
				"if this is a permission error on /secrets, the Docker daemon likely predates Docker Engine 26 "+
				"(required for tmpfs uid/gid mount options); upgrade the daemon", req.AgentSlug, credWriteErr)
		}
		o.loggerForRun(req).Warn("failed to write credential files", "error", credWriteErr, "agent_id", req.AgentID)
	}
	// A file-delivered login (Codex's $CODEX_HOME/auth.json, Gemini's
	// ~/.gemini/oauth_creds.json — auth_delivery.go, #2428) lives under the
	// agent's HOME, not /secrets. Same fail-loud posture as the file-mounted
	// credentials above: without the file the CLI does not fail closed, it
	// falls through to the dummy key. A no-op for adapters with no file form.
	if err := syncLoginFile(ctx, batch, req.ContainerID, req, o.loggerForRun(req)); err != nil {
		o.loggerForRun(req).Error("failed to deliver login file", "error", err, "agent_id", req.AgentID, "cli_adapter", req.CLIAdapter)
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("deliver %s login for %s: %w", req.CLIAdapter, req.AgentSlug, err)
	}
	var credentialEnvErr error
	env, credentialEnvErr = appendCredentialFileEnv(env, fileCredentials, secretsAgentDir, keeperEnabled, collectRequestMCPEnvRefs(req))
	if credentialEnvErr != nil {
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("prepare credential environment: %w", credentialEnvErr)
	}
	env = append(env, "CREWSHIP_SECRETS_DIR="+secretsAgentDir)

	env = append(env, "CREWSHIP_OUTPUT_DIR="+outputDir)

	if err := setupManagedToolchainSettings(ctx, batch, req, o.loggerForRun(req)); err != nil {
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("prepare managed toolchain settings: %w", err)
	}

	// Write non-secret Claude config (skip onboarding). Credentials are
	// also available as files in /secrets/{agent-slug}/ for CLI tools.
	if err := setupClaudeConfig(ctx, batch, req.ContainerID, req.AgentSlug, req.RunID, o.loggerForRun(req)); err != nil {
		o.loggerForRun(req).Warn("failed to inject claude config", "error", err, "agent_id", req.AgentID)
	}

	// Write MCP server configuration via the per-CLI adapter. Each adapter
	// knows its own file path + format (Claude .mcp.json, Codex
	// .codex/config.toml, Gemini .gemini/settings.json, OpenCode opencode.json
	// under "mcp" key, Cursor .cursor/mcp.json, Droid .factory/mcp.json).
	// Adapters that don't support MCP (currently none after the multi-CLI
	// wave; unknownAdapter only) make this a no-op.
	req.GridCraftMCPRead = req.GridCraftMCPRead && o.GridCraftMCPReadEnabled(ctx, req.AgentID, req.CrewID, req.CLIAdapter)
	hasMCP := req.GridCraftMCPRead || req.CrewMCPConfigJSON != "" || req.AgentMCPConfigJSON != "" || len(req.MCPServers) > 0
	mcpAdapter := getAdapter(req.CLIAdapter)
	if mcpAdapter.SupportsMCP() {
		o.reportMCPLaunchDiagnostics(ctx, req)
		o.reportStdioMCPCredentialFindings(ctx, req)
		o.reportUndeliveredMCPBindings(ctx, req)
		o.reportMCPConfigNotices(ctx, req)
		var err error
		req.runEnv = env
		if req.CLIAdapter == "OPENCODE" && bedrockRun(req) {
			var withMCP []string
			if withMCP, err = addOpenCodeProjectConfigToEnv(ctx, batch, req.ContainerID, req, workDir); err == nil {
				env = withMCP
			}
		} else {
			err = mcpAdapter.WriteMCPConfig(ctx, batch, req.ContainerID, req, workDir, o.loggerForRun(req))
		}
		if err != nil {
			if hasMCP {
				o.failRun(ctx, req, runID, "error")
				return nil, "", fmt.Errorf("inject MCP config (%s): %w", req.CLIAdapter, err)
			}
			o.loggerForRun(req).Warn("failed to inject MCP config", "error", err, "agent_id", req.AgentID, "cli_adapter", req.CLIAdapter)
		}
	}

	// Inject OAuth token files for MCP servers that need them.
	// When Crewship holds access+refresh tokens from OAuth flow, write them
	// to the location MCP servers expect (e.g. ~/.config/<server>/tokens.json).
	if err := injectMCPOAuthTokensForRun(ctx, batch, req.ContainerID, req, o.loggerForRun(req)); err != nil {
		o.loggerForRun(req).Warn("failed to inject MCP OAuth tokens", "error", err, "agent_id", req.AgentID)
	}

	// Write CLI-specific system prompt files (e.g. AGENTS.md for OpenCode).
	// workDir is this run's own output directory, created by the mkdir step
	// above, so it holds no skill folders from an earlier assignment: the
	// skill prune would list an empty tree at the cost of a read probe and a
	// forced flush. See withFreshSkillDir.
	if err := setupSystemPromptFiles(withFreshSkillDir(ctx), batch, req.ContainerID, req, workDir, o.loggerForRun(req)); err != nil {
		o.loggerForRun(req).Warn("failed to write system prompt files", "error", err, "agent_id", req.AgentID, "cli_adapter", req.CLIAdapter)
	}

	// One exec for everything queued above. Steps that were their own exec
	// before #1646 reported failure through their own return value; they now
	// report it here, by name, so the three fail-loud paths below read the
	// same signal they always did.
	flushErr := batch.Flush(ctx)
	unlockSecrets()
	releaseDelivery()
	switch {
	case flushErr == nil:
	case batch.onlyStepFailed(preflightStepCrewManifest):
		// The pre-create is best-effort and nothing gates on it.
		// Logged at Debug as before it joined the merged script, so a host
		// where uid 1001 cannot write /crew does not warn on every run.
		o.loggerForRun(req).Debug("manifest pre-create skipped", "error", flushErr, "agent_id", req.AgentID)
	default:
		o.loggerForRun(req).Warn("preflight steps failed", "error", flushErr, "agent_id", req.AgentID)
	}

	if req.CLIAdapter == "GEMINI_CLI" && batch.stepFailed("file:"+managedGeminiSettingsFile) {
		// An earlier read probe may already have flushed this step. Its
		// recorded failure still matters even when the last flush succeeded.
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("prepare managed toolchain settings: Gemini system settings were not written")
	}

	if fileCreds && (batch.stepFailed(preflightStepAgentDirs) || batch.stepFailed(preflightStepCredentials)) {
		// A run carrying file-mounted credentials must not start without
		// them. The classic cause is a Docker daemon older than Engine 26,
		// which drops the /secrets tmpfs uid/gid options and leaves the mount
		// root-owned so UID 1001 can't mkdir.
		o.loggerForRun(req).Error("agent dirs or credential files failed; run carries file-mounted credentials",
			"error", flushErr, "agent_id", req.AgentID)
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("prepare /secrets/%s for file-mounted credentials: %w — "+
			"if this is a permission error on /secrets, the Docker daemon likely predates Docker Engine 26 "+
			"(required for tmpfs uid/gid mount options); upgrade the daemon", req.AgentSlug, flushErr)
	}
	// Every file-login step (#2428) is queued on the batch like the others, so
	// its failure surfaces here, not at the call. Both arms matter: a write
	// that did not land starts Codex on the dummy key, and a REMOVAL that did
	// not land leaves a previous login in the persistent HOME paying for a run
	// nobody assigned it to.
	delivery := getAdapter(req.CLIAdapter).AuthDelivery()
	if delivery.FileDelivered() &&
		(batch.stepFailed("file:"+delivery.File) || batch.stepFailed("rm:"+delivery.File)) {
		// A read probe may already have flushed this step. The final Flush
		// can then succeed (or have no work), but prior failure still counts.
		if flushErr == nil {
			flushErr = fmt.Errorf("login file step failed in an earlier preflight batch: %s", delivery.File)
		}
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("deliver %s login for %s: %w", req.CLIAdapter, req.AgentSlug, flushErr)
	}
	if batch.stepFailed(preflightStepOpenCodeMCPValues) {
		// Without the files the servers would be called with empty headers and
		// arguments. An earlier read probe may already have flushed the step.
		if flushErr == nil {
			flushErr = errors.New("the step failed in an earlier preflight batch")
		}
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("the MCP server settings of %s could not be written into the container: %w", req.AgentSlug, flushErr)
	}
	if hasMCP && batch.stepFailed(preflightStepMCPConfig) {
		o.failRun(ctx, req, runID, "error")
		return nil, "", fmt.Errorf("inject MCP config (%s): %w", req.CLIAdapter, flushErr)
	}

	if fileCreds {
		if err := o.recordNativeCredentialDeliveries(ctx, req, keeperEnabled); err != nil {
			o.failRun(ctx, req, runID, "error")
			return nil, "", err
		}
	}

	return env, workDir, nil
}

// shellJoin renders argv as a single-quoted shell command line. Used to turn
// the preflight's former exec-argv steps into script fragments the merged
// script can carry without the quoting hazard of naive concatenation.
func shellJoin(args ...string) string {
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, "'"+shellEscape(a)+"'")
	}
	return strings.Join(quoted, " ")
}

// buildExecCommand wraps the agent CLI command for execution — stdbuf
// line-buffering, the tmux observation session when available, and stdin
// delivery for oversized prompts — and assembles the provider.ExecConfig for
// the run. Pure extraction from RunAgent; the only error is the shared E2BIG
// guard for arg-path adapters.
func (o *Orchestrator) buildExecCommand(ctx context.Context, req AgentRunRequest, cmd, env []string, workDir string) (provider.ExecConfig, error) {
	if req.strictContentPrivacy {
		// Bypass tmux and its writable argv/env/script files. This does not
		// qualify the native CLI's own histories or a shared container.
		if req.HostOutputDir != "" || req.DurableOutputDir != "" || req.managedLaunch != nil {
			return provider.ExecConfig{}, ErrPrivateRunUnqualified
		}
		cfg := provider.ExecConfig{ContainerID: req.ContainerID, Cmd: directRunCommand(req.RunID, cmd), Env: env, WorkingDir: workDir, User: "1001:1001"}
		if getAdapter(req.CLIAdapter).PromptViaStdin(req) {
			cfg.Stdin = bytes.NewReader(promptStdin(req))
		} else if tooLarge, _ := firstOversizedArg(cmd); tooLarge {
			return provider.ExecConfig{}, ErrPrivateRunUnqualified
		}
		return cfg, nil
	}
	if req.HostOutputDir != "" {
		if req.managedLaunch != nil {
			return managedExecConfig(req, cmd, env, workDir)
		}
		// A stop confirms the end of a captured agent by its session.
		start := cmd
		if req.hostStartSession {
			start = append([]string{provider.SidecarPath, provider.StartInSessionFlag}, cmd...)
		}
		cfg := provider.ExecConfig{ContainerID: req.ContainerID, Cmd: start, Env: env, WorkingDir: workDir, User: "1001:1001"}
		if getAdapter(req.CLIAdapter).PromptViaStdin(req) {
			cfg.Stdin = bytes.NewReader(promptStdin(req))
		} else if tooLarge, _ := firstOversizedArg(cmd); tooLarge {
			return provider.ExecConfig{}, fmt.Errorf("agent argument exceeds execve limit")
		}
		return cfg, nil
	}
	if req.DurableOutputDir != "" {
		if req.managedLaunch != nil {
			return provider.ExecConfig{}, fmt.Errorf("durable output is not qualified with managed native launch")
		}
		return buildDurableExecCommand(req, cmd, env, workDir)
	}
	if req.managedLaunch != nil {
		return managedExecConfig(req, cmd, env, workDir)
	}
	// Wrap agent CLI command with stdbuf to force line-buffered stdout.
	// Apple's container runtime buffers exec output which causes choppy
	// streaming in chat. stdbuf -oL flushes on every newline so JSON
	// stream events arrive immediately.
	//
	// When tmux is available, wrap the command inside a named tmux session
	// so users can attach via the web terminal to observe the running agent.
	// The tmux session is named "agent-{slug}" and stdout still flows through
	// the exec pipe for chat streaming.
	// When the adapter delivers the prompt via stdin (claudeCodeAdapter does
	// this for messages over ~96 KiB, to dodge Linux's 128 KiB MAX_ARG_STRLEN
	// execve limit), bypass the tmux wrapper: a detached tmux session's stdin
	// is NOT wired to the docker-exec stream, so a prompt sent on stdin would
	// never reach the CLI. The trade-off — losing web-terminal attach for that
	// one run — is acceptable for the rare oversized-prompt case; normal-size
	// runs keep the tmux path unchanged.
	var execCmd []string
	var execStdin io.Reader
	if getAdapter(req.CLIAdapter).PromptViaStdin(req) {
		execCmd = directRunCommand(req.RunID, cmd)
		execStdin = bytes.NewReader(promptStdin(req))
		o.loggerForRun(req).Info("delivering oversized agent prompt via stdin (tmux bypassed)",
			"agent_id", req.AgentID, "prompt_bytes", len(req.UserMessage))
	} else {
		// Shared E2BIG guard. Only the Claude adapter currently routes
		// oversized prompts via stdin; the others fold system+user into a
		// single positional argv element (e.g. gemini `-p <prompt>`), which
		// execve rejects with E2BIG once any element exceeds Linux's 128 KiB
		// MAX_ARG_STRLEN. Left unguarded that surfaced as the agent exiting 255
		// at $0.00 with no actionable reason. Catch it BEFORE exec at the
		// shared layer and fail with a legible error for EVERY arg-path
		// adapter, rather than per-adapter. (Enabling stdin delivery for a
		// given CLI is a follow-up gated on confirming that CLI reads its
		// prompt from stdin in non-interactive mode.)
		if oversizedArg, n := firstOversizedArg(cmd); oversizedArg {
			return provider.ExecConfig{}, fmt.Errorf("agent prompt too large for %s: a single argument is %d bytes, over the %d-byte execve limit; "+
				"this CLI delivers the prompt as a command-line argument and cannot accept input this large — "+
				"reduce the input fed into the agent_run step, or use a Claude agent (which delivers large prompts via stdin)",
				req.CLIAdapter, n, maxArgStrLen)
		}
		var tmuxErr error
		execCmd, tmuxErr = o.setupTmuxExec(ctx, req.ContainerID, cmd, req.AgentSlug, req.RunID, env)
		if tmuxErr != nil {
			if _, seen := o.tmuxWarned.LoadOrStore(req.ContainerID, true); seen {
				o.loggerForRun(req).Debug("tmux setup failed, falling back to direct exec", "error", tmuxErr)
			} else {
				o.loggerForRun(req).Warn("tmux setup failed, falling back to direct exec (further occurrences for this container log at debug)",
					"error", tmuxErr, "container_id", req.ContainerID)
			}
			execCmd = directRunCommand(req.RunID, cmd)
		}
	}

	return provider.ExecConfig{
		ContainerID: req.ContainerID,
		Cmd:         execCmd,
		Env:         env,
		WorkingDir:  workDir,
		User:        "1001:1001",
		Stdin:       execStdin,
	}, nil
}

// shortID truncates a container ID to the familiar 12-char short form for
// logs and journal payloads. IDs shorter than 12 chars pass through unchanged.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// collectSecretValues gathers the run's credential plain values for the
// scrubbers. Called once per run, before the first journal emit.
//
// HEADER values count as credential values. A bring-your-own endpoint can
// authenticate entirely through a custom header — `X-Api-Key: <secret>` —
// and those headers are written into OPENCODE_CONFIG_CONTENT, which an agent
// can simply print. Registering only PlainValue left an opaque header secret
// matching no built-in pattern and surviving Scrub into the chat UI and the
// journal. Same omission as the sidecar's registerCredentialLiterals had,
// one package away, which is how it was missed here.
func collectSecretValues(req AgentRunRequest) []string {
	var secretValues []string
	seenSecret := make(map[string]bool)
	addSecret := func(v string) {
		if strings.TrimSpace(v) != "" && !seenSecret[v] {
			seenSecret[v] = true
			secretValues = append(secretValues, v)
		}
	}
	// A header value is registered only when it is long enough to plausibly BE
	// a secret. Custom headers are not always secret — the field's own contract
	// calls them "an org / route selector some gateways require" — and a global
	// redaction literal is not free: registering "acme-production" turns every
	// occurrence of that string in agent output, chat and the journal into
	// REDACTED, which reads as a bug and hides the text an operator is trying
	// to debug. The scrubber's own floor is 5 characters, calibrated for values
	// that are secrets by construction; header values need a higher one because
	// most of them are not.
	//
	// The trade-off is named rather than hidden: a genuine header secret shorter
	// than this is NOT scrubbed. That is the losing case, and it is chosen
	// because the scrubber is defence in depth here — a routed endpoint's headers
	// live only in the sidecar and never enter agent output at all, so this path
	// matters only for an UNROUTED run, where the headers are in the OpenCode
	// config and already reported as an env exposure.
	addHeaderSecret := func(v string) {
		if len(strings.TrimSpace(v)) >= minHeaderSecretLen {
			addSecret(v)
		}
	}
	for _, c := range req.Credentials {
		addSecret(c.PlainValue)
		addSecret(c.brokeredValue)
		addSecret(credpolicy.FileValue(c.Type, c.PlainValue))
		for _, field := range c.Fields {
			if field.IsSecret {
				addSecret(field.Value)
			}
		}
		// A rotation's grace value (#1882) is the previous secret, held for
		// the sidecar's 401 replay; it is exactly as secret as the current one.
		addSecret(c.GraceToken)
		for _, k := range sortedKeys(c.Headers) {
			addHeaderSecret(c.Headers[k])
		}
	}
	// The resolved local-model endpoint travels outside req.Credentials. Its
	// APIKey is a token by construction, so it is unconditional.
	addSecret(req.LocalModelAPIKey)
	for _, k := range sortedKeys(req.LocalModelHeaders) {
		addHeaderSecret(req.LocalModelHeaders[k])
	}
	return secretValues
}

// scrubArgv returns a copy of the CLI argv with the run's credential values —
// and the scrubber's built-in credential patterns — redacted from every
// element. Its result is what the exec.command journal payloads carry; the raw
// argv is what actually gets exec'd and never leaves this process.
//
// The journal is hash-chained and append-only: whatever lands in a payload here
// can never be redacted later (GDPR erasure explicitly skips journal entries,
// internal/api/admin_gdpr.go), so the argv must go through the same credential
// scrubber the rest of the outbound path uses BEFORE it is written, not after.
// That is the reasoning exec_stream.go already states over the sibling
// exec.output_chunk emit, and the argv needs it at least as much: BuildCLICommand
// puts the verbatim user message in argv, so a human who pastes a token into
// agent chat has nothing else standing between it and permanent storage.
//
// Every element is scrubbed on its own rather than a joined form, because the
// payload travels to the UI as a list — a redaction applied only to a join
// would never reach what is rendered.
//
// The Scrubber is per-call, never a shared package-level instance:
// AddSecretValues mutates the underlying Scrubber by adding patterns, so a
// shared one would leak this run's credential patterns into every other run's
// output (over-redaction + unbounded growth). Same reason wrapScrubHandler
// gives for building its own base.
func scrubArgv(argv []string, secretValues []string) []string {
	if len(argv) == 0 {
		return argv
	}
	s := scrubber.New()
	if len(secretValues) > 0 {
		s.AddSecretValues(secretValues...)
	}
	out := make([]string, len(argv))
	for i, arg := range argv {
		out[i] = s.Scrub(arg)
	}
	return out
}

// emitExecEnd emits the terminal exec.command journal entry that closes a
// Crow's Nest command block. The payload carries the shared exec.command shape
// plus duration_ms; extra holds the per-outcome fields (exit_code, reason, …).
//
// journalCmd is the journalArgv view, which is the only argv form that may be
// persisted: this helper holds no credential values and cannot sanitise for
// you. Passing the raw argv here is what the static guard in
// exec_command_scrub_test.go exists to catch.
func (o *Orchestrator) emitExecEnd(ctx context.Context, req AgentRunRequest, execID string, journalCmd journalCmdView, severity, summary string, execStart time.Time, extra map[string]any) {
	// duration_ms first so a caller's extra can still override it, as it
	// could before this helper shared a payload builder with the other two
	// emit sites. Built into a fresh map rather than written into extra: the
	// callers pass literals today, and a helper that mutates its argument is
	// a trap for the one that does not.
	fields := map[string]any{"duration_ms": time.Since(execStart).Milliseconds()}
	for k, v := range extra {
		fields[k] = v
	}
	payload := execCommandPayload(req, journalCmd, "end", fields)
	_, _ = o.journalForRun(req).Emit(ctx, JournalEntry{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		MissionID:   req.MissionID,
		Type:        "exec.command",
		Severity:    severity,
		ActorType:   "agent",
		ActorID:     req.AgentID,
		Summary:     summary,
		Payload:     payload,
		Refs:        map[string]any{"chat_id": req.ChatID, "exec_id": execID},
	})
}

// markAgentOnline flips the Watch Roster presence back to "online" at the end
// of a run. details is optional (nil on the normal-exit path); terminal error
// paths pass a reason so the roster shows why the run ended.
func (o *Orchestrator) markAgentOnline(ctx context.Context, req AgentRunRequest, details map[string]any) {
	_ = o.getPresence().Track(ctx, PresenceInput{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		MissionID:   req.MissionID,
		Status:      "online",
		Details:     details,
	})
}

// Start runs the container TTL manager, periodically stopping idle containers
// that have exceeded their configured time-to-live.

// mcpPackageDomains maps well-known MCP npm packages to the API domains
// they need to reach. Used to auto-populate the sidecar allowlist in
// restricted network mode so stdio MCP servers can make outbound API calls.
var mcpPackageDomains = map[string][]string{
	"@modelcontextprotocol/server-github": {"api.github.com"},
	"@anthropic-ai/brave-search-mcp":      {"api.search.brave.com"},
	"@supabase/mcp-server-supabase":       {"api.supabase.com"},
	"@notionhq/notion-mcp-server":         {"api.notion.com"},
	"@stripe/mcp":                         {"api.stripe.com"},
	"@datadog/mcp-server":                 {"api.datadoghq.com"},
	"linear-mcp":                          {"api.linear.app"},
	"@anthropic-ai/slack-mcp":             {"slack.com"},
	"@dguido/google-workspace-mcp":        {"www.googleapis.com", "accounts.google.com", "oauth2.googleapis.com"},
	"mcp-server-sentry":                   {"sentry.io"},
}

// mcpStdioDomains extracts API domains for stdio MCP servers by matching
// their args against known packages.
// knownPackageLaunchers are commands that take a package name as the next
// non-flag argument. We only extract domains from these positions to prevent
// arbitrary args from widening the restricted-mode allowlist.
var knownPackageLaunchers = map[string]bool{
	"npx": true, "pnpm": true, "yarn": true, "bunx": true,
}

// emitStaleSidecarSignal surfaces a detected stale bind-mounted sidecar
// (#1008) on a durable, operator-watchable channel (#1160). The original
// #1008 signal was a single logger.Error to stdout — exactly the channel
// class nobody was watching when a stale sidecar silently degraded memory
// recall and egress policy. A severity:error journal entry lands in the
// activity feed where it is queryable, filterable, and alertable.
//
// The human-readable logger.Error fires on EVERY detection (kept for local
// `dev.sh` tails), but the journal entry is emitted at most ONCE per
// (container_id, running_sidecar_hash): stale detection runs on every
// RunAgent, and a stuck container stays stale until an operator recycles it,
// so an un-deduped journal write would produce hundreds of identical
// severity:error rows/day — the #1008 log-spam relocated into the DB rather
// than fixed. Keying on the hash as well as the container means a redeploy
// that swaps the sidecar binary (new hash, still stale relative to an
// even-newer deploy) legitimately re-alerts once.
//
// Best-effort: a journal hiccup never blocks the run — the sidecar still
// starts; it's operator visibility at stake, not this run's correctness.
func (o *Orchestrator) emitStaleSidecarSignal(ctx context.Context, req AgentRunRequest, runningHash string) {
	cIDShort := shortID(req.ContainerID)
	const remediation = "crewship crew restart-agents"
	o.loggerForRun(req).Error("stale sidecar detected: container is serving an OLD crewship-sidecar binary from before the last redeploy — memory recall and egress policy may be silently degraded; recreate the crew's containers ("+remediation+") to pick up the new sidecar",
		"agent_id", req.AgentID,
		"container_id", cIDShort,
		"running_sidecar_hash", runningHash,
	)

	// Emit the journal row once per container+hash. LoadOrStore returns
	// loaded=true when this key was already recorded, so a repeat detection
	// short-circuits before the DB write.
	dedupeKey := req.ContainerID + "\x00" + runningHash
	if _, loaded := o.staleSidecarJournaled.LoadOrStore(dedupeKey, struct{}{}); loaded {
		return
	}

	_, _ = o.journalForRun(req).Emit(ctx, JournalEntry{
		WorkspaceID: req.WorkspaceID,
		CrewID:      req.CrewID,
		AgentID:     req.AgentID,
		Type:        string(journal.EntrySidecarStale),
		Severity:    string(journal.SeverityError),
		ActorType:   "system",
		ActorID:     "orchestrator",
		Summary: fmt.Sprintf(
			"stale crewship-sidecar in %s's crew container — serving an OLD binary from before the last redeploy; memory recall and egress policy may be silently degraded. Run `%s` to recycle.",
			req.AgentSlug, remediation),
		Payload: map[string]any{
			"container_id":         cIDShort,
			"running_sidecar_hash": runningHash,
			"agent_slug":           req.AgentSlug,
			"remediation":          remediation,
		},
		Refs: map[string]any{"agent_id": req.AgentID, "container_id": req.ContainerID},
	})
}

// minHeaderSecretLen is the floor for registering a CUSTOM HEADER value as a
// scrub literal. Every credential shape the scrubber already knows by pattern is
// well above it (sk-… 20+, AIza… 39, ghp_… 36+, glpat-… 26+), while the route
// and org selectors headers usually carry — "acme", "prod", "us-east-1",
// "team-a" — are well below. Deliberately stricter than the scrubber's own
// 5-character floor, which exists for values that are secrets by construction.
const minHeaderSecretLen = 16

// sortedKeys returns a map's keys in a deterministic order. Go randomises map
// iteration, and the scrubber's registration order decides which pattern name a
// redaction is reported under — so without this, two runs with identical
// credentials could attribute the same redaction to different headers.
func sortedKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// approvalRunCorrelation uses host-issued provenance. ChatID alone can name a
// bootstrap or parent chat and must never make an approval appear in that chat.
func approvalRunCorrelation(ctx context.Context, req AgentRunRequest) map[string]any {
	c := map[string]any{"run_id": req.RunID}
	r := chataudience.ReceiptFromContext(ctx)
	trigger := runauthority.TriggerMessageFromContext(ctx)
	if r != nil && r.Kind == "" && r.ChatID != "" && r.ChatID == req.ChatID && r.WorkspaceID == req.WorkspaceID && r.AgentID == req.AgentID && trigger != "" {
		c["chat_id"] = r.ChatID
		c["trigger_message_id"] = trigger
		c["trigger_type"] = "human_chat"
	}
	return c
}

// crewManifestPath is the crew manifest the sidecar serves (internal/sidecar).
const crewManifestPath = "/crew/manifest.json"

// crewManifestPrecreateScript seeds an empty crew manifest when none exists.
//
// It runs as the agent (1001), not as root. /crew is the agent's own
// directory, so root writing `>` into it and running chmod on the name
// followed any symlink the agent had planted there: a write and a 0666 chmod
// as root on a file of the agent's choosing. Root was never needed: the
// sidecar replaces the manifest by rename (internal/sidecar writeManifest),
// which depends on the directory, not on the file's mode, and reads it the
// same whoever owns it.
//
// The agent owns the result. It still refuses to touch anything that is not
// a plain file it owns, so a planted link is never followed even with the
// agent's own rights.
func crewManifestPrecreateScript(path string) string {
	q := shellJoin(path)
	return `f=` + q + `
if [ ! -e "$f" ] && [ ! -L "$f" ]; then
  printf '%s\n' '{"version":1,"packages":{"apt":[],"npm":[],"pip":[]},"credentials":[],"setup_commands":[]}' >"$f" || exit 1
fi
[ -f "$f" ] && [ ! -L "$f" ] && [ -O "$f" ] || exit 0
chmod 0666 "$f"`
}

// ReplyLanguageInstruction describes the default for agent conversation.
func ReplyLanguageInstruction(preference string) string {
	const notes = " Short notes between tool steps are part of the reply: write them in the same language, or leave them out."
	if preference == "" || preference == "English" {
		return "Default reply language: English. Use the user’s language when they write or ask to converse in another language." + notes
	}
	return "Default reply language: " + preference + ". Write issue comments, summaries and handoffs in it too. Follow the user's requested language when they ask to switch." + notes
}
