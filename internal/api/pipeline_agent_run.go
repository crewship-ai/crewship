package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// An agent starts a routine through its sidecar, which gives up on a request
// after 15 seconds. The run does not end with that request: the agent gets the
// run's id before the limit, and sending the same request again leads to the
// same run instead of a second one.

const (
	// agentRunAnswerWithin is counted from the arrival of the request. It leaves
	// the answer five seconds of the sidecar's limit.
	agentRunAnswerWithin = 10 * time.Second
	// agentRunKeyTTL outlives every source run. A key is of no use after its
	// source run, whose token the server then refuses.
	agentRunKeyTTL = 10 * 365 * 24 * time.Hour
	// agentRunStartGap tells a run that was never written from one that was
	// cleaned up. The shortest retention keeps a run for a day after its start,
	// so a younger reservation without a run belongs to one that never began.
	// An older one is not started any more.
	agentRunStartGap = 23 * time.Hour
	agentRunPoll     = 250 * time.Millisecond
	agentRunKeyMark  = "agent-run:"
)

// agentRunKey names one intended run. It has three parts, so that a stored run
// proves by its key alone who started it and which series it belongs to:
// the source run, then the routine with its inputs, then the run it follows.
// The parts are keyed hashes, because the public route accepts a caller's own
// key and must not be able to occupy one of these.
type agentRunKey struct{ source, series, full string }

func newAgentRunKey(secret, workspace, agent, sourceRun, pipelineID string, inputs map[string]any, after string) (agentRunKey, error) {
	if inputs == nil {
		inputs = map[string]any{}
	}
	canonical, err := json.Marshal(inputs) // sorts the keys at every depth
	if err != nil {
		return agentRunKey{}, err
	}
	part := func(values ...string) string {
		raw, _ := json.Marshal(values)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte("crewship agent routine run\n"))
		mac.Write(raw)
		return hex.EncodeToString(mac.Sum(nil)) + ":"
	}
	k := agentRunKey{}
	k.source = agentRunKeyMark + part("source", workspace, agent, sourceRun)
	k.series = k.source + part("series", k.source, pipelineID, string(canonical))
	k.full = k.series + part("after", k.series, after)
	return k, nil
}

// agentRunRequest is a start or a question of an agent whose run is proven.
type agentRunRequest struct {
	workspace, agent, sourceRun string
	pipelineID, slug            string
	key                         agentRunKey
	after                       string
	deadline                    time.Time
}

// agentRunAnswer is what the agent reads: a run's result, or its state and how
// to ask again.
type agentRunAnswer struct {
	*pipeline.RunResult
	Message string `json:"message,omitempty"`
}

var (
	errAgentRunUnknown = errors.New("no such run of this agent run")
	errAgentRunGone    = errors.New("the result of this run is no longer kept")
	// errAgentRunUnconfirmed is a start that has not been written yet. It may
	// still begin or be refused, so its id is not given to anybody.
	errAgentRunUnconfirmed = errors.New("the start of this run is not confirmed")
)

// boundAgentRun returns the run already reserved under the key, and whether the
// reservation is too old for a run that was never written.
func (h *PipelineHandler) boundAgentRun(ctx context.Context, a agentRunRequest) (runID string, old bool, err error) {
	err = h.db.QueryRowContext(ctx, `SELECT run_id, julianday('now')-julianday(created_at) > ?
 FROM pipeline_run_idempotency WHERE workspace_id=? AND pipeline_id=? AND idempotency_key=?`,
		agentRunStartGap.Hours()/24, a.workspace, a.pipelineID, a.key.full).Scan(&runID, &old)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return runID, old, err
}

// ownAgentRun reads a run and refuses one that the prefix of its key does not
// prove to be the caller's.
func (h *PipelineHandler) ownAgentRun(ctx context.Context, a agentRunRequest, runID, prefix string) (*pipeline.RunRecord, error) {
	rec, err := h.runStore.Get(ctx, runID)
	if errors.Is(err, pipeline.ErrRunNotFoundInStore) {
		return nil, errAgentRunUnknown
	}
	if err != nil {
		return nil, err
	}
	if rec.WorkspaceID != a.workspace || rec.InvokingAgentID != a.agent || !strings.HasPrefix(rec.IdempotencyKey, prefix) {
		return nil, errAgentRunUnknown
	}
	return rec, nil
}

// awaitAgentRun follows a run until it ends, waits for a person or the time to
// answer is up. It never starts anything.
func (h *PipelineHandler) awaitAgentRun(ctx context.Context, a agentRunRequest, runID, prefix string) (*pipeline.RunResult, error) {
	for {
		rec, err := h.ownAgentRun(ctx, a, runID, prefix)
		if err != nil {
			return nil, err
		}
		res, err := h.agentRunState(ctx, rec)
		if err != nil || res.Status != "RUNNING" || !sleepUntil(ctx, agentRunPoll, a.deadline) {
			return res, err
		}
	}
}

