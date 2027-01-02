package api

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// maxExecBodyBytes caps the JSON request body on the pipeline exec
// surface (run / dry_run / test / approve). Run inputs and inline
// definitions can dwarf a UI-preference blob, so this sits well above
// user_preferences.go's 16 KB — but still bounds the decoder so a single
// oversized POST can't pin memory. MaxBytesReader trips past the cap and
// Decode surfaces the error as a 400.
const maxExecBodyBytes = 1 << 20 // 1 MiB

// runRequestBody is the shared shape for /run + /dry_run.
//
// TierOverride is the eval-suite knob that replaces every agent_run
// step's complexity for the duration of one run. Accepted values
// match pipeline.Complexity (trivial | fast | moderate | smart);
// any other value is silently ignored (treat as no override) so a
// future tier name added to the executor doesn't break old clients.
type runRequestBody struct {
	PinnedVersion          *int           `json:"pinned_version,omitempty"`
	ExpectedDefinitionHash string         `json:"expected_definition_hash,omitempty"`
	Inputs                 map[string]any `json:"inputs"`
	TierOverride           string         `json:"tier_override,omitempty"`
	// TriggeredVia + TriggeredByID let the caller (UI button, issue
	// detail panel, etc.) attribute the run for the dashboards. Server
	// validates against the closed enum so a malicious / typo'd value
	// can't show up in the runs list as a forged source. Defaults to
	// "manual" when empty.
	TriggeredVia  string `json:"triggered_via,omitempty"`
	TriggeredByID string `json:"triggered_by_id,omitempty"`
	// Tags label the run for filtering/grouping (trigger.dev parity);
	// Metadata is a JSON scratchpad stored on the run and exposed to
	// steps. Both optional.
	Tags     []string       `json:"tags,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
	// Deferred-dispatch options (trigger.dev delay/ttl/debounce/priority).
	// Any of DelaySeconds>0 or DebounceKey set parks the trigger in
	// pending_runs; the dispatcher fires it priority-first, expiring it
	// if TTLSeconds elapses first. Priority orders the dispatch queue.
	FireAt               string `json:"fire_at,omitempty"`
	DelaySeconds         int    `json:"delay_seconds,omitempty"`
	TTLSeconds           int    `json:"ttl_seconds,omitempty"`
	DebounceKey          string `json:"debounce_key,omitempty"`
	DebounceWindowSecond int    `json:"debounce_window_seconds,omitempty"`
	DebounceMaxSeconds   int    `json:"debounce_max_seconds,omitempty"`
	Priority             int    `json:"priority,omitempty"`
	// QueueIfBusy: an immediate start whose concurrency_key slot is full is
	// accepted into the deferred queue (202 SCHEDULED, queued) unless this
	// is false, which keeps the 429 refusal (#3025).
	QueueIfBusy *bool `json:"queue_if_busy,omitempty"`
	// IdempotencyKeyTTLSeconds bounds the dedupe window for the
	// Idempotency-Key header (0 = default 24h).
	IdempotencyKeyTTLSeconds int `json:"idempotency_key_ttl_seconds,omitempty"`
}

// Run invokes a saved pipeline by slug.
// POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run
//
// Body: { "inputs": { ... } }  (all fields optional; defaults applied
// per the pipeline's input spec)
//
// Returns: full RunResult with status, output, step_outputs,
// duration_ms, cost_usd. For a streaming run dashboard, subscribe to
// the workspace WebSocket channel and watch for pipeline.* journal
// entries — the run id in the response payload joins them.
func (h *PipelineHandler) Run(w http.ResponseWriter, r *http.Request) {
	if h.serveRestrictedWorkflow(w, r) {
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	// Running a routine spawns execution (control-plane) — MANAGER+, or a
	// member an admin has explicitly granted routine.run. Layered gate, the
	// same shape CreateSchedule uses: the role check runs first and passes
	// every caller who used to pass, so nothing about the MANAGER+ path
	// changes; only when it denies does the capability get a say.
	//
	// What routine.run does NOT do is skip anything below it. The
	// governance status gate, the integrations / resources / credentials
	// preconditions and the routine's own spend caps all run afterwards
	// and refuse a capability-admitted caller exactly as they refuse an
	// ADMIN. The capability decides who may ask; the gates decide what
	// the platform agrees to. A `proposed` routine is 409 for both.
	role := RoleFromContext(r.Context())
	callerID := ""
	if caller := UserFromContext(r.Context()); caller != nil {
		callerID = caller.ID
	}
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerID, role,
		CapabilityRoutineRun, "routine.run", "routine:"+slug,
		"create") {
		return
	}
	if h.runner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "pipeline runner not wired",
			"hint":  "the orchestrator hasn't booted yet, or this build was assembled without the runner adapter",
		})
		return
	}

	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline run: load", "error", err, "slug", slug)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}

	// Governance status gate (alongside the W0 integration gate below):
	// refuse to run a routine that isn't 'active'. proposed → awaiting
	// approval, disabled → admin airbag. dry_run still previews freely.
	if h.gateRoutineStatus(w, p) {
		return
	}

	var body runRequestBody
	if r.Body != nil {
		// Chunked requests have unknown length. An absent/empty body still
		// means the legacy default inputs; malformed JSON remains an error.
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body)
		if err != nil && !(errors.Is(err, io.EOF) && r.ContentLength <= 0) {
			replyError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}

	if body.ExpectedDefinitionHash != "" {
		decoded, decodeErr := hex.DecodeString(body.ExpectedDefinitionHash)
		if decodeErr != nil || len(decoded) != 32 {
			replyError(w, http.StatusBadRequest, "expected_definition_hash must be a SHA-256 hex digest")
			return
		}
		if body.DelaySeconds > 0 || body.DebounceKey != "" || body.FireAt != "" {
			replyError(w, http.StatusBadRequest, "expected_definition_hash is supported only for immediate starts")
			return
		}
	}

	// A receipt is still subject to current authority and routine status.
	// An accepted start keeps its original pin even if HEAD has changed.
	var opts deferredOptions
	if key := r.Header.Get("Idempotency-Key"); h.db != nil && (body.FireAt != "" || body.DelaySeconds > 0 && body.DebounceKey == "") && key != "" {
		if !validDeferral(w, body) {
			return
		}
		opts.id = scheduledStartID(workspaceID, p.ID, callerID, key)
		unlock := h.queuedKeys.lock(opts.id)
		defer unlock()
		if h.replayScheduledStart(w, r, workspaceID, p.ID, opts.id, body) {
			return
		}
	}

	// Historical manual starts still pass current governance and the selected
	// recipe's integration/resource/credential preflight. Never gate HEAD and
	// then execute a different archived definition.
	if body.PinnedVersion != nil || body.ExpectedDefinitionHash != "" {
		if body.PinnedVersion == nil {
			// Resolve HEAD and its hash in one DB read, then pin the immutable
			// version. A later publish cannot change what this request executes.
			var head int
			var headHash string
			headErr := h.db.QueryRowContext(r.Context(), `SELECT head_version, definition_hash FROM pipelines WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, p.ID, workspaceID).Scan(&head, &headHash)
			if headErr != nil {
				replyError(w, http.StatusInternalServerError, "load current recipe version")
				return
			}
			if !strings.EqualFold(headHash, body.ExpectedDefinitionHash) {
				if h.existingIdempotentRun(w, r, workspaceID, p.ID, body) {
					return
				}
				replyError(w, http.StatusConflict, "recipe changed since preview; reload before running")
				return
			}
			body.PinnedVersion = &head
		}
		if *body.PinnedVersion <= 0 {
			replyError(w, http.StatusBadRequest, "pinned_version must be positive")
			return
		}
		if body.DelaySeconds > 0 || body.DebounceKey != "" {
			replyError(w, http.StatusBadRequest, "pinned_version is supported for immediate or one-time starts; delay and debounce retain their existing version policy")
			return
		}
		v, verr := h.store.GetVersion(r.Context(), p.ID, *body.PinnedVersion)
		if errors.Is(verr, pipeline.ErrNotFound) {
			if body.ExpectedDefinitionHash != "" {
				if h.existingIdempotentRun(w, r, workspaceID, p.ID, body) {
					return
				}
			}
			replyError(w, http.StatusNotFound, "recipe version not found")
			return
		}
		if verr != nil {
			replyError(w, http.StatusInternalServerError, "load recipe version")
			return
		}
		if err := h.store.CheckVersionApproved(r.Context(), workspaceID, p.ID, *body.PinnedVersion); err != nil {
			if !writeVersionNotApproved(w, err) {
				h.logger.Error("pipeline run: check version approval", "error", err, "slug", slug)
				replyError(w, http.StatusInternalServerError, "check recipe version")
			}
			return
		}
		if body.ExpectedDefinitionHash != "" && !strings.EqualFold(v.DefinitionHash, body.ExpectedDefinitionHash) {
			if h.existingIdempotentRun(w, r, workspaceID, p.ID, body) {
				return
			}
			replyError(w, http.StatusConflict, "recipe changed since preview; reload before running")
			return
		}
		p.DefinitionJSON = v.DefinitionJSON
	}

	// invoking_crew_id / invoking_agent_id are NOT read from this
	// request. This route is JWT/CLI-token authenticated, so the only
	// identity the server has verified is the human (or their CLI
	// token) in the context below — there is no verified crew or agent
	// to attribute the run to, and the run is recorded as user-driven.
	//
	// It used to read X-Crewship-Invoking-Crew / -Agent here "for the
	// sidecar to inject". No legitimate caller ever could: RequireAuth
	// rejects the sidecar's X-Internal-Token, and the sidecar's own IPC
	// proxy never forwarded the headers anyway. What the header read did
	// do was let any workspace member stamp a run with an arbitrary
	// crew/agent id, which then showed as the "From" crew on the
	// approval card and — because routineTrust prefers the invoking
	// crew's autonomy dial — could route a strict author crew's gate
	// through a standing trust grant. Agent-invoked runs carry their
	// identity in the body of InternalRun, where it is checked against
	// the token's cryptographic crew binding and the agents table
	// (assertInvokingIdentity).
	invokingCrew := ""
	invokingAgent := ""

	// invoking_user_id is the authenticated caller — the person who
	// triggered this run. notify steps targeting `to: trigger` deliver
	// their inbox update to this user; empty (service/token calls) makes
	// `to: trigger` fall back to a workspace-wide notice.
	invokingUser := ""
	if u := UserFromContext(r.Context()); u != nil {
		invokingUser = u.ID
	}

	// Idempotency-Key header dedupes webhook redeliveries: a second
	// request with the same key (within 24h) returns the original
	// run id with status=DEDUPED instead of executing twice. Falls
	// through silently if the executor's idempotency store isn't
	// wired (tests, dev without DB).
	idempotencyKey := r.Header.Get("Idempotency-Key")

	tierOverride := pipeline.Complexity(body.TierOverride)
	switch tierOverride {
	case "", pipeline.ComplexityTrivial, pipeline.ComplexityFast, pipeline.ComplexityModerate, pipeline.ComplexitySmart:
		// accepted (empty = no override)
	default:
		// Unknown tier: drop the override silently. A future tier
		// name added server-side will then ignore old clients
		// gracefully rather than 400-ing them.
		tierOverride = ""
	}

	// Validate triggered_via against the closed enum so the runs list
	// dashboard can trust the value without sanitizing again. Anything
	// outside the enum falls back to "manual" — same forgive-and-carry-on
	// semantics as TierOverride above.
	triggeredVia := acceptedTriggerSource(body.TriggeredVia)

	// Integration gate (run-time enforcement of integrations_required).
	// Block the run before any dispatch when the routine declares
	// integrations its author crew hasn't connected. We parse the stored,
	// already-validated definition; a parse failure here is non-fatal — we
	// skip the gate and let the executor below surface the malformed
	// definition. Deferred runs are gated here at ENQUEUE time (the
	// dispatcher path doesn't re-check), which fails fast on a forgotten
	// integration rather than after the delay elapses.
	if dsl, perr := pipeline.Parse([]byte(p.DefinitionJSON)); perr == nil {
		if err := pipeline.ValidateFormInputs(dsl, body.Inputs); err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		if h.gateMissingIntegrations(w, r, workspaceID, p.AuthorCrewID, "", dsl.NormalizedIntegrationsRequired()) {
			return
		}
		// Resource precondition gate (run-time enforcement of the declared
		// resources block): block when the routine requires a datastore/tool
		// the author crew's container doesn't have. Same fail-open / no-op
		// contract as the integration gate above, evaluated here at ENQUEUE
		// time so deferred runs fail fast rather than after the delay.
		ds, tools := declaredResources(dsl)
		if h.gateMissingResources(w, r, workspaceID, p.AuthorCrewID, "", ds, tools) {
			return
		}
		// Credential gate (run-time enforcement of credentials_required):
		// block when the routine declares a {{ secrets.* }} credential type
		// the author crew's vault doesn't hold, so a live run fails fast with
		// a clear 422 instead of an opaque auth error deep in a runner.
		if h.gateMissingCredentials(w, r, workspaceID, p.AuthorCrewID, "", dsl) {
			return
		}
	}

	// Deferred dispatch: a delay or a debounce key parks the trigger in
	// pending_runs instead of executing now. The in-process dispatcher
	// fires it priority-first once fire_at arrives (and expires it if
	// ttl elapses first). Immediate runs (no delay/debounce) fall through
	// to the synchronous path below unchanged.
	if h.db != nil && (body.DelaySeconds > 0 || body.DebounceKey != "" || body.FireAt != "") {
		h.enqueueDeferredRun(w, r, workspaceID, invokingUser, p, body, opts)
		return
	}
	// Requests with one Idempotency-Key pass the lookup → run → queue
	// sequence one at a time, until the run has started (and holds the
	// executor's key reservation) or its refusal has been queued.
	releaseKey := func() {}
	if keyID := queuedStartID(workspaceID, p.ID, idempotencyKey); keyID != "" && h.db != nil {
		releaseKey = h.queuedKeys.lock(keyID)
	}
	defer releaseKey()
	// A retry of a start that was queued for capacity answers with what
	// became of that start, even once the slot has freed: running it now as
	// well would execute the same request twice.
	if h.replyQueuedStart(w, r, workspaceID, p.ID, queuedStartID(workspaceID, p.ID, idempotencyKey), body) {
		return
	}

	exec := h.newExecutor()
	input := pipeline.RunInput{
		ChatOriginID:          runauthority.OriginIDFromContext(r.Context()),
		PinnedVersion:         body.PinnedVersion,
		UseReviewedDefinition: body.ExpectedDefinitionHash != "",
		PipelineID:            p.ID,
		WorkspaceID:           workspaceID,
		InvokingCrewID:        invokingCrew,
		InvokingAgentID:       invokingAgent,
		InvokingUserID:        invokingUser,
		InvocationAuthority:   pipeline.HumanInvocationAuthority(invokingUser, pipeline.RoutineRunAuthority),
		Inputs:                body.Inputs,
		Mode:                  pipeline.ModeRun,
		IdempotencyKey:        idempotencyKey,
		TierOverride:          tierOverride,
		TriggeredVia:          triggeredVia,
		TriggeredByID:         body.TriggeredByID,
		Tags:                  body.Tags,
		MetadataJSON:          marshalMetadata(body.Metadata),
		IdempotencyKeyTTL:     time.Duration(body.IdempotencyKeyTTLSeconds) * time.Second,
		OnStarted:             func(string) { releaseKey() },
	}
	if dispatch, ok := r.Context().Value(issueRoutineDispatchKey{}).(issueRoutineDispatch); ok {
		input.RunIDOverride = dispatch.RunID
		finish := beginBackgroundWork()
		go func() {
			defer finish()
			parent := h.lifecycleCtx
			if parent == nil {
				parent = context.Background()
			}
			runCtx, cancel := context.WithCancel(parent)
			defer cancel()
			done := make(chan struct{})
			defer close(done)
			if !dispatch.Active(runCtx) {
				return
			}
			monitorFinish := beginBackgroundWork()
			go func() {
				defer monitorFinish()
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case <-runCtx.Done():
						return
					case <-ticker.C:
						if !dispatch.Active(runCtx) {
							cancel()
							return
						}
					}
				}
			}()
			_, runErr := exec.Run(runCtx, input)
			if runErr != nil {
				dispatch.Failed(runErr)
			}
		}()
		writeJSON(w, http.StatusAccepted, map[string]string{"run_id": dispatch.RunID, "status": "IN_PROGRESS"})
		return
	}
	var res *pipeline.RunResult
	if strings.Contains(r.Header.Get("Prefer"), "respond-async") {
		type finishedRun struct {
			result *pipeline.RunResult
			err    error
		}
		started := make(chan string, 1)
		finished := make(chan finishedRun, 1)
		input.OnStarted = func(id string) {
			releaseKey()
			select {
			case started <- id:
			default:
			}
		}
		finish := beginBackgroundWork()
		parent := h.lifecycleCtx
		if parent == nil {
			parent = context.Background()
		}
		go func() {
			defer finish()
			defer func() {
				if recovered := recover(); recovered != nil {
					finished <- finishedRun{err: fmt.Errorf("routine panicked: %v", recovered)}
				}
			}()
			result, runErr := exec.Run(parent, input)
			finished <- finishedRun{result, runErr}
		}()
		select {
		case id := <-started:
			w.Header().Set("Preference-Applied", "respond-async")
			writeJSON(w, http.StatusAccepted, map[string]string{"run_id": id, "status": "IN_PROGRESS"})
			return
		case done := <-finished:
			res, err = done.result, done.err
		}
	} else {
		var receipt *pipeline.RunResult
		res, receipt, err = h.runSynchronously(r, exec, input)
		if receipt != nil {
			writeCostAwareJSON(w, r, http.StatusOK, receipt)
			return
		}
	}
	if err != nil {
		// Concurrency rejection is a normal 429, not an internal
		// error. Map before the catch-all.
		if errors.Is(err, pipeline.ErrConcurrencyLimitReached) {
			// Waiting is the default (#3025): the start joins the deferred
			// queue and its dispatcher retries until the TTL. The executor
			// released the idempotency reservation, so the key now belongs
			// to the queued start.
			if h.db != nil && (body.QueueIfBusy == nil || *body.QueueIfBusy) {
				h.enqueueDeferredRun(w, r, workspaceID, invokingUser, p, body, deferredOptions{
					queuedForCapacity: true,
					id:                queuedStartID(workspaceID, p.ID, idempotencyKey),
					triggeredVia:      triggeredVia,
					triggeredByID:     body.TriggeredByID,
				})
				return
			}
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error":  "concurrency limit reached for this pipeline",
				"reason": "another run with the same concurrency_key is already in flight",
			})
			return
		}
		if writeForeignAuthorCrew(w, err) {
			return
		}
		h.logger.Error("pipeline run: exec", "error", err, "slug", slug)
		replyError(w, http.StatusInternalServerError, "Failed to start pipeline run")
		return
	}
	if res != nil && res.Deduped {
		if !h.manualReceiptAllowed(w, r, workspaceID, p.ID, res.RunID, body, false) {
			return
		}
		w.Header().Set("Idempotency-Replayed", "true")
	}
	writeCostAwareJSON(w, r, http.StatusOK, res)
}

