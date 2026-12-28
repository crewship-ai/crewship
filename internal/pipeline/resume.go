package pipeline

// Boot-time resume-from-step (Release 1.0 hardening W6).
//
// The executor persists current_step_id (pipeline_runs) + each step's
// output (pipeline_run_step_outputs, migration v156) at every step
// boundary (executor.go persistStepEntry / persistStepOutput), so after
// a hard kill there's enough durable state to re-enter the run instead
// of stamping it "interrupted":
//
//   - completed steps are restored from pipeline_run_step_outputs and skipped
//   - the in-flight step (current_step_id) re-executes from scratch —
//     at-least-once semantics for the step that was mid-flight
//   - runs parked on a `wait` approval step re-register their
//     listener on the ORIGINAL waitpoint token (WaitpointResumer), so
//     the approval card in the inbox stays answerable across restarts
//
// "Interrupted" remains the fallback whenever persisted state is
// insufficient to resume safely: missing/undecodable pipeline,
// definition drift (persisted step ids that no longer exist), or a
// non-resumable mode. Honesty over heroics — a wrong resume is worse
// than a clean interruption.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// ErrResumeQueueHeld is returned by ResumeInterruptedRuns while the instance
// "queue" hold is set. `crewship recover` leaves that hold so that a
// recovered instance runs nothing with the source's credentials before an
// administrator resumes it. The in-flight rows are left untouched (neither
// resumed nor stamped interrupted); the caller runs the scan again once the
// hold is resumed (WaitQueueHoldReleased).
var ErrResumeQueueHeld = errors.New("pipeline: boot resume deferred while the instance queue hold is set")

// resumeQueueHeld reports whether the instance queue hold is set. A variable
// so tests can swap it without touching the process-wide holds.
var resumeQueueHeld = func() bool { return quiesce.DefaultHolds().Held(quiesce.HoldQueue) }

// resumeHoldPoll is how often a postponed run looks whether the hold is gone.
// A variable so tests need not wait for it.
var resumeHoldPoll = 5 * time.Second

// WaitQueueHoldReleased blocks until the instance queue hold is cleared
// (`crewship holds resume queue`), checking every poll (<= 0: 5s). It returns
// nil at once when the hold is not set, and ctx.Err() when ctx ends first.
func WaitQueueHoldReleased(ctx context.Context, poll time.Duration) error {
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if !resumeQueueHeld() {
		return nil
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if !resumeQueueHeld() {
				return nil
			}
		}
	}
}

// errResumePlanStale means another lifetime progressed this run while the
// plan waited for admission. Stand down; the current wait owns its next wake.
var errResumePlanStale = errors.New("pipeline: resume plan superseded")

// errResumeNotClaimed means the database did not say whether the parked run was
// claimed. No step ran; the run stays as it is and is tried again.
var errResumeNotClaimed = errors.New("pipeline: parked run could not be claimed")

// ErrResumeDefinitionChanged is returned by Run when a boot-time
// resume's re-validation (see resumeDefinitionDrift) detects that the
// pipeline definition changed between the scan-time gate and the
// actual re-entry — e.g. an edit landing while the resumed run waited
// on its concurrency slot.
var ErrResumeDefinitionChanged = errors.New("definition changed while waiting to resume")

// resumePlan is the validated state needed to re-enter one run.
type resumePlan struct {
	rec      *RunRecord
	inputs   map[string]any
	restored map[string]string
	// reason distinguishes the boot-scan path from the in-process
	// approval path in the journal (see resumeReason* constants).
	reason string
	// Effective recipe captured before the first step, including overrides.
	// Empty only for legacy runs that have no execution snapshot.
	definitionJSON string
}

