package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Retired material is checked after the audit append as well as by the
// native scrub triggers. Keep the runtime column predicate in one place.
const retiredCredentialErasedMaterialSQL = `COALESCE(encrypted_value,'')='' AND
            COALESCE(oauth_resource,'')='' AND
            COALESCE(oauth_issuer,'')='' AND
            COALESCE(encrypted_refresh_token,'')='' AND
            COALESCE(oauth_client_secret_enc,'')='' AND
            COALESCE(oauth_refresh_token_enc,'')='' AND
            COALESCE(username,'')='' AND
            COALESCE(account_email,'')='' AND
            COALESCE(account_label,'')='' AND
            COALESCE(description,'')='' AND
            COALESCE(last_error,'')='' AND
            COALESCE(last_used_ips,'')='' AND
            COALESCE(tags,'')='' AND
            COALESCE(oauth_client_id,'')='' AND
            COALESCE(oauth_auth_url,'')='' AND
            COALESCE(oauth_token_url,'')='' AND
            COALESCE(oauth_scopes,'')='' AND
            COALESCE(oauth_token_expires_at,'')='' AND
            COALESCE(token_expires_at,'')=''`

// Credential audit & last-used signal — backs the row-level "is this
// credential still in use?" affordance plus the inline Audit tab in
// the detail Sheet (CONNECTIONS.md §4.2, §4.3).
//
// Two persistence layers cooperate:
//  1. credentials.last_used_at + credentials.last_used_ips — denormalised
//     snapshot for fast list-row rendering. Updated on every USE event,
//     debounced at the call site (sidecar) to avoid burning writes on
//     hot credentials.
//  2. credential_audit — full event timeline (USE, ROTATE, TEST,
//     REVOKE, DETECTED). Append-only.

const (
	// Ringbuffer cap for credentials.last_used_ips. Matches GitLab's
	// "last 5 IPs" UX pattern referenced in CONNECTIONS.md §3.5; the
	// schema stores a JSON array TEXT, the cap is enforced here in Go.
	lastUsedIPRingSize = 5

	// Default page size for the audit timeline endpoint. The Doppler
	// inline drawer pattern that we're cribbing renders 50 events at
	// a time and lazy-loads on scroll.
	auditDefaultLimit = 50
	auditMaxLimit     = 500
)

// CredentialAuditEvent is the supported set of event_type values.
// Validated in RecordCredentialEvent — the column itself is
// schema-free so adding a new event class never requires a migration.
type CredentialAuditEvent string

