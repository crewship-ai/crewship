package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// scheduleResponse is the wire shape for pipeline_schedules. We
// expose pipeline_slug alongside target_pipeline_id so the UI does
// not need a second roundtrip to render a recognizable label, and
// we strip inputs_json into a real object so the caller doesn't
// have to JSON-decode a string field nested inside JSON.
type scheduleResponse struct {
	ID                    string `json:"id"`
	WorkspaceID           string `json:"workspace_id"`
	Name                  string `json:"name"`
	TargetPipelineID      string `json:"target_pipeline_id"`
	TargetPipelineSlug    string `json:"target_pipeline_slug,omitempty"`
	TargetPipelineVersion *int   `json:"target_pipeline_version,omitempty"`
	// EffectiveVersion is the version a fire would run right now (#2560):
	// the pin when there is one, else the target's current head. null when
	// the target pipeline is gone. Always present so the UI can say "Uses
	// latest (now v3)" or "Pinned to v2" without a second fetch.
	EffectiveVersion *int           `json:"effective_version"`
	VersionPinned    bool           `json:"version_pinned"`
	CronExpr         string         `json:"cron_expr"`
	Timezone         string         `json:"timezone"`
	Inputs           map[string]any `json:"inputs"`
	Enabled          bool           `json:"enabled"`
	LastRunAt        *time.Time     `json:"last_run_at,omitempty"`
	LastStatus       string         `json:"last_status,omitempty"`
	LastSkipReason   string         `json:"last_skip_reason,omitempty"`
	LastRunID        string         `json:"last_run_id,omitempty"`
	// NextRunAt is when the schedule will actually be picked up next: the
	// nominal cron occurrence plus the stable spread offset (when a spread is
	// set). NextOccurrenceAt is the nominal cron occurrence itself, present
	// only for a schedule with a spread; it is what the run's identity uses.
	NextRunAt        *time.Time `json:"next_run_at,omitempty"`
	NextOccurrenceAt *time.Time `json:"next_occurrence_at,omitempty"`
	// SpreadSeconds is the fire-time spread window; SpreadOffsetSeconds this
	// schedule's stable offset inside it. Both omitted while the spread is off.
	SpreadSeconds       int `json:"spread_seconds,omitempty"`
	SpreadOffsetSeconds int `json:"spread_offset_seconds,omitempty"`
	// Wake gate — see pipeline.Schedule. WakeInputs is always a real
	// object (like Inputs) so callers don't branch on null; the
	// telemetry fields are omitted while zero to keep ungated
	// schedules' payloads unchanged.
	WakePipelineID   string         `json:"wake_pipeline_id,omitempty"`
	WakePipelineSlug string         `json:"wake_pipeline_slug,omitempty"`
	WakeInputs       map[string]any `json:"wake_inputs,omitempty"`
	WakeFailClosed   bool           `json:"wake_fail_closed,omitempty"`
	WakeCheckCount   int            `json:"wake_check_count,omitempty"`
	WakeFireCount    int            `json:"wake_fire_count,omitempty"`
	LastWakeAt       *time.Time     `json:"last_wake_at,omitempty"`
	LastWakeStatus   string         `json:"last_wake_status,omitempty"`
	// CatchupPolicy + LastMissedCount — missed-run catch-up (#1422 item
	// 2). CatchupPolicy is always populated (defaults to "once");
	// LastMissedCount is telemetry from the most recent tick (0 = current
	// or a fully-drained backlog).
	CatchupPolicy   string `json:"catchup_policy"`
	LastMissedCount int    `json:"last_missed_count,omitempty"`
	// Circuit breaker (#1405). ConsecutiveFailures/MaxConsecutiveFailures
	// are always present (unlike the wake fields) since every schedule has
	// a breaker threshold whether or not it has ever failed.
	// DisabledReason is "" for an operator-disabled schedule and
	// "circuit_breaker" once the breaker has tripped it.
	ConsecutiveFailures    int    `json:"consecutive_failures"`
	MaxConsecutiveFailures int    `json:"max_consecutive_failures"`
	DisabledReason         string `json:"disabled_reason,omitempty"`
	// Activation is "draft" for a trigger atomic routine authoring created
	// with activation="draft" and still awaiting a MANAGER's sign-off (B8,
	// #2359) — distinct from an operator/circuit-breaker disable, and the
	// one thing that tells an operator THIS `enabled: false` needs a
	// `.../activate` call, not `schedules enable`. Omitted for every
	// ordinary schedule.
	Activation string `json:"activation,omitempty"`
	// ActivationRevision, on a draft only, names the schedule and the routine
	// version as listed; activating sends it back.
	ActivationRevision string `json:"activation_revision,omitempty"`
	// CreatorKind is "human" or "agent": who created or last saved the
	// schedule (#5339); omitted when unknown (saved before it was
	// recorded). CreatorUserID is that person's id for "human".
	CreatorKind   string `json:"creator_kind,omitempty"`
	CreatorUserID string `json:"creator_user_id,omitempty"`
	// ArtifactAccess says whether the schedule's fires may reach their
	// agents' standing artifacts (#5339, owner decision for #5356): "active"
	// or "stopped", with StoppedReason. Omitted with the flag off. The
	// person-standing reasons are shown only to the creator and to workspace
	// OWNER/ADMIN; others see creator_not_in_good_standing.
	ArtifactAccess string    `json:"artifact_access,omitempty"`
	StoppedReason  string    `json:"stopped_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// scheduleContentKeys are the PATCH fields that change what a schedule runs.
var scheduleContentKeys = []string{"cron_expr", "timezone", "inputs", "target_pipeline_id", "target_pipeline_slug", "target_pipeline_version", "wake_pipeline_id", "wake_pipeline_slug", "wake_inputs", "wake_fail_closed"}

// scheduleFieldsMentioned matches the same Unicode case-folded field names
// as json.Unmarshal, so presence checks agree with the decoded request.
func scheduleFieldsMentioned(rawKeys map[string]json.RawMessage, fields ...string) bool {
	for key := range rawKeys {
		for _, k := range fields {
			if strings.EqualFold(key, k) {
				return true
			}
		}
	}
	return false
}

// scheduleContentChanged reports whether the schedule a PATCH writes runs
// anything different from the stored one: cron, timezone, target, pin,
// inputs or wake gate. It judges the effective result, so no spelling of a
// key can change content without the creator following.
func scheduleContentChanged(existing *pipeline.Schedule, in pipeline.SaveScheduleInput) bool {
	pin := func(v *int) int {
		if v == nil {
			return -1
		}
		return *v
	}
	return in.CronExpr != existing.CronExpr ||
		in.Timezone != existing.Timezone ||
		in.TargetPipelineID != existing.TargetPipelineID ||
		pin(in.TargetPipelineVersion) != pin(existing.TargetPipelineVersion) ||
		in.WakePipelineID != existing.WakePipelineID ||
		in.WakeFailClosed != existing.WakeFailClosed ||
		canonicalScheduleInputs(in.Inputs) != canonicalStoredInputs(existing.InputsJSON) ||
		canonicalScheduleInputs(in.WakeInputs) != canonicalStoredInputs(existing.WakeInputsJSON)
}

// canonicalScheduleInputs is a stable spelling of an inputs object; empty
// and absent are the same.
func canonicalScheduleInputs(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m) // map keys are sorted
	if err != nil {
		return "\x00unencodable"
	}
	return string(b)
}

func canonicalStoredInputs(raw string) string {
	if raw == "" {
		return "{}"
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return raw
	}
	return canonicalScheduleInputs(m)
}

// scheduleCreatorFromRequest names who is saving a schedule (#5339). Only a
// request authenticated by a person's own session or CLI token, through the
// public API, counts as that person: the original credential captured by
// the auth middleware must name the same user, and no internal (crew or
// workspace) token may be on the request. Everything else, including an
// internal route that propagated X-Caller-User-Id, is an agent.
func scheduleCreatorFromRequest(r *http.Request) (kind, userID string) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	original := auth.OriginalCredentialFromContext(ctx)
	if user == nil || user.ID == "" || original == nil || original.UserID != user.ID || (user.SessionID == "" && user.TokenID == "") ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return pipeline.ScheduleCreatorAgent, ""
	}
	return pipeline.ScheduleCreatorHuman, user.ID
}

// signedInSaver is the signed-in person behind a request that saves something
// that will start work by itself, "" for an agent or an internal path.
func signedInSaver(r *http.Request) string {
	_, user := scheduleCreatorFromRequest(r)
	return user
}

// nominalNextRun is the unshifted cron occurrence, reported only when a spread
// makes it differ from the displayed next_run_at.
func nominalNextRun(s *pipeline.Schedule) *time.Time {
	if s.SpreadSeconds <= 0 {
		return nil
	}
	return s.NextRunAt
}

func (h *PipelineHandler) toScheduleResponse(s *pipeline.Schedule, slug, wakeSlug string) scheduleResponse {
	var inputs map[string]any
	if s.InputsJSON != "" {
		_ = json.Unmarshal([]byte(s.InputsJSON), &inputs)
	}
	if inputs == nil {
		inputs = map[string]any{}
	}
	var wakeInputs map[string]any
	if s.WakePipelineID != "" && s.WakeInputsJSON != "" {
		if err := json.Unmarshal([]byte(s.WakeInputsJSON), &wakeInputs); err != nil {
			h.logger.Warn("unmarshal wake_inputs_json", "schedule_id", s.ID, "error", err)
		}
	}
	var effective *int
	if s.TargetPipelineVersion != nil {
		v := *s.TargetPipelineVersion
		effective = &v
	}
	return scheduleResponse{
		ID:                     s.ID,
		WorkspaceID:            s.WorkspaceID,
		Name:                   s.Name,
		TargetPipelineID:       s.TargetPipelineID,
		TargetPipelineSlug:     slug,
		TargetPipelineVersion:  s.TargetPipelineVersion,
		EffectiveVersion:       effective,
		VersionPinned:          s.TargetPipelineVersion != nil,
		CronExpr:               s.CronExpr,
		Timezone:               s.Timezone,
		Inputs:                 inputs,
		Enabled:                s.Enabled,
		LastRunAt:              s.LastRunAt,
		LastStatus:             s.LastStatus,
		LastSkipReason:         s.LastSkipReason,
		LastRunID:              s.LastRunID,
		NextRunAt:              s.EffectiveNextRunAt(),
		NextOccurrenceAt:       nominalNextRun(s),
		SpreadSeconds:          s.SpreadSeconds,
		SpreadOffsetSeconds:    s.SpreadOffsetSeconds,
		WakePipelineID:         s.WakePipelineID,
		WakePipelineSlug:       wakeSlug,
		WakeInputs:             wakeInputs,
		WakeFailClosed:         s.WakeFailClosed,
		WakeCheckCount:         s.WakeCheckCount,
		WakeFireCount:          s.WakeFireCount,
		LastWakeAt:             s.LastWakeAt,
		LastWakeStatus:         s.LastWakeStatus,
		CatchupPolicy:          s.CatchupPolicy,
		LastMissedCount:        s.LastMissedCount,
		ConsecutiveFailures:    s.ConsecutiveFailures,
		MaxConsecutiveFailures: s.MaxConsecutiveFailures,
		DisabledReason:         s.DisabledReason,
		Activation:             s.Activation,
		CreatorKind:            s.CreatorKind,
		CreatorUserID:          s.CreatorUserID,
		CreatedAt:              s.CreatedAt,
		UpdatedAt:              s.UpdatedAt,
	}
}

type scheduleRequestBody struct {
	Name                  string         `json:"name"`
	TargetPipelineSlug    string         `json:"target_pipeline_slug"`
	TargetPipelineID      string         `json:"target_pipeline_id"`
	TargetPipelineVersion *int           `json:"target_pipeline_version,omitempty"`
	CronExpr              string         `json:"cron_expr"`
	Timezone              string         `json:"timezone"`
	Inputs                map[string]any `json:"inputs"`
	Enabled               *bool          `json:"enabled,omitempty"`
	// Wake gate. Pointers so PATCH can distinguish "absent — keep the
	// existing gate" from explicit `""` — clear it. Slug preferred
	// (UI-facing), ID accepted for CLI/API callers, same convention
	// as the target_pipeline pair above.
	WakePipelineSlug *string        `json:"wake_pipeline_slug,omitempty"`
	WakePipelineID   *string        `json:"wake_pipeline_id,omitempty"`
	WakeInputs       map[string]any `json:"wake_inputs,omitempty"`
	// WakeFailClosed opts the gate into fail-closed probe-failure
	// handling (#1372). Pointer so PATCH can tell "absent — keep the
	// existing policy" from an explicit false. Only meaningful when a
	// wake gate is set; ignored on an ungated schedule.
	WakeFailClosed *bool `json:"wake_fail_closed,omitempty"`
	// CatchupPolicy — see pipeline.Schedule.CatchupPolicy (#1422 item 2).
	// Empty on create defaults to "once"; empty on update keeps the
	// existing value (same absent-keeps-existing convention as the wake
	// gate fields above).
	CatchupPolicy string `json:"catchup_policy,omitempty"`
	// SpreadSeconds offsets the fire time by a stable per-schedule value in
	// [0, spread_seconds) so schedules sharing a cron do not all fire in the
	// same second. 0 = off. Pointer so PATCH can tell "absent — keep" from an
	// explicit 0 that clears it. Must be less than the cron interval.
	SpreadSeconds *int `json:"spread_seconds,omitempty"`
	// MaxConsecutiveFailures overrides the circuit breaker's trip
	// threshold (#1405). Pointer so PATCH can distinguish "absent — keep
	// the existing/default threshold" from an explicit override. nil or
	// <= 0 on create means "use the store default" (5).
	MaxConsecutiveFailures *int `json:"max_consecutive_failures,omitempty"`
}

// resolveWakePipeline validates a wake-gate reference at save time —
// this is the enforcement point for "wake checks are free":
//
//  1. the probe exists in this workspace,
//  2. it is NOT the schedule's own routine (self-gating runs the
//     target twice per tick), and
//  3. its definition declares `agentless: true`, so by the agentless
//     guarantee it can never invoke an LLM.
//
// Returns (id, slug, error); errors are user-facing 400 material.
func (h *PipelineHandler) resolveWakePipeline(r *http.Request, workspaceID, targetPipelineID, wakeID, wakeSlug string) (string, string, error) {
	var p *pipeline.Pipeline
	var err error
	switch {
	case wakeID != "":
		p, err = h.store.GetByID(r.Context(), wakeID)
		if err == nil && p.WorkspaceID != workspaceID {
			err = errors.New("not in this workspace")
		}
	case wakeSlug != "":
		p, err = h.store.GetBySlug(r.Context(), workspaceID, wakeSlug)
	default:
		return "", "", errors.New("wake_pipeline_slug or wake_pipeline_id required")
	}
	if err != nil {
		return "", "", errors.New("wake pipeline not found")
	}
	if p.ID == targetPipelineID {
		return "", "", errors.New("wake gate cannot reference the schedule's own routine")
	}
	dsl, err := pipeline.Parse([]byte(p.DefinitionJSON))
	if err != nil {
		return "", "", errors.New("wake pipeline definition does not parse")
	}
	if !dsl.Agentless {
		return "", "", errors.New("wake gate requires an agentless routine — declare \"agentless\": true in " + p.Slug + " (wake checks must be free of LLM spend)")
	}
	return p.ID, p.Slug, nil
}

// CreateSchedule POST /workspaces/{wsId}/pipeline-schedules
//
// Accepts either target_pipeline_slug or target_pipeline_id. Slug is
// the natural caller — UI fills target_pipeline_slug from the row
// the user clicks on. ID path is for the CLI (which already has the
// id from `crewship pipeline get`).

// gateSchedulePreset refuses a plan whose stored inputs its target routine
// would refuse at dispatch (#2496). Answers true when it has written the
// response and the caller must return.
//
// Same function the run path uses — pipeline.ValidateFormInputs — deliberately
// and not a second opinion: a preset that this accepts and the executor then
// rejects would be worse than no check, because the plan would look healthy in
// the calendar and fail for the first time at 02:30 with no run to inspect.
// hasInputForm still decides what carries a contract at all, so a legacy
// untyped recipe stays exactly as permissive as it is today, and `false`, `0`
// and an empty list stay answers rather than absences.
//
// Pinned plans are validated against the version they name, unpinned ones
// against HEAD — the recipe each would actually execute. A pin that names
// no archived version is refused outright: there is nothing for the plan
// to run, and the request that wrote the pin is the moment to say so (the
// alternative, found by the opponent review of #2503, was an enabled plan
// pinned to nothing, with a 200). A lookup that FAILS is a 500 for the same
// reason — the gate could not judge, so it must not answer as if it had.
// Only a target routine whose definition no longer parses is not held
// against the plan: the executor surfaces that, and refusing to edit a plan
// because its target is broken would take away the screen an operator fixes
// it from. Callers only invoke the gate for a request that writes the pin,
// the target or the inputs, so `{"enabled": false}` on a broken plan is
// never judged and stays the way out.
func (h *PipelineHandler) gateSchedulePreset(w http.ResponseWriter, r *http.Request, pipelineID string, version *int, inputs map[string]any) bool {
	if h.store == nil || pipelineID == "" {
		return false
	}
	definition := ""
	if version != nil {
		v, err := h.store.GetVersion(r.Context(), pipelineID, *version)
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusBadRequest, fmt.Sprintf("The target routine has no archived version %d. Pin the plan to a published version, or leave the version out to run the current one.", *version))
			return true
		}
		if err != nil {
			h.logger.Error("schedule preset gate: load pinned version", "error", err, "pipeline_id", pipelineID, "version", *version)
			replyError(w, http.StatusInternalServerError, "Could not load the pinned version to check the plan's inputs against it.")
			return true
		}
		definition = v.DefinitionJSON
	} else {
		p, err := h.store.GetByID(r.Context(), pipelineID)
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusBadRequest, "The target routine does not exist.")
			return true
		}
		if err != nil {
			h.logger.Error("schedule preset gate: load target", "error", err, "pipeline_id", pipelineID)
			replyError(w, http.StatusInternalServerError, "Could not load the target routine to check the plan's inputs against it.")
			return true
		}
		definition = p.DefinitionJSON
	}
	dsl, err := pipeline.Parse([]byte(definition))
	if err != nil {
		return false
	}
	if verr := pipeline.ValidateFormInputs(dsl, inputs); verr != nil {
		replyError(w, http.StatusBadRequest, verr.Error())
		return true
	}
	return false
}

// ctxScheduleAgent carries the *pipeline.ScheduleAgent of a request that came
// through the agents' door, whatever caller header it has.
type ctxScheduleAgent struct{}

// CreateSchedule attaches a cron plan to a routine. See the slug/id
// resolution note above resolveSchedulePipelineID's callers.
func (h *PipelineHandler) CreateSchedule(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: creating a schedule fires the pipeline on cron
	// — same blast radius as Save. Layered gate: MANAGER+ role passes
	// straight through; MEMBER with explicit routine.create capability
	// also passes (slash command UX). PRD-SLASH-CAPABILITIES-2026 §6.
	role := RoleFromContext(r.Context())
	caller := UserFromContext(r.Context())
	callerID := ""
	if caller != nil {
		callerID = caller.ID
	}
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerID, role,
		CapabilityRoutineCreate, "routine.create", "workspace:"+workspaceID,
		"create") {
		return
	}

	// #1416 item 4: cap the request body like every exec route already
	// does (maxExecBodyBytes) -- CreateSchedule had no MaxBytesReader at
	// all, so a create-role (or capability-granted) member could pin
	// server memory with an oversized body.
	var body scheduleRequestBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if body.CronExpr == "" {
		replyError(w, http.StatusBadRequest, "cron_expr required")
		return
	}
	pipelineID, slug, err := h.resolveSchedulePipelineID(r, workspaceID, &body)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	wakeID, wakeSlug := "", ""
	if reqWakeID, reqWakeSlug, set := wakeRefFromBody(&body); set && (reqWakeID != "" || reqWakeSlug != "") {
		wakeID, wakeSlug, err = h.resolveWakePipeline(r, workspaceID, pipelineID, reqWakeID, reqWakeSlug)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if h.gateSchedulePreset(w, r, pipelineID, body.TargetPipelineVersion, body.Inputs) {
		return
	}
	// The wake gate carries its own preset for its own routine, and fails
	// the same way at the same 02:30 if that preset does not fit.
	if wakeID != "" && h.gateSchedulePreset(w, r, wakeID, nil, body.WakeInputs) {
		return
	}

	maxFailures := 0
	if body.MaxConsecutiveFailures != nil {
		maxFailures = *body.MaxConsecutiveFailures
	}
	in := pipeline.SaveScheduleInput{
		ChatOriginID:           runauthority.OriginIDFromContext(r.Context()),
		WorkspaceID:            workspaceID,
		Name:                   defaultIfBlank(body.Name, slug),
		TargetPipelineID:       pipelineID,
		TargetPipelineVersion:  body.TargetPipelineVersion,
		CronExpr:               body.CronExpr,
		Timezone:               body.Timezone,
		Inputs:                 body.Inputs,
		Enabled:                enabled,
		WakePipelineID:         wakeID,
		WakeInputs:             body.WakeInputs,
		WakeFailClosed:         body.WakeFailClosed != nil && *body.WakeFailClosed,
		CatchupPolicy:          body.CatchupPolicy,
		SpreadSeconds:          derefInt(body.SpreadSeconds),
		MaxConsecutiveFailures: maxFailures,
	}
	in.CreatorKind, in.CreatorUserID = scheduleCreatorFromRequest(r)
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		in.CreateKey = pipeline.ScheduledFireIdempotencyKey("create", callerID, key)
	}
	in.Agent, _ = r.Context().Value(ctxScheduleAgent{}).(*pipeline.ScheduleAgent)
	saved, err := h.schedules.SaveValidated(r.Context(), in)
	if errors.Is(err, pipeline.ErrScheduleCreateConflict) {
		replyError(w, http.StatusConflict, "This request ID belongs to a different or deleted schedule.")
		return
	}
	var kept *pipeline.ScheduleKept
	if errors.As(err, &kept) {
		status := http.StatusConflict
		if kept.Reason == pipeline.ScheduleKeptOtherCrew || kept.Reason == pipeline.ScheduleKeptStrict {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"code": kept.Reason, "error": kept.Error()})
		return
	}
	if err != nil {
		// Cron parse / timezone errors come back as plain errors —
		// surface them as 400 not 500 so the UI can show "fix the
		// cron expression" instead of "server error".
		if writeRoutineOriginError(w, err) {
			return
		}
		if isUserScheduleError(err) {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Warn("create pipeline schedule", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to create schedule")
		return
	}
	if saved.CreateReplayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	writeJSON(w, http.StatusCreated, h.withOneArtifactAccess(r, saved, h.withEffectiveVersion(r.Context(), h.toScheduleResponse(saved, slug, wakeSlug))))
}

// wakeRefFromBody collapses the wake_pipeline_slug / wake_pipeline_id
// pointer pair into (id, slug, set). set=false means the caller didn't
// mention the gate at all (PATCH keeps the existing one); set=true
// with both values empty is an explicit clear.
func wakeRefFromBody(body *scheduleRequestBody) (id, slug string, set bool) {
	if body.WakePipelineID == nil && body.WakePipelineSlug == nil {
		return "", "", false
	}
	if body.WakePipelineID != nil {
		id = *body.WakePipelineID
	}
	if body.WakePipelineSlug != nil {
		slug = *body.WakePipelineSlug
	}
	return id, slug, true
}

// ListSchedules GET /workspaces/{wsId}/pipeline-schedules
func (h *PipelineHandler) ListSchedules(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	q := r.URL.Query()
	limit, offset, ok := routineListPage(w, q.Get("limit"), q.Get("offset"), 0)
	if !ok {
		return
	}
	rows, err := h.schedules.ListPage(r.Context(), workspaceID, limit, offset)
	if err != nil {
		h.logger.Warn("list pipeline schedules", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to list schedules")
		return
	}
	out := make([]scheduleResponse, 0, len(rows))
	ids := make([]string, 0, len(rows)*2)
	for _, s := range rows {
		ids = append(ids, s.TargetPipelineID, s.WakePipelineID)
	}
	projections, err := loadRoutineProjections(r.Context(), h.db, workspaceID, ids)
	if err != nil {
		h.logger.Warn("project pipeline schedules", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to load schedule routines")
		return
	}
	access := h.scheduleAccess(r.Context(), workspaceID)
	for _, s := range rows {
		target := projections[s.TargetPipelineID]
		wake := projections[s.WakePipelineID]
		row := h.toScheduleResponse(s, target.Slug, wake.Slug)
		if !row.VersionPinned && target.HeadVersion > 0 {
			version := target.HeadVersion
			row.EffectiveVersion = &version
		}
		if s.Activation == pipeline.TriggerActivationDraft {
			if row, err = h.withDraftReview(r.Context(), row); err != nil {
				h.logger.Warn("read a schedule that waits", "schedule_id", s.ID, "error", err)
				replyError(w, http.StatusInternalServerError, "failed to list schedules")
				return
			}
		}
		out = append(out, h.withArtifactAccess(r, access, s, target.AuthorAgentID, row))
	}
	setRoutineListNextOffset(w, offset, limit, len(rows))
	writeJSON(w, http.StatusOK, out)
}

// withDraftReview is row as it is now, with the revision of that moment. A
// draft that somebody activated or deleted since keeps no revision.
func (h *PipelineHandler) withDraftReview(ctx context.Context, row scheduleResponse) (scheduleResponse, error) {
	review, err := h.schedules.ReviewDraft(ctx, row.ID)
	if errors.Is(err, pipeline.ErrNotFound) || errors.Is(err, pipeline.ErrScheduleNotDraft) {
		return row, nil
	}
	if err != nil {
		return row, err
	}
	now := h.toScheduleResponse(review.Schedule, row.TargetPipelineSlug, row.WakePipelineSlug)
	now.EffectiveVersion, now.ActivationRevision = &review.Version, review.Revision
	return now, nil
}

// applyEffectiveVersions resolves effective_version for every unpinned row
// from the targets' current head_version in one query. A pinned row already
// carries its pin; a row whose target is gone (deleted, or never resolved)
// keeps null. Best-effort: a query error leaves the unpinned rows at null
// rather than failing the response.
func (h *PipelineHandler) applyEffectiveVersions(ctx context.Context, rows []scheduleResponse) {
	if len(rows) == 0 || h.db == nil {
		return
	}
	idSet := map[string]struct{}{}
	for _, row := range rows {
		if !row.VersionPinned && row.TargetPipelineID != "" {
			idSet[row.TargetPipelineID] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return
	}
	args := make([]any, 0, len(idSet)+1)
	args = append(args, rows[0].WorkspaceID)
	placeholders := make([]string, 0, len(idSet))
	for id := range idSet {
		args = append(args, id)
		placeholders = append(placeholders, "?")
	}
	res, err := h.db.QueryContext(ctx,
		`SELECT id, head_version FROM pipelines WHERE workspace_id = ? AND deleted_at IS NULL AND id IN (`+strings.Join(placeholders, ",")+`)`,
		args...)
	if err != nil {
		h.logger.Warn("schedule effective versions", "error", err)
		return
	}
	defer res.Close()
	heads := map[string]int{}
	for res.Next() {
		var id string
		var head int
		if err := res.Scan(&id, &head); err == nil && head > 0 {
			heads[id] = head
		}
	}
	for i := range rows {
		if rows[i].VersionPinned {
			continue
		}
		if head, ok := heads[rows[i].TargetPipelineID]; ok {
			v := head
			rows[i].EffectiveVersion = &v
		}
	}
}

// Seams for the per-request read counts (tests only).
var (
	scheduleArtifactFlag = featureflags.IsChosenOnWith
	newScheduleAccess    = func(q pipeline.RowQuerier, workspaceID string) *pipeline.ScheduleAccess {
		return pipeline.NewScheduleAccess(q, workspaceID)
	}
)

// scheduleAccess is the check for one response's schedules, nil unless the
// workspace turned the flag on itself (or it is unreadable): then no artifact state is shown.
func (h *PipelineHandler) scheduleAccess(ctx context.Context, workspaceID string) *pipeline.ScheduleAccess {
	if on, err := scheduleArtifactFlag(ctx, h.db, workspaceID, artifactrun.FlagKey); err != nil || !on {
		return nil
	}
	return newScheduleAccess(h.db, workspaceID)
}

// withOneArtifactAccess is withArtifactAccess for a single-row response
// (create / update / activate).
func (h *PipelineHandler) withOneArtifactAccess(r *http.Request, s *pipeline.Schedule, row scheduleResponse) scheduleResponse {
	access := h.scheduleAccess(r.Context(), s.WorkspaceID)
	if access == nil {
		return row
	}
	projections, err := loadRoutineProjections(r.Context(), h.db, s.WorkspaceID, []string{s.TargetPipelineID})
	if err != nil {
		h.logger.Warn("schedule artifact access routine", "schedule", s.ID, "error", err)
		return row
	}
	return h.withArtifactAccess(r, access, s, projections[s.TargetPipelineID].AuthorAgentID, row)
}

// withArtifactAccess fills whether the schedule's fires reach artifacts now
// (#5339, owner decision for #5356), from the same check every fire runs
// (pipeline.ScheduleAccess.Stopped, with the routine's agent author). A nil
// access (flag off), or the check failing, leaves both fields empty. A
// person-standing reason is shown only to the creator and to workspace
// OWNER/ADMIN.
func (h *PipelineHandler) withArtifactAccess(r *http.Request, access *pipeline.ScheduleAccess, s *pipeline.Schedule, routineAuthorAgentID string, row scheduleResponse) scheduleResponse {
	if access == nil {
		return row
	}
	ctx := r.Context()
	reason, err := access.Stopped(ctx, pipeline.CreatorOf(h.db, s), routineAuthorAgentID)
	if err != nil {
		h.logger.Warn("schedule artifact access state", "schedule", s.ID, "error", err)
		return row
	}
	if reason == "" {
		row.ArtifactAccess = "active"
		return row
	}
	row.ArtifactAccess, row.StoppedReason = "stopped", reason
	if pipeline.ScheduleStoppedIsPersonal(reason) {
		viewer := UserFromContext(ctx)
		role := RoleFromContext(ctx)
		if (viewer == nil || viewer.ID != s.CreatorUserID) && role != "OWNER" && role != "ADMIN" {
			row.StoppedReason = pipeline.ScheduleStoppedNotInGoodStanding
		}
	}
	return row
}

// withEffectiveVersion is applyEffectiveVersions for a single-row response
// (create / update / activate).
func (h *PipelineHandler) withEffectiveVersion(ctx context.Context, row scheduleResponse) scheduleResponse {
	batch := []scheduleResponse{row}
	h.applyEffectiveVersions(ctx, batch)
	return batch[0]
}

// UpdateSchedule PATCH /workspaces/{wsId}/pipeline-schedules/{scheduleId}
//
// Whole-row replace semantics: caller sends the post-edit state. This
// matches how the UI thinks about schedules ("save form") and is
// simpler than partial-update merging logic.
func (h *PipelineHandler) UpdateSchedule(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: edits to an active schedule shift firing
	// behaviour / inputs — manage tier matches the post-promotion
	// destructive-mutation contract.
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	scheduleID := r.PathValue("scheduleId")
	if scheduleID == "" {
		replyError(w, http.StatusBadRequest, "scheduleId required")
		return
	}
	existing, err := h.schedules.GetByID(r.Context(), scheduleID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "schedule not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load schedule")
		return
	}
	if existing.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "schedule not found")
		return
	}

	// Decode to raw keys first so pointer-typed fields can distinguish
	// "absent — keep existing" from an explicit null. Matters for the
	// version pin: without this, ANY unrelated PATCH (cron tweak,
	// rename, disable) would silently unpin a production schedule back
	// onto head — the exact hazard pinning exists to prevent.
	// Bound the read: schedule PATCH bodies are small JSON documents;
	// cap at 1 MiB to match the webhook dispatch handler's limit.
	const maxBody = 1 << 20
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		replyError(w, http.StatusBadRequest, "could not read body")
		return
	}
	var body scheduleRequestBody
	if err := json.Unmarshal(rawBody, &body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	var rawKeys map[string]json.RawMessage
	_ = json.Unmarshal(rawBody, &rawKeys)
	if !scheduleFieldsMentioned(rawKeys, "target_pipeline_version") {
		// Absent → keep the existing pin. Explicit null (key present,
		// body.TargetPipelineVersion == nil) clears it.
		body.TargetPipelineVersion = existing.TargetPipelineVersion
	}

	pipelineID := existing.TargetPipelineID
	slug := ""
	if body.TargetPipelineSlug != "" || body.TargetPipelineID != "" {
		pid, sl, err := h.resolveSchedulePipelineID(r, workspaceID, &body)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		pipelineID = pid
		slug = sl
	} else if p, perr := h.store.GetByID(r.Context(), pipelineID); perr == nil {
		slug = p.Slug
	}

	cronExpr := body.CronExpr
	if cronExpr == "" {
		cronExpr = existing.CronExpr
	}
	tz := body.Timezone
	if tz == "" {
		tz = existing.Timezone
	}
	enabled := existing.Enabled
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	inputs := body.Inputs
	if inputs == nil {
		// Empty body Inputs → keep existing
		_ = json.Unmarshal([]byte(existing.InputsJSON), &inputs)
	}

	// Wake gate merge: absent fields keep the existing gate, an
	// explicit empty ref clears it, a non-empty ref re-validates
	// (exists, agentless, not self) like create.
	wakeID := existing.WakePipelineID
	wakeSlug := ""
	if reqWakeID, reqWakeSlug, set := wakeRefFromBody(&body); set {
		if reqWakeID == "" && reqWakeSlug == "" {
			wakeID = ""
		} else {
			wakeID, wakeSlug, err = h.resolveWakePipeline(r, workspaceID, pipelineID, reqWakeID, reqWakeSlug)
			if err != nil {
				replyError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	} else if wakeID != "" {
		// Unchanged gate — re-check it didn't become the new target
		// (a PATCH that retargets the schedule onto its own probe).
		if wakeID == pipelineID {
			replyError(w, http.StatusBadRequest, "wake gate cannot reference the schedule's own routine")
			return
		}
		if p, perr := h.store.GetByID(r.Context(), wakeID); perr == nil {
			wakeSlug = p.Slug
		}
	}
	wakeInputs := body.WakeInputs
	if wakeInputs == nil && wakeID != "" {
		_ = json.Unmarshal([]byte(existing.WakeInputsJSON), &wakeInputs)
	}
	// Fail-closed policy merge: absent field keeps the existing value,
	// an explicit bool sets it. Clearing the gate (wakeID == "") also
	// resets the policy — a policy without a gate is meaningless.
	wakeFailClosed := existing.WakeFailClosed
	if body.WakeFailClosed != nil {
		wakeFailClosed = *body.WakeFailClosed
	}
	if wakeID == "" {
		wakeFailClosed = false
	}
	// catchup_policy merge: absent field keeps the existing value (same
	// convention as name/cron/timezone above), explicit value replaces it.
	catchupPolicy := existing.CatchupPolicy
	if body.CatchupPolicy != "" {
		catchupPolicy = body.CatchupPolicy
	}

	// Judge the plan this PATCH produces — target routine, effective pin,
	// effective inputs — whenever the request changes any of the three
	// things the preset is fed to, or enables a previously disabled plan. A PATCH that touches none of them
	// (disabling, a new cron, a rename) is not judged, so an operator whose
	// plan predates this gate can still switch it off or reschedule it
	// without first repairing a preset the request never mentions.
	//
	// body.TargetPipelineVersion is already the EFFECTIVE pin at this point:
	// absent kept the stored one, explicit null cleared it (see the rawKeys
	// resolution above). The first version of this gate re-applied the
	// stored pin on top of that, which validated an explicit unpin against
	// the OLD version and then saved a plan that runs HEAD with a preset HEAD
	// rejects; and it only ran when `inputs` was present, so repinning alone
	// walked a v1 preset onto v2 unjudged. Both reproduced by the opponent
	// review of #2498.
	versionMentioned := scheduleFieldsMentioned(rawKeys, "target_pipeline_version")
	targetChanged := versionMentioned || body.TargetPipelineSlug != "" || body.TargetPipelineID != ""
	enabling := !existing.Enabled && enabled
	if body.Inputs != nil || targetChanged || enabling {
		if h.gateSchedulePreset(w, r, pipelineID, body.TargetPipelineVersion, inputs) {
			return
		}
	}
	wakeMentioned := scheduleFieldsMentioned(rawKeys, "wake_pipeline_id", "wake_pipeline_slug")
	if wakeID != "" && (body.WakeInputs != nil || wakeMentioned || enabling) {
		if h.gateSchedulePreset(w, r, wakeID, nil, wakeInputs) {
			return
		}
	}

	spreadSeconds := existing.SpreadSeconds
	if body.SpreadSeconds != nil {
		spreadSeconds = *body.SpreadSeconds
	}
	maxFailures := 0
	if body.MaxConsecutiveFailures != nil {
		maxFailures = *body.MaxConsecutiveFailures
	}
	in := pipeline.SaveScheduleInput{
		ChatOriginID:           runauthority.OriginIDFromContext(r.Context()),
		ID:                     scheduleID,
		WorkspaceID:            workspaceID,
		Name:                   defaultIfBlank(body.Name, existing.Name),
		TargetPipelineID:       pipelineID,
		TargetPipelineVersion:  body.TargetPipelineVersion,
		CronExpr:               cronExpr,
		Timezone:               tz,
		Inputs:                 inputs,
		Enabled:                enabled,
		WakePipelineID:         wakeID,
		WakeInputs:             wakeInputs,
		WakeFailClosed:         wakeFailClosed,
		CatchupPolicy:          catchupPolicy,
		SpreadSeconds:          spreadSeconds,
		MaxConsecutiveFailures: maxFailures,
	}
	// #5339: only a save that sets what the schedule runs (its timing, its
	// target or pin, its inputs, its wake gate), by naming such a field in
	// any letter case or by changing it in effect, names who vouches for it.
	// Enable, disable, rename and spread/catch-up/breaker tweaks keep the
	// stored creator, so an admin re-enabling an agent's schedule does not
	// silently vouch for it.
	if scheduleFieldsMentioned(rawKeys, scheduleContentKeys...) || scheduleContentChanged(existing, in) {
		in.CreatorKind, in.CreatorUserID = scheduleCreatorFromRequest(r)
	} else {
		in.KeepCreator = true
	}
	saved, err := h.schedules.PatchValidated(r.Context(), in, existing)
	if errors.Is(err, pipeline.ErrScheduleChanged) {
		replyError(w, http.StatusConflict, "Schedule changed. Reload it and retry your edit.")
		return
	}
	if err != nil {
		if writeRoutineOriginError(w, err) {
			return
		}
		if isUserScheduleError(err) {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		h.logger.Warn("update pipeline schedule", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to update schedule")
		return
	}
	writeJSON(w, http.StatusOK, h.withOneArtifactAccess(r, saved, h.withEffectiveVersion(r.Context(), h.toScheduleResponse(saved, slug, wakeSlug))))
}

// DeleteSchedule DELETE /workspaces/{wsId}/pipeline-schedules/{scheduleId}
//
// Soft delete; the scheduler skips deleted_at IS NOT NULL rows on
// the next tick, so a scheduled run that's already in flight will
// finish but no new runs will fire.
func (h *PipelineHandler) DeleteSchedule(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: stop a recurring fire trigger -- delete tier.
	role := RoleFromContext(r.Context())
	if !canRole(role, "delete") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	scheduleID := r.PathValue("scheduleId")
	if scheduleID == "" {
		replyError(w, http.StatusBadRequest, "scheduleId required")
		return
	}
	existing, err := h.schedules.GetByID(r.Context(), scheduleID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "schedule not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load schedule")
		return
	}
	if existing.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "schedule not found")
		return
	}
	if err := h.schedules.SoftDelete(r.Context(), scheduleID); err != nil {
		h.logger.Warn("delete pipeline schedule", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to delete schedule")
		return
	}
	// A draft awaiting activation that gets deleted instead needs its review
	// item resolved too, or a decided-nothing card lingers in the inbox for
	// a schedule that no longer exists.
	if existing.Activation == pipeline.TriggerActivationDraft {
		actorID := ""
		if user := UserFromContext(r.Context()); user != nil {
			actorID = user.ID
		}
		inbox.ResolveByThreadOrSource(r.Context(), h.db, h.logger, workspaceID,
			inbox.KindEscalation, routineTriggerActivationInboxSource(workspaceID, scheduleID), scheduleRoutineThreadKey(r.Context(), h, workspaceID, existing.TargetPipelineID), "dismissed", actorID)
		h.broadcastInboxUpdated(workspaceID, "routine_trigger_dismissed")
	}
	w.WriteHeader(http.StatusNoContent)
}

// ActivateSchedule turns a draft trigger on (B8, #2359): the one decision a
// draft-activation review item asks for. MANAGER+ (canRole "create" — same
// threshold CreateSchedule uses for an ordinary trigger, since activating
// one is no more privileged than creating it outright).
//
// POST /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/activate
func (h *PipelineHandler) ActivateSchedule(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "MANAGER+ role required to activate a routine trigger")
		return
	}
	scheduleID := r.PathValue("scheduleId")
	if scheduleID == "" {
		replyError(w, http.StatusBadRequest, "scheduleId required")
		return
	}
	existing, err := h.schedules.GetByID(r.Context(), scheduleID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "schedule not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load schedule")
		return
	}
	if existing.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "schedule not found")
		return
	}
	// What the person saw. Without it nobody can tell whether they saw this.
	var body struct {
		Revision string `json:"revision"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	activated, err := h.schedules.ActivateValidated(r.Context(), scheduleID, body.Revision)
	if errors.Is(err, pipeline.ErrDraftChanged) {
		if p, perr := h.store.GetByID(r.Context(), existing.TargetPipelineID); perr == nil {
			h.proposeTriggerActivationInbox(r.Context(), workspaceID, p, existing, "Routine schedule")
		}
		replyCode(w, http.StatusConflict, "draft_changed", "The schedule or its routine changed since you opened it. Look at it again, then activate it.")
		return
	}
	if errors.Is(err, pipeline.ErrInvalidTrigger) {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, pipeline.ErrScheduleNotDraft) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "schedule is not awaiting activation",
		})
		return
	}
	if err != nil {
		h.logger.Warn("activate pipeline schedule", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to activate schedule")
		return
	}
	actorID := ""
	if user := UserFromContext(r.Context()); user != nil {
		actorID = user.ID
	}
	inbox.ResolveByThreadOrSource(r.Context(), h.db, h.logger, workspaceID,
		inbox.KindEscalation, routineTriggerActivationInboxSource(workspaceID, scheduleID), scheduleRoutineThreadKey(r.Context(), h, workspaceID, activated.TargetPipelineID), "approved", actorID)
	h.broadcastInboxUpdated(workspaceID, "routine_trigger_activated")
	h.broadcastRoutinesChanged(workspaceID, "trigger_activated")
	slug := ""
	if p, perr := h.store.GetByID(r.Context(), activated.TargetPipelineID); perr == nil {
		slug = p.Slug
	}
	writeJSON(w, http.StatusOK, h.withOneArtifactAccess(r, activated, h.withEffectiveVersion(r.Context(), h.toScheduleResponse(activated, slug, ""))))
}