// resumeDefinitionDrift is the shared drift gate for resume-from-step:
// the persisted run state must still line up with the definition that
// would execute. Returns "" when consistent, otherwise a human-readable
// reason. Called once at scan time (buildResumePlan) and again inside
// Run on every resume re-entry — the concurrency-slot retry loop can
// wait arbitrarily long, and each retry reloads the pipeline fresh, so
// the scan-time check alone leaves a TOCTOU window.
func resumeDefinitionDrift(stampedHash, currentHash string, dsl *DSL, restored map[string]string, currentStepID string) string {
	// Content-hash gate (stamped at persistRunStart, v114): any edit
	// since the run started — including an in-place edit that keeps
	// every step id — means the persisted outputs were produced by
	// different steps than the ones that would execute now. Rows from
	// before v114 have no stamp and fall through to the weaker
	// step-id-existence gate below.
	if stampedHash != "" && stampedHash != currentHash {
		return "definition changed since run started (content hash mismatch)"
	}
	known := make(map[string]struct{}, len(dsl.Steps))
	for i := range dsl.Steps {
		known[dsl.Steps[i].ID] = struct{}{}
	}
	// Every persisted step id must still exist in the definition. A
	// renamed/removed step means the restored outputs no longer line
	// up with the steps that would execute — resuming could skip the
	// wrong work or double the right work.
	for stepID := range restored {
		if _, ok := known[stepID]; !ok {
			return fmt.Sprintf("definition drifted: persisted output for unknown step %q", stepID)
		}
	}
	if currentStepID != "" {
		if _, ok := known[currentStepID]; !ok {
			return fmt.Sprintf("definition drifted: current step %q no longer exists", currentStepID)
		}
	}
	return ""
}

// ResumeInterruptedRuns is the boot-time recovery scan. It walks every
// queued/running pipeline_runs row left over from the previous process
// lifetime and either re-enters the run from its last persisted step
// (own goroutine per run — a resumed run parked on a wait step may
// block for hours) or stamps it interrupted when state is
// insufficient.
//
// Returns (resumed, interrupted) counts; resumed counts runs whose
// re-entry was INITIATED — their eventual completion lands in
// pipeline_runs like any live run. The caller (server boot) logs both
// so abnormal interruption accumulation stays observable.
//
// The supplied ctx should be the server's lifetime context: a resumed
// run cancelled by shutdown finishes through the executor's normal
// cancellation path.
//
// While the instance queue hold is set it touches nothing and returns
// ErrResumeQueueHeld; see WaitQueueHoldReleased.
func (e *Executor) ResumeInterruptedRuns(ctx context.Context, logger *slog.Logger) (resumed, interrupted int, err error) {
	if e.runStore == nil {
		return 0, 0, errors.New("pipeline: resume requires a wired RunStore")
	}
	if logger == nil {
		logger = slog.Default()
	}
	// The scan restarts agent steps. A recovered instance must not do that
	// before its queue hold is resumed; the rows stay in flight and the
	// caller scans again after the resume. The lifetime fence below keeps
	// that later scan from touching runs this process started meanwhile.
	if resumeQueueHeld() {
		return 0, 0, ErrResumeQueueHeld
	}
	// Lifetime fence (defense in depth against boot-ordering races):
	// the scan must only touch runs left over from a PREVIOUS process
	// lifetime. A row started at-or-after the cutoff, or whose id is
	// live in the RunRegistry, was started by THIS process (scheduler
	// tick or HTTP trigger firing before the scan) — "resuming" it
	// would launch a second concurrent execution under the same run
	// id. Such rows are skipped outright: not resumed, not stamped
	// interrupted (they are healthy and already running).
	cutoff := e.resumeCutoff
	if cutoff.IsZero() {
		cutoff = time.Now()
	}
	recs, err := e.runStore.ListInFlight(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("pipeline: resume scan: %w", err)
	}
	for _, rec := range recs {
		if !rec.StartedAt.Before(cutoff) {
			logger.Info("pipeline resume: skipping run started in current lifetime",
				"run_id", rec.ID, "started_at", rec.StartedAt, "boot_cutoff", cutoff)
			continue
		}
		if e.runs != nil && e.runs.IsLive(rec.ID) {
			logger.Info("pipeline resume: skipping run live in this process's registry",
				"run_id", rec.ID)
			continue
		}
		plan, reason := e.buildResumePlan(ctx, rec)
		if plan != nil {
			plan.reason = resumeReasonRestart
		}
		if plan == nil {
			if markErr := e.runStore.MarkInterrupted(ctx, rec.ID, "not resumable after restart: "+reason); markErr != nil {
				logger.Warn("pipeline resume: interrupted fallback write failed",
					"run_id", rec.ID, "error", markErr)
			}
			logger.Info("pipeline run marked interrupted (state insufficient to resume)",
				"run_id", rec.ID, "pipeline_slug", rec.PipelineSlug, "reason", reason)
			interrupted++
			continue
		}
		logger.Info("resuming pipeline run from persisted step state",
			"run_id", rec.ID, "pipeline_slug", rec.PipelineSlug,
			"current_step_id", rec.CurrentStepID, "restored_steps", len(plan.restored))
		resumed++
		go e.runResumedRun(ctx, plan, logger)
	}
	return resumed, interrupted, nil
}