const (
	// Keeper policy decision, never proof of authentication or USE.
	AuditEventKeeperDecision CredentialAuditEvent = "KEEPER_DECISION"
	AuditEventUse            CredentialAuditEvent = "USE"
	// File delivery is not proof of a successful authentication.
	AuditEventDelivered CredentialAuditEvent = "DELIVERED"
	// Proxy admission is an allowed attempt, not a forwarded request or
	// successful upstream authentication. It never updates last_used_at.
	AuditEventProxyAdmitted CredentialAuditEvent = "PROXY_ADMITTED"
	AuditEventRotate        CredentialAuditEvent = "ROTATE"
	AuditEventTest          CredentialAuditEvent = "TEST"
	AuditEventRevoke        CredentialAuditEvent = "REVOKE"
	AuditEventDetected      CredentialAuditEvent = "DETECTED"
	AuditEventCreated       CredentialAuditEvent = "CREATED"
	// Approval lifecycle for agent-proposed credentials (v119): an agent
	// proposes a credential (CREATED, status PENDING_APPROVAL) and a human
	// then APPROVED it (→ ACTIVE) or REJECTED it (→ soft-deleted).
	AuditEventApproved CredentialAuditEvent = "APPROVED"
	AuditEventRejected CredentialAuditEvent = "REJECTED"
	// AuditEventLeased (#1373): the credential's grant to an agent was
	// (re-)issued as a short-lived lease — by an operator's explicit --ttl, or
	// automatically on a Keeper ALLOW / escalation approve when the workspace
	// has auto_lease_seconds configured. The metadata carries the source, the
	// resulting expiry and the authorising request id, so "why did this
	// credential stop working at 14:32?" is answerable from the timeline.
	AuditEventLeased CredentialAuditEvent = "LEASED"
	// AuditEventReveal (PRD-CREDENTIALS-V2-2026 §2.6 L4): the plaintext
	// was disclosed to a human through POST /credentials/{id}/reveal.
	//
	// This table is NOT the authoritative record of a reveal — it has no
	// hash chain, so a row can be deleted without trace. The tamper-evident
	// copy lives in internal/journal as credential.revealed and its write
	// is a precondition of the disclosure. This row exists so the reveal
	// shows up in the credential detail Sheet's timeline alongside every
	// other event on the same credential, which is where an operator
	// actually looks first.
	//
	// Metadata carries who/why/classification and the journal entry id that
	// anchors it to the chain. Never the value.
	AuditEventReveal CredentialAuditEvent = "REVEAL"
	// AuditEventRefresh (docs/prd/provider-logins.md §5.7): the server
	// renewed a provider login's access token from its sealed refresh
	// token — by the monitor, before a run start, or on request. Metadata
	// carries the trigger, the outcome and the new expiry; never a token.
	AuditEventRefresh CredentialAuditEvent = "REFRESH"

	// AuditEventReattributed (#2308): an Art. 17 erasure handed the
	// credential's created_by to a custodian because the human who
	// created it was erased and the column is NOT NULL. Metadata carries
	// the gdpr_actions id and the custodian; never the erased subject.
	// See admin_gdpr_erase_identity.go, "Credentials".
	AuditEventReattributed CredentialAuditEvent = "REATTRIBUTED"

	// AuditEventMoved: the credential was filed in, moved between or taken out
	// of a Vault folder. Metadata carries the two folder ids; never the value.
	AuditEventMoved CredentialAuditEvent = "MOVED"

	// AuditEventAllowedHosts (#5045): a person set, changed or cleared the
	// credential's approved hosts. Metadata carries the action
	// (set|changed|cleared), the previous and new lists and the actor; never
	// the value.
	AuditEventAllowedHosts CredentialAuditEvent = "ALLOWED_HOSTS_CHANGED"

	// AuditEventDeliveryDecision (credentials v2, creddelivery.Decide): a
	// delivery path asked whether a credential part may reach a consumer and
	// the answer was worth a trace — an admin or system EXCEPTION delivered in
	// plaintext, a refusal enforced before decryption, a handle_only/refresh
	// part withheld, or (delivery-v2 flag off) a refusal only warned about.
	// Metadata carries outcome, mode, reason, part, consumer and purpose;
	// never the value.
	AuditEventDeliveryDecision CredentialAuditEvent = "DELIVERY_DECISION"
	// AuditEventAgentDeliveryException (credentials PRD 1.0 M-04): an admin
	// approved or withdrew the plaintext exception for agent delivery.
	// Metadata carries the action (set|changed|cleared), the reason, the
	// previous reason and the actor; never the value.
	AuditEventAgentDeliveryException CredentialAuditEvent = "AGENT_DELIVERY_EXCEPTION"

	// AuditEventMCPBinding records a decision to put the credential on an
	// agent's MCP binding (allowed or refused, with the caller's role),
	// mcp_binding_authz.go.
	AuditEventMCPBinding CredentialAuditEvent = "MCP_BINDING"

	// AuditEventRunRejected: the model provider answered a run with 401
	// while this credential was the agent's model credential
	// (run_credential_rejected.go). Metadata carries the run id, the status
	// and the fingerprint of the stored value; never the value or the
	// provider's text.
	AuditEventRunRejected CredentialAuditEvent = "RUN_REJECTED"

	// AuditEventAccessChanged records a change of who receives the credential
	// or under which Keeper tier: its scope, crews, type or tier (PATCH), a
	// slot binding, or an agent assignment. Metadata carries the action, the
	// old and new values and the actor.
	AuditEventAccessChanged CredentialAuditEvent = "ACCESS_CHANGED"

	// AuditEventFieldChanged records a custom field written or removed.
	// Metadata carries the key, never the value.
	AuditEventFieldChanged CredentialAuditEvent = "FIELD_CHANGED"
)

