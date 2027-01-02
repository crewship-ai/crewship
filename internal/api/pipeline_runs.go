package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// CancelRun POST /workspaces/{wsId}/pipelines/runs/{runId}/cancel
//
// Pre-empts an in-flight pipeline run by triggering its context.
// The run loop checks ctx.Err() between steps and propagates the
// cancellation into the AgentRunner, which kills the underlying CLI
// process.
//
// Idempotent: cancelling an already-cancelled run is a no-op (200
// with same response). Cancelling a finished run returns 404 because
// the registry only tracks live runs.
func (h *PipelineHandler) CancelRun(w http.ResponseWriter, r *http.Request) {
	if h.runs == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "run registry not wired",
			"hint":  "the cancel API requires the in-memory registry; tests / dev builds may skip this",
		})
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: cancelling another user's run is a manage-
	// tier action -- otherwise a MEMBER can stop production
	// pipelines that an OWNER/ADMIN kicked off.
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	runID := r.PathValue("runId")
	if runID == "" {
		replyError(w, http.StatusBadRequest, "runId required")
		return
	}

	// Authorization scope — only cancel runs in this workspace.
	// Without the scope check, a workspace_a user could cancel
	// workspace_b's runs by guessing the runID. The registry's
	// IsCancelRequested doesn't expose workspace metadata, so we
	// scan Active() for a matching id.
	found := false
	for _, info := range h.runs.Active(workspaceID) {
		if info.RunID == runID {
			found = true
			break
		}
	}
	// A parked WAITING run (#1426, 3.1) is cancelled through the run store.
	// An async approval-parked run released its concurrency slot + registry
	// entry when it parked, so the scan above usually misses it; when it
	// still lists the run, the lifetime that parked it has not returned yet
	// and cancelling only that lifetime would leave the row WAITING (#2910).
	// cancelParkedRun answers parkedRunNotParked for any other run.
	if h.runStore != nil {
		outcome, err := h.cancelParkedRun(r.Context(), workspaceID, runID)
		switch {
		case err != nil && found:
			// The live lifetime can still be stopped without the store.
			h.logger.Warn("cancel run: read parked state", "error", err, "run_id", runID)
		case err != nil:
			h.logger.Warn("cancel parked run", "error", err, "run_id", runID)
			replyError(w, http.StatusInternalServerError, "failed to cancel run")
			return
		case outcome == parkedRunCancelled:
			writeCancelRequested(w, runID, true)
			return
		case outcome == parkedRunLiveCancelled:
			writeCancelRequested(w, runID, false)
			return
		case outcome == parkedRunContended:
			replyError(w, http.StatusConflict, "run is being resumed; retry the cancel")
			return
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "run not found in this workspace (already finished or not started here)",
		})
		return
	}

	if err := h.runs.Cancel(runID); err != nil {
		if errors.Is(err, pipeline.ErrRunNotFound) {
			replyError(w, http.StatusNotFound, "run not found")
			return
		}
		h.logger.Warn("cancel pipeline run", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "failed to cancel run")
		return
	}
	writeCancelRequested(w, runID, false)
}