// ResumeAfterApproval re-enters a run that PARKED on a wait(approval) step
// (status=waiting) once the approval has been recorded. It is the in-process
// analogue of the boot-time scan: load the run row, build the same resume plan
// (restored step outputs + drift gate), and re-run via the normal Run path with
// resume=true. The resumed wait step finds the approval already decided and
// continues; completed steps are skipped from restored outputs.
//
// Call AFTER CompleteApproval has committed the decision (the approve HTTP
// handler does exactly this). Runs in its own goroutine on a detached context
// so it outlives the approve request; a shutdown mid-resume leaves the row
// in-flight for the next boot scan. Safe to call for non-resumable rows — it
// no-ops with a logged reason rather than erroring.
//
// The instance queue hold postpones only this: the decision or the timeout is
// already recorded and stays as it is. The run continues after the resume, or
// after a restart through the boot scan.
func (e *Executor) ResumeAfterApproval(runID string, logger *slog.Logger) {
	e.resumeAfterApproval(runID, logger, 0)
}

// resumeReadPause is the pause before the first repeated read of a decided
// run; it doubles up to resumeReadRetries times. A variable for tests.
var resumeReadPause = time.Second

const resumeReadRetries = 5

func (e *Executor) lifetimeContext() context.Context {
	if e.lifetime != nil {
		return e.lifetime
	}
	return context.Background()
}