var validAuditEvents = map[CredentialAuditEvent]struct{}{
	AuditEventKeeperDecision: {},
	AuditEventUse:            {},
	AuditEventDelivered:      {},
	AuditEventProxyAdmitted:  {},
	AuditEventRotate:         {},
	AuditEventTest:           {},
	AuditEventRevoke:         {},
	AuditEventDetected:       {},
	AuditEventCreated:        {},
	AuditEventApproved:       {},
	AuditEventRejected:       {},
	AuditEventLeased:         {},
	AuditEventReveal:         {},
	AuditEventRefresh:        {},

	AuditEventReattributed: {},
	AuditEventMoved:        {},

	AuditEventAllowedHosts: {},

	AuditEventDeliveryDecision:       {},
	AuditEventAgentDeliveryException: {},
	AuditEventMCPBinding:             {},
	AuditEventRunRejected:            {},
	AuditEventAccessChanged:          {},
	AuditEventFieldChanged:           {},
}

// credentialAuditDropped counts audit events that a best-effort call
// site failed to persist (see recordCredentialEventBestEffort). The
// mutation the event describes already succeeded, so the row is gone
// for good — this counter is the "lost compliance event" signal for
// those call sites, exposed on /metrics as
// crewshipd_credential_audit_dropped_total.
var credentialAuditDropped atomic.Int64

// CredentialAuditDroppedTotal returns the number of credential audit
// events dropped by best-effort writers since process start. Read by
// the /metrics handler in internal/server.
func CredentialAuditDroppedTotal() int64 {
	return credentialAuditDropped.Load()
}