// A retry after an uncertain response must recover the original run even if
// HEAD changed since the first request. The key has the same workspace and
// pipeline scope and TTL as the executor's idempotency reservation.
func (h *PipelineHandler) existingIdempotentRun(w http.ResponseWriter, r *http.Request, workspaceID, pipelineID string, body runRequestBody) bool {
	key := r.Header.Get("Idempotency-Key")
	if key == "" || h.db == nil {
		return false
	}
	var id string
	err := h.db.QueryRowContext(r.Context(), `SELECT run_id FROM pipeline_run_idempotency
 WHERE workspace_id=? AND pipeline_id=? AND idempotency_key=? AND expires_at>?`,
		workspaceID, pipelineID, key, time.Now().UTC().Format(time.RFC3339Nano)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		replyInternalError(w, h.logger, "lookup idempotent routine run", err)
		return true
	}
	if h.manualReceiptAllowed(w, r, workspaceID, pipelineID, id, body, false) {
		w.Header().Set("Idempotency-Replayed", "true")
		writeJSON(w, http.StatusOK, map[string]any{"run_id": id, "status": "DEDUPED", "deduped": true})
	}
	return true
}

// Reservations identify work, not the person who requested it. Check the
// exact durable row before returning its ID, including on an insert race.
func (h *PipelineHandler) manualReceiptAllowed(w http.ResponseWriter, r *http.Request, ws, pipelineID, id string, body runRequestBody, pending bool) bool {
	query := `SELECT COALESCE(invoking_user_id,''),COALESCE(triggered_via,''),COALESCE(triggered_by_id,''),COALESCE(invoking_agent_id,'')
 FROM pipeline_runs WHERE workspace_id=? AND pipeline_id=? AND id=?`
	if pending {
		query = `SELECT COALESCE(invoking_user_id,''),COALESCE(triggered_via,''),COALESCE(triggered_by_id,''),''
 FROM pending_runs WHERE workspace_id=? AND pipeline_id=? AND id=?`
	}
	var owner, via, source, agent string
	err := h.db.QueryRowContext(r.Context(), query, ws, pipelineID, id).Scan(&owner, &via, &source, &agent)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "check routine receipt", err)
		return false
	}
	caller := UserFromContext(r.Context())
	if err != nil || caller == nil || caller.ID == "" || owner == "" || via == "" {
		replyError(w, http.StatusConflict, "Start unconfirmed. Please check the run history, then retry with the same key.")
		return false
	}
	origin := pipeline.TriggeredVia(via)
	if owner != caller.ID || agent != "" || (origin != pipeline.TriggeredViaManual && origin != pipeline.TriggeredViaIssue) || origin != acceptedTriggerSource(body.TriggeredVia) || source != body.TriggeredByID {
		replyError(w, http.StatusConflict, "This key is already in use, choose another key.")
		return false
	}
	return true
}