// sleepUntil reports false when there is no time left for another look.
func sleepUntil(ctx context.Context, d time.Duration, deadline time.Time) bool {
	if time.Until(deadline) < d {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// agentRunState puts a stored run in the form a finished start returns.
func (h *PipelineHandler) agentRunState(ctx context.Context, rec *pipeline.RunRecord) (*pipeline.RunResult, error) {
	res := &pipeline.RunResult{
		RunID: rec.ID, PipelineID: rec.PipelineID, PipelineSlug: rec.PipelineSlug,
		Status: strings.ToUpper(string(rec.Status)), Output: rec.Output, DurationMs: rec.DurationMs, CostUSD: rec.CostUSD,
		FailedAtStep: rec.FailedAtStep, ErrorMessage: rec.ErrorMessage,
	}
	if rec.StepOutputsJSON != "" {
		if err := json.Unmarshal([]byte(rec.StepOutputsJSON), &res.StepOutputs); err != nil {
			return nil, fmt.Errorf("step outputs of run %s: %w", rec.ID, err)
		}
	}
	switch rec.Status {
	case pipeline.RunStatusQueued, pipeline.RunStatusRunning, pipeline.RunStatusWaiting:
	default:
		return res, nil
	}
	// A step inside a loop waits while the run's own row stays running.
	err := h.db.QueryRowContext(ctx, `SELECT token, step_id FROM pipeline_waitpoints
 WHERE pipeline_run_id=? AND workspace_id=? AND kind='approval' AND status='pending' ORDER BY created_at, token LIMIT 1`,
		rec.ID, rec.WorkspaceID).Scan(&res.WaitpointToken, &res.CurrentStep)
	switch {
	case err == nil:
		res.Status = "WAITING"
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	case rec.Status != pipeline.RunStatusWaiting:
		res.Status, res.CurrentStep = "RUNNING", rec.CurrentStepID
	}
	return res, nil
}

// startAgentRun starts the run of a request. reserved is the id a request with
// the same key reserved without the run ever being written, or empty: then
// nothing of that run has happened and it starts under the same id. input
// carries everything but the run's id and key.
func (h *PipelineHandler) startAgentRun(r *http.Request, exec *pipeline.Executor, a agentRunRequest, reserved string, input pipeline.RunInput) (*pipeline.RunResult, bool, error) {
	ctx, runID := r.Context(), reserved
	if runID == "" {
		runID = pipeline.NewRunID()
	}
	input.RunIDOverride, input.ClaimReservedRun = runID, true
	input.IdempotencyKey, input.IdempotencyKeyTTL = a.key.full, agentRunKeyTTL
	res, err := h.runBesideRequest(r, exec, a, input)
	switch {
	case err == nil && res.Status != "DEDUPED":
		return res, false, nil
	case err == nil:
		runID = res.RunID
	case errors.Is(err, errAgentRunUnconfirmed):
		// Another request with the same key may hold the reservation, under an id
		// of its own.
		bound, _, boundErr := h.boundAgentRun(ctx, a)
		if boundErr != nil || bound == "" {
			return nil, false, errors.Join(err, boundErr)
		}
		runID = bound
	case errors.Is(err, pipeline.ErrDuplicateRunID):
		// Another request is starting the run under this very id.
	default:
		// Another request with the same key may have been faster.
		if _, own := h.ownAgentRun(ctx, a, runID, a.key.full); own != nil {
			return nil, false, err
		}
	}
	res, err = h.repeatedAgentRun(ctx, a, runID)
	if errors.Is(err, errAgentRunUnknown) {
		err = errAgentRunUnconfirmed // reserved, and not written so far
	}
	return res, true, err
}

// repeatedAgentRun follows a bound run. Its row may be a moment behind the
// reservation.
func (h *PipelineHandler) repeatedAgentRun(ctx context.Context, a agentRunRequest, runID string) (*pipeline.RunResult, error) {
	first := time.Now().Add(2 * time.Second)
	if a.deadline.Before(first) {
		first = a.deadline
	}
	for {
		res, err := h.awaitAgentRun(ctx, a, runID, a.key.full)
		if !errors.Is(err, errAgentRunUnknown) || !sleepUntil(ctx, agentRunPoll/5, first) {
			return res, err
		}
	}
}

// runBesideRequest runs a routine that outlives its request. Only a person who
// stops the run or the agent behind it, and the server's shutdown, end it.
// It says RUNNING only about a run that is written: until then the start can
// still be refused, or turn out to be the run of another request.
func (h *PipelineHandler) runBesideRequest(r *http.Request, exec *pipeline.Executor, a agentRunRequest, input pipeline.RunInput) (*pipeline.RunResult, error) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	stopLifecycle := func() bool { return false }
	if h.lifecycleCtx != nil {
		stopLifecycle = context.AfterFunc(h.lifecycleCtx, cancel)
	}
	waits := make(chan humanWait, 1)
	input.OnHumanWait = func(runID, stepID, token string) {
		select {
		case waits <- humanWait{runID, stepID, token}:
		default:
		}
	}
	started := make(chan struct{})
	confirm := sync.OnceFunc(func() { close(started) })
	input.OnStarted = func(string) { confirm() }
	type finishedRun struct {
		result *pipeline.RunResult
		err    error
	}
	finished := make(chan finishedRun, 1)
	var left atomic.Bool
	runCtx = pipeline.WithLeftoverNotice(runCtx, func() { left.Store(true) })
	ended := func(bool) {}
	if h.followAgentStop != nil {
		ended = h.followAgentStop(a.sourceRun)
	}
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer func() { ended(left.Load()) }()
		defer cancel()
		defer stopLifecycle()
		defer func() {
			if recovered := recover(); recovered != nil {
				finished <- finishedRun{err: fmt.Errorf("routine panicked: %v", recovered)}
			}
		}()
		if h.beforeAgentRun != nil {
			h.beforeAgentRun(runCtx)
		}
		result, err := exec.Run(runCtx, input)
		if err != nil {
			h.logger.Warn("routine started by an agent ended with an error", "error", err, "run_id", input.RunIDOverride)
		}
		finished <- finishedRun{result, err}
	}()
	watched := beginBackgroundWork()
	go func() {
		defer watched() // ends with runCtx: after the run, or when the server stops
		h.stopWithAgentRun(runCtx, cancel, a, input.RunIDOverride)
	}()

	answer := time.NewTimer(time.Until(a.deadline))
	defer answer.Stop()
	select {
	case done := <-finished:
		return done.result, done.err
	case wait := <-waits:
		select {
		case done := <-finished:
			return done.result, done.err
		default:
		}
		return &pipeline.RunResult{RunID: wait.runID, PipelineID: a.pipelineID, PipelineSlug: a.slug, Status: "WAITING", WaitpointToken: wait.token, CurrentStep: wait.stepID}, nil
	case <-answer.C:
	case <-r.Context().Done():
	}
	select {
	case <-started:
		return &pipeline.RunResult{RunID: input.RunIDOverride, PipelineID: a.pipelineID, PipelineSlug: a.slug, Status: "RUNNING"}, nil
	default:
		return nil, errAgentRunUnconfirmed
	}
}