// auditExecer is the subset of *sql.DB / *sql.Tx the audit writers
// need — lets RecordCredentialEventTx ride a caller-owned transaction
// while RecordCredentialEvent keeps managing its own.
type auditExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RecordCredentialEventTx appends one row to credential_audit — and,
// for USE events, refreshes the denormalised last_used_at +
// last_used_ips snapshot — using the CALLER's transaction. Commit and
// rollback stay with the caller: a mutation handler that already runs
// in a tx includes its audit row atomically, so the timeline can never
// silently miss an event the mutation succeeded for (audit fails →
// whole mutation rolls back).
//
// ip is optional — empty string is stored as NULL. metadata is
// optional — pass nil for events whose type alone is sufficient.
func RecordCredentialEventTx(
	ctx context.Context,
	tx auditExecer,
	credentialID string,
	event CredentialAuditEvent,
	agentID string,
	ip string,
	metadata map[string]any,
) error {
	if _, ok := validAuditEvents[event]; !ok {
		return fmt.Errorf("invalid audit event %q", event)
	}
	if credentialID == "" {
		return errors.New("credentialID required")
	}

	var metaJSON sql.NullString
	if len(metadata) > 0 {
		raw, err := json.Marshal(metadata)
		if err != nil {
			return fmt.Errorf("marshal audit metadata: %w", err)
		}
		metaJSON = sql.NullString{Valid: true, String: string(raw)}
	}

	var agentArg sql.NullString
	if agentID != "" {
		agentArg = sql.NullString{Valid: true, String: agentID}
	}

	var ipArg sql.NullString
	if ip != "" {
		ipArg = sql.NullString{Valid: true, String: ip}
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// workspace_id is derived from the credential in the same statement
	// rather than taken as a parameter. Two reasons: no caller has to know
	// the workspace to write an audit row (there are a dozen call sites and
	// several only hold a credential id), and the column physically cannot
	// disagree with the credential it describes — which is the failure a
	// denormalised tenant column invites. See the migration
	// 20260810153104_credential_audit_workspace_scope for why the column
	// exists at all.
	var workspace sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM credentials WHERE id=?`, credentialID).Scan(&workspace); err != nil {
		return fmt.Errorf("insert audit row: read credential workspace: %w", err)
	}
	eventID := generateCUID()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, agent_id, ip_address, metadata_json, occurred_at)
		VALUES (?, ?, (SELECT workspace_id FROM credentials WHERE id = ?), ?, ?, ?, ?, ?)`,
		eventID, credentialID, credentialID, string(event), agentArg, ipArg, metaJSON, now)
	if err != nil {
		return fmt.Errorf("insert audit row: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("insert audit row not acknowledged: affected=%d error=%v", n, err)
	}

	var acknowledged bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credential_audit
	 WHERE id=? AND credential_id=? AND workspace_id IS ? AND event_type=?
	 AND agent_id IS ? AND ip_address IS ? AND metadata_json IS ? AND occurred_at=?)`,
		eventID, credentialID, workspace, string(event), agentArg, ipArg, metaJSON, now).Scan(&acknowledged); err != nil {
		return fmt.Errorf("verify audit row: %w", err)
	}
	if !acknowledged {
		return errors.New("audit row was removed or changed before acknowledgement")
	}

	// USE events refresh the denormalised snapshot. ROTATE/TEST/etc.
	// don't — they describe lifecycle changes, not actual usage. The
	// 5-state status taxonomy's Stale check (last_used_at < now-90d)
	// must reflect real usage to be meaningful.
	if event == AuditEventUse {
		if err := pushLastUsedIP(ctx, tx, credentialID, ip, now); err != nil {
			return err
		}
	}

	return nil
}

// RecordCredentialEvent appends one row to credential_audit and, when
// event is USE, also refreshes the denormalised last_used_at +
// last_used_ips on credentials.
//
// Callers provide the full context. ip is optional — empty string is
// stored as NULL. metadata is optional — pass nil for events whose
// type alone is sufficient.
//
// The whole operation runs in a single transaction so the row-level
// snapshot can never drift from the timeline (e.g. last_used_at
// pointing at an event that wasn't actually persisted). Mutation
// handlers that already run in their own transaction should call
// RecordCredentialEventTx inside it instead, so the audit row commits
// or rolls back together with the mutation.
func RecordCredentialEvent(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	credentialID string,
	event CredentialAuditEvent,
	agentID string,
	ip string,
	metadata map[string]any,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit tx: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) && logger != nil {
			logger.Warn("audit tx rollback", "error", rbErr)
		}
	}()

	if err := RecordCredentialEventTx(ctx, tx, credentialID, event, agentID, ip, metadata); err != nil {
		return err
	}

	return tx.Commit()
}

// recordCredentialEventBestEffort persists an audit event for a
// mutation that has ALREADY committed (no surrounding tx to ride). A
// failure never propagates to the caller — the mutation is done and
// must not be reported as failed — but it is counted in
// credentialAuditDropped and logged under the stable event name
// "credential_audit_write_failed" so operators can alarm on lost
// compliance events instead of grepping for free-form Warn lines.
func recordCredentialEventBestEffort(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	credentialID string,
	event CredentialAuditEvent,
	agentID string,
	ip string,
	metadata map[string]any,
) {
	if err := RecordCredentialEvent(ctx, db, logger, credentialID, event, agentID, ip, metadata); err != nil {
		credentialAuditDropped.Add(1)
		if logger != nil {
			logger.Warn("credential_audit_write_failed",
				"event", string(event),
				"credential_id", credentialID,
				"error", err,
			)
		}
	}
}

// pushLastUsedIP updates credentials.last_used_at and pushes the IP
// onto the front of last_used_ips, capping the ringbuffer at
// lastUsedIPRingSize. A repeat IP is moved to the front (so the list
// always reads "5 most recent unique IPs in order"). NULL/empty IPs
// are skipped — last_used_at still updates so the Stale check works.
func pushLastUsedIP(ctx context.Context, tx auditExecer, credentialID, ip, now string) error {
	if ip == "" {
		_, err := tx.ExecContext(ctx, `UPDATE credentials SET last_used_at = ? WHERE id = ?`, now, credentialID)
		return err
	}

	var existing sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT last_used_ips FROM credentials WHERE id = ?`, credentialID).Scan(&existing); err != nil {
		return fmt.Errorf("read last_used_ips: %w", err)
	}

	ips := []string{}
	if existing.Valid && strings.TrimSpace(existing.String) != "" {
		_ = json.Unmarshal([]byte(existing.String), &ips)
	}

	// Move-to-front semantics: drop any prior occurrence of this IP,
	// prepend, then truncate to the cap.
	out := []string{ip}
	for _, prev := range ips {
		if prev == ip {
			continue
		}
		out = append(out, prev)
		if len(out) >= lastUsedIPRingSize {
			break
		}
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("marshal last_used_ips: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE credentials SET last_used_at = ?, last_used_ips = ? WHERE id = ?`,
		now, string(raw), credentialID)
	return err
}