func (e *Executor) resumeAfterApproval(runID string, logger *slog.Logger, reads int) {
	if e.runStore == nil {
		return
	}
	if resumeQueueHeld() {
		go func() {
			if WaitQueueHoldReleased(e.lifetimeContext(), resumeHoldPoll) == nil {
				e.resumeAfterApproval(runID, logger, reads)
			}
		}()
		return
	}
	// The decision can commit before MarkWaiting, or while the parked run
	// still owns its registry entry. Wait for that lifetime to finish before
	// reading its durable state and attempting to acquire its slot again.
	if e.runs != nil {
		if released := e.runs.released(runID); released != nil {
			go func() {
				<-released
				e.resumeAfterApproval(runID, logger, reads)
			}()
			return
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	ctx := context.Background()
	rec, err := e.runStore.Get(ctx, runID)
	if errors.Is(err, ErrRunNotFoundInStore) || (err == nil && rec == nil) {
		logger.Warn("approval resume: run not found", "run_id", runID)
		return
	}
	if err != nil {
		// No sweeper takes a decided approval over, so try again here.
		if reads == resumeReadRetries {
			logger.Error("approval resume: the run could not be read and stays waiting; its decision is saved. Check the database, then restart the server to continue the run",
				"run_id", runID, "error", err)
			return
		}
		pause := resumeReadPause << reads
		logger.Warn("approval resume: read failed; trying again", "run_id", runID, "pause", pause, "error", err)
		go func() {
			timer := time.NewTimer(pause)
			defer timer.Stop()
			select {
			case <-e.lifetimeContext().Done():
			case <-timer.C:
				e.resumeAfterApproval(runID, logger, reads+1)
			}
		}()
		return
	}
	if rec.Status != RunStatusWaiting {
		// Not parked (already resumed, completed, or a non-suspend run) —
		// nothing to do. Avoids double-execution if approve fires twice.
		logger.Info("approval resume: run not in waiting state; skipping",
			"run_id", runID, "status", rec.Status)
		return
	}
	plan, reason := e.buildResumePlan(ctx, rec)
	if plan != nil {
		plan.reason = resumeReasonApproval
	}
	if plan == nil {
		markCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = e.runStore.MarkInterrupted(markCtx, rec.ID, "not resumable after approval: "+reason)
		cancel()
		logger.Warn("approval resume: not resumable", "run_id", runID, "reason", reason)
		return
	}
	logger.Info("resuming pipeline run after approval", "run_id", runID, "pipeline_slug", rec.PipelineSlug)
	go e.runResumedRun(ctx, plan, logger)
}

// ResumeAfterSignal re-enters a run that PARKED on a wait(event) step
// (status=waiting) once a signal has been durably delivered
// (SignalWaitStore.Deliver committed, #1409). In-process analogue of
// ResumeAfterApproval: load the run row, build the same resume plan,
// and re-run via the normal Run path with resume=true. The resumed
// wait step finds the delivered payload already sitting in
// pipeline_signal_waits (ConsumeDelivered) and continues without
// blocking again.
//
// Call AFTER the signal endpoint's Deliver has committed. Runs in its
// own goroutine on a detached context so it outlives the HTTP request;
// a shutdown mid-resume leaves the row in-flight for the next boot
// scan (which reaches the same wait step and finds the same delivered
// row — no signal is lost either way). Safe to call for non-resumable
// rows — it no-ops with a logged reason rather than erroring.
// Lifecycle owners should use synchronous ResumeEventRun and track/join it.
func (e *Executor) ResumeAfterSignal(runID string, logger *slog.Logger) {
	go e.ResumeEventRun(context.Background(), runID, logger)
}

// buildResumePlan validates that a run's persisted state is
// sufficient to resume. Returns (nil, reason) when it is not — the
// reason lands in the row's error_message so operators can see WHY a
// run fell back to interrupted.
func (e *Executor) buildResumePlan(ctx context.Context, rec *RunRecord) (*resumePlan, string) {
	phase, phaseErr := e.runStore.startPhase(ctx, rec.ID)
	if phaseErr != nil {
		return nil, "start phase unreadable: " + phaseErr.Error()
	}
	if phase == startPhasePreHooks {
		return nil, "setup interrupted before body; external hook effects may have occurred"
	}

	if rec.Mode != ModeRun {
		// dry_run never persists a row in production — nobody is
		// waiting on a preview after a restart; re-running would only
		// burn tokens. Only live runs resume.
		return nil, fmt.Sprintf("mode %q is not resumable (only live runs resume)", rec.Mode)
	}
	p, err := e.store.GetByID(ctx, rec.PipelineID)
	if err != nil {
		return nil, "pipeline not loadable: " + err.Error()
	}
	// Prefer the actual executed recipe over today's HEAD or overrides. Normal
	// manual runs do not stamp PipelineVersion, but production captures this
	// snapshot before dispatch. Without it, retain the legacy fail-closed drift
	// checks rather than guessing which recipe produced the saved outputs.
	definitionJSON, currentHash := p.DefinitionJSON, p.DefinitionHash
	var captured sql.NullString
	if e.executionStore != nil {
		if err := e.runStore.db.QueryRowContext(ctx, `SELECT executed_definition_json FROM pipeline_runs WHERE id=?`, rec.ID).Scan(&captured); err != nil {
			return nil, "executed recipe unreadable: " + err.Error()
		}
	}
	if captured.Valid {
		definitionJSON, currentHash = captured.String, rec.DefinitionHash
	} else if rec.PipelineVersion != nil {
		v, verr := e.store.GetVersion(ctx, rec.PipelineID, *rec.PipelineVersion)
		if verr != nil {
			return nil, fmt.Sprintf("pinned version %d not loadable: %v", *rec.PipelineVersion, verr)
		}
		definitionJSON, currentHash = v.DefinitionJSON, v.DefinitionHash
	}
	dsl, err := Parse([]byte(definitionJSON))
	if err != nil {
		return nil, "stored definition no longer parses: " + err.Error()
	}

	// Step outputs live in pipeline_run_step_outputs (migration v156), not
	// rec.StepOutputsJSON — that column stopped being written on the hot
	// per-step path (#1411 item 4) and only pre-migration history is
	// backfilled there. See internal/pipeline/runs.go GetStepOutputs.
	restored, err := e.runStore.GetStepOutputs(ctx, rec.ID)
	if err != nil {
		return nil, "persisted step outputs unreadable: " + err.Error()
	}
	// Drift gate — shared with Run's resume re-validation (see
	// resumeDefinitionDrift for the rationale behind each check).
	if reason := resumeDefinitionDrift(rec.DefinitionHash, currentHash, dsl, restored, rec.CurrentStepID); reason != "" {
		return nil, reason
	}

	inputs := map[string]any{}
	if rec.InputsJSON != "" {
		if err := json.Unmarshal([]byte(rec.InputsJSON), &inputs); err != nil {
			return nil, "persisted inputs unreadable: " + err.Error()
		}
	}
	return &resumePlan{rec: rec, inputs: inputs, restored: restored, definitionJSON: captured.String}, ""
}

// runResumedRun re-enters one run through the normal Run path with
// the resume markers set. Run re-acquires the concurrency slot and
// registry entry (so /runs/{id}/cancel works on resumed runs), runDSL
// seeds the restored outputs and skips completed steps, and the
// existing terminal persistence lands the final row.
//
// IdempotencyKey is deliberately NOT carried over: the original key
// already maps to this run id in the dedupe store, and re-presenting
// it would short-circuit to DEDUPED instead of executing.
//
// Transient failures are retried, permanent ones interrupt:
//
//   - ErrConcurrencyLimitReached just means the slot is busy right
//     now (another resumed run, a fresh scheduled run on the same
//     key). Hours of restored step work must not be abandoned over a
//     timing collision, so we wait and retry with capped exponential
//     backoff for as long as the server lives — behaviourally the
//     run is queued on the slot. A shutdown mid-wait leaves the row
//     in 'running' so the NEXT boot's scan picks it up again.
//   - ErrDuplicateRunID means this run id is already executing on
//     this process (lifetime-fence race). Never stamp the row — that
//     would clobber the live run's state. Log and stand down.
//   - Anything else (pipeline reload failure, broken inputs) is
//     permanent for this lifetime → interrupted with the reason.
func (e *Executor) runResumedRun(ctx context.Context, plan *resumePlan, logger *slog.Logger) {
	e.runResumedRunWithRetry(ctx, plan, logger, true, nil)
}

func (e *Executor) runResumedRunWithRetry(ctx context.Context, plan *resumePlan, logger *slog.Logger, waitForSlot bool, onAdmitted func()) {
	rec := plan.rec
	backoff := e.resumeRetryBase
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	maxBackoff := e.resumeRetryMax
	if maxBackoff <= 0 {
		maxBackoff = time.Minute
	}
	for {
		res, err := e.Run(ctx, RunInput{
			PipelineID:            rec.PipelineID,
			WorkspaceID:           rec.WorkspaceID,
			InvokingCrewID:        rec.InvokingCrewID,
			InvokingAgentID:       rec.InvokingAgentID,
			InvokingUserID:        rec.InvokingUserID,
			InvocationAuthority:   rec.InvocationAuthority,
			ChatOriginID:          rec.ChatOriginID,
			InvocationSourceRunID: rec.InvocationSourceRunID,
			Inputs:                plan.inputs,
			Mode:                  ModeRun,
			RunIDOverride:         rec.ID,
			TriggeredVia:          rec.TriggeredVia,
			TriggeredByID:         rec.TriggeredByID,
			// Re-pin: the run started on this immutable version, so the
			// resume must execute it too. Run's own drift re-check then
			// compares the stamped hash against the pinned definition.
			PinnedVersion:   rec.PipelineVersion,
			resume:          true,
			legacyOutcome:   !rec.outcomeEvidenceRequired,
			resumeAdmitted:  onAdmitted,
			resumeReason:    plan.reason,
			restoredOutputs: plan.restored,
			restoredCostUSD: rec.CostUSD,
			// Carried so Run can re-validate the definition against the
			// state this run actually persisted — see the
			// ErrResumeDefinitionChanged case below.
			resumeDefinitionHash: rec.DefinitionHash,
			resumeDefinitionJSON: plan.definitionJSON,
			resumeCurrentStepID:  rec.CurrentStepID,
			resumeParked:         rec.Status == RunStatusWaiting,
		})
		switch {
		case err == nil:
			logger.Info("resumed pipeline run finished", "run_id", rec.ID, "status", res.Status)
			return
		case ctx.Err() != nil:
			// Preflight may sanitize a lifecycle cancellation into a different
			// error. Trust the parent context, leave durable state intact for
			// revalidation next boot/tick; live-context failures still fail.
			logger.Info("pipeline resume: shutdown during admission; run remains recoverable",
				"run_id", rec.ID)
			return
		case errors.Is(err, ErrDuplicateRunID), errors.Is(err, errResumePlanStale):
			logger.Info("pipeline resume: another lifetime owns this run; standing down",
				"run_id", rec.ID, "reason", err)
			return
		case errors.Is(err, ErrResumeDefinitionChanged):
			// TOCTOU gate fired: the pipeline was edited between the
			// scan-time validation and this re-entry (e.g. while the
			// run waited on its concurrency slot). Same fallback as the
			// scan-time gate — interrupted, never a wrong resume.
			markCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if markErr := e.runStore.MarkInterrupted(markCtx, rec.ID, err.Error()); markErr != nil {
				logger.Warn("pipeline resume: terminal fallback write failed",
					"run_id", rec.ID, "error", markErr)
			}
			cancel()
			logger.Info("pipeline run marked interrupted (definition changed while waiting to resume)",
				"run_id", rec.ID, "pipeline_slug", rec.PipelineSlug, "error", err)
			return
		case errors.Is(err, ErrConcurrencyLimitReached), errors.Is(err, errResumeNotClaimed):
			if !waitForSlot {
				return
			} // sweep retries durably on a later tick
			logger.Info("pipeline resume: run not taken over yet; will retry",
				"run_id", rec.ID, "retry_in", backoff, "reason", err)
			// Test rendezvous (nil in production): the run is now
			// demonstrably parked on the slot, and no Run attempt is
			// in flight, so anything the hook does lands strictly
			// before the next iteration's reload + drift re-check.
			if e.onResumeSlotBusy != nil {
				e.onResumeSlotBusy(rec.ID)
			}
			select {
			case <-ctx.Done():
				// Shutdown while queued on the slot. Leave the row in
				// 'running' — the next boot scan re-enters it with the
				// same restored state.
				logger.Info("pipeline resume: shutdown while waiting for slot; run left in-flight for next boot",
					"run_id", rec.ID)
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		default:
			// Run() failed before runDSL's terminal defer could take
			// over (pipeline reload, broken state) — close the audit
			// story here so the row doesn't sit in 'running' forever.
			// Fresh context: the resume ctx may already be shutting down.
			markCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if markErr := e.runStore.MarkInterrupted(markCtx, rec.ID, "resume failed: "+err.Error()); markErr != nil {
				logger.Warn("pipeline resume: terminal fallback write failed",
					"run_id", rec.ID, "error", markErr)
			}
			cancel()
			logger.Warn("pipeline run resume failed", "run_id", rec.ID, "error", err)
			return
		}
	}
}