// stopWithAgentRun stops the routine when a person stops the agent run that
// started it. The agent finishing its own run does not. The request itself is
// enough: the agent's process may wait for this routine, so waiting for its end
// would wait for the routine too. The journal also knows a stop this process did
// not see. cancel ends the routine also before the registry knows it.
func (h *PipelineHandler) stopWithAgentRun(ctx context.Context, cancel context.CancelFunc, a agentRunRequest, runID string) {
	tick := time.NewTicker(h.agentStopPoll())
	defer tick.Stop()
	var asked <-chan struct{}
	if h.agentStopRequested != nil {
		asked = h.agentStopRequested(a.sourceRun)
	}
	for {
		select {
		case <-ctx.Done():
			// The stop can come together with the end of the server.
			select {
			case <-asked:
			default:
				return
			}
		case <-asked:
		case <-tick.C:
			var stopped bool
			err := h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM journal_entries WHERE trace_id=? AND workspace_id=? AND entry_type='run.cancelled')`,
				a.sourceRun, a.workspace).Scan(&stopped)
			if err != nil || !stopped {
				continue // asked again at the next tick
			}
		}
		if h.runs == nil || h.runs.Cancel(runID) != nil {
			// Not registered yet. A run that registers from now on finds its
			// context cancelled and writes nothing. One that registered just now
			// is recorded as cancelled by the second call.
			cancel()
			if h.runs != nil {
				_ = h.runs.Cancel(runID)
			}
		}
		return
	}
}

func (h *PipelineHandler) agentStopPoll() time.Duration {
	if h.agentStopEvery > 0 {
		return h.agentStopEvery
	}
	return 2 * time.Second
}

func (h *PipelineHandler) agentRunDeadline(arrived time.Time) time.Time {
	if h.agentAnswerWithin > 0 {
		return arrived.Add(h.agentAnswerWithin)
	}
	return arrived.Add(agentRunAnswerWithin)
}

// writeAgentRun sends a run's result, or its state with what to do next.
func writeAgentRun(w http.ResponseWriter, res *pipeline.RunResult, repeated bool) {
	out, status := agentRunAnswer{RunResult: res}, http.StatusOK
	switch {
	case res.Status == "RUNNING":
		status = http.StatusAccepted
		out.Message = "The routine is still running and goes on without this call. Do not start it again. To get its result, call run_routine with the same slug and run_id " + res.RunID + "."
	case repeated:
		out.Message = "This request had already started run " + res.RunID + ", so nothing was started now. To run the routine once more on purpose, call run_routine with again_after " + res.RunID + "."
	}
	writeJSON(w, status, out)
}

func writeAgentRunError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, errAgentRunUnknown):
		replyError(w, http.StatusNotFound, "no run with this id was started by your current run; nothing was started")
	case errors.Is(err, errAgentRunUnconfirmed):
		w.Header().Set("Retry-After", "2")
		replyError(w, http.StatusServiceUnavailable, "The start of the routine is not confirmed yet, and it may still begin. Send exactly the same request again in a moment: it leads to the same run and starts nothing twice. Do not add or change again_after.")
	case errors.Is(err, errAgentRunGone):
		replyError(w, http.StatusGone, "this request had already started a run whose result is no longer kept; nothing was started")
	default:
		return false
	}
	return true
}