// parseLastUsedIPs unmarshals the credentials.last_used_ips TEXT
// column (JSON array) into a Go slice. Defensive against malformed
// JSON — returns []string{} so the response field is always present
// as an array, never null. Used by both List and Get handlers.
func parseLastUsedIPs(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return []string{}
	}
	var ips []string
	if err := json.Unmarshal([]byte(raw.String), &ips); err != nil {
		return []string{}
	}
	return ips
}

// parseTags unmarshals credentials.tags into a slice. NULL/empty/
// malformed all collapse to []string{} so callers don't have to
// branch.
func parseTags(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return []string{}
	}
	var tags []string
	if err := json.Unmarshal([]byte(raw.String), &tags); err != nil {
		return []string{}
	}
	return tags
}

const (
	maxCredentialTags      = 8
	maxCredentialTagLength = 32
)

// credentialTagsProblem says why a list somebody sent cannot be stored whole,
// or "". Writers ask before normaliseTags, which would drop the rest silently.
func credentialTagsProblem(in []string) string {
	tags := distinctTags(in)
	for _, t := range tags {
		if utf8.RuneCountInString(t) > maxCredentialTagLength {
			return fmt.Sprintf("a tag can have up to %d characters; %q is longer", maxCredentialTagLength, string([]rune(t)[:maxCredentialTagLength])+"…")
		}
	}
	if len(tags) > maxCredentialTags {
		return fmt.Sprintf("a credential can have up to %d different tags; got %d", maxCredentialTags, len(tags))
	}
	return ""
}

// credentialTagsIn reads the tags of a PATCH body; anything but a list is none.
func credentialTagsIn(raw any) []string {
	list, _ := raw.([]any)
	var tags []string
	for _, v := range list {
		if s, ok := v.(string); ok {
			tags = append(tags, s)
		}
	}
	return tags
}

// normaliseTags trims, lowercases, dedupes, and caps the tag list to
// keep storage predictable. Empty input → nil so the column stays
// NULL rather than "[]"-as-text.
func normaliseTags(in []string) []string {
	var out []string
	for _, t := range distinctTags(in) {
		if utf8.RuneCountInString(t) > maxCredentialTagLength {
			continue
		}
		out = append(out, t)
		if len(out) >= maxCredentialTags {
			break
		}
	}
	return out
}