// internalRunRequest is the sidecar→main body for an agent-invoked routine
// run. Workspace + invoker identity are injected by the sidecar from its IPC
// config (never the model), mirroring the save flow's trust boundary.
type internalRunRequest struct {
	SourceRunID     string         `json:"source_run_id"`
	WorkspaceID     string         `json:"workspace_id"`
	Slug            string         `json:"slug"`
	Inputs          map[string]any `json:"inputs"`
	InvokingCrewID  string         `json:"invoking_crew_id"`
	InvokingAgentID string         `json:"invoking_agent_id"`
	// RunID asks for the state of a run the same source run started before.
	RunID *string `json:"run_id"`
	// AgainAfter starts the same routine with the same inputs once more, after
	// the named run. Without it the same request always means the same run.
	AgainAfter *string `json:"again_after"`
}

// InternalRun invokes a saved routine by slug on behalf of an in-container
// agent (the run_routine MCP tool). It is the internal-token counterpart of
// the public Run handler: the public route is JWT-authed and rejects the
// sidecar's internal token, so agents need this internal surface to RUN a
// routine the same way InternalSave lets them author one.
//
// Trust: workspace_id + invoking_{crew,agent}_id come from the sidecar IPC
// config; assertInternalTokenWorkspace pins the body workspace to the token's
// binding so a captured token can't drive a foreign tenant's routine. The run
// mirrors the public Run gates (status, integrations, resources) but executes
// synchronously (no deferred dispatch) and attributes the run as call_pipeline.
//
// POST /api/v1/internal/pipelines/run
func (h *PipelineHandler) InternalRun(w http.ResponseWriter, r *http.Request) {
	if h.runner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "pipeline runner not wired"})
		return
	}
	arrived := time.Now()
	var body internalRunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.WorkspaceID == "" || body.Slug == "" {
		replyError(w, http.StatusBadRequest, "workspace_id and slug required")
		return
	}
	if (body.RunID != nil && *body.RunID == "") || (body.AgainAfter != nil && *body.AgainAfter == "") {
		replyError(w, http.StatusBadRequest, "run_id and again_after must name a run; leave them out to start the routine")
		return
	}
	if body.RunID != nil && body.AgainAfter != nil {
		replyError(w, http.StatusBadRequest, "use run_id to ask about a run or again_after to start another, not both")
		return
	}
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	// #1186: invoking_crew_id rides in the body independent of workspace_id —
	// a crew-bound token could otherwise attribute a run (and any waitpoint
	// approval card it raises, which shows this as the "From" crew) to a
	// SIBLING crew in the same workspace. Same guard InternalSave already
	// applies to author_crew_id below. For a crew-bound (crwv1) token this
	// also FILLS IN an omitted invoking_crew_id with the token's own crew
	// (#1222), so the run is never left unattributed.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &body.InvokingCrewID) {
		return
	}
	// The crew-bound check above proves the CREW; nothing so far has
	// looked at invoking_agent_id, and a master/workspace-bound caller has
	// not proven the crew lives in body.WorkspaceID either. Both become
	// the run's persisted provenance — the "From" line on approval cards
	// and, via routineTrust, the autonomy posture consulted before a
	// standing trust grant fires — so both must resolve to real rows
	// inside the workspace the run belongs to, with the agent a member of
	// the invoking crew.
	if !assertInvokingIdentity(w, r, h.db, h.logger, body.WorkspaceID, &body.InvokingCrewID, body.InvokingAgentID) {
		return
	}

	// Missing proof retains the legacy invocation path. An explicitly supplied
	// credential must bind this exact workspace, agent and active source run.
	verifiedInvocation := false
	if proof := r.Header.Get("X-Crewship-Run-Token"); proof != "" {
		key := internaltoken.DeriveAgentRunKey(h.runTokenSecret, body.WorkspaceID, body.InvokingCrewID)
		ws, agent, run, valid := internaltoken.ValidateAgentRunToken(key, proof)
		if h.runTokenSecret == "" || !valid || ws != body.WorkspaceID || agent != body.InvokingAgentID || run != body.SourceRunID {
			writeChatIssueError(w, runauthority.ErrIdentityMismatch)
			return
		}
		verifiedInvocation = true
	}
	agentRun, reserved := verifiedInvocation && h.runStore != nil, ""
	if !agentRun && (body.RunID != nil || body.AgainAfter != nil) {
		replyError(w, http.StatusForbidden, "run_id and again_after need the token of the current run")
		return
	}
	request := agentRunRequest{workspace: body.WorkspaceID, agent: body.InvokingAgentID, sourceRun: body.SourceRunID, slug: body.Slug, deadline: h.agentRunDeadline(arrived)}
	if agentRun {
		if _, err := runauthority.Resolve(r.Context(), h.db, body.SourceRunID, body.InvokingAgentID, body.WorkspaceID); err != nil {
			writeChatIssueError(w, err)
			return
		}
	}
	if body.RunID != nil {
		key, err := newAgentRunKey(h.runTokenSecret, request.workspace, request.agent, request.sourceRun, "", nil, "")
		var res *pipeline.RunResult
		if err == nil {
			res, err = h.awaitAgentRun(r.Context(), request, *body.RunID, key.source)
		}
		if err != nil {
			if !writeAgentRunError(w, err) {
				h.logger.Error("internal pipeline run: state", "error", err, "run_id", *body.RunID)
				replyError(w, http.StatusInternalServerError, "read routine run")
			}
			return
		}
		writeAgentRun(w, res, false)
		return
	}
	p, err := h.store.GetBySlug(r.Context(), body.WorkspaceID, body.Slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "routine not found")
		return
	}
	if err != nil {
		h.logger.Error("internal pipeline run: load", "error", err, "slug", body.Slug)
		replyError(w, http.StatusInternalServerError, "load routine")
		return
	}
	if agentRun {
		if body.AgainAfter != nil {
			request.after = *body.AgainAfter
		}
		request.pipelineID = p.ID
		if request.key, err = newAgentRunKey(h.runTokenSecret, request.workspace, request.agent, request.sourceRun, p.ID, body.Inputs, request.after); err != nil {
			replyError(w, http.StatusBadRequest, "invalid inputs")
			return
		}
		// A repeated request gets its run before anything that only a new start
		// needs: the named predecessor, and gates that may have closed since.
		if id, old, err := h.boundAgentRun(r.Context(), request); err != nil {
			h.logger.Error("internal pipeline run: bound run", "error", err, "slug", body.Slug)
			replyError(w, http.StatusInternalServerError, "read routine run")
			return
		} else if id != "" {
			res, err := h.repeatedAgentRun(r.Context(), request, id)
			if err == nil {
				writeAgentRun(w, res, true)
				return
			}
			if errors.Is(err, errAgentRunUnknown) && old {
				writeAgentRunError(w, errAgentRunGone)
				return
			}
			reserved = id
			if !errors.Is(err, errAgentRunUnknown) {
				h.logger.Error("internal pipeline run: repeated", "error", err, "run_id", id)
				replyError(w, http.StatusInternalServerError, "read routine run")
				return
			}
		} else if request.after != "" {
			if _, err := h.ownAgentRun(r.Context(), request, request.after, request.key.series); errors.Is(err, errAgentRunUnknown) {
				replyError(w, http.StatusBadRequest, "again_after must name a run of this routine with the same inputs that your current run started; nothing was started")
				return
			} else if err != nil {
				h.logger.Error("internal pipeline run: previous run", "error", err, "run_id", request.after)
				replyError(w, http.StatusInternalServerError, "read routine run")
				return
			}
		}
	}
	// Governance status gate — proposed/disabled routines are not runnable.
	if h.gateRoutineStatus(w, p) {
		return
	}
	// Integration + resource preconditions (same fail-open contract as Run).
	if dsl, perr := pipeline.Parse([]byte(p.DefinitionJSON)); perr == nil {
		if err := pipeline.ValidateFormInputs(dsl, body.Inputs); err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		if h.gateMissingIntegrations(w, r, body.WorkspaceID, p.AuthorCrewID, "", dsl.NormalizedIntegrationsRequired()) {
			return
		}
		ds, tools := declaredResources(dsl)
		if h.gateMissingResources(w, r, body.WorkspaceID, p.AuthorCrewID, "", ds, tools) {
			return
		}
		// Credential gate — run-time enforcement of credentials_required.
		if h.gateMissingCredentials(w, r, body.WorkspaceID, p.AuthorCrewID, "", dsl) {
			return
		}
	}

	originID, invocationSource, callingRun := "", "", ""
	if body.SourceRunID != "" {
		tx, e := h.db.BeginTx(r.Context(), nil)
		if e != nil {
			writeChatIssueError(w, e)
			return
		}
		origin, e := runauthority.CaptureOrigin(r.Context(), tx, body.SourceRunID, body.InvokingAgentID, body.WorkspaceID)
		if e != nil {
			_ = tx.Rollback()
			writeChatIssueError(w, e)
			return
		}
		if verifiedInvocation {
			invocationSource, e = pipelineInvocationSource(r.Context(), tx, body.SourceRunID, body.InvokingAgentID, body.WorkspaceID)
			if e != nil {
				_ = tx.Rollback()
				writeChatIssueError(w, e)
				return
			}
		}
		if callingRun, e = routineRunOfAgentRun(r.Context(), tx, body.SourceRunID, body.InvokingAgentID, body.WorkspaceID); e != nil {
			_ = tx.Rollback()
			writeChatIssueError(w, e)
			return
		}
		if e = tx.Commit(); e != nil {
			writeChatIssueError(w, e)
			return
		}
		originID = origin.ID
	}
	exec := h.newExecutor()
	input := pipeline.RunInput{
		PipelineID:            p.ID,
		ChatOriginID:          originID,
		InvocationSourceRunID: invocationSource,
		WorkspaceID:           body.WorkspaceID,
		InvokingCrewID:        body.InvokingCrewID,
		InvokingAgentID:       body.InvokingAgentID,
		Inputs:                body.Inputs,
		Mode:                  pipeline.ModeRun,
		TriggeredVia:          pipeline.TriggeredViaCallPipeline,
		TriggeredByID:         callingRun,
	}
	var res, receipt *pipeline.RunResult
	repeated := false
	if agentRun {
		res, repeated, err = h.startAgentRun(r, exec, request, reserved, input)
	} else {
		res, receipt, err = h.runSynchronously(r, exec, input)
	}
	if err != nil {
		if writeAgentRunError(w, err) {
			return
		}
		if writeForeignAuthorCrew(w, err) || writeRoutineOriginError(w, err) {
			return
		}
		if errors.Is(err, pipeline.ErrConcurrencyLimitReached) {
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error":  "concurrency limit reached for this routine",
				"reason": "another run with the same concurrency_key is already in flight",
			})
			return
		}
		h.logger.Error("internal pipeline run: exec", "error", err, "slug", body.Slug)
		replyError(w, http.StatusInternalServerError, "Failed to start routine run")
		return
	}
	if receipt != nil {
		// Waiting for a person; the run continues without this request.
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	if agentRun {
		writeAgentRun(w, res, repeated)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// DryRun returns the structured WouldExecute report for a saved
// pipeline against the supplied inputs. No agent invocations,
// no journal entries beyond a single audit row.
// POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/dry_run
func (h *PipelineHandler) DryRun(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline dry_run: load", "error", err)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	var body runRequestBody
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
			replyError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	// Enrich the preview with the declared MANIFEST — the routine's full
	// blast radius (integrations, egress, credentials, agents, routines,
	// datastores, tools, has_http/has_code) so the UI can show "would use:
	// ansible, Postgres, discord.com, agent jordan" alongside the
	// would_execute step plan. Best-effort: a definition that no longer
	// parses leaves manifest null (and we still return a report below — a
	// dry_run is an honest STATIC plan, not a success proof).
	var manifest *pipeline.Manifest
	dsl, perr := pipeline.Parse([]byte(p.DefinitionJSON))
	if perr == nil {
		manifest = dsl.ExtractManifest()
	}

	// Embed RunResult's fields at the top level (existing clients see no
	// shape change) and attach manifest as a sibling field.
	type dryRunResponse struct {
		*pipeline.RunResult
		Manifest *pipeline.Manifest `json:"manifest"`
	}

	// A corrupt stored definition (manual DB edit / failed migration — Save
	// validates, so this is an edge case) can't be planned by the executor.
	// Return a best-effort empty report with manifest null rather than a 500
	// so the UI can still render "this routine's definition no longer parses".
	if perr != nil {
		h.logger.Warn("pipeline dry_run: stored definition unparseable", "slug", slug, "error", perr)
		writeCostAwareJSON(w, r, http.StatusOK, dryRunResponse{
			RunResult: &pipeline.RunResult{
				PipelineID:   p.ID,
				PipelineSlug: p.Slug,
				Status:       "FAILED",
				StepOutputs:  map[string]string{},
				ErrorMessage: "stored definition no longer parses: " + perr.Error(),
			},
			Manifest: nil,
		})
		return
	}

	exec := h.newExecutor()
	res, err := exec.Run(r.Context(), pipeline.RunInput{
		PipelineID:  p.ID,
		WorkspaceID: workspaceID,
		Inputs:      body.Inputs,
		Mode:        pipeline.ModeDryRun,
	})
	if err != nil {
		h.logger.Error("pipeline dry_run: exec", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to dry-run pipeline")
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, dryRunResponse{RunResult: res, Manifest: manifest})
}

// TestRun is the PUBLIC, JWT-authed draft-validation gate behind the UI's
// "Test run" button (simple + advanced authoring). It mirrors InternalTestRun's
// dry-run validation — parse + Validate + integration/resource gates + a
// ModeDryRun pass (no agent invocation; you cannot run an agent "dry") — but is
// reachable by a browser/CLI with a workspace JWT rather than the sidecar's
// internal token, and on success it MINTS an HMAC save_token bound to
// (workspace, definition_hash, user). That token is the proof Save verifies:
// without a minting endpoint the save test-gate degrades to self-asserted body
// fields (last_test_run_passed), which any client can forge — so this endpoint
// is what keeps the gate honest for the user authoring flow.
//
// POST /api/v1/workspaces/{workspaceId}/pipelines/test_run
func (h *PipelineHandler) TestRun(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if h.runner == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline runner not wired")
		return
	}
	var body struct {
		Definition   json.RawMessage `json:"definition"`
		AuthorCrewID string          `json:"author_crew_id"`
		SampleInputs map[string]any  `json:"sample_inputs"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body.Definition) == 0 {
		replyError(w, http.StatusBadRequest, "definition required")
		return
	}
	dsl, err := pipeline.Parse(body.Definition)
	if err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Accept any agent slug here (nil sets) — slugs are validated strictly at
	// save. The authoring loop stays fast: a typo gets a quick error rather
	// than a strict cross-crew membership check on every keystroke.
	if err := pipeline.Validate(dsl, nil, nil); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Bind the client-supplied crew to the caller's JWT workspace before the
	// gates resolve its integrations/resources. TestRun is JWT-authed, so
	// assertBoundCrewWorkspaceDB (which keys off the internal token) is a no-op
	// here — without this explicit check a caller could pass another tenant's
	// author_crew_id and enumerate that crew's capabilities via the gate
	// responses. Fail closed: a missing or foreign crew gets the same 403 so it
	// is not an existence oracle. Empty crew stays a no-op (the draft flow).
	if body.AuthorCrewID != "" {
		var boundID string
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT id FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
			body.AuthorCrewID, workspaceID).Scan(&boundID); err != nil {
			replyError(w, http.StatusForbidden, "crew does not belong to this workspace")
			return
		}
	}
	// Same preconditions a real run would hit (best-effort — author_crew_id is
	// optional in the UI draft flow; an empty crew makes both gates no-op).
	if h.gateMissingIntegrations(w, r, workspaceID, body.AuthorCrewID, "", dsl.NormalizedIntegrationsRequired()) {
		return
	}
	ds, tools := declaredResources(dsl)
	if h.gateMissingResources(w, r, workspaceID, body.AuthorCrewID, "", ds, tools) {
		return
	}
	// Credential gate — run-time enforcement of credentials_required.
	if h.gateMissingCredentials(w, r, workspaceID, body.AuthorCrewID, "", dsl) {
		return
	}

	res, err := h.newExecutor().RunDefinition(r.Context(), dsl, pipeline.RunInput{
		WorkspaceID:  workspaceID,
		AuthorCrewID: body.AuthorCrewID,
		Inputs:       body.SampleInputs,
		Mode:         pipeline.ModeDryRun,
	})
	if err != nil {
		h.logger.Error("pipeline test_run: exec", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to test-run routine")
		return
	}

	// Mint the save_token only when the dry-run actually passed AND a signing
	// secret is wired. DRY_RUN_OK is the dry-run's pass status (see executor);
	// COMPLETED is tolerated for forward-compat. The token proves THIS user
	// validated THIS definition_hash, so Save can clear the test-gate without
	// trusting any body-supplied "it passed" claim.
	var saveToken string
	if res != nil && (res.Status == "DRY_RUN_OK" || res.Status == "COMPLETED") && len(h.saveTokenSecret) > 0 {
		userID := ""
		if user := UserFromContext(r.Context()); user != nil {
			userID = user.ID
		}
		defHash := definitionHashHex(body.Definition)
		saveToken = signSaveToken(h.saveTokenSecret, workspaceID, defHash, userID, time.Now())
	}
	// Keep the outcome against the tested definition, so the draft and the
	// versions holding it can say "Test run passed" truthfully (ODCH-RT-13).
	if res != nil {
		testedBy := ""
		if user := UserFromContext(r.Context()); user != nil {
			testedBy = user.ID
		}
		passed := res.Status == "DRY_RUN_OK" || res.Status == "COMPLETED"
		if err := h.store.RecordTestResult(r.Context(), workspaceID, definitionHashHex(body.Definition), passed, res.Status, testedBy); err != nil {
			h.logger.Warn("pipeline test_run: record result", "error", err)
		}
	}
	type testRunResponse struct {
		*pipeline.RunResult
		SaveToken string `json:"save_token,omitempty"`
	}
	writeCostAwareJSON(w, r, http.StatusOK, testRunResponse{RunResult: res, SaveToken: saveToken})
}

// InternalTestRun is the X-Internal-Token save gate used by the sidecar
// agent-authoring flow (POST /pipelines/save Step 1). It is the internal
// validation gate for an unsaved draft: parse + Validate + integration gate,
// then a DRY-RUN of the draft (no agent invocation). It is NOT a real run —
// the public test_run surface was removed because you cannot run an agent
// "dry" (its scripts have uninterceptable side effects), so there is no
// honest "test run" distinct from a real run. Structural + template validity
// is what authoring needs; real execution happens on the first live run, and
// risky routines are human-reviewed (governance) before they go live.
// Workspace comes from the body (internal routes have no wsCtx).
//
// POST /api/v1/internal/pipelines/test_run  (X-Internal-Token)
func (h *PipelineHandler) InternalTestRun(w http.ResponseWriter, r *http.Request) {
	if h.runner == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline runner not wired")
		return
	}
	var body struct {
		WorkspaceID  string          `json:"workspace_id"`
		Definition   json.RawMessage `json:"definition"`
		AuthorCrewID string          `json:"author_crew_id"`
		SampleInputs map[string]any  `json:"sample_inputs"`
		// Same delegation as InternalSave, and it has to be here too: the
		// save_token this endpoint mints is signed over the AUTHORING crew,
		// and InternalSave re-derives it over the crew the routine actually
		// lands on. Dry-running as the caller and saving as the target would
		// mint a token that never verifies — and the dry run would evaluate
		// the wrong crew's egress policy and integrations besides.
		TargetCrewSlug string `json:"target_crew_slug,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.WorkspaceID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id required")
		return
	}
	if len(body.Definition) == 0 {
		replyError(w, http.StatusBadRequest, "definition required")
		return
	}
	if body.AuthorCrewID == "" {
		replyError(w, http.StatusBadRequest, "author_crew_id required")
		return
	}
	// Cross-tenant guard (parity with InternalSave / InternalRun): the
	// sidecar's internal token is workspace-bound. Pin the body workspace to
	// the token's binding so a captured token can't drive a dry-run — which
	// renders templates against, and probes the connected integrations of —
	// a foreign tenant's crew. author_crew_id is independent of workspace_id,
	// so prove it belongs to the bound workspace too before the gate below
	// reads that crew's integrations.
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &body.AuthorCrewID) {
		return
	}
	if !resolveDelegatedAuthorCrew(w, r, h.db, h.logger, body.WorkspaceID, body.TargetCrewSlug, &body.AuthorCrewID) {
		return
	}
	dsl, err := pipeline.Parse(body.Definition)
	if err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err := pipeline.Validate(dsl, nil, nil); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Integration gate — a draft that can't reach a required integration
	// fails fast here rather than landing an unrunnable routine.
	if h.gateMissingIntegrations(w, r, body.WorkspaceID, body.AuthorCrewID, "", dsl.NormalizedIntegrationsRequired()) {
		return
	}
	// The save gate uses DRY-RUN: it walks the DSL, renders every template,
	// and validates step shapes WITHOUT invoking any agent (ModeDryRun skips
	// the runner — see TestExecutor_DryRun_NoAgentInvocation). There is no
	// "full test run" alternative — you cannot run an agent dry (its scripts
	// have uninterceptable side effects), so a real run is reserved for the
	// first live invocation. Structure + template validity is what authoring
	// needs; risky routines are human-reviewed (governance) before they go live.
	res, err := h.newExecutor().RunDefinition(r.Context(), dsl, pipeline.RunInput{
		WorkspaceID:  body.WorkspaceID,
		AuthorCrewID: body.AuthorCrewID,
		Inputs:       body.SampleInputs,
		Mode:         pipeline.ModeDryRun,
	})
	if err != nil {
		h.logger.Error("pipeline internal test_run: exec", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to test-run pipeline")
		return
	}

	// Mint an internal save_token when the dry-run passed and a signing secret
	// is wired — the agent-authoring parity of the public /test_run token
	// (pipelines_exec.go TestRun). InternalSave verifies this instead of
	// trusting the forgeable last_test_run_passed body field, so the
	// autonomous authoring path is no weaker than the interactive one (#1371).
	// The token binds (workspace_id, definition_hash, crew) — Save re-derives
	// the HMAC over the definition it is about to persist and the authoring
	// crew, so a token can't be replayed against a tampered definition or a
	// sibling crew.
	var saveToken string
	if res != nil && (res.Status == "DRY_RUN_OK" || res.Status == "COMPLETED") && len(h.saveTokenSecret) > 0 {
		defHash := definitionHashHex(body.Definition)
		saveToken = signSaveToken(h.saveTokenSecret, body.WorkspaceID, defHash,
			internalSaveTokenSubject(body.AuthorCrewID), time.Now())
	}
	type internalTestRunResponse struct {
		*pipeline.RunResult
		SaveToken string `json:"save_token,omitempty"`
	}
	writeJSON(w, http.StatusOK, internalTestRunResponse{RunResult: res, SaveToken: saveToken})
}

// ListRunRecords returns runs from the pipeline_runs table directly
// (column-typed, B-tree scan). Faster than ListRuns because it skips
// the LIKE-pattern + json_extract path on journal_entries; ideal for
// the active-runs dashboard and run-history list views that don't
// need per-step event detail.
//
// GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run-records
//
// Returns 503 when the runStore is not wired (legacy deployment with
// only journal-backed runs); UI clients should fall back to ListRuns
// in that case.
func (h *PipelineHandler) ListRunRecords(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	if h.runStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "pipeline_runs store not wired; fall back to /runs (journal-backed)",
			"hint":   "this deployment predates migration v83 or runStore is unset in cmd_start.go",
			"legacy": "/runs",
		})
		return
	}
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline list run-records: load", "error", err)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := parseSmallInt(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	statusFilter := pipeline.RunStatus(r.URL.Query().Get("status"))
	tagFilter := r.URL.Query().Get("tag")
	runs := h.runStore.ReadableBy(runViewer(r))
	var records []*pipeline.RunRecord
	if tagFilter != "" {
		records, err = runs.ListByTag(r.Context(), p.ID, tagFilter, limit)
	} else {
		records, err = runs.ListByPipeline(r.Context(), p.ID, statusFilter, limit, r.URL.Query().Get("before"))
	}
	if errors.Is(err, pipeline.ErrUnknownRunCursor) {
		replyError(w, http.StatusBadRequest, "unknown 'before' cursor for this routine")
		return
	}
	if err != nil {
		h.logger.Error("pipeline list run-records: query", "error", err)
		replyError(w, http.StatusInternalServerError, "list run records")
		return
	}
	where, args := "r.pipeline_id = ?", []any{p.ID}
	if statusFilter != "" && tagFilter == "" {
		where, args = where+" AND r.status = ?", append(args, string(statusFilter))
	}
	if h.runsWithheld(r, where, args, limit) {
		w.Header().Set("X-Runs-Withheld", "true")
	}
	// Stable wire shape — explicit DTO so internal renames don't
	// silently break the API contract.
	type runRecordDTO struct {
		PipelineVersion  *int    `json:"pipeline_version,omitempty"`
		ID               string  `json:"id"`
		PipelineID       string  `json:"pipeline_id"`
		PipelineSlug     string  `json:"pipeline_slug"`
		Status           string  `json:"status"`
		Mode             string  `json:"mode"`
		StartedAt        string  `json:"started_at"`
		EndedAt          string  `json:"ended_at,omitempty"`
		CurrentStepID    string  `json:"current_step_id,omitempty"`
		Output           string  `json:"output,omitempty"`
		CostUSD          float64 `json:"cost_usd"`
		DurationMs       int64   `json:"duration_ms"`
		ErrorMessage     string  `json:"error_message,omitempty"`
		FailedAtStep     string  `json:"failed_at_step,omitempty"`
		ErrorFingerprint string  `json:"error_fingerprint,omitempty"`
		TriggeredVia     string  `json:"triggered_via"`
		TriggeredByID    string  `json:"triggered_by_id,omitempty"`
		IdempotencyKey   string  `json:"idempotency_key,omitempty"`
		// ChainDepth is how many COMPOSED hops separate this run from
		// whatever a human did (migration v20260807160100). 0 — a run
		// somebody started — is the overwhelming majority, so it is the
		// one field here that is always emitted: a caller can then tell
		// "root" from "this server predates the column" without guessing.
		ChainDepth int `json:"chain_depth"`
		// ChainOrigin is the run or journal entry that started the chain.
		// Empty on a root, where the run's own id is the origin.
		ChainOrigin string `json:"chain_origin,omitempty"`
		// AutomationID / AutomationName / TriggerEventType recover the
		// RULE behind a rule-fired run.
		//
		// They are not derivable from TriggeredVia. PendingRunDispatcher
		// fires every deferred run with triggered_via="schedule"
		// (internal/pipeline/pending_dispatcher.go), automations included,
		// so the enum reports a cron and a rule identically. The rule's
		// identity survives only in metadata_json, written by the
		// automation flusher. Lifting it here is what lets a page say
		// "started by <rule>" instead of misreporting it as a schedule.
		AutomationID     string `json:"automation_id,omitempty"`
		AutomationName   string `json:"automation_name,omitempty"`
		TriggerEventType string `json:"trigger_event_type,omitempty"`
		// Outcome is the §9.6 routing decision (work package B6, #2349) —
		// NO_CHANGE | SUCCEEDED | WORK_CREATED | PARTIAL | NEEDS_HUMAN |
		// FAILED | CANCELLED. Empty on a non-terminal run, or one that
		// predates the outcome column.
		Outcome string `json:"outcome,omitempty"`
	}
	out, ids := make([]runRecordDTO, 0, len(records)), make([]string, 0, len(records))
	for _, rec := range records {
		dto := runRecordDTO{
			PipelineVersion: rec.PipelineVersion,
			ID:              rec.ID,
			PipelineID:      rec.PipelineID,
			PipelineSlug:    rec.PipelineSlug,
			Status:          string(rec.Status),
			Mode:            string(rec.Mode),
			StartedAt:       rec.StartedAt.Format(time.RFC3339Nano),
			CurrentStepID:   rec.CurrentStepID,
			Output:          rec.Output,
			CostUSD:         rec.CostUSD,
			DurationMs:      rec.DurationMs,
			// Sanitize: error_message comes verbatim from executor /
			// runner / DB driver — could carry stack traces, file
			// paths, half-rendered prompts, secrets the validation
			// gate didn't catch. Truncate hard at 200 chars and
			// strip anything past the first newline so multi-line
			// stack traces don't leak through the dashboard. Full
			// error stays in journal_entries (audit-of-record).
			ErrorMessage:     truncateErrorForList(rec.ErrorMessage),
			FailedAtStep:     rec.FailedAtStep,
			ErrorFingerprint: rec.ErrorFingerprint,
			TriggeredVia:     string(rec.TriggeredVia),
			TriggeredByID:    rec.TriggeredByID,
			IdempotencyKey:   rec.IdempotencyKey,
			ChainDepth:       rec.ChainDepth,
			ChainOrigin:      rec.ChainOrigin,
			Outcome:          rec.Outcome,
		}
		dto.AutomationID, dto.AutomationName, dto.TriggerEventType = automationProvenance(rec.MetadataJSON)
		if rec.EndedAt != nil && !rec.EndedAt.IsZero() {
			dto.EndedAt = rec.EndedAt.Format(time.RFC3339Nano)
		}
		out = append(out, dto)
		ids = append(ids, rec.ID)
	}
	if !h.recordRunReads(w, r, p.WorkspaceID, ids) {
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, out)
}

