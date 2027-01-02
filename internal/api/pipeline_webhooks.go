package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/tsformat"
	"github.com/crewship-ai/crewship/internal/webhook"
	"github.com/crewship-ai/crewship/internal/webhook/profiles"
	"github.com/crewship-ai/crewship/internal/work"
)

// Webhook senders stop retrying after acceptance; retain queued work for a day.
const defaultWebhookQueueTTL = 24 * time.Hour

// generateWebhookSigningSecret returns 32 bytes of urandom encoded as
// 64 hex chars -- the canonical shape downstream code expects when it
// HMAC-signs incoming webhook bodies. Used by CreateWebhook when the
// caller submitted an empty signing_secret: opting out of HMAC was
// possible on the old path and silently let an attacker who learned
// the webhook URL forge requests. Audit M2.
func generateWebhookSigningSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("webhook signing secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// defaultWebhookRatePerMin floors the per-token rate at 10/sec when
// the row has rate_limit_per_min <= 0. Audit A17.2 M1: the prior
// behaviour was "limit=0 = unlimited" at the rate-limiter level, which
// meant every webhook created without an explicit value (the default
// when a sender just POSTs a CreateWebhook body without
// rate_limit_per_min) had no flood defense. 600/min is generous for
// every legitimate burst-shape we see in production (Stripe events,
// GitHub push hooks, ngrok-style dev tunnels) while denying a signed
// sender from replay-bursting at line-rate.
//
// Operators who genuinely want unlimited can set rate_limit_per_min to
// a high explicit value (e.g. 100000); the floor only applies when the
// row was zero / negative.
const defaultWebhookRatePerMin = 600

// reservedWebhookInputKeys lists the inputs map keys that are derived
// directly from the request bytes (event payload, raw body, headers).
// Audit A17.2 M2: an operator-defined inputs_template used to be able
// to overwrite any key in the inputs map, including these three, which
// turned the executor into a confused deputy -- a template like
// {"event": "tampered"} would silently replace the real payload before
// the pipeline DSL saw it. Templates may still add new keys; they
// just can't override the request-derived ones.
//
// Aliased to pipeline.WebhookUntrustedInputKeys (#1416 item 1) so this
// "can't be overridden by inputs_template" allowlist and the executor's
// "must be fenced before reaching an agent_run prompt" allowlist share one
// definition instead of silently drifting apart.
var reservedWebhookInputKeys = pipeline.WebhookUntrustedInputKeys

// webhookResponse is the wire shape returned by webhook list/get/save.
// The token surfaces in CRUD responses so the UI can show the user
// the public URL once on creation; thereafter the row sits in the
// database and the UI doesn't need to surface it again. Signing
// secret is NEVER returned post-create — the only path that reveals
// it is the create response, mirroring how Stripe / GitHub do it.
type webhookResponse struct {
	IngressProfile        string `json:"ingress_profile"`
	ID                    string `json:"id"`
	WorkspaceID           string `json:"workspace_id"`
	Name                  string `json:"name"`
	TargetPipelineID      string `json:"target_pipeline_id"`
	TargetPipelineSlug    string `json:"target_pipeline_slug,omitempty"`
	TargetPipelineVersion *int   `json:"target_pipeline_version,omitempty"`
	Token                 string `json:"token"`
	SigningSecretSet      bool   `json:"signing_secret_set"`
	SigningSecret         string `json:"signing_secret,omitempty"` // only on create
	// PreviousSecretExpiresAt is set while a rotation's grace window is open:
	// the secret before the current one is still accepted until then.
	PreviousSecretExpiresAt *time.Time     `json:"previous_secret_expires_at,omitempty"`
	InputsTemplate          map[string]any `json:"inputs_template"`
	// Signal delivery mode: a verified delivery wakes parked wait:event steps
	// (matched by correlation key) instead of starting a run.
	SignalEventType       string     `json:"signal_event_type,omitempty"`
	SignalCorrelationPath string     `json:"signal_correlation_path,omitempty"`
	Enabled               bool       `json:"enabled"`
	RateLimitPerMin       int        `json:"rate_limit_per_min"`
	LastFiredAt           *time.Time `json:"last_fired_at,omitempty"`
	LastStatus            string     `json:"last_status,omitempty"`
	LastRunID             string     `json:"last_run_id,omitempty"`
	FireCount             int64      `json:"fire_count"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

func (h *PipelineHandler) toWebhookResponse(w *pipeline.Webhook, slug string, includeSecret bool) webhookResponse {
	var tmpl map[string]any
	if w.InputsTemplateJSON != "" {
		_ = json.Unmarshal([]byte(w.InputsTemplateJSON), &tmpl)
	}
	if tmpl == nil {
		tmpl = map[string]any{}
	}
	resp := webhookResponse{
		IngressProfile:        w.IngressProfile,
		ID:                    w.ID,
		WorkspaceID:           w.WorkspaceID,
		Name:                  w.Name,
		TargetPipelineID:      w.TargetPipelineID,
		TargetPipelineSlug:    slug,
		TargetPipelineVersion: w.TargetPipelineVersion,
		Token:                 w.Token,
		SigningSecretSet:      w.SigningSecret != "",
		InputsTemplate:        tmpl,
		SignalEventType:       w.SignalEventType,
		SignalCorrelationPath: w.SignalCorrelationPath,
		Enabled:               w.Enabled,
		RateLimitPerMin:       w.RateLimitPerMin,
		LastFiredAt:           w.LastFiredAt,
		LastStatus:            w.LastStatus,
		LastRunID:             w.LastRunID,
		FireCount:             w.FireCount,
		CreatedAt:             w.CreatedAt,
		UpdatedAt:             w.UpdatedAt,
	}
	if w.PreviousSigningSecret != "" && w.PreviousSecretExpiresAt != nil && w.PreviousSecretExpiresAt.After(time.Now()) {
		resp.PreviousSecretExpiresAt = w.PreviousSecretExpiresAt
	}
	if includeSecret {
		resp.SigningSecret = w.SigningSecret
	}
	return resp
}

type webhookRequestBody struct {
	IngressProfile        string         `json:"ingress_profile"`
	Name                  string         `json:"name"`
	TargetPipelineSlug    string         `json:"target_pipeline_slug"`
	TargetPipelineID      string         `json:"target_pipeline_id"`
	TargetPipelineVersion *int           `json:"target_pipeline_version,omitempty"`
	SigningSecret         string         `json:"signing_secret"`
	InputsTemplate        map[string]any `json:"inputs_template"`
	Enabled               *bool          `json:"enabled,omitempty"`
	RateLimitPerMin       int            `json:"rate_limit_per_min"`
	// SignalEventType + SignalCorrelationPath switch the webhook to signal
	// delivery. On PATCH, absent keeps the current value; empty strings for
	// both return the webhook to starting runs.
	SignalEventType       string `json:"signal_event_type"`
	SignalCorrelationPath string `json:"signal_correlation_path"`
	// RotateSecret is PATCH-only (F21, B9 #2362): the explicit, opt-in
	// signal to mint a new HMAC signing secret. Absent/false means "leave
	// the existing secret alone" — the whole point of this endpoint over
	// the old delete+recreate dance is that an ordinary edit (rename,
	// change the rate limit, tweak the inputs template) never invalidates
	// what the sender already has configured. The token — and therefore
	// the webhook's public URL — never rotates through this endpoint at
	// all; that still requires delete + recreate.
	RotateSecret bool `json:"rotate_secret,omitempty"`
	// RotateGraceSeconds keeps the secret a rotation replaces valid for this
	// long (ODCH-INT-11): 0 (the default) or 60..604800 (7 days), and only with
	// rotate_secret. The response says when it stops, never what it was.
	RotateGraceSeconds *int `json:"rotate_grace_seconds,omitempty"`
	// RevokePreviousSecret ends an open overlap window now. It cannot be
	// combined with rotate_secret (a rotation already decides the window).
	RevokePreviousSecret bool `json:"revoke_previous_secret,omitempty"`
}

// Overlap window bounds for a rotated secret, in seconds. 0 means no overlap.
const (
	webhookOverlapMinSeconds = 60
	webhookOverlapMaxSeconds = 7 * 24 * 3600
)

func validWebhookOverlapSeconds(n int) bool {
	return n == 0 || (n >= webhookOverlapMinSeconds && n <= webhookOverlapMaxSeconds)
}

// CreateWebhook POST /workspaces/{wsId}/pipeline-webhooks
func (h *PipelineHandler) CreateWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_webhooks backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted + chain finding root cause: a MEMBER could
	// create a webhook → the resulting public URL bypassed every
	// auth surface on the dispatch side. Gating CreateWebhook on
	// "create" closes the chain at its source.
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// #1416 item 4: cap the request body like every exec route already
	// does (maxExecBodyBytes) -- CreateWebhook had no MaxBytesReader at
	// all, so a create-role member could pin server memory with an
	// oversized body.
	var body webhookRequestBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if body.IngressProfile != "" && body.IngressProfile != "crewship" && body.IngressProfile != "github" {
		replyError(w, http.StatusBadRequest, "unsupported ingress_profile")
		return
	}
	pipelineID, slug, err := h.resolveWebhookPipelineID(r, workspaceID, &body)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	// Force HMAC signing on every webhook -- if the caller didn't
	// supply a secret, mint a 32-byte hex one server-side. The legacy
	// path accepted empty here and pipeline.Webhook.Verify silently
	// returned nil for empty SigningSecret (see pipeline/webhooks.go:222),
	// which meant any unsigned POST to the public webhook URL passed
	// the verification step. The create response surfaces the secret
	// once (Stripe/GitHub pattern below) so callers can configure
	// their sender even when they don't pre-generate. Audit M2.
	signingSecret := body.SigningSecret
	if signingSecret == "" {
		gen, err := generateWebhookSigningSecret()
		if err != nil {
			h.logger.Error("create pipeline webhook: generate signing secret", "error", err)
			replyError(w, http.StatusInternalServerError, "failed to create webhook")
			return
		}
		signingSecret = gen
	}

	in := pipeline.SaveWebhookInput{
		SavedByUserID:         signedInSaver(r),
		IngressProfile:        body.IngressProfile,
		WorkspaceID:           workspaceID,
		Name:                  defaultIfBlank(body.Name, slug),
		TargetPipelineID:      pipelineID,
		TargetPipelineVersion: body.TargetPipelineVersion,
		SigningSecret:         signingSecret,
		InputsTemplate:        body.InputsTemplate,
		SignalEventType:       body.SignalEventType,
		SignalCorrelationPath: body.SignalCorrelationPath,
		Enabled:               enabled,
		RateLimitPerMin:       body.RateLimitPerMin,
	}
	saved, err := h.webhooks.Save(r.Context(), in)
	if err != nil {
		if writeVersionNotApproved(w, err) {
			return
		}
		if errors.Is(err, pipeline.ErrInvalidSignalDelivery) {
			replyError(w, http.StatusBadRequest, signalDeliveryConfigMsg(err))
			return
		}
		if errors.Is(err, pipeline.ErrInvalidTrigger) {
			replyError(w, http.StatusBadRequest, "target does not support automatic triggers")
			return
		}
		h.logger.Warn("create pipeline webhook", "error", err)
		// #1254 item 1: the HMAC signing secret fails CLOSED when no
		// encryption key is configured. Surface the misconfiguration with
		// the fix instead of a generic failure.
		if errors.Is(err, encryption.ErrPlaintextRefused) {
			replyError(w, http.StatusInternalServerError, encryptionNotConfiguredMsg)
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to create webhook")
		return
	}
	// Reveal the signing secret only on create — the UI shows it
	// once, the user copies it into the sender, and we never expose
	// it again. Stripe / GitHub use the same one-shot pattern.
	writeJSON(w, http.StatusCreated, h.toWebhookResponse(saved, slug, true))
}

func signalDeliveryConfigMsg(err error) string {
	return "invalid signal delivery configuration: signal_event_type and signal_correlation_path (a dotted JSON path) " +
		"must be set together, on a crewship-profile webhook (" + err.Error() + ")"
}

// UpdateWebhook PATCH /workspaces/{wsId}/pipeline-webhooks/{webhookId}
//
// F21 (B9, #2362): the only way to change a webhook used to be delete +
// recreate, which mints a new token and therefore a new URL — every sender
// configured against the old one breaks. This edits in place: name,
// target pipeline (+ version pin), inputs_template, enabled and
// rate_limit_per_min all follow the same absent-keeps-existing convention
// UpdateSchedule uses. The token is never touched by this handler, full
// stop — there is no field that rotates it. The signing secret is
// preserved unless the caller explicitly sets rotate_secret:true, in which
// case a freshly minted secret is revealed once in the response, exactly
// like CreateWebhook's create-time reveal.
func (h *PipelineHandler) UpdateWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_webhooks backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Same tier as UpdateSchedule: an edit changes what a sender's request
	// does (retarget, disable, reshape inputs) — manage, not create.
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	webhookID := r.PathValue("webhookId")
	if webhookID == "" {
		replyError(w, http.StatusBadRequest, "webhookId required")
		return
	}
	existing, err := h.webhooks.GetByID(r.Context(), webhookID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "webhook not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load webhook")
		return
	}
	if existing.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "webhook not found")
		return
	}

	rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExecBodyBytes))
	if err != nil {
		replyError(w, http.StatusBadRequest, "could not read body")
		return
	}
	var body webhookRequestBody
	if err := json.Unmarshal(rawBody, &body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	// Distinguish "target_pipeline_version absent — keep the pin" from an
	// explicit null clearing it, same reasoning as UpdateSchedule.
	var rawKeys map[string]json.RawMessage
	_ = json.Unmarshal(rawBody, &rawKeys)
	if _, mentioned := rawKeys["target_pipeline_version"]; !mentioned {
		body.TargetPipelineVersion = existing.TargetPipelineVersion
	}

	pipelineID := existing.TargetPipelineID
	slug := ""
	if body.TargetPipelineSlug != "" || body.TargetPipelineID != "" {
		pid, sl, rerr := h.resolveWebhookPipelineID(r, workspaceID, &body)
		if rerr != nil {
			replyError(w, http.StatusBadRequest, rerr.Error())
			return
		}
		pipelineID, slug = pid, sl
	} else if p, perr := h.store.GetByID(r.Context(), pipelineID); perr == nil {
		// Unchanged target — reuse UpdateSchedule's shape (pipeline_schedules.go)
		// rather than resolving twice: resolveWebhookPipelineID above already
		// returns the slug on the retarget path, so this lookup only runs
		// when the target didn't change.
		slug = p.Slug
	}

	enabled := existing.Enabled
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	inputsTemplate := body.InputsTemplate
	if _, mentioned := rawKeys["inputs_template"]; !mentioned {
		_ = json.Unmarshal([]byte(existing.InputsTemplateJSON), &inputsTemplate)
	}
	// Mentioned-only, matching every other field in this merge (and
	// CreateWebhook, which stores whatever value it's given verbatim — the
	// fire path's defaultWebhookRatePerMin floor is what turns 0 into
	// "effectively unlimited-ish default", not this handler). An earlier
	// version additionally required > 0, which silently dropped an
	// explicit 0 or negative value with a 200 that echoed the OLD limit —
	// indistinguishable from success to a caller resetting to default.
	rateLimit := existing.RateLimitPerMin
	if _, mentioned := rawKeys["rate_limit_per_min"]; mentioned {
		rateLimit = body.RateLimitPerMin
	}

	signalEventType, signalPath := existing.SignalEventType, existing.SignalCorrelationPath
	if _, mentioned := rawKeys["signal_event_type"]; mentioned {
		signalEventType = body.SignalEventType
	}
	if _, mentioned := rawKeys["signal_correlation_path"]; mentioned {
		signalPath = body.SignalCorrelationPath
	}

	// Secret rotation is explicit and opt-in (F21). Every other path keeps
	// the existing plaintext (GetByID already decrypted it) so Save's
	// re-encrypt is a no-op change in content.
	signingSecret := existing.SigningSecret
	rotated := false
	var previousUntil *time.Time
	previousSecret := ""
	if body.RotateGraceSeconds != nil {
		if !body.RotateSecret {
			replyError(w, http.StatusBadRequest, "rotate_grace_seconds only applies together with rotate_secret")
			return
		}
		if !validWebhookOverlapSeconds(*body.RotateGraceSeconds) {
			replyError(w, http.StatusBadRequest, "rotate_grace_seconds must be 0 or between 60 and 604800 (7 days)")
			return
		}
	}
	if body.RevokePreviousSecret && body.RotateSecret {
		replyError(w, http.StatusBadRequest, "revoke_previous_secret cannot be combined with rotate_secret")
		return
	}
	if body.RotateSecret {
		gen, gerr := generateWebhookSigningSecret()
		if gerr != nil {
			h.logger.Error("update pipeline webhook: rotate signing secret", "error", gerr)
			replyError(w, http.StatusInternalServerError, "failed to rotate signing secret")
			return
		}
		signingSecret = gen
		rotated = true
		// The replaced secret keeps working for the requested window; no
		// window (or none asked for) clears whatever an earlier rotation left.
		// Recorded in the same transaction as the new secret (RotatePrevious).
		if body.RotateGraceSeconds != nil && *body.RotateGraceSeconds > 0 && existing.SigningSecret != "" {
			t := time.Now().UTC().Add(time.Duration(*body.RotateGraceSeconds) * time.Second)
			previousUntil, previousSecret = &t, existing.SigningSecret
		}
	}

	if body.IngressProfile != "" && body.IngressProfile != existing.IngressProfile {
		replyError(w, http.StatusBadRequest, "create a new webhook to change its signature profile")
		return
	}
	in := pipeline.SaveWebhookInput{
		SavedByUserID:         signedInSaver(r),
		IngressProfile:        existing.IngressProfile,
		ID:                    webhookID,
		WorkspaceID:           workspaceID,
		Name:                  defaultIfBlank(body.Name, existing.Name),
		TargetPipelineID:      pipelineID,
		TargetPipelineVersion: body.TargetPipelineVersion,
		SigningSecret:         signingSecret,
		InputsTemplate:        inputsTemplate,
		SignalEventType:       signalEventType,
		SignalCorrelationPath: signalPath,
		Enabled:               enabled,
		RateLimitPerMin:       rateLimit,
		RotatePrevious:        rotated,
		PreviousSecret:        previousSecret,
		PreviousExpires:       previousUntil,
	}
	saved, err := h.webhooks.Save(r.Context(), in)
	if err != nil {
		if writeVersionNotApproved(w, err) {
			return
		}
		if errors.Is(err, pipeline.ErrInvalidSignalDelivery) {
			replyError(w, http.StatusBadRequest, signalDeliveryConfigMsg(err))
			return
		}
		if errors.Is(err, pipeline.ErrInvalidTrigger) {
			replyError(w, http.StatusBadRequest, "target does not support automatic triggers")
			return
		}
		h.logger.Warn("update pipeline webhook", "error", err)
		if errors.Is(err, encryption.ErrPlaintextRefused) {
			replyError(w, http.StatusInternalServerError, encryptionNotConfiguredMsg)
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to update webhook")
		return
	}
	if rotated {
		until := previousUntil
		meta := map[string]interface{}{"overlap": until != nil}
		if until != nil {
			meta["previous_secret_expires_at"] = until.Format(time.RFC3339)
		}
		auditFromRequest(r, h.db, "webhook.secret.rotated", "PIPELINE_WEBHOOK", webhookID, meta)
		if reloaded, rerr := h.webhooks.GetByID(r.Context(), webhookID); rerr == nil {
			reloaded.Token = saved.Token
			saved = reloaded
		}
	}
	if body.RevokePreviousSecret {
		if err := h.webhooks.SetPreviousSecret(r.Context(), webhookID, "", nil); err != nil {
			h.logger.Error("update pipeline webhook: revoke previous secret", "error", err, "webhook_id", webhookID)
			replyError(w, http.StatusInternalServerError, "failed to revoke the previous secret")
			return
		}
		auditFromRequest(r, h.db, "webhook.previous_secret.revoked", "PIPELINE_WEBHOOK", webhookID, nil)
		if reloaded, rerr := h.webhooks.GetByID(r.Context(), webhookID); rerr == nil {
			reloaded.Token = saved.Token
			saved = reloaded
		}
	}
	// Reveal the new secret only when this call minted one — same
	// show-once contract CreateWebhook uses. An ordinary edit (no
	// rotate_secret) never returns the secret, rotated or not.
	writeJSON(w, http.StatusOK, h.toWebhookResponse(saved, slug, rotated))
}

// ListWebhooks GET /workspaces/{wsId}/pipeline-webhooks
func (h *PipelineHandler) ListWebhooks(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_webhooks backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	rows, err := h.webhooks.List(r.Context(), workspaceID)
	if err != nil {
		h.logger.Warn("list pipeline webhooks", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to list webhooks")
		return
	}
	out := make([]webhookResponse, 0, len(rows))
	slugCache := map[string]string{}
	for _, wh := range rows {
		slug, ok := slugCache[wh.TargetPipelineID]
		if !ok {
			if p, perr := h.store.GetByID(r.Context(), wh.TargetPipelineID); perr == nil {
				slug = p.Slug
			}
			slugCache[wh.TargetPipelineID] = slug
		}
		out = append(out, h.toWebhookResponse(wh, slug, false))
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteWebhook DELETE /workspaces/{wsId}/pipeline-webhooks/{webhookId}
func (h *PipelineHandler) DeleteWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_webhooks backend not wired")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: delete a public-URL trigger -- delete tier.
	role := RoleFromContext(r.Context())
	if !canRole(role, "delete") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	webhookID := r.PathValue("webhookId")
	if webhookID == "" {
		replyError(w, http.StatusBadRequest, "webhookId required")
		return
	}
	existing, err := h.webhooks.GetByID(r.Context(), webhookID)
	if err != nil {
		if errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "webhook not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load webhook")
		return
	}
	if existing.WorkspaceID != workspaceID {
		replyError(w, http.StatusNotFound, "webhook not found")
		return
	}
	if err := h.webhooks.SoftDelete(r.Context(), webhookID); err != nil {
		h.logger.Warn("delete pipeline webhook", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to delete webhook")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// webhookFireFailureAlertThreshold is how many consecutive fire failures
// the SAME webhook must accumulate before a human is paged (PRD-ISSUES-
// AND-ROUTINES-2026.md §17 A4, F20). One failure is noise-tolerant — a
// momentary DB busy, a governance load hiccup, a sender retry landing
// mid-deploy — and paging on it is exactly the alert fatigue that trains
// people to ignore the inbox. Three in a row for the same webhook means
// the fire path is structurally broken for it, not unlucky timing, and
// every one of those three represents a delivery the sender believes it
// made that never became a run. Deliberately lower than a schedule's
// default of 5 (defaultMaxConsecutiveFailures, schedules.go): a schedule
// fire that reaches FAILED at least produced a run whose failure has its
// own EntryPipelineRunFailed trail (see EntryPipelineWebhookFireFailed's
// doc comment); a webhook FIRE failure means no run exists AT ALL, so
// finding out sooner matters more.
const webhookFireFailureAlertThreshold = 3

// alertWebhookFireFailure is the single chokepoint every "the fire did
// not become a run" branch in FireWebhook calls, in place of the bare
// `_ = h.webhooks.RecordFire(...)` this replaced. It ALWAYS writes a
// journal entry — the durable, queryable "should have run, didn't"
// record A4 asks for, mirroring EntryAutomationEnqueueFailed's
// every-failure cadence — and only once the webhook's consecutive-
// failure streak (read back atomically from RecordFire's RETURNING, so
// concurrent fires of the same webhook can't each see a stale count and
// both think they crossed the line) reaches webhookFireFailureAlertThreshold
// does it raise a MANAGER inbox card. This is the same split the schedule
// path already draws between "every failure is journaled"
// (EntryPipelineRunFailed, per run) and "only a repeated failure pages a
// human" (maybeTripCircuitBreaker, schedules.go).
//
// wh is the webhook row read before the fire attempt; runID is empty when
// the fire never got far enough to allocate one (every synchronous
// pre-check failure) and populated for the async-dispatch failure path;
// reason is a short, human-readable cause safe to show in the inbox.
//
// Upsert, not Insert, on the inbox write: the SAME webhook can cross this
// threshold more than once across its life (fail, recover, fail again),
// and each crossing is news about the SAME subject (source_id = webhook
// ID) rather than a new one-off event — a card a human already resolved
// must be resurrected to unread, not silently swallowed by the (kind,
// source_id) unique index the way a second Insert would be.
func (h *PipelineHandler) alertWebhookFireFailure(ctx context.Context, wh *pipeline.Webhook, runID, reason string) {
	var streak int64
	if h.webhooks != nil {
		var err error
		streak, err = h.webhooks.RecordFire(ctx, wh.ID, runID, "FAILED")
		if err != nil {
			h.logger.Warn("webhook fire: record failure", "error", err, "webhook_id", wh.ID)
		}
	}

	if h.emitter != nil {
		_, _ = h.emitter.Emit(ctx, journal.Entry{
			WorkspaceID: wh.WorkspaceID,
			Type:        journal.EntryPipelineWebhookFireFailed,
			Severity:    journal.SeverityError,
			ActorType:   journal.ActorSystem,
			ActorID:     "webhook",
			Summary:     fmt.Sprintf("Webhook %s failed to fire: %s", wh.Name, reason),
			Payload: map[string]any{
				"webhook_id":           wh.ID,
				"pipeline_id":          wh.TargetPipelineID,
				"run_id":               runID,
				"reason":               reason,
				"consecutive_failures": streak,
			},
		})
	}

	// Fire the alert exactly ONCE per streak, at the moment it crosses the
	// threshold — not "every failure from here on", which would be the same
	// flood the threshold exists to prevent. A later success (RecordFire
	// resets consecutive_fire_failures to 0) lets a FUTURE streak cross the
	// threshold again and Upsert the same card back to unread.
	if streak != webhookFireFailureAlertThreshold {
		return
	}
	if err := inbox.WriteThreaded(ctx, h.db, h.logger, inbox.Item{
		WorkspaceID: wh.WorkspaceID,
		Kind:        inbox.KindWebhookFireFailed,
		SourceID:    wh.ID,
		TargetRole:  "MANAGER",
		Title:       fmt.Sprintf("Webhook failing to fire: %s", wh.Name),
		BodyMD: fmt.Sprintf(
			"Webhook **%s** has failed to fire %d times in a row — %s. "+
				"Check the routine's recent runs and the Journal for the underlying cause.",
			wh.Name, streak, reason),
		SenderType: "pipeline",
		SenderName: wh.Name,
		Priority:   "high",
		Payload: map[string]interface{}{
			"webhook_id":           wh.ID,
			"pipeline_id":          wh.TargetPipelineID,
			"consecutive_failures": streak,
		},
		ThreadKey:      "webhook:" + wh.ID + ":fire_failed",
		AttentionClass: inbox.AttentionRepair,
		Actions:        []inbox.Action{{ID: "acknowledge", Label: "Acknowledge", Effect: "Marks the failing webhook reviewed", Irreversible: false}},
	}); err != nil {
		h.logger.Warn("webhook fire: inbox alert", "error", err, "webhook_id", wh.ID)
	}
}

// FireWebhook POST /api/v1/webhooks/{token}
//
// Public dispatch entrypoint — NO auth middleware. Auth is the
// secret embedded in the token itself plus optional HMAC verification
// via X-Crewship-Signature.
//
// Dispatch is ASYNCHRONOUS: everything security-relevant (token
// lookup, HMAC verification, rate limit, governance status,
// concurrency pre-check, idempotency reservation) runs synchronously
// in the request, then the
// run itself starts in a background goroutine and the sender gets a
// 202 + {run_id, status: "PENDING"} immediately. Real senders
// (GitHub/Stripe) time out deliveries in 5–10s while an agent_run
// routine can take minutes — and the run context derives from the
// server lifecycle, NOT the request, so a sender hanging up cannot
// cancel an in-flight run server-side (wasted tokens). Poll the run_id
// via GET /pipeline-runs/{runId} (CLI: `crewship routine logs <run_id>`)
// for the outcome.
//
// A receipt is committed before returning 202. The pipeline engine owns
// execution; routine receipts deliberately have no work_id. This direct
// dispatch path does not provide the agent queue's crash recovery guarantee.
// Duplicate deliveries return the original run_id; a changed body conflicts.
func (h *PipelineHandler) FireWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil || h.runner == nil {
		replyError(w, http.StatusServiceUnavailable, "webhook dispatch not wired")
		return
	}
	token := r.PathValue("token")
	wh, err := h.webhooks.GetByToken(r.Context(), token)
	if err != nil {
		// 404 on every failure — never reveal which tokens exist.
		replyError(w, http.StatusNotFound, "unknown webhook")
		return
	}
	if !wh.Enabled {
		replyError(w, http.StatusNotFound, "unknown webhook")
		return
	}

	// Read the body under a REAL limit. It used to be
	// io.ReadAll(io.LimitReader(r.Body, 1<<20)), and a LimitReader does not
	// fail: it stops at the limit and reports EOF. A 2 MiB delivery was
	// therefore silently TRUNCATED to its first mebibyte and handed to HMAC
	// verification, where it failed — so the sender was told 401 "signature
	// mismatch" when the truth was that we had refused to read its request,
	// and an operator debugging it had nothing pointing at the size.
	//
	// http.MaxBytesReader errors instead, so the oversized case is answerable
	// with §5's 413, and it counts bytes actually read, so the cap holds for a
	// chunked upload that declares no Content-Length.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, webhook.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.logger.Warn("webhook fire: body over the ingress limit",
				"webhook_id", wh.ID, "limit_bytes", webhook.MaxBodyBytes)
			replyError(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		replyError(w, http.StatusBadRequest, "could not read body")
		return
	}

	if isGitHubRoutine(r.Context()) != (wh.IngressProfile == "github") {
		replyError(w, http.StatusNotFound, "webhook endpoint not configured")
		return
	}
	// HMAC verification before rate limiting -- invalid signatures
	// shouldn't even consume rate-limit slots. Required (not optional):
	// ValidateSignature returns false when the webhook row has an
	// empty SigningSecret, so a legacy row (predates audit #490's
	// auto-generation, or a DB write that bypassed the HTTP create
	// handler) cannot dispatch with an unsigned body. Same 401 +
	// "signature mismatch" response shape for both "wrong sig" and
	// "no secret on this row" so an attacker can't enumerate which
	// is which.
	//
	// #1416 item 2: when the sender includes X-Crewship-Timestamp, the
	// signature must cover "<timestamp>.<body>" AND the timestamp must be
	// fresh (DefaultWebhookTimestampTolerance) — the same ts.body scheme +
	// freshness window internal/webhook.Handler already enforces for
	// agent webhooks. This closes the replay gap ValidateSignature's
	// bare-body HMAC leaves open: a captured signed request could
	// otherwise be re-fired any time inside the (up to 24h,
	// Forget-reopenable) idempotency window. Optional — a sender that
	// hasn't adopted the header falls back to the body-only scheme
	// unchanged, so existing integrations keep working.
	if isGitHubRoutine(r.Context()) {
		verdict := profiles.Verify(profiles.VerifyRequest{Profile: profiles.ProfileGitHub, Header: r.Header, RawBody: body, Keys: githubVerifyKeys(wh, time.Now()), Now: time.Now()})
		if !verdict.OK {
			replyError(w, http.StatusUnauthorized, "invalid GitHub webhook")
			return
		}
		if strings.HasSuffix(verdict.KeyID, ":previous") {
			h.auditPreviousSecretUse(r, wh, "github")
		}
		// This endpoint has one fixed action: invoke this routine for PR changes.
		// Unsigned event headers cannot select a different target or action.
		if verdict.EventType == profiles.EventPing {
			writeJSON(w, http.StatusOK, map[string]any{"status": "IGNORED", "reason": "ping"})
			return
		}
		if verdict.EventType != "pull_request" {
			writeJSON(w, http.StatusOK, map[string]any{"status": "IGNORED", "reason": "not a pull request event"})
			return
		}
		var payload struct {
			Action      string `json:"action"`
			PullRequest *struct {
				Number int `json:"number"`
			} `json:"pull_request"`
		}
		if json.Unmarshal(body, &payload) != nil || payload.PullRequest == nil || (payload.Action != "opened" && payload.Action != "synchronize" && payload.Action != "reopened") {
			writeJSON(w, http.StatusOK, map[string]any{"status": "IGNORED", "reason": "not a supported pull request action"})
			return
		}
		if verdict.SourceEventID == "" {
			replyError(w, http.StatusBadRequest, "X-GitHub-Delivery is required")
			return
		}
	} else {
		sig := r.Header.Get("X-Crewship-Signature")
		var sigOK, usedPrev bool
		scheme := "hmac"
		if ts := r.Header.Get("X-Crewship-Timestamp"); ts != "" {
			scheme = "hmac-timestamped"
			sigOK, usedPrev = wh.MatchTimestampedSignature(body, ts, sig, time.Now(), 0)
		} else {
			sigOK, usedPrev = wh.MatchSignature(body, sig, time.Now())
		}
		if !sigOK {
			replyError(w, http.StatusUnauthorized, "signature mismatch")
			return
		}
		if usedPrev {
			h.auditPreviousSecretUse(r, wh, scheme)
		}

	}

	// Audit A17.2 M1: a rate_limit_per_min of 0 (the default for
	// rows created without an explicit value) used to mean
	// "unlimited" in pipeline.AllowWebhookFire. That left every
	// freshly-created webhook with no flood defense -- a signed
	// sender could replay-burst at line-rate and the only guard was
	// the per-run idempotency window. Floor at defaultWebhookRatePerMin
	// (600/min ≈ 10/s) when the operator hasn't set a stricter
	// limit; explicit non-zero values pass through unchanged so an
	// operator who wants "unlimited" can still set a high cap
	// (e.g. 100000) deliberately.
	effectiveLimit := wh.RateLimitPerMin
	if effectiveLimit <= 0 {
		effectiveLimit = defaultWebhookRatePerMin
	}

	// The receipt lookup comes BEFORE the rate gate and before every other
	// capacity pre-check, and after the signature check. A sender retrying a
	// delivery we already accepted is asking for the receipt it already owns,
	// and §5 is explicit that a duplicate of accepted work is never refused
	// for fullness — only NEW work is. The gate used to run first, so a retry
	// that landed inside a busy minute was told "rate limit exceeded" about
	// work that was sitting accepted in the ledger, and a sender that believed
	// it gave up on an event we already held.
	//
	// The identity and body rules do not change under throttling either: the
	// same id with a different body is a conflict, not a duplicate, and an
	// unreadable ledger is "unavailable", never "you are sending too fast".
	// This is a read; the acceptance transaction below still owns the atomic
	// reservation, so two concurrent first arrivals are settled there.
	idemKey := webhookIdempotencyKey(r, body, wh.Token)
	bodySum := sha256.Sum256(body)
	bodySHA := hex.EncodeToString(bodySum[:])
	if h.db != nil {
		existing, err := lookupRoutineReceipt(r.Context(), h.db, wh, idemKey, bodySHA)
		switch {
		case errors.Is(err, work.ErrDeliveryConflict):
			h.logger.Warn("webhook fire: delivery conflict", "webhook_id", wh.ID)
			replyError(w, http.StatusConflict, "delivery_conflict")
			return
		case err != nil:
			h.logger.Error("webhook fire: receipt lookup failed; refusing rather than guessing",
				"error", err, "webhook_id", wh.ID)
			w.Header().Set("Retry-After", webhook.IngressRetryAfterSeconds)
			replyError(w, http.StatusServiceUnavailable, "acceptance unavailable")
			return
		case existing != nil:
			h.answerRoutineDuplicate(w, r, wh, *existing)
			return
		}
	}

	// A webhook switched back from signal delivery (--clear-signal) still holds
	// the receipts of the bodies it processed as signals. Within their retention
	// a replay of such a body is a duplicate, not new work: otherwise clearing
	// the mode would reopen the replay window for every captured request.
	if wh.SignalEventType == "" && h.db != nil {
		if res, found, err := pipeline.LookupSignalReceipt(r.Context(), h.db, wh.ID, bodySHA); err != nil {
			h.logger.Error("webhook fire: signal receipt lookup failed; refusing rather than guessing",
				"error", err, "webhook_id", wh.ID)
			w.Header().Set("Retry-After", webhook.IngressRetryAfterSeconds)
			replyError(w, http.StatusServiceUnavailable, "acceptance unavailable")
			return
		} else if found {
			status := "DELIVERED"
			if res.Outcome == "ignored" {
				status = "IGNORED"
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": status, "delivered": len(res.RunIDs), "run_ids": res.RunIDs, "duplicate": true})
			return
		}
	}

	if !pipeline.AllowWebhookFire(wh.Token, effectiveLimit) {
		w.Header().Set("Retry-After", "60")
		replyError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	// Signal-delivery mode: the verified delivery wakes parked wait:event
	// steps by correlation key. It never starts a run, so none of the run
	// pre-checks below apply. Reached only after signature verification.
	if wh.SignalEventType != "" {
		h.fireWebhookSignal(w, r, wh, idemKey, body)
		return
	}

	// Build pipeline inputs. Default: pass body under "event" so the
	// pipeline can reference {{ inputs.event }}. The inputs_template
	// (if non-empty) is merged on top so a webhook can hand-shape
	// the event into the pipeline's input schema.
	//
	// Audit A17.2 M2 (confused-deputy): the merge used to overwrite
	// any key, including the canonical request-derived fields
	// (event / raw / headers). An operator-defined template like
	// {"event": "tampered"} would silently replace the actual
	// payload bytes before the pipeline ever saw them. Reserve the
	// three request-derived keys: if a template includes them,
	// drop the template's value (request bytes win). The template
	// is still useful for layering NEW keys onto the input shape.
	inputs, droppedKeys := buildWebhookInputs(wh.InputsTemplateJSON, body, r.Header)
	for _, k := range droppedKeys {
		// Operator template tried to override a request-derived field.
		// Log and skip -- don't fail the request (legacy templates in
		// production might lean on the old shape; surface the warning so
		// the operator can clean up).
		h.logger.Warn("webhook inputs_template tried to override reserved key",
			"webhook_id", wh.ID, "key", k)
	}

	// Governance pre-check, synchronous. The executor re-checks at run
	// time (its airbag chokepoint stays authoritative), but a
	// 'proposed'/'disabled' routine must answer 409 to the SENDER —
	// fire-and-forgetting a 202 for a policy-blocked routine would
	// leave the operator debugging a run that never existed.
	target, err := h.store.GetByID(r.Context(), wh.TargetPipelineID)
	if err != nil {
		h.alertWebhookFireFailure(r.Context(), wh, "", "could not load the target routine")
		h.logger.Warn("webhook fire: load target pipeline", "error", err, "webhook_id", wh.ID)
		replyError(w, http.StatusInternalServerError, "pipeline run failed")
		return
	}
	if !pipeline.StatusRunnable(target.Status) {
		h.alertWebhookFireFailure(r.Context(), wh, "", "target routine is not active (awaiting approval or disabled)")
		replyError(w, http.StatusConflict, "routine is not active (awaiting approval or disabled)")
		return
	}

	// Pin pre-check, synchronous — same reasoning as the governance
	// pre-check above: a webhook pinned to a deleted routine version
	// must answer 409 to the SENDER, never fall back to head silently
	// (the executor re-checks authoritatively via PinnedVersion, but
	// by then the sender already holds a 202 for a run that will
	// fail). The pinned definition also feeds the concurrency
	// pre-check below so the key renders from what will actually run.
	targetDefinitionJSON := target.DefinitionJSON
	if wh.TargetPipelineVersion != nil {
		ver, verr := h.store.GetVersion(r.Context(), wh.TargetPipelineID, *wh.TargetPipelineVersion)
		if verr != nil {
			h.alertWebhookFireFailure(r.Context(), wh, "", "pinned routine version no longer exists")
			replyError(w, http.StatusConflict, fmt.Sprintf(
				"routine %q has no version %d (was it deleted? update or unpin the webhook)",
				target.Slug, *wh.TargetPipelineVersion))
			return
		}
		targetDefinitionJSON = ver.DefinitionJSON
	}

	// Reject invalid inputs before committing acceptance/deduplication or
	// returning a polling handle. Run repeats this gate authoritatively,
	// but a pre-run rejection there cannot create a pipeline_runs row.
	targetDSL, parseErr := pipeline.Parse([]byte(targetDefinitionJSON))
	if parseErr != nil {
		h.alertWebhookFireFailure(r.Context(), wh, "", "target routine definition is invalid")
		replyError(w, http.StatusConflict, "target routine definition is invalid")
		return
	}
	if inputErr := pipeline.ValidateFormInputs(targetDSL, inputs); inputErr != nil {
		h.alertWebhookFireFailure(r.Context(), wh, "", "webhook inputs are invalid: "+inputErr.Error())
		replyError(w, http.StatusBadRequest, inputErr.Error())
		return
	}

	// Capacity is enforced by the durable dispatcher: acceptance must not
	// race an in-memory slot or lose an already acknowledged delivery.
	runID := pipeline.NewRunID()

	receipt, acceptErr := h.acceptRoutineDelivery(r, wh, idemKey, runID, bodySHA, len(body), inputs, target.Slug)
	if acceptErr != nil {
		switch {
		case errors.Is(acceptErr, work.ErrDeliveryConflict):
			// Same source delivery id, different body. §5: keep the original
			// record and say so; do not guess which of the two is right.
			h.logger.Warn("webhook fire: delivery conflict", "webhook_id", wh.ID)
			replyError(w, http.StatusConflict, "delivery_conflict")
		default:
			// Budget exceeded, database unavailable, constraint fault: 503 and
			// no dispatch. Never a false 202 — §5's last row.
			h.logger.Error("webhook fire: acceptance did not commit; no run started",
				"error", acceptErr, "webhook_id", wh.ID)
			w.Header().Set("Retry-After", webhook.IngressRetryAfterSeconds)
			replyError(w, http.StatusServiceUnavailable, "acceptance unavailable")
		}
		return
	}
	if receipt.Duplicate {
		// Lost the reservation race to a concurrent first arrival of the same
		// delivery: the ledger holds the other one, so this is its duplicate.
		h.answerRoutineDuplicate(w, r, wh, receipt)
		return
	}

	pipeline.NotifyPendingRuns(h.db)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id": runID, "status": "PENDING", "deduped": false, "delivery_id": receipt.DeliveryID, "pending_id": receipt.PendingID, "duplicate": false,
	})
}

// fireWebhookSignal answers a verified delivery to a signal-mode webhook.
// 200 {"status":"DELIVERED"} when waits were woken, 503 {"status":"IGNORED",
// "retry":true} with Retry-After when no wait was armed yet (the body is not
// consumed, so a redelivery can still wake a later wait), 200 IGNORED when the
// body can never match, and the
// same body with duplicate:true when the same signed body was already processed,
// and 409 delivery_conflict when the delivery id was used for a different body.
func (h *PipelineHandler) fireWebhookSignal(w http.ResponseWriter, r *http.Request, wh *pipeline.Webhook, deliveryID string, body []byte) {
	if h.db == nil {
		replyError(w, http.StatusServiceUnavailable, "signal wait store not wired")
		return
	}
	res, err := pipeline.DeliverWebhookSignal(r.Context(), h.db, wh, deliveryID, body)
	if errors.Is(err, pipeline.ErrSignalDeliveryConflict) {
		h.logger.Warn("webhook signal: delivery conflict", "webhook_id", wh.ID)
		replyError(w, http.StatusConflict, "delivery_conflict")
		return
	}
	if err != nil {
		// Waits claimed before the failure are already durable: wake them now
		// and let the sender's retry of the same body finish the remainder.
		for _, runID := range res.RunIDs {
			if h.signals != nil {
				h.signals.Signal(runID, wh.SignalEventType, string(body))
			}
			h.resumeAfterSignal(runID)
		}
		h.logger.Error("webhook signal: durable deliver", "error", err, "webhook_id", wh.ID)
		w.Header().Set("Retry-After", webhook.IngressRetryAfterSeconds)
		replyError(w, http.StatusServiceUnavailable, "signal delivery unavailable")
		return
	}
	if !res.Duplicate {
		for _, runID := range res.RunIDs {
			if h.signals != nil {
				h.signals.Signal(runID, wh.SignalEventType, string(body))
			}
			h.resumeAfterSignal(runID)
		}
		status := "SIGNALED"
		if res.Outcome == "ignored" {
			status = "IGNORED"
			h.logger.Info("webhook signal: no matching wait", "webhook_id", wh.ID, "reason", res.Reason, "delivery_id", deliveryID)
		}
		// Operator-visible: last_status on `routine webhooks list`.
		_, _ = h.webhooks.RecordFire(r.Context(), wh.ID, "", status)
	}
	status := "DELIVERED"
	if res.Outcome == "ignored" {
		status = "IGNORED"
	}
	resp := map[string]any{"status": status, "delivered": len(res.RunIDs), "run_ids": res.RunIDs, "duplicate": res.Duplicate}
	if res.Reason != "" {
		resp["reason"] = res.Reason
	}
	if res.Retry {
		// Nothing was waiting yet and the body was not consumed: tell the
		// sender to redeliver once the wait has armed.
		resp["retry"] = true
		w.Header().Set("Retry-After", webhook.IngressRetryAfterSeconds)
		writeJSON(w, http.StatusServiceUnavailable, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// routineReceipt identifies accepted work whose pending start committed with it.
type routineReceipt struct {
	DeliveryID string
	PendingID  string
	RunID      string
	Duplicate  bool
}

// routineReceiptQuerier is what the receipt lookup needs from a *sql.DB or a
// *sql.Tx, so the same query answers the pre-gate read and the in-transaction
// conflict check.
type routineReceiptQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lookupRoutineReceipt answers "was this delivery already accepted for this
// endpoint". Nil means no: this is new work. A receipt means the sender holds
// it already. ErrDeliveryConflict means the same id arrived with a different
// body — the original record wins and the caller says so.
func lookupRoutineReceipt(
	ctx context.Context, q routineReceiptQuerier, wh *pipeline.Webhook, sourceDeliveryID, bodySHA string,
) (*routineReceipt, error) {
	var rec routineReceipt
	var recordedSHA string
	pendingIDQuery := `(SELECT p.id FROM pending_runs p WHERE p.workspace_id=routine_webhook_receipts.workspace_id AND p.run_id=routine_webhook_receipts.run_id LIMIT 1)`
	query := `SELECT id, run_id, body_sha256, ` + pendingIDQuery + ` FROM routine_webhook_receipts
      WHERE workspace_id = ? AND endpoint_id = ? AND source_delivery_id = ?`
	args := []any{wh.WorkspaceID, wh.ID, sourceDeliveryID}
	if isGitHubRoutine(ctx) {
		query = `SELECT id, run_id, body_sha256, ` + pendingIDQuery + ` FROM routine_webhook_receipts
          WHERE workspace_id = ? AND endpoint_id = ? AND (source_delivery_id = ? OR (profile = 'github' AND body_sha256 = ?))
          ORDER BY (source_delivery_id = ?) DESC LIMIT 1`
		args = append(args, bodySHA, sourceDeliveryID)
	}
	var pendingID sql.NullString
	err := q.QueryRowContext(ctx, query, args...).Scan(&rec.DeliveryID, &rec.RunID, &recordedSHA, &pendingID)
	rec.PendingID = pendingID.String
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if recordedSHA != bodySHA {
		return nil, work.ErrDeliveryConflict
	}
	rec.Duplicate = true
	return &rec, nil
}

// answerRoutineDuplicate answers a redelivery with the ORIGINAL run's id so
// retried webhooks see a stable success response. No dispatch, and no second
// attempt merely because the message arrived twice.
func (h *PipelineHandler) answerRoutineDuplicate(w http.ResponseWriter, r *http.Request, wh *pipeline.Webhook, receipt routineReceipt) {
	_, _ = h.webhooks.RecordFire(r.Context(), wh.ID, receipt.RunID, "DEDUPED")
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id":      receipt.RunID,
		"status":      "DEDUPED",
		"deduped":     true,
		"delivery_id": receipt.DeliveryID,
		"pending_id":  receipt.PendingID,
		"duplicate":   true,
	})
}

// routineDeliveryProfile records which of the two legacy routine signature
// shapes the request presented. §12 forbids converting an endpoint's
// signature behaviour without an explicit configuration change, so this only
// writes down what verified the request; it never chooses.
func routineDeliveryProfile(r *http.Request) string {
	if isGitHubRoutine(r.Context()) {
		return "github"
	}
	if r.Header.Get("X-Crewship-Timestamp") != "" {
		return "legacy-routine-ts-hmac"
	}
	return "legacy-routine-hmac"
}

func (h *PipelineHandler) acceptRoutineDelivery(
	r *http.Request, wh *pipeline.Webhook, sourceDeliveryID, runID, bodySHA string, bodyBytes int, inputs map[string]any, pipelineSlug string,
) (routineReceipt, error) {
	receipt := routineReceipt{DeliveryID: generateCUID(), RunID: runID}
	receipt.PendingID = receipt.DeliveryID
	receivedAt := time.Now().UTC()
	acceptor := &mainHandleAcceptor{db: h.db, budget: work.DefaultAcceptanceBudget}
	err := acceptor.Do(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		// Acquire the SQLite writer before the lookup, so concurrent arrivals
		// cannot both reserve the same delivery. The receipt carries its own
		// age and expiry: §6 keeps it for at least 30 days, and the retention
		// sweeper removes it after that — from then on the same identifier is
		// new work again.
		res, err := tx.ExecContext(ctx, `INSERT INTO routine_webhook_receipts
   (id, workspace_id, endpoint_id, source_delivery_id, body_sha256, run_id,
    received_at, dedup_expires_at, body_bytes, profile)
   VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			receipt.DeliveryID, wh.WorkspaceID, wh.ID, sourceDeliveryID, bodySHA, runID,
			tsformat.Format(receivedAt), tsformat.Format(pipeline.RoutineReceiptDedupExpiry(receivedAt)),
			bodyBytes, routineDeliveryProfile(r))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			expiresAt := receivedAt.Add(defaultWebhookQueueTTL)
			raw, err := json.Marshal(inputs)
			if err != nil {
				return err
			}
			_, _, err = pipeline.NewPendingRunStoreTx(tx).Enqueue(ctx, pipeline.PendingRun{
				ID: receipt.DeliveryID, WorkspaceID: wh.WorkspaceID, PipelineID: wh.TargetPipelineID, PipelineSlug: pipelineSlug,
				RunID: runID, IdempotencyKey: "routine-delivery:" + receipt.DeliveryID, InputsJSON: string(raw), FireAt: receivedAt, ExpiresAt: &expiresAt,
				PinnedVersion: wh.TargetPipelineVersion, TriggeredVia: pipeline.TriggeredViaWebhook, TriggeredByID: wh.ID,
			})
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE pending_runs SET reason_code='scheduled' WHERE id=?`, receipt.DeliveryID)
			return err
		}
		existing, err := lookupRoutineReceipt(ctx, tx, wh, sourceDeliveryID, bodySHA)
		if err != nil {
			return err
		}
		if existing == nil {
			// The INSERT reported a conflict and the SELECT found nothing:
			// the row vanished inside our own immediate transaction, which
			// cannot happen. Refuse rather than mint a receipt for nothing.
			return fmt.Errorf("routine receipt for %s disappeared inside the acceptance transaction", sourceDeliveryID)
		}
		receipt = *existing
		return nil
	})
	return receipt, err
}

func (h *PipelineHandler) resolveWebhookPipelineID(r *http.Request, workspaceID string, body *webhookRequestBody) (string, string, error) {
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

// webhookIdempotencyKey resolves the dedupe key for a webhook
// dispatch. Audit A17.2 follow-up: previously the dedupe path was
// opt-in via Idempotency-Key / X-Crewship-Event-ID headers, which
// left a replay window open for senders that don't set one (the
// majority of legacy webhooks). Auto-dedupe closes that window.
//
// Cascade:
//
//  1. Sender-provided Idempotency-Key (RFC 9110 draft).
//  2. Sender-provided X-Crewship-Event-ID (our own convention).
//  3. Synthetic sha256(token || "\x00" || signature || "\x00" || body).
//     Token salts the digest so two webhooks with the same body don't
//     collide. Signature is included so a sender that genuinely wants
//     to re-fire with the same body (e.g. test runs) can rotate the
//     signature deliberately. body is the raw payload bytes.
//
// The synthetic shape is prefix-tagged ("auto:") so an attacker who
// observes a key cannot use it as a future Idempotency-Key header to
// pre-poison dedupe -- the key would still hash differently from
// the sender-provided form.
func webhookIdempotencyKey(r *http.Request, body []byte, token string) string {
	if isGitHubRoutine(r.Context()) {
		return "github:" + r.Header.Get(profiles.HeaderGitHubDelivery)
	}
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		return k
	}
	if k := r.Header.Get("X-Crewship-Event-ID"); k != "" {
		return k
	}
	sig := r.Header.Get("X-Crewship-Signature")
	h := sha256.New()
	_, _ = h.Write([]byte(token))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(sig))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(body)
	return "auto:" + hex.EncodeToString(h.Sum(nil))
}

// tryParseJSON returns the parsed JSON object/array if the body is
// valid JSON, else returns the raw string. Most webhook bodies are
// JSON, but we don't 400 on non-JSON — the pipeline can still read
// inputs.raw if it wants the unparsed form.
func tryParseJSON(body []byte) any {
	if len(body) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(body, &v); err == nil {
		return v
	}
	return string(body)
}

// flattenHeaders converts http.Header (map[string][]string) into a
// flat string→string map for template-friendly access:
//
//	{{ inputs.headers.x_event_type }}
//
// Multi-value headers are joined with commas (the standard).
func flattenHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vs := range h {
		out[strings.ToLower(strings.ReplaceAll(k, "-", "_"))] = strings.Join(vs, ",")
	}
	return out
}

// Explicit route selection preserves the legacy endpoint's signature contract.
type githubRoutineContextKey struct{}

func isGitHubRoutine(ctx context.Context) bool {
	value, _ := ctx.Value(githubRoutineContextKey{}).(bool)
	return value
}

// FireGitHubPullRequest verifies GitHub SHA-256 deliveries for a fixed routine.
// It does not publish reviews or change the repository's review configuration.
func (h *PipelineHandler) FireGitHubPullRequest(w http.ResponseWriter, r *http.Request) {
	h.FireWebhook(w, r.WithContext(context.WithValue(r.Context(), githubRoutineContextKey{}, true)))
}

// buildWebhookInputs is the inputs map a delivery hands the routine: the
// request-derived keys (event, raw, headers) with the webhook's inputs_template
// layered on top. A template key that collides with a request-derived one is
// dropped and returned so the caller can say so. Shared by FireWebhook and
// DryRunWebhook so "Test mapping" can never disagree with a real call.
func buildWebhookInputs(templateJSON string, body []byte, header http.Header) (map[string]any, []string) {
	inputs := map[string]any{
		"event":   tryParseJSON(body),
		"raw":     string(body),
		"headers": flattenHeaders(header),
	}
	var dropped []string
	if strings.TrimSpace(templateJSON) != "" && templateJSON != "{}" {
		var tmpl map[string]any
		if err := json.Unmarshal([]byte(templateJSON), &tmpl); err == nil {
			keys := make([]string, 0, len(tmpl))
			for k := range tmpl {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if _, reserved := reservedWebhookInputKeys[k]; reserved {
					dropped = append(dropped, k)
					continue
				}
				inputs[k] = tmpl[k]
			}
		}
	}
	return inputs, dropped
}

// webhookDryRunRequest is a sample call: the JSON the sender would POST, and
// any headers the mapping reads.
type webhookDryRunRequest struct {
	Sample  json.RawMessage   `json:"sample"`
	Headers map[string]string `json:"headers"`
}

type webhookDryRunResponse struct {
	// Inputs is what the routine would receive for this sample.
	Inputs map[string]any `json:"inputs"`
	// IgnoredTemplateKeys are template keys dropped because they collide with
	// request-derived ones (event, raw, headers).
	IgnoredTemplateKeys []string `json:"ignored_template_keys"`
	// Valid is whether the routine would accept those inputs; Problem says why not.
	Valid   bool   `json:"valid"`
	Problem string `json:"problem,omitempty"`
}

// DryRunWebhook POST /workspaces/{wsId}/pipeline-webhooks/{webhookId}/test
//
// ODCH-INT-09: shows what a sample call would hand the routine, using the same
// builder and the same input gate as FireWebhook, and starts nothing: no run,
// no idempotency reservation, no fire count. It needs no signature, because it
// never leaves the server's own process and returns no secret.
func (h *PipelineHandler) DryRunWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhooks == nil {
		replyError(w, http.StatusServiceUnavailable, "pipeline_webhooks backend not wired")
		return
	}
	if !canRole(RoleFromContext(r.Context()), "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	wh, err := h.webhooks.GetByID(r.Context(), r.PathValue("webhookId"))
	if err != nil || wh.WorkspaceID != WorkspaceIDFromContext(r.Context()) {
		if err == nil || errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "webhook not found")
			return
		}
		replyError(w, http.StatusInternalServerError, "failed to load webhook")
		return
	}
	var req webhookDryRunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	sample := []byte(req.Sample)
	if len(sample) == 0 {
		sample = []byte("{}")
	}
	header := http.Header{}
	for k, v := range req.Headers {
		header.Set(k, v)
	}
	inputs, dropped := buildWebhookInputs(wh.InputsTemplateJSON, sample, header)

	out := webhookDryRunResponse{Inputs: inputs, IgnoredTemplateKeys: dropped}
	if out.IgnoredTemplateKeys == nil {
		out.IgnoredTemplateKeys = []string{}
	}
	target, err := h.store.GetByID(r.Context(), wh.TargetPipelineID)
	switch {
	case err != nil:
		out.Problem = "the target routine could not be loaded"
	case !pipeline.StatusRunnable(target.Status):
		out.Problem = "the routine is not active (awaiting approval or disabled)"
	default:
		definition := target.DefinitionJSON
		if wh.TargetPipelineVersion != nil {
			if ver, verr := h.store.GetVersion(r.Context(), wh.TargetPipelineID, *wh.TargetPipelineVersion); verr == nil {
				definition = ver.DefinitionJSON
			} else {
				out.Problem = fmt.Sprintf("the pinned version %d no longer exists", *wh.TargetPipelineVersion)
			}
		}
		if out.Problem == "" {
			if dsl, perr := pipeline.Parse([]byte(definition)); perr != nil {
				out.Problem = "the routine definition is invalid"
			} else if ierr := pipeline.ValidateFormInputs(dsl, inputs); ierr != nil {
				out.Problem = ierr.Error()
			}
		}
	}
	out.Valid = out.Problem == ""
	writeJSON(w, http.StatusOK, out)
}

// githubVerifyKeys lists the secrets a GitHub-profile delivery may be signed
// with: the current one, then the one a rotation replaced while its grace
// window is open.
func githubVerifyKeys(wh *pipeline.Webhook, now time.Time) []profiles.Key {
	secrets := wh.AcceptedSecrets(now)
	keys := make([]profiles.Key, 0, len(secrets))
	for i, s := range secrets {
		id := wh.ID
		if i > 0 {
			id += ":previous"
		}
		keys = append(keys, profiles.Key{ID: id, Secret: []byte(s)})
	}
	return keys
}

// auditPreviousSecretUse records that a delivery verified with the previous
// secret of an open rotation overlap, so operators can see when every sender
// has moved to the new one. Metadata carries no secret material.
func (h *PipelineHandler) auditPreviousSecretUse(r *http.Request, wh *pipeline.Webhook, scheme string) {
	meta := map[string]interface{}{"scheme": scheme}
	if wh.PreviousSecretExpiresAt != nil {
		meta["previous_secret_expires_at"] = wh.PreviousSecretExpiresAt.UTC().Format(time.RFC3339)
	}
	WriteAuditLog(r.Context(), h.db, nil, "webhook.previous_secret.used", "PIPELINE_WEBHOOK", wh.ID, "", wh.WorkspaceID, meta)
}