// distinctTags is the whole list in its stored form, over the limits too:
// what is compared must not lose a tag that is there.
func distinctTags(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, t := range in {
		t = strings.TrimSpace(strings.ToLower(t))
		if _, ok := seen[t]; ok || t == "" {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// encodeTagsJSON serialises a slice for the credentials.tags column.
// Returns ("", false) for empty input so callers can write SQL NULL.
func encodeTagsJSON(tags []string) (string, bool) {
	tags = normaliseTags(tags)
	if len(tags) == 0 {
		return "", false
	}
	b, err := json.Marshal(tags)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// auditEventResponse is the shape returned by the audit list endpoint.
// metadata_json is exposed as a parsed object so the FE doesn't need
// to second-parse the embedded JSON string.
type auditEventResponse struct {
	ID         string         `json:"id"`
	EventType  string         `json:"event_type"`
	AgentID    *string        `json:"agent_id"`
	IPAddress  *string        `json:"ip_address"`
	Metadata   map[string]any `json:"metadata"`
	OccurredAt string         `json:"occurred_at"`

	// Who did it, resolved once here rather than guessed per surface.
	//
	// The actor was recorded in two different shapes and, within metadata,
	// under five different keys — `agent_id` for a sidecar read, then
	// `revealed_by` / `rotated_by` / `created_by` / `approved_by` /
	// `rejected_by` for the human paths. A console reading the timeline could
	// therefore say WHAT happened and not WHO, which is the first question
	// asked of an audit log and the whole point of keeping one.
	//
	// ActorKind is "agent", "user", "crew" or "system". "crew" is a sidecar
	// fetch, which serves a container rather than one agent; "system" is the
	// honest answer for a row nobody signed, not a placeholder for a lookup we
	// skipped.
	ActorKind string `json:"actor_kind"`
	// ActorID is the agent id or the user id. Empty for "system", and it is
	// what an avatar is keyed by.
	ActorID string `json:"actor_id"`
	// ActorName is the agent's name or the user's full name (falling back to
	// their email). Empty when the actor is known by id but no longer exists —
	// a deleted agent still did the thing, so the row keeps its id.
	ActorName string `json:"actor_name"`
}

// auditActorMetadataKeys are the metadata keys that have been used to record
// the human behind an event, newest convention first.
//
// One list, in one place, because the alternative is every reader inventing
// its own — and a reader that has not heard of `rejected_by` silently reports
// a rejection as unattributed.
var auditActorMetadataKeys = []string{
	"revealed_by", "rotated_by", "created_by", "approved_by",
	"rejected_by", "updated_by", "deleted_by", "actor_id",
}

// resolveAuditActor decides who an event belongs to.
//
// Agent wins over metadata: the column is a foreign key the database enforces,
// while the metadata keys are free-form and, on an agent-driven path, may
// carry the operator who set the automation up rather than the actor.
func resolveAuditActor(agentID *string, metadata map[string]any) (kind, id string) {
	if agentID != nil && *agentID != "" {
		return "agent", *agentID
	}
	for _, key := range auditActorMetadataKeys {
		if v, ok := metadata[key].(string); ok && v != "" {
			return "user", v
		}
	}
	// A sidecar fetch has no agent — it serves a whole container — but it does
	// have the crew that owns it, and "the platform crew's container read this"
	// is an answer where "system" is only an admission.
	//
	// Gated on the marker, not on crew_id alone: plenty of events could carry a
	// crew id as SCOPE rather than as actor, and attributing one of those to a
	// crew would be a confident wrong answer where "system" was merely a dull
	// right one.
	if src, _ := metadata["source"].(string); src == "sidecar_fetch" {
		if v, ok := metadata["crew_id"].(string); ok && v != "" {
			return "crew", v
		}
	}
	return "system", ""
}

// AuditTimeline returns the most recent N audit events for a single
// credential. Backs the Audit tab in the detail Sheet.
//
// GET /api/v1/credentials/{credentialId}/audit?limit=50
func (h *CredentialHandler) AuditTimeline(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	credentialID := r.PathValue("credentialId")
	role := RoleFromContext(r.Context())

	// Audit reveals IPs of admin actions (rotate, test, revoke) — that's
	// forensic data, not for VIEWER/MEMBER eyes. Anyone who can update
	// credentials can read their audit; below that, 403.
	if !canRole(role, "update") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Workspace isolation: a missing or cross-workspace credential
	// must 404 the same way the rest of the credential handlers do,
	// rather than leak existence via a 200 with empty timeline.
	var exists string
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT id FROM credentials
		WHERE id = ? AND workspace_id = ?`, // audit is forensic — must survive soft-delete (REVOKE is written after deleted_at is set)
		credentialID, workspaceID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		replyInternalError(w, h.logger, "audit: check credential exists", err)
		return
	}

	limit := auditDefaultLimit
	if l := r.URL.Query().Get("limit"); l != "" {
		var n int
		if _, err := fmt.Sscanf(l, "%d", &n); err == nil && n > 0 && n <= auditMaxLimit {
			limit = n
		}
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT id, event_type, agent_id, ip_address, metadata_json, occurred_at
		FROM credential_audit
		WHERE credential_id = ?
		ORDER BY occurred_at DESC, id DESC
		LIMIT ?`, credentialID, limit)
	if err != nil {
		replyInternalError(w, h.logger, "query credential audit", err)
		return
	}
	defer rows.Close()

	out := []auditEventResponse{}
	for rows.Next() {
		var e auditEventResponse
		var rawMeta sql.NullString
		if err := rows.Scan(&e.ID, &e.EventType, &e.AgentID, &e.IPAddress, &rawMeta, &e.OccurredAt); err != nil {
			h.logger.Error("scan credential audit", "error", err)
			continue
		}
		if rawMeta.Valid && rawMeta.String != "" {
			_ = json.Unmarshal([]byte(rawMeta.String), &e.Metadata)
		}
		e.ActorKind, e.ActorID = resolveAuditActor(e.AgentID, e.Metadata)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (credential audit)", err)
		return
	}
	h.nameAuditActors(r.Context(), out)

	writeJSON(w, http.StatusOK, out)
}

// nameAuditActors fills ActorName in place, one query per actor kind for the
// whole page rather than one per row.
//
// A name that cannot be resolved is left empty rather than replaced with the
// id: the id is already on the row, and printing it twice under a heading that
// says "name" is how a console starts asserting that somebody is called
// "cmslzgmw9000eaf679312". The caller decides what to show instead.
func (h *CredentialHandler) nameAuditActors(ctx context.Context, events []auditEventResponse) {
	agentIDs := map[string]struct{}{}
	userIDs := map[string]struct{}{}
	crewIDs := map[string]struct{}{}
	for _, e := range events {
		switch e.ActorKind {
		case "agent":
			agentIDs[e.ActorID] = struct{}{}
		case "user":
			userIDs[e.ActorID] = struct{}{}
		case "crew":
			crewIDs[e.ActorID] = struct{}{}
		}
	}

	names := map[string]string{}
	h.collectNames(ctx, names, agentIDs,
		"SELECT id, name FROM agents WHERE id IN (%s)")
	h.collectNames(ctx, names, userIDs,
		"SELECT id, COALESCE(NULLIF(full_name, ''), email) FROM users WHERE id IN (%s)")
	h.collectNames(ctx, names, crewIDs,
		"SELECT id, name FROM crews WHERE id IN (%s)")

	for i := range events {
		if n, ok := names[events[i].ActorID]; ok {
			events[i].ActorName = n
		}
	}
}

// collectNames runs one id → name lookup and merges it into `into`. A failed
// query leaves the names unresolved, which the timeline renders as an
// unattributed row — never as a wrong attribution.
func (h *CredentialHandler) collectNames(
	ctx context.Context, into map[string]string, ids map[string]struct{}, queryFmt string,
) {
	if len(ids) == 0 {
		return
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	rows, err := h.db.QueryContext(ctx, fmt.Sprintf(queryFmt, sqlPlaceholders(len(args))), args...)
	if err != nil {
		h.logger.Error("audit: resolve actor names", "error", err, "n", len(args))
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var name sql.NullString
		if err := rows.Scan(&id, &name); err != nil {
			h.logger.Error("audit: scan actor name", "error", err)
			continue
		}
		if name.Valid && name.String != "" {
			into[id] = name.String
		}
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("audit: iterate actor names", "error", err)
	}
}