func writeCancelRequested(w http.ResponseWriter, runID string, parked bool) {
	body := map[string]any{
		"run_id":              runID,
		"cancel_requested":    true,
		"cancel_requested_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
	if parked {
		body["parked"] = true
	}
	writeJSON(w, http.StatusOK, body)
}

// parkedRunCancelOutcome is what cancelParkedRun did; CancelRun turns it into
// the response (so every status the endpoint answers stays in its body).
type parkedRunCancelOutcome int

const (
	// parkedRunNotParked: not a WAITING run of this workspace (any more).
	parkedRunNotParked parkedRunCancelOutcome = iota
	// parkedRunCancelled: this cancel recorded the row CANCELLED.
	parkedRunCancelled
	// parkedRunLiveCancelled: a lifetime owned the run; it was cancelled and
	// records the outcome itself.
	parkedRunLiveCancelled
	// parkedRunContended: resumes kept taking the run; nothing was decided.
	parkedRunContended
)

// cancelParkedRun cancels a WAITING run that no lifetime on this process owns.
//
// The persisted cancel is fenced against resume admission (#2910). Every
// resume (approval, signal, event sweeper, boot) re-enters through
// Executor.Run, which takes the run's registry entry before it re-reads the
// persisted status. This takes that same entry first, so exactly one side
// wins:
//
//   - cancel holds the entry: a concurrent resume gets ErrDuplicateRunID and
//     stands down; a later one reads the committed CANCELLED row and stops
//     before any step runs.
//   - a lifetime already holds it: that lifetime is cancelled as a live run.
//     A resumed lifetime lands the CANCELLED row itself; the lifetime that
//     parked the run and has not returned yet records nothing terminal, so
//     once the entry is released the row is looked at again and, if it is
//     still WAITING, cancelled here under the fence.
func (h *PipelineHandler) cancelParkedRun(ctx context.Context, workspaceID, runID string) (parkedRunCancelOutcome, error) {
	parked := func() (*pipeline.RunRecord, bool, error) {
		rec, err := h.runStore.Get(ctx, runID)
		if errors.Is(err, pipeline.ErrRunNotFoundInStore) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("read run: %w", err)
		}
		return rec, rec != nil && rec.WorkspaceID == workspaceID && rec.Status == pipeline.RunStatusWaiting, nil
	}
	rec, ok, err := parked()
	if err != nil || !ok {
		return parkedRunNotParked, err
	}
	const attempts = 3
	for attempt := 0; attempt < attempts; attempt++ {
		if h.parkedCancelStage != nil {
			h.parkedCancelStage("before-fence", runID)
		}
		_, release, err := h.runs.Acquire(context.Background(), pipeline.AcquireOpts{
			RunID: runID, WorkspaceID: workspaceID, PipelineID: rec.PipelineID, PipelineSlug: rec.PipelineSlug,
		})
		if errors.Is(err, pipeline.ErrDuplicateRunID) {
			if cerr := h.runs.Cancel(runID); cerr != nil && !errors.Is(cerr, pipeline.ErrRunNotFound) {
				return parkedRunNotParked, fmt.Errorf("cancel live lifetime: %w", cerr)
			}
			waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			released := h.runs.AwaitRelease(waitCtx, runID)
			cancel()
			if !released {
				// Still executing: its cancelled context stops it at the
				// next step and it records the outcome itself.
				return parkedRunLiveCancelled, nil
			}
			if rec, ok, err = parked(); err != nil {
				return parkedRunNotParked, err
			} else if !ok {
				return parkedRunLiveCancelled, nil
			}
			continue
		}
		if err != nil {
			return parkedRunNotParked, fmt.Errorf("fence: %w", err)
		}
		return h.cancelParkedRunFenced(ctx, runID, release, parked)
	}
	return parkedRunContended, nil
}

// cancelParkedRunFenced commits the cancel while holding the run's registry
// entry, then releases it.
func (h *PipelineHandler) cancelParkedRunFenced(ctx context.Context, runID string, release func(), parked func() (*pipeline.RunRecord, bool, error)) (parkedRunCancelOutcome, error) {
	defer release()
	if h.parkedCancelStage != nil {
		h.parkedCancelStage("fenced", runID)
	}
	// Re-read under the fence: a resume that ran to completion (or parked
	// again on a later step) between the first read and the fence must not
	// be overwritten by a cancel aimed at the earlier state.
	if _, ok, err := parked(); err != nil || !ok {
		return parkedRunNotParked, err
	}
	// Mark the persisted row cancelled and cancel its pending waitpoint(s)
	// so the inbox approval card stops being actionable (an approve/deny
	// would otherwise resolve a waitpoint whose run the user just killed).
	if err := h.runStore.MarkTerminal(ctx, pipeline.MarkTerminalInput{
		RunID:        runID,
		Status:       pipeline.RunStatusCancelled,
		ErrorMessage: "run cancelled while waiting for approval",
	}); err != nil {
		return parkedRunNotParked, fmt.Errorf("mark terminal: %w", err)
	}
	if wc, ok := h.waitpoints.(pipeline.WaitpointCanceller); ok {
		if _, err := wc.CancelWaitpointsForRun(ctx, runID); err != nil {
			h.logger.Warn("cancel parked run: cancel waitpoints", "error", err, "run_id", runID)
		}
	}
	return parkedRunCancelled, nil
}