// schedulePreviewMaxCount caps how many fire times a single preview call
// can compute. 20 mirrors the catch-up backfill cap (schedules.go) — enough
// to sanity-check a cadence by eye, small enough that a hostile ?count=
// can't be used to burn CPU on cron arithmetic.
const schedulePreviewMaxCount = 20

// schedulePreviewDefaultCount is what the editor and the CLI both ask for
// when the caller doesn't override it — B9's "next five fire times".
const schedulePreviewDefaultCount = 5

// PreviewSchedule computes the next N fire times for a cron expression in a
// timezone WITHOUT requiring a saved schedule (B9, #2362, §13.2 "When").
// Stateless by design: the editor calls this on every keystroke while a
// cron/timezone pair is still being drafted, before Save exists to read one
// back from. The same computation backs `crewship routine schedules preview`.
//
// GET /api/v1/workspaces/{workspaceId}/pipeline-schedules/preview
//
//	?cron_expr=...&timezone=...&count=...
//	?phrase=every+weekday+at+8:30&timezone=...&count=...   (ODCH-RT-15)
//
// phrase is the "When, in words" form: it is turned into a cron by
// pipeline.ParseNaturalCron and the response carries the derived cron_expr
// next to the phrase. Exactly one of cron_expr and phrase.
func (h *PipelineHandler) PreviewSchedule(w http.ResponseWriter, r *http.Request) {
	cronExpr := strings.TrimSpace(r.URL.Query().Get("cron_expr"))
	phrase := strings.TrimSpace(r.URL.Query().Get("phrase"))
	if cronExpr != "" && phrase != "" {
		replyError(w, http.StatusBadRequest, "pass cron_expr or phrase, not both")
		return
	}
	if phrase != "" {
		derived, perr := pipeline.ParseNaturalCron(phrase)
		if perr != nil {
			replyError(w, http.StatusBadRequest, perr.Error())
			return
		}
		cronExpr = derived
	}
	if cronExpr == "" {
		replyError(w, http.StatusBadRequest, "cron_expr or phrase required")
		return
	}
	timezone := r.URL.Query().Get("timezone")
	if timezone == "" {
		timezone = "UTC"
	}
	count := schedulePreviewDefaultCount
	if raw := r.URL.Query().Get("count"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			replyError(w, http.StatusBadRequest, "count must be a positive integer")
			return
		}
		count = n
	}
	if count > schedulePreviewMaxCount {
		count = schedulePreviewMaxCount
	}
	occurrences, err := pipeline.NextOccurrences(cronExpr, timezone, count, time.Now())
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	out := make([]string, len(occurrences))
	for i, t := range occurrences {
		out[i] = t.Format(time.RFC3339)
	}
	resp := map[string]any{
		"cron_expr":   cronExpr,
		"timezone":    timezone,
		"occurrences": out,
	}
	if phrase != "" {
		resp["phrase"] = phrase
	}
	writeJSON(w, http.StatusOK, resp)
}