// pipelineRunEntriesSQL lists a routine's journal entries for ListRuns. Args:
// the reader (chataudience.JournalTextWithheldArgs), workspace_id, entry_type
// LIKE pattern, pipeline id, the reader again, limit. The json_valid
// and IS NOT NULL terms repeat the partial predicate of
// idx_journal_ws_pipeline_ts, so the planner seeks that index instead of
// reading every journal entry of the workspace, and a malformed payload
// elsewhere in the journal cannot fail the query.
var pipelineRunEntriesSQL = `
SELECT id, ts, entry_type, severity, summary, payload, ` + chataudience.JournalTextWithheldSQL + `
FROM journal_entries
WHERE workspace_id = ?
  AND (entry_type LIKE ? OR entry_type = 'summary.generated')
  AND json_valid(payload) AND json_extract(payload, '$.pipeline_id') IS NOT NULL
  AND json_extract(payload, '$.pipeline_id') = ?
  AND ` + chataudience.JournalTextReadSQL + `
ORDER BY ts DESC
LIMIT ?`

// ListRuns returns the journal entries for the named pipeline,
// filtered server-side to pipeline.* entry types so the response
// is purpose-built for a runs table UI without leaking unrelated
// activity.
// GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/runs
func (h *PipelineHandler) ListRuns(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline list runs: load", "error", err)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		// Cheap parse — out-of-range falls back to the default.
		if n, err := parseSmallInt(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	// include_steps=1 widens the filter to also return
	// pipeline.step.* entries so the UI can render a waterfall
	// timeline for each run. Default off to keep the list-page
	// payload small (a 5-step pipeline run produces 11 entries:
	// 1 run.started + 5 step.started + 5 step.completed +
	// 1 run.completed; multiply by 50 runs and the response
	// balloons). Detail panel passes ?include_steps=1.
	includeSteps := r.URL.Query().Get("include_steps") == "1"

	// We index pipeline runs purely through journal_entries.
	// json_extract is supported by modernc.org/sqlite + every
	// recent mainline SQLite (>= 3.38), so we use it inline for
	// the pipeline_id filter rather than carrying a "fast path
	// vs fallback" branch (the previous version had a 7-column
	// fast path the scanner couldn't decode — dead code per
	// CodeRabbit).
	entryFilter := "pipeline.run.%"
	if includeSteps {
		entryFilter = "pipeline.%"
	}
	// summary.generated (#1403, the post-run outcome verdict) is a
	// run-level entry like pipeline.run.completed, but its own type
	// name doesn't match the "pipeline.%" LIKE prefix — it's emitted by
	// internal/runverdict, not internal/pipeline/journal.go. OR it in
	// explicitly (in both default and include_steps modes; a verdict is
	// as run-level as pipeline.run.completed) rather than renaming the
	// type, which would break the existing summary.generated consumers
	// (lib/journal-icons.ts, the Timeline tab's entry-type grouping).
	args := append(chataudience.JournalTextWithheldArgs(runViewer(r)), workspaceID, entryFilter, p.ID)
	args = append(append(args, chataudience.JournalTextReadArgs(runViewer(r))...), limit)
	rows, err := h.db.QueryContext(r.Context(), pipelineRunEntriesSQL, args...)
	if err != nil {
		h.logger.Error("pipeline list runs: query", "error", err)
		replyError(w, http.StatusInternalServerError, "list runs")
		return
	}
	defer rows.Close()

	type runEntry struct {
		ID         string          `json:"id"`
		Timestamp  string          `json:"ts"`
		EntryType  string          `json:"entry_type"`
		Severity   string          `json:"severity"`
		Summary    string          `json:"summary"`
		PipelineID string          `json:"pipeline_id"`
		RunID      string          `json:"run_id,omitempty"`
		Payload    json.RawMessage `json:"payload"`
	}
	out := make([]runEntry, 0, limit)
	var read []string
	for rows.Next() {
		var (
			e          runEntry
			payloadRaw string
			withheld   bool
		)
		if err := rows.Scan(&e.ID, &e.Timestamp, &e.EntryType, &e.Severity, &e.Summary, &payloadRaw, &withheld); err != nil {
			h.logger.Warn("pipeline list runs: scan", "error", err)
			continue
		}
		// SQL already filtered by pipeline_id; we still parse the
		// payload to surface run_id (and confirm pipeline_id) on
		// the wire. JSON parse failures are non-fatal — surface
		// the row anyway so a malformed payload doesn't hide a
		// real run from the dashboard.
		var meta map[string]any
		if err := json.Unmarshal([]byte(payloadRaw), &meta); err == nil {
			if pid, ok := meta["pipeline_id"].(string); ok {
				e.PipelineID = pid
			}
			if rid, ok := meta["run_id"].(string); ok {
				e.RunID = rid
			}
		}
		if withheld || meta != nil {
			// Older entries quote what a reader is not shown, as in the journal.
			shown := journal.ReadableEntry(journal.Entry{Type: journal.EntryType(e.EntryType), Summary: e.Summary, Payload: meta})
			e.Summary = shown.Summary
			if withheld {
				shown = journal.WithholdText(journal.Entry{Payload: shown.Payload})
			}
			raw, err := json.Marshal(shown.Payload)
			if err != nil {
				h.logger.Warn("pipeline list runs: payload", "error", err)
				continue
			}
			payloadRaw = string(raw)
		}
		e.Payload = json.RawMessage(payloadRaw)
		out = append(out, e)
		if !withheld && e.RunID != "" {
			read = append(read, e.RunID)
		}
	}
	if err := rows.Err(); err != nil {
		h.logger.Warn("pipeline list runs: rows iteration", "error", err)
	}
	_ = rows.Close()
	if !h.recordRunReads(w, r, workspaceID, read) {
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, out)
}

// ApproveWaitpoint completes a pending wait-step approval. POST
// /api/v1/workspaces/{ws}/pipelines/waitpoints/{token}/approve
// Body: { "approved": true|false, "comment": "..." }
//
// Reaches into the wired WaitpointStore (production: SQLWaitpointStore
// from internal/pipeline). The corresponding pipeline run goroutine
// is parked on WaitFor(token); this call wakes it.
func (h *PipelineHandler) ApproveWaitpoint(w http.ResponseWriter, r *http.Request) {
	// Approving a human-in-the-loop waitpoint releases a gated run — MANAGER+.
	if !requireRole(w, r, "update") {
		return
	}
	if h.waitpoints == nil {
		replyError(w, http.StatusServiceUnavailable, "waitpoint store not wired")
		return
	}
	token := r.PathValue("token")
	if token == "" {
		replyError(w, http.StatusBadRequest, "token required")
		return
	}
	// Approved uses the Go zero value (false) as its default: an omitted
	// or body-less request DENIES the waitpoint, even though the route
	// is named ".../approve". This is intentional and asymmetric with
	// the PUBLIC callback (CompleteWaitpointToken in
	// pipeline_waitpoint_callback.go), which defaults an omitted
	// `approved` to true. Rationale: this endpoint is JWT-authed
	// (requireRole MANAGER+) — a human or system with a real session is
	// expected to state the decision, and failing closed means a
	// malformed/truncated request leaves the gated run parked instead of
	// silently releasing it. The public endpoint has no JWT (the token
	// in the path is the sole credential) and exists for external
	// systems whose only completion signal is often a bare POST
	// ("task finished, continue") — trigger.dev wait.forToken parity —
	// so it fails open instead. Both defaults are deliberate for their
	// own caller population; do not assume they match. See
	// docs/api-reference/workspaces.mdx "Defaults differ from the
	// public callback".
	var body struct {
		ActionID string         `json:"action_id"`
		Data     map[string]any `json:"data"`
		Approved bool           `json:"approved"`
		Comment  string         `json:"comment"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
			replyError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	// We accept either the SQLWaitpointStore concrete type or any
	// other implementation that satisfies the interface. Decide is a
	// method on the SQL store, but the WaitpointStore interface only
	// exposes WaitFor + CreateApproval — so we type-assert here.
	// Production wiring always uses the SQL store.
	wp, ok := h.waitpoints.(waitpointDecideDoor)
	if !ok {
		replyError(w, http.StatusServiceUnavailable, "waitpoint store does not support completion")
		return
	}
	// The decider is derived from the request's auth context, never from
	// the body (B14, #2388): a person via session or CLI token is a user
	// decider; an agent's crew-bound internal token would be an agent
	// decider, which the door refuses; a request with no principal at
	// all is refused too. See waitpointDeciderFromRequest.
	decider := waitpointDeciderFromRequest(r)
	payload := body.Comment
	if body.ActionID != "" || body.Data != nil {
		raw, err := json.Marshal(pipeline.DecisionAnswer{ActionID: body.ActionID, Data: body.Data, Comment: body.Comment})
		if err != nil {
			replyError(w, 400, "invalid decision data")
			return
		}
		payload = string(raw)
	}
	// Workspace isolation (#1415): resolve the token strictly within the
	// caller's own workspace — mirrors SignalRun's rec.WorkspaceID check
	// in pipeline_run_metadata.go. Without this, a MANAGER of workspace A
	// who learns/guesses a pending waitpoint token from workspace B could
	// approve/deny B's gated run.
	workspaceID := WorkspaceIDFromContext(r.Context())
	if err := wp.Decide(r.Context(), workspaceID, token, body.Approved, decider, payload); err != nil {
		err = explainDecideError(r.Context(), wp, workspaceID, token, err)
		replyWaitpointDecideError(w, h.logger, "waitpoint complete", token, err)
		return
	}

	// Async WAITING model: a run parked on this approval (status=waiting)
	// released its slot when it suspended, so there's no blocked WaitFor to
	// wake — we must explicitly resume it. CompleteApproval committed the
	// decision above, so the resumed wait step resolves it immediately
	// (approved → continue, denied/timeout → fail). Resume on EITHER outcome
	// so a denial doesn't strand the run in 'waiting'. ResumeAfterApproval
	// no-ops if the run isn't actually parked (e.g. a legacy blocking run
	// whose WaitFor goroutine already handled the channel signal).
	type runLookup interface {
		RunIDForToken(ctx context.Context, token string) (string, error)
	}
	answer := waitpointDecided{OK: true, Approved: body.Approved}
	if lk, ok := h.waitpoints.(runLookup); ok {
		if runID, lerr := lk.RunIDForToken(r.Context(), token); lerr == nil && runID != "" {
			h.newExecutor().ResumeAfterApproval(runID, h.logger)
			answer.QueuePaused = body.Approved && h.runWaitsForQueue(r.Context(), runID)
		} else if lerr != nil {
			h.logger.Warn("waitpoint resume: run lookup failed", "error", lerr, "token", tokenFingerprint(token))
		}
	}

	writeJSON(w, http.StatusOK, answer)
}

// ListPendingWaitpoints returns the workspace's pending approval
// waitpoints so the inbox UI can render approval cards. GET
// /api/v1/workspaces/{ws}/pipelines/waitpoints
func (h *PipelineHandler) ListPendingWaitpoints(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	rows, err := h.db.QueryContext(r.Context(), `
SELECT wp.token, wp.pipeline_run_id, wp.step_id, wp.kind, COALESCE(wp.prompt, ''), COALESCE(wp.invoking_crew_id, ''),
       wp.timeout_at, wp.created_at, wp.decision_form_json,
       COALESCE((SELECT i.id FROM inbox_items i WHERE i.workspace_id=wp.workspace_id AND i.kind='waitpoint' AND i.source_id=wp.token LIMIT 1), ''),
       `+chataudience.RoutineRunReadSQL("wp.pipeline_run_id", "wp.workspace_id")+`
FROM pipeline_waitpoints wp
WHERE wp.workspace_id = ? AND wp.status = 'pending'
ORDER BY wp.created_at DESC
LIMIT 200`, append(chataudience.RoutineRunReadArgs(runViewer(r)), workspaceID)...)
	if err != nil {
		h.logger.Error("waitpoints list", "error", err)
		replyError(w, http.StatusInternalServerError, "list waitpoints")
		return
	}
	defer rows.Close()
	type wpRow struct {
		DecisionForm   json.RawMessage `json:"decision_form,omitempty"`
		InboxItemID    string          `json:"inbox_item_id,omitempty"`
		Token          string          `json:"token"`
		PipelineRunID  string          `json:"pipeline_run_id"`
		StepID         string          `json:"step_id"`
		Kind           string          `json:"kind"`
		Prompt         string          `json:"prompt"`
		PromptWithheld bool            `json:"prompt_withheld,omitempty"`
		InvokingCrewID string          `json:"invoking_crew_id,omitempty"`
		TimeoutAt      string          `json:"timeout_at"`
		CreatedAt      string          `json:"created_at"`
		// CallbackAvailable says whether a MANAGER can mint a public
		// callback URL for this waitpoint (POST …/waitpoints/{token}/
		// callback-token). The URL itself is never listed (#1910): it is
		// a bearer capability, shown once when minted, stored only as a
		// digest. Token above is the public waitpoint id, not a secret.
		CallbackAvailable bool `json:"callback_available"`
	}
	out := make([]wpRow, 0, 50)
	var asked []int
	for rows.Next() {
		var row wpRow
		var form string
		var readable bool
		if err := rows.Scan(&row.Token, &row.PipelineRunID, &row.StepID, &row.Kind, &row.Prompt, &row.InvokingCrewID, &row.TimeoutAt, &row.CreatedAt, &form, &row.InboxItemID, &readable); err != nil {
			h.logger.Error("waitpoints list: scan", "error", err)
			replyError(w, http.StatusInternalServerError, "list waitpoints")
			return
		}
		if pipeline.IsSendApprovalStepKey(row.StepID) {
			asked = append(asked, len(out))
		}
		// The question is filled in from the run. Everybody sees that it waits.
		if !readable {
			row.Prompt, row.PromptWithheld = "", true
		} else if form != "" {
			row.DecisionForm = json.RawMessage(form)
		}
		// A typed decision or a held routine action (OWNER/ADMIN only)
		// cannot be completed by the callback, so none is offered.
		row.CallbackAvailable = pipeline.CallbackOffered(row.StepID, form)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("waitpoints list: iterate", "error", err)
		replyError(w, http.StatusInternalServerError, "list waitpoints")
		return
	}
	// Text about to leave a chat is for the one person who decides, not for
	// everybody who may read the run.
	_ = rows.Close()
	for _, i := range asked {
		allowed, err := pipeline.SendDeciderAllowed(r.Context(), h.db, workspaceID, out[i].PipelineRunID, runViewer(r))
		if err != nil {
			h.logger.Error("waitpoints list: who decides", "error", err)
		}
		if err != nil || !allowed {
			out[i].Prompt, out[i].PromptWithheld = "", true
		}
	}
	var read []string
	for _, row := range out {
		if !row.PromptWithheld {
			read = append(read, row.PipelineRunID)
		}
	}
	if !h.recordRunReads(w, r, workspaceID, read) {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// acceptedTriggerSource decides what a caller-supplied `triggered_via` is
// allowed to claim on the user-facing run endpoint.
//
// A named function rather than an inline switch because it answers a security
// question, and an inline switch cannot be tested without standing up an HTTP
// request: "automation" is refused here, and only that refusal keeps the
// causal graph honest.
//
// triggered_by_id is body-supplied on this route, so accepting the pair would
// let any member stamp a hand-started run as rule-fired and name an existing
// rule as its cause. internal/chain reads exactly that pair to draw "this rule
// caused this run" — a topology whose whole job is explaining what caused what
// must not take the answer from the caller. Only PendingRunDispatcher sets it,
// from the pending row Registry.Flush wrote.
//
// Anything unrecognised — including "automation" — downgrades to manual rather
// than erroring, matching the forgive-and-carry-on handling of TierOverride
// above: the run is legitimate, only its claimed provenance is not.
func acceptedTriggerSource(raw string) pipeline.TriggeredVia {
	switch v := pipeline.TriggeredVia(raw); v {
	case pipeline.TriggeredViaManual,
		pipeline.TriggeredViaSchedule,
		pipeline.TriggeredViaWebhook,
		pipeline.TriggeredViaCallPipeline,
		pipeline.TriggeredViaIssue:
		return v
	default:
		return pipeline.TriggeredViaManual
	}
}