// GetRun GET /workspaces/{wsId}/pipeline-runs/{runId}
//
// Top-level /pipeline-runs/ instead of /pipelines/runs/ to avoid a
// net/http ServeMux pattern conflict with /pipelines/{slug}/runs.
//
// Returns the persisted state of a single pipeline run — status,
// current step, accumulated step outputs, error info. Used by the
// inbox waitpoint detail panel to render "where did it pause" with
// real data from pipeline_runs (the projection table v83 introduced).
//
// Step outputs are loaded separately from pipeline_run_step_outputs
// (migration v156, RunStore.GetStepOutputs) rather than parsed off a
// step_outputs_json column here — that column stopped being written on
// the hot per-step path (#1411 item 4). Returned pre-shaped as an
// object so the UI doesn't have to JSON.parse twice; the frontend
// renders one panel per (step_id, output) pair.
func (h *PipelineHandler) GetRun(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	runID := r.PathValue("runId")
	if runID == "" {
		replyError(w, http.StatusBadRequest, "runId required")
		return
	}
	if !h.requireRunRead(w, r, workspaceID, runID) {
		return
	}

	var (
		id, wsID, pipelineID, pipelineSlug, status, mode string
		currentStepID, output                            sql.NullString
		startedAt                                        string
		endedAt, errorMessage, failedAtStep              sql.NullString
		costUSD                                          float64
		durationMs                                       int64
		triggeredVia, triggeredByID, idempotencyKey      sql.NullString
		inputsJSON                                       string
		pipelineName, issueIdentifier                    sql.NullString
		metadataJSON, replayOf                           sql.NullString
		isReplay                                         int64
		warningsJSON                                     sql.NullString
		outcome                                          sql.NullString
	)
	// Same LEFT JOIN as ListWorkspaceRuns so /pipeline-runs/{id}
	// returns the human pipeline name + issue identifier without
	// forcing the FE to do a second fetch. The trace canvas
	// (/activity) needs both for its trigger node + toolbar label.
	//
	// `p.deleted_at IS NULL` matches the soft-delete contract used by
	// every other pipelines query (v78 migration). Without this, a
	// run from a deleted pipeline would still surface the deleted
	// pipeline's name to anyone who can guess the run id.
	err := h.db.QueryRowContext(r.Context(), `
		SELECT r.id, r.workspace_id, r.pipeline_id, r.pipeline_slug, r.status, r.mode,
		       r.current_step_id, r.output, r.started_at,
		       r.ended_at, r.error_message, r.failed_at_step,
		       r.cost_usd, r.duration_ms,
		       r.triggered_via, r.triggered_by_id, r.idempotency_key, r.inputs_json,
		       r.metadata_json, r.is_replay, r.replay_of, r.warnings_json,
		       p.name, m.identifier, r.outcome
		FROM pipeline_runs r
		LEFT JOIN pipelines p ON r.pipeline_id = p.id
		                     AND p.workspace_id = r.workspace_id
		                     AND p.deleted_at IS NULL
		LEFT JOIN missions m ON r.triggered_via = 'issue'
		                    AND m.identifier = r.triggered_by_id
		                    AND m.workspace_id = r.workspace_id
		WHERE r.id = ? AND r.workspace_id = ?`,
		runID, workspaceID,
	).Scan(
		&id, &wsID, &pipelineID, &pipelineSlug, &status, &mode,
		&currentStepID, &output, &startedAt,
		&endedAt, &errorMessage, &failedAtStep,
		&costUSD, &durationMs,
		&triggeredVia, &triggeredByID, &idempotencyKey, &inputsJSON,
		&metadataJSON, &isReplay, &replayOf, &warningsJSON,
		&pipelineName, &issueIdentifier, &outcome,
	)
	if errors.Is(err, sql.ErrNoRows) {
		h.getAcceptedRun(w, r, workspaceID, runID)
		return
	}
	if err != nil {
		h.logger.Error("get pipeline run", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load run")
		return
	}

	// Step outputs live in pipeline_run_step_outputs (migration v156), not
	// a step_outputs_json column — see RunStore.GetStepOutputs. Queried via
	// a throwaway RunStore (a stateless *sql.DB wrapper) rather than
	// h.runStore, which some handler-construction paths (including tests)
	// leave nil — this data must not depend on that field being wired, the
	// way it never used to depend on it when it was a plain column in the
	// main SELECT above. Best-effort: a lookup failure shouldn't sink the
	// rest of the run detail response.
	stepOutputs := map[string]string{}
	outputsAvailable := true
	if so, soErr := pipeline.NewRunStore(h.db).GetStepOutputs(r.Context(), runID); soErr == nil {
		stepOutputs = so
	} else {
		outputsAvailable = false
		h.logger.Warn("get pipeline run: step outputs", "error", soErr, "run_id", runID)
	}
	var inputs map[string]interface{}
	if inputsJSON != "" {
		_ = json.Unmarshal([]byte(inputsJSON), &inputs)
	}
	var metadata map[string]interface{}
	if metadataJSON.Valid && metadataJSON.String != "" {
		_ = json.Unmarshal([]byte(metadataJSON.String), &metadata)
	}
	// warnings surfaces non-fatal, run-scoped issues (currently: a failed
	// after_all/on_failure lifecycle hook — see pipeline.RunStore.
	// AppendWarning) that don't flip the terminal status but must not be
	// silently dropped into server logs. Always an array, never null/
	// missing, so the CLI/UI can render it without a nil guard.
	warnings := []pipeline.RunWarning{}
	if warningsJSON.Valid && warningsJSON.String != "" && warningsJSON.String != "[]" {
		_ = json.Unmarshal([]byte(warningsJSON.String), &warnings)
	}
	// Tags live in the run_tags join table; best-effort fetch so a tag
	// query failure doesn't sink the whole run detail.
	var tags []string
	if h.runStore != nil {
		if t, err := h.runStore.TagsFor(r.Context(), runID); err == nil {
			tags = t
		}
	}

	errorMessage.String = setupfail.RunText(errorMessage.String)
	for i := range warnings {
		warnings[i].Message = setupfail.RunText(warnings[i].Message)
	}
	resp := map[string]interface{}{
		"id":              id,
		"workspace_id":    wsID,
		"pipeline_id":     pipelineID,
		"pipeline_slug":   pipelineSlug,
		"pipeline_name":   pipelineName.String,
		"status":          status,
		"mode":            mode,
		"current_step_id": currentStepID.String,
		"step_outputs":    stepOutputs,
		"output":          output.String,
		"started_at":      startedAt,
		"ended_at":        endedAt.String,
		"error_message":   errorMessage.String,
		"failed_at_step":  failedAtStep.String,
		"cost_usd":        costUSD,
		"duration_ms":     durationMs,
		// outcome is the §9.6 routing decision (work package B6, #2349) —
		// empty for a non-terminal run, or one that predates the column.
		"outcome":          outcome.String,
		"triggered_via":    triggeredVia.String,
		"triggered_by_id":  triggeredByID.String,
		"idempotency_key":  idempotencyKey.String,
		"inputs":           inputs,
		"issue_identifier": issueIdentifier.String,
		"metadata":         metadata,
		"is_replay":        isReplay != 0,
		"replay_of":        replayOf.String,
		"tags":             tags,
		"warnings":         warnings,
		// sub_spans is the DEEP trace data: for an agent_run step, the
		// agent's individual tool calls (Bash/Write/Read/MCP/HTTP) captured
		// as run.agent_span journal entries, keyed by step_id. A run that
		// recorded none (old run, agent with no tool calls, LLMRunner mode)
		// gets an empty object — same shape, no error.
		"sub_spans": h.loadRunAgentSpans(r.Context(), workspaceID, runID, resolveIOStep(r)),
	}
	resp["step_outputs_available"] = outputsAvailable
	if h.runStore != nil {
		if reason := h.runStore.WaitingFor(id); reason != "" {
			resp["waiting_reason"] = reason
		}
	}
	dsl := h.enrichRunDefinition(r.Context(), workspaceID, runID, resp)
	h.enrichRunFailure(r.Context(), runID, status, outcome.String, errorMessage.String, failedAtStep.String, currentStepID.String, dsl, stepOutputs, resp)
	if !h.recordRunReads(w, r, workspaceID, []string{runID}) {
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, resp)
}

// getAcceptedRun exposes the planned identity before its pipeline_runs row
// exists. Like GetPendingRun, it is protected by workspace middleware and an
// explicitly workspace-scoped lookup; foreign identities remain opaque 404s.
func (h *PipelineHandler) getAcceptedRun(w http.ResponseWriter, r *http.Request, workspaceID, runID string) {
	var pendingID, pipelineID, slug, pendingStatus, reason string
	err := h.db.QueryRowContext(r.Context(), `SELECT id,pipeline_id,pipeline_slug,status,COALESCE(NULLIF(reason_code,''),'unknown')
 FROM pending_runs WHERE workspace_id=? AND run_id=? AND COALESCE(fired_run_id,'')='' ORDER BY id LIMIT 1`, workspaceID, runID).Scan(&pendingID, &pipelineID, &slug, &pendingStatus, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		h.logger.Error("get accepted pipeline run", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load run")
		return
	}
	status := "QUEUED"
	switch pendingStatus {
	case "failed", "expired", "cancelled":
		status = strings.ToUpper(pendingStatus)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": runID, "workspace_id": workspaceID, "pipeline_id": pipelineID, "pipeline_slug": slug,
		"status": status, "pending_id": pendingID, "reason_code": reason,
	})
}

// resolveIOStep reads the sub-span I/O gate from the GetRun query (#863):
//   - ?io_step=<stepId> → inline input/output only for that step's spans
//     (what the detail panel fetches when a step is opened)
//   - ?include_io=1     → inline for every span (a full dump; e.g. the CLI)
//   - neither           → omit I/O bodies (the light poll payload)
func resolveIOStep(r *http.Request) string {
	if r.URL.Query().Get("include_io") == "1" {
		return "*"
	}
	return r.URL.Query().Get("io_step")
}

// runAgentSpanQueryLimit bounds how many sub-spans GetRun pulls for one run.
// The capture site caps each agent_run step at orchestrator.RunAgentSpanMaxPerStep
// (200); a run with several agent_run steps can therefore legitimately have a
// few hundred. 2000 covers the realistic ceiling while still bounding a
// pathological journal read.
const runAgentSpanQueryLimit = 2000

// loadRunAgentSpans pulls a run's captured agent sub-spans (run.agent_span
// journal entries, anchored to the run via trace_id) and returns them grouped
// by step_id, each step's slice ordered by seq. Best-effort: a query failure
// logs and yields an empty (non-nil) map so the run detail still renders.
//
// ioStep gates the HEAVY per-span input/output bodies (#863): "" omits them
// from every span (the light poll payload — the Activity canvas refetches this
// on every step event + a 3s tick, and only needs the waterfall metadata);
// "*" includes them for all spans; a specific step id includes them only for
// that step's spans (what the detail panel fetches for the OPENED step). The
// cheap truncated flags are ALWAYS surfaced so the "truncated" chip renders in
// the light view. Response shape is backward-compatible — fields just absent.
func (h *PipelineHandler) loadRunAgentSpans(ctx context.Context, workspaceID, runID, ioStep string) map[string][]map[string]any {
	out := map[string][]map[string]any{}
	if h.db == nil || workspaceID == "" || runID == "" {
		return out
	}
	entries, _, err := journal.List(ctx, h.db, journal.Query{
		WorkspaceID: workspaceID,
		TraceID:     runID,
		Types:       []journal.EntryType{journal.EntryRunAgentSpan},
		Limit:       runAgentSpanQueryLimit,
	})
	if err != nil {
		h.logger.Warn("load run agent sub-spans", "error", err, "run_id", runID)
		return out
	}
	for _, e := range entries {
		p := e.Payload
		if p == nil {
			continue
		}
		stepID, _ := p["step_id"].(string)
		if stepID == "" {
			continue
		}
		span := map[string]any{
			"seq":         p["seq"],
			"kind":        p["kind"],
			"name":        p["name"],
			"started_at":  p["started_at"],
			"duration_ms": p["duration_ms"],
			"status":      p["status"],
		}
		if d, ok := p["detail"]; ok {
			span["detail"] = d
		}
		// Truncated flags are cheap — always surface them so the light poll
		// view can still show a "truncated" chip before the body is fetched.
		if it, ok := p["input_truncated"]; ok {
			span["input_truncated"] = it
		}
		if ot, ok := p["output_truncated"]; ok {
			span["output_truncated"] = ot
		}
		// Heavy I/O bodies — only for the requested step (or all, or none).
		if ioStep == "*" || ioStep == stepID {
			if in, ok := p["input"]; ok {
				span["input"] = in
			}
			if o, ok := p["output"]; ok {
				span["output"] = o
			}
		}
		if a, ok := p["attributes"]; ok {
			span["attributes"] = a
		}
		out[stepID] = append(out[stepID], span)
	}
	// journal.List returns newest-first; re-sort each step by seq ascending so
	// the trace renders in execution order.
	for k := range out {
		spans := out[k]
		sort.SliceStable(spans, func(i, j int) bool {
			return seqValue(spans[i]["seq"]) < seqValue(spans[j]["seq"])
		})
	}
	return out
}

// seqValue coerces a JSON-decoded seq (float64 from the journal payload) to an
// int for ordering. Unknown shapes sort first (0).
func seqValue(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

// runLogEntry is the wire shape for one line in a run's console. Mirrors
// the loose {ts, level, message} shape the dashboard log renderers already
// consume (exec-tab / logs-tab), so the same component works for agent
// logs and run logs without branching.
type runLogEntry struct {
	TS      string `json:"ts"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Type    string `json:"type,omitempty"`
}

// RunLogs GET /workspaces/{wsId}/pipeline-runs/{runId}/logs
//
// The exec console for a single run. Reads journal_entries scoped to the
// run's trace_id (run id == trace_id) and projects each entry to a log
// line. Powers the dock's Logs tab on /activity (the selected run) and
// /routines (the routine's latest run, resolved by the client first).
//
// Workspace-scoped via journal.Query.WorkspaceID, and the run is confirmed
// to exist in this workspace first so a foreign / unknown run id surfaces
// as 404 rather than an empty log (consistent with GetRun's existence
// masking). Returns oldest-first so the console reads top-to-bottom.
func (h *PipelineHandler) RunLogs(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	runID := r.PathValue("runId")
	if runID == "" {
		replyError(w, http.StatusBadRequest, "runId required")
		return
	}
	// Run logs are journal-backed and can carry prompts / partial responses
	// — gate on read like AgentLogs / the git-diff endpoints, and fail
	// closed on an empty/unmapped role.
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if !h.requireRunRead(w, r, workspaceID, runID) {
		return
	}

	// Existence + workspace scope check — masks cross-tenant lookups as
	// 404 the same way GetRun does.
	var exists int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM pipeline_runs WHERE id = ? AND workspace_id = ?`, runID, workspaceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		h.logger.Error("run logs: existence check", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load run")
		return
	}

	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, perr := parseSmallInt(v); perr == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}

	// Pipeline runs tag their journal entries with the run id in the
	// payload (payload.run_id) — NOT the trace_id column (trace_id carries
	// the OTel/mission trace). Agent-driven runs use trace_id instead. Match
	// either so the console works for both. `run_id` is the VIRTUAL generated
	// column (v120) over payload.run_id, indexed via idx_journal_ws_run, so
	// both OR arms are index-unionable instead of full-scanning the journal.
	// ORDER BY ts ASC → oldest-first. Entries follow the same source audience
	// as every other journal read.
	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	args := append([]any{workspaceID, runID, runID}, chataudience.DecisionJournalReadArgs(viewerID)...)
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT ts, severity, entry_type, summary, COALESCE(payload,'{}'), COALESCE(agent_id,''), actor_type
		FROM journal_entries
		WHERE workspace_id = ?
		  AND (trace_id = ? OR run_id = ?)
		  AND `+chataudience.DecisionJournalReadSQL+`
		ORDER BY ts ASC
		LIMIT ?`, append(args, limit)...)
	if err != nil {
		h.logger.Error("run logs: query", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load logs")
		return
	}
	defer rows.Close()

	out := make([]runLogEntry, 0, limit)
	for rows.Next() {
		var ts, severity, entryType, summary, payload, agentID, actorType string
		if err := rows.Scan(&ts, &severity, &entryType, &summary, &payload, &agentID, &actorType); err != nil {
			h.logger.Error("run logs: scan", "error", err, "run_id", runID)
			replyError(w, http.StatusInternalServerError, "load logs")
			return
		}
		if severity == "" {
			severity = "info"
		}
		out = append(out, runLogEntry{
			TS:      ts,
			Level:   severity,
			Message: journal.KeeperSummary(entryType, summary, payload, agentID, actorType),
			Type:    entryType,
		})
	}
	if err := rows.Err(); err != nil {
		// Don't present a half-streamed log as complete.
		h.logger.Error("run logs: rows", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "load logs")
		return
	}
	if !h.recordRunReads(w, r, workspaceID, []string{runID}) {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ListWorkspaceRuns GET /workspaces/{wsId}/pipeline-runs
//
// Workspace-scoped run feed for the /activity Runs sub-tab. Returns
// recent runs across every pipeline with enrichment (pipeline_name,
// issue_identifier when triggered_via=issue) so the UI can render
// the source-pill chip without a second fetch.
//
// Filters:
//
//	?status=running|completed|failed|...|active   (active = running+queued+paused+waiting)
//	?since=<RFC3339>                              created_at lower bound
//	?limit=50                                     hard cap 200
//
// Sorted by started_at DESC — newest first matches the user's mental
// model ("what just happened / is happening now"). Older runs paginate
// with ?since= rather than offset because cron-heavy workspaces churn
// fast enough that page numbers drift between requests.
func (h *PipelineHandler) ListWorkspaceRuns(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	q := r.URL.Query()

	limit := 50
	if v := q.Get("limit"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}

	args := []interface{}{workspaceID}
	where := []string{"r.workspace_id = ?"}
	switch q.Get("status") {
	case "active":
		// "active" is the dashboard shortcut for "still doing
		// something" — running + queued + paused + waiting.
		// 'waiting' is what SetWaiting writes when a run parks on a
		// human waitpoint approval (internal/pipeline/runs.go), and
		// the store's ListActive scan includes it; the workspace feed
		// must match or parked runs disappear from live surfaces.
		where = append(where, `r.status IN ('running', 'queued', 'paused', 'waiting')`)
	case "":
		// no filter
	default:
		where = append(where, "r.status = ?")
		args = append(args, q.Get("status"))
	}
	if since := q.Get("since"); since != "" {
		where = append(where, "r.created_at >= ?")
		args = append(args, since)
	}

	withheld := h.runsWithheld(r, strings.Join(where, " AND "), args, limit)
	where = append(where, chataudience.RoutineRunReadSQL("r.id", "r.workspace_id"))
	args = append(args, chataudience.RoutineRunReadArgs(runViewer(r))...)

	// LEFT JOIN pipelines for the human name + LEFT JOIN missions on
	// triggered_by_id (when triggered_via='issue') for the issue
	// identifier. Both joins are workspace-scoped so a stale ID can't
	// leak from another tenant. `p.deleted_at IS NULL` matches every
	// other pipelines query (v78) so a soft-deleted pipeline doesn't
	// resurface its name in run lists.
	//
	// step_outputs_json is deliberately NOT selected here (#1255 item 1).
	// It can carry many KB of agent transcript/tool-result JSON per row —
	// data only the expanded run-detail view renders — and this feed is
	// polled by the dashboard every few seconds. GetRun (the single-run
	// endpoint) still returns it in full; the frontend (RunStepTree,
	// runs-view.tsx) fetches that lazily on row expansion via useTrace
	// instead of reading it off the list response.
	query := `
		SELECT r.id, r.pipeline_id, r.pipeline_slug, p.name,
		       r.status, r.mode, r.started_at, r.ended_at,
		       r.current_step_id,
		       r.cost_usd, r.duration_ms,
		       r.triggered_via, r.triggered_by_id,
		       r.invoking_crew_id, r.invoking_agent_id, r.invoking_user_id,
		       r.error_message, r.failed_at_step,
		       m.identifier, r.outcome, r.chain_origin
		FROM pipeline_runs r
		LEFT JOIN pipelines p ON r.pipeline_id = p.id
		                     AND p.workspace_id = r.workspace_id
		                     AND p.deleted_at IS NULL
		LEFT JOIN missions m ON r.triggered_via = 'issue'
		                    AND m.identifier = r.triggered_by_id
		                    AND m.workspace_id = r.workspace_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY r.started_at DESC
		LIMIT ?`
	args = append(args, limit)

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		h.logger.Error("list pipeline runs", "error", err)
		replyError(w, http.StatusInternalServerError, "list runs")
		return
	}
	defer rows.Close()

	out := make([]map[string]interface{}, 0)
	for rows.Next() {
		var (
			id, pipelineID, pipelineSlug, status, mode, startedAt string
			pipelineName, currentStepID                           sql.NullString
			endedAt                                               sql.NullString
			costUSD                                               float64
			durationMs                                            int64
			triggeredVia, triggeredByID                           sql.NullString
			invokingCrewID, invokingAgentID, invokingUserID       sql.NullString
			errorMessage, failedAtStep                            sql.NullString
			issueIdentifier                                       sql.NullString
			outcome                                               sql.NullString
			chainOrigin                                           sql.NullString
		)
		if err := rows.Scan(
			&id, &pipelineID, &pipelineSlug, &pipelineName,
			&status, &mode, &startedAt, &endedAt,
			&currentStepID,
			&costUSD, &durationMs,
			&triggeredVia, &triggeredByID,
			&invokingCrewID, &invokingAgentID, &invokingUserID,
			&errorMessage, &failedAtStep,
			&issueIdentifier, &outcome, &chainOrigin,
		); err != nil {
			h.logger.Warn("scan pipeline run", "error", err)
			continue
		}
		out = append(out, map[string]interface{}{
			"id":            id,
			"pipeline_id":   pipelineID,
			"pipeline_slug": pipelineSlug,
			// The chain the run belongs to (#3002) — what lets the Activity
			// home narrow its runs to the rail's chains.
			"chain_origin":      chainOrigin.String,
			"pipeline_name":     pipelineName.String,
			"status":            status,
			"mode":              mode,
			"started_at":        startedAt,
			"ended_at":          endedAt.String,
			"current_step_id":   currentStepID.String,
			"cost_usd":          costUSD,
			"duration_ms":       durationMs,
			"triggered_via":     triggeredVia.String,
			"triggered_by_id":   triggeredByID.String,
			"invoking_crew_id":  invokingCrewID.String,
			"invoking_agent_id": invokingAgentID.String,
			"invoking_user_id":  invokingUserID.String,
			"error_message":     pipelineErrorScrubber.Scrub(setupfail.RunText(errorMessage.String)),
			"failed_at_step":    failedAtStep.String,
			"issue_identifier":  issueIdentifier.String,
			// outcome (§9.6, work package B6, #2349) — empty for a
			// non-terminal run or one that predates the column.
			"outcome": outcome.String,
		})
	}
	_ = rows.Close()
	ids := make([]string, len(out))
	for i, row := range out {
		ids[i] = row["id"].(string)
	}
	if !h.recordRunReads(w, r, workspaceID, ids) {
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, map[string]interface{}{
		"rows":  out,
		"count": len(out),
		// Some of these runs are not listed: the viewer may not read them.
		"withheld": withheld,
	})
}

// ListActiveRuns GET /workspaces/{wsId}/pipelines/runs/active
//
// Returns the current in-flight run set scoped to this workspace.
// Used by the inbox UI / dashboard to show "what is running right
// now" with cancel buttons. Single-instance scope: a multi-replica
// deployment would only see runs on the queried replica until we
// add a leader-elected shared registry.
//
// IN-FLIGHT INCLUDES WAITING. This used to read the in-process registry and
// nothing else, and a run that parks on an approval waitpoint RELEASES its
// registry entry and its concurrency slot by design (executor.go: "Return
// WAITING promptly so the caller — and the slot — is released"). So a run
// that was very much in flight, and that resumed and completed the moment
// somebody approved it, reported "No active runs."
//
// The two sources answer different halves and neither is redundant: the
// registry knows what is executing on THIS replica right now, including a
// cancel request that has not been persisted yet; the store knows every
// queued/running/waiting row, including the parked ones nothing is holding.
// RunStore.ListActive and the workspace feed's ?status=active already agree
// on that definition (queued/running/waiting) — this endpoint was the
// odd one out.
func (h *PipelineHandler) ListActiveRuns(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	resp := make([]map[string]any, 0, 8)
	seen := map[string]struct{}{}

	if h.runs != nil {
		for _, info := range h.runs.Active(workspaceID) {
			seen[info.RunID] = struct{}{}
			resp = append(resp, map[string]any{
				"run_id":        info.RunID,
				"workspace_id":  info.WorkspaceID,
				"pipeline_id":   info.PipelineID,
				"pipeline_slug": info.PipelineSlug,
				// The registry holds executing runs; a persisted status is
				// not part of its record, so this is the honest label for
				// what it knows. The store rows below carry their real one.
				"status":           string(pipeline.RunStatusRunning),
				"concurrency_key":  info.ConcurrencyKey,
				"started_at":       info.StartedAt.UTC().Format(time.RFC3339Nano),
				"cancel_requested": info.CancelRequested,
			})
		}
	}

	// Best-effort: a store read that fails must not empty a list the registry
	// already answered. The registry half is the one the cancel buttons need.
	if h.runStore != nil {
		rows, err := h.runStore.ListActive(r.Context(), workspaceID)
		if err != nil {
			h.logger.Warn("list active runs: store read failed", "error", err)
		} else {
			for _, rec := range rows {
				if _, dup := seen[rec.ID]; dup {
					continue
				}
				resp = append(resp, map[string]any{
					"run_id":           rec.ID,
					"workspace_id":     rec.WorkspaceID,
					"pipeline_id":      rec.PipelineID,
					"pipeline_slug":    rec.PipelineSlug,
					"status":           string(rec.Status),
					"concurrency_key":  rec.ConcurrencyKey,
					"started_at":       rec.StartedAt.UTC().Format(time.RFC3339Nano),
					"cancel_requested": false,
				})
			}
		}
	}
	// The key is filled in from the inputs, so it follows the readers of the run.
	// The rest of a row says only that the run is there.
	var read []string
	for _, row := range resp {
		if row["concurrency_key"] == "" {
			continue
		}
		readable, err := chataudience.CanReadRoutineRun(r.Context(), h.db, workspaceID, row["run_id"].(string), runViewer(r))
		if err != nil {
			h.logger.Warn("list active runs: run audience", "error", err)
		}
		if err != nil || !readable {
			row["concurrency_key"] = ""
			continue
		}
		read = append(read, row["run_id"].(string))
	}
	// The cancel buttons need this list, so without a record it goes out without keys.
	if err := chataudience.RecordRunReads(r.Context(), h.db, workspaceID, runViewer(r), read); err != nil {
		h.logger.Warn("list active runs: record reading runs", "error", err)
		for _, row := range resp {
			row["concurrency_key"] = ""
		}
	}
	writeJSON(w, http.StatusOK, resp)
}