// resolveSchedulePipelineID figures out which pipeline the schedule
// is bound to. Slug is preferred (UI-facing); ID is accepted for
// CLI/API callers that already know it.
//
// Returns (id, slug, error). The slug round-trip is so the response
// includes target_pipeline_slug without a follow-up query.
func (h *PipelineHandler) resolveSchedulePipelineID(r *http.Request, workspaceID string, body *scheduleRequestBody) (string, string, error) {
	if body.TargetPipelineID != "" {
		p, err := h.store.GetByID(r.Context(), body.TargetPipelineID)
		if err != nil {
			return "", "", errors.New("target_pipeline_id not found")
		}
		if p.WorkspaceID != workspaceID {
			return "", "", errors.New("target_pipeline_id not in this workspace")
		}
		return p.ID, p.Slug, nil
	}
	if body.TargetPipelineSlug != "" {
		p, err := h.store.GetBySlug(r.Context(), workspaceID, body.TargetPipelineSlug)
		if err != nil {
			return "", "", errors.New("target_pipeline_slug not found")
		}
		return p.ID, p.Slug, nil
	}
	return "", "", errors.New("target_pipeline_slug or target_pipeline_id required")
}

// isUserScheduleError recognizes typed trigger errors and the legacy store
// prefixes, including when a transaction stage adds diagnostic context.
func isUserScheduleError(err error) bool {
	if errors.Is(err, pipeline.ErrInvalidTrigger) {
		return true
	}
	for ; err != nil; err = errors.Unwrap(err) {
		msg := err.Error()
		if strings.HasPrefix(msg, "invalid cron expression") || strings.HasPrefix(msg, "invalid timezone") || strings.HasPrefix(msg, "pipeline_schedules:") {
			return true
		}
	}
	return false
}

func defaultIfBlank(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// RunSchedule force-fires a schedule out of cycle: it runs the schedule's
// target pipeline NOW with the schedule's stored inputs, without touching
// the cron cadence (no recordRun, so next_run_at is unchanged). This is the
// server side of `crewship routine schedules now <id>`, which previously
// 404'd because the endpoint didn't exist.
//
// POST /api/v1/workspaces/{workspaceId}/pipeline-schedules/{scheduleId}/run
func (h *PipelineHandler) RunSchedule(w http.ResponseWriter, r *http.Request) {
	if h.schedules == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_schedules backend not wired")
		return
	}
	if h.runner == nil {
		replyError(w, http.StatusServiceUnavailable,
			"pipeline runner not wired (orchestrator not booted yet, or this build was assembled without the runner adapter)")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Firing a schedule runs a pipeline — same tier as a manual run.
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	scheduleID := r.PathValue("scheduleId")
	if scheduleID == "" {
		replyError(w, http.StatusBadRequest, "scheduleId required")
		return
	}

	sched, err := h.schedules.GetByID(r.Context(), scheduleID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "schedule not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load schedule")
		return
	}
	if sched.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "schedule not found")
		return
	}

	p, err := h.store.GetByID(r.Context(), sched.TargetPipelineID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "schedule target pipeline not found")
			return
		}
		h.logger.Error("schedule run: load target", "error", err, "schedule", scheduleID)
		replyError(w, http.StatusInternalServerError, "load target pipeline")
		return
	}
	// Defense-in-depth tenant isolation: the schedule is already scoped to
	// this workspace, but its target is loaded by pipeline ID alone — a row
	// pointing at a foreign pipeline must not run it here. Surface as 404,
	// same as a missing target.
	if p.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "schedule target pipeline not found")
		return
	}

	var inputs map[string]any
	if sched.InputsJSON != "" {
		// Don't silently drop a corrupt stored payload — that would force-fire
		// the run with nil inputs (wrong run shape). Fail loudly instead.
		if err := json.Unmarshal([]byte(sched.InputsJSON), &inputs); err != nil {
			h.logger.Error("schedule run: malformed stored inputs", "error", err, "schedule", scheduleID)
			replyError(w, http.StatusInternalServerError, "schedule has malformed stored inputs")
			return
		}
	}

	exec := h.newExecutor()
	var runKey string
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		runKey = pipeline.ScheduledFireIdempotencyKey("schedule-now", sched.ID, user.ID+"\x00"+key)
	}
	in := pipeline.RunInput{
		IdempotencyKey:     runKey,
		BindScheduleTarget: runKey != "",
		PipelineID:         p.ID,
		ChatOriginID:       sched.ChatOriginID,
		// Manual force-fire retains the authenticated operator. Its create-tier
		// floor matches batch execution, not an autonomous scheduler trigger.
		InvokingUserID:      user.ID,
		InvocationAuthority: pipeline.HumanInvocationAuthority(user.ID, pipeline.RoutineBatchAuthority),
		// Force-fire honours the schedule's version pin exactly like the
		// cron path — `schedules now` exists to smoke-test what the cron
		// will do, so it must execute the same definition.
		PinnedVersion: sched.TargetPipelineVersion,
		WorkspaceID:   workspaceID,
		Inputs:        inputs,
		Mode:          pipeline.ModeRun,
		TriggeredVia:  pipeline.TriggeredViaSchedule,
		TriggeredByID: sched.ID,
		// #5339: "run now" follows the schedule's own rule. Its steps reach
		// artifacts only when the schedule's creator is a person still in
		// good standing; the person pressing run now lends nothing.
		ArtifactScheduleID: sched.ID,
	}
	res, receipt, err := h.runSynchronously(r, exec, in.WithScheduleOrigin(sched))
	if err != nil {
		if errors.Is(err, pipeline.ErrScheduleTargetChanged) {
			replyError(w, http.StatusConflict, "This request key belongs to another schedule target. Check the original run before starting a new one.")
			return
		}
		if writeForeignAuthorCrew(w, err) || writeRoutineOriginError(w, err) {
			return
		}
		if errors.Is(err, pipeline.ErrInvocationAuthorityRevoked) || errors.Is(err, pipeline.ErrInvokingUserNotMember) {
			replyError(w, http.StatusForbidden, "Scheduled run is not available with your access")
			return
		}
		if errors.Is(err, pipeline.ErrConcurrencyLimitReached) {
			w.Header().Set("Retry-After", "5")
			replyError(w, http.StatusTooManyRequests,
				"concurrency limit reached for this pipeline: another run with the same concurrency_key is already in flight")
			return
		}
		// The schedule pins a version that no longer exists — a config
		// problem on the schedule, not a server fault. 409 with the
		// executor's legible error (names routine + version).
		if errors.Is(err, pipeline.ErrPinnedVersionNotFound) {
			replyError(w, http.StatusConflict, err.Error())
			return
		}
		h.logger.Error("schedule run: exec", "error", err, "schedule", scheduleID)
		replyError(w, http.StatusInternalServerError, "Failed to start scheduled run")
		return
	}
	if receipt != nil {
		// Waiting for a person; the run continues without this request.
		writeJSON(w, http.StatusOK, receipt)
		return
	}
	// A reservation precedes Acquire. A competing attempt can still lose
	// its slot and drop the reservation without ever creating a run.
	if res != nil && res.Deduped && runKey != "" {
		var started bool
		err := h.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM pipeline_runs
 WHERE id=? AND workspace_id=? AND pipeline_id=? AND idempotency_key=?
 AND triggered_via='schedule' AND triggered_by_id=? AND invoking_user_id=?)`,
			res.RunID, workspaceID, p.ID, runKey, sched.ID, user.ID).Scan(&started)
		if err != nil {
			replyInternalError(w, h.logger, "check scheduled run receipt", err)
			return
		}
		if !started {
			w.Header().Set("Retry-After", "5")
			replyError(w, http.StatusTooManyRequests, "Schedule start unconfirmed. Check the run history, then retry with the same key.")
			return
		}
		w.Header().Set("Idempotency-Replayed", "true")
	}
	writeJSON(w, http.StatusOK, res)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
