package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// Credential rotation with grace overlap — the biggest enterprise
// differentiator on this surface (CONNECTIONS.md §7.1, MUST-add #1).
//
// GitLab's pattern: new token issued, original becomes inactive
// immediately. Crewship goes one better: configurable grace overlap
// (default 24h, range 0..7d) so dependent crews can drain in-flight
// runs that cached the old value at start.
//
// Lifecycle of a credential_rotations row:
//
//	ACTIVE   ─ rotated_at..expires_at ─→ EXPIRED (cron scrubs old_value)
//	   │
//	   └─ user clicks "End grace early" ─→ CANCELLED (handler scrubs old_value)
//
// During the ACTIVE window:
//   - credentials.encrypted_value already holds the NEW value (so all
//     fresh agent starts pick up the new key from injection time)
//   - the old value is reachable via credential_rotations.old_value and
//     is delivered to the crew sidecar beside the new one (#1882, see
//     credential_grace_delivery.go): a sidecar that boots inside the
//     window replays a request once with it when the upstream answers
//     401 to the new value. A sidecar that booted BEFORE the rotation is
//     still running on the old value and needs nothing.

const (
	// Default grace window matches the CONNECTIONS.md §7.1 wireframe
	// recommendation. Custom grace must be 0..maxGraceSeconds — a 7d
	// ceiling is a security sanity check; longer overlaps shouldn't
	// happen in practice and would defeat the point of rotation.
	defaultGraceSeconds = 24 * 60 * 60
	maxGraceSeconds     = 7 * 24 * 60 * 60

	// rotationExpiryInterval is how often the background worker
	// scans for ACTIVE rotations whose expires_at has passed and
	// scrubs old_value. 1h matches the Doppler/GitLab cron cadence
	// and is forgiving of clock skew.
	rotationExpiryInterval = 1 * time.Hour
)

type credentialRotateRequest struct {
	Value        string `json:"value"`
	GraceSeconds *int   `json:"grace_seconds"`

	// Endpoint field-level rotation (#984). For an ENDPOINT_URL credential the
	// stored value is a {baseURL,apiKey,headers} object; a caller rotating just
	// the token cannot preserve headers CLI-side (secrets are never readable),
	// so the server MERGES these fields over the decrypted existing value —
	// unspecified (nil) fields are kept. Pointers distinguish "not provided"
	// (keep) from "provided" (replace, even with an empty value to clear).
	// Present on a non-ENDPOINT_URL credential → 400 (guards a --value+--auth
	// footgun that would otherwise store a JSON blob as a bare secret).
	EndpointBaseURL *string            `json:"endpoint_base_url,omitempty"`
	EndpointToken   *string            `json:"endpoint_auth_token,omitempty"`
	EndpointHeaders *map[string]string `json:"endpoint_headers,omitempty"`
}

// hasEndpointFields reports whether the rotate request carries any endpoint
// field-merge input.
func (req *credentialRotateRequest) hasEndpointFields() bool {
	return req.EndpointBaseURL != nil || req.EndpointToken != nil || req.EndpointHeaders != nil
}

type rotationResponse struct {
	ID           string  `json:"id"`
	CredentialID string  `json:"credential_id"`
	GraceSeconds int     `json:"grace_seconds"`
	RotatedAt    string  `json:"rotated_at"`
	ExpiresAt    string  `json:"expires_at"`
	RotatedBy    string  `json:"rotated_by"`
	Status       string  `json:"status"`
	OldValueGone bool    `json:"old_value_gone"`
	CancelledAt  *string `json:"cancelled_at,omitempty"`
}

// Rotate issues a new value for a credential and starts a grace
// overlap window. The old encrypted value is moved to
// credential_rotations.old_value so the sidecar can fall back during
// in-flight runs.
//
// POST /api/v1/credentials/{credentialId}/rotate
func (h *CredentialHandler) Rotate(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Layered gate (mirrors Create): ADMIN+ passes via role; a
	// MANAGER/MEMBER holding an explicit credential.rotate capability
	// also passes — that's the "oncall user can rotate a leaked token
	// without blanket vault-add reach" grant, which the internal
	// sidecar mirror already honoured but this public route ignored.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialRotate, "credential.rotate", "credential:"+credID,
		"manage") {
		return
	}
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req credentialRotateRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	// value is optional in endpoint field-merge mode (e.g. rotating only the
	// token keeps the existing baseURL), required otherwise.
	if strings.TrimSpace(req.Value) == "" && !req.hasEndpointFields() {
		replyError(w, http.StatusBadRequest, "value required")
		return
	}
	// Per-value size cap (mirrors validateCredentialPayload on Create).
	// ENDPOINT_URL rotations get the stricter 2048-byte cap during the
	// merge below; this bounds every other type's rotated value.
	if len(req.Value) > maxCredentialValueLen {
		replyError(w, http.StatusBadRequest, credentialValueTooLongMsg)
		return
	}
	if req.EndpointToken != nil && len(*req.EndpointToken) > maxCredentialValueLen {
		replyError(w, http.StatusBadRequest, "endpoint_auth_token is too long (max 65536 bytes)")
		return
	}

	graceSec := defaultGraceSeconds
	if req.GraceSeconds != nil {
		if *req.GraceSeconds < 0 || *req.GraceSeconds > maxGraceSeconds {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("grace_seconds must be 0..%d", maxGraceSeconds),
			})
			return
		}
		graceSec = *req.GraceSeconds
	}

	// Read the current encrypted value inside the same workspace
	// scope check so cross-workspace rotation attempts 404. The
	// existing soft-delete filter applies — rotating a deleted
	// credential makes no sense.
	var oldEncrypted, credType, credStatus, credProvider string
	err := h.db.QueryRowContext(r.Context(), `
		SELECT encrypted_value, type, status, COALESCE(provider, '') FROM credentials
		WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		credID, workspaceID).Scan(&oldEncrypted, &credType, &credStatus, &credProvider)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		replyInternalError(w, h.logger, "read credential for rotate", err)
		return
	}

	// #1084 segregation-of-duties: rotate must NOT be a back door that activates
	// an agent-proposed credential still awaiting four-eyes approval. The UPDATE
	// below flips status to 'ACTIVE'; on a PENDING_APPROVAL row that would bypass
	// the second-approver gate the escalation flow enforces. Route it back there.
	if credStatus == "PENDING_APPROVAL" {
		replyError(w, http.StatusConflict,
			"credential is pending approval — approve or reject it via its escalation, not by rotating")
		return
	}

	// Type-aware rotation. Historically Rotate stored the new value opaquely —
	// fine for bare secrets, but an ENDPOINT_URL credential carries a structured
	// {baseURL,apiKey,headers} value (#961). A naive full-value rotate would
	// overwrite the whole object (dropping baseURL/headers), and the CLI cannot
	// "preserve" the token/headers because secrets are never readable. So the
	// server does a field-level MERGE over the decrypted existing value: replace
	// only the fields the request carries, keep the rest. A full-value rotate
	// (no endpoint_* fields) still validates the whole new value.
	//
	// The gate is "does this credential STORE an endpoint object", not "is its
	// type ENDPOINT_URL". An API_KEY credential whose provider takes its upstream
	// from the credential (OPENAI_COMPAT) stores exactly the same
	// {baseURL,apiKey,headers} shape, so keying on type alone sent it down the
	// else-branch below: `--endpoint-auth-token` 400'd with a message saying it
	// is not an endpoint credential, and a full-value rotate stored a bare key
	// with no validation at all — silently discarding the baseURL and leaving a
	// credential that routes nowhere.
	if credProvider == "AWS_BEDROCK" {
		replyError(w, http.StatusBadRequest, "Replace the complete Bedrock account through credential update so region, models and expiry rotate atomically")
		return
	}
	valueToStore := req.Value
	if credType == CredTypeEndpointURL || (providerNeedsEndpointValue(credProvider) && credProvider != "AWS_BEDROCK") {
		merged, msg := mergeEndpointRotateValue(&req, oldEncrypted)
		if msg != "" {
			replyError(w, http.StatusBadRequest, msg)
			return
		}
		valueToStore = merged
	} else if req.hasEndpointFields() {
		// Footgun guard: endpoint_* fields on a non-endpoint credential would
		// otherwise be ignored while a caller believes they rotated auth.
		replyError(w, http.StatusBadRequest, "endpoint_base_url/endpoint_auth_token/endpoint_headers are only valid for credentials that store an endpoint (type ENDPOINT_URL, or an OpenAI-compatible provider)")
		return
	}

	if msg := credentialValueShapeError(credType, valueToStore); msg != "" {
		replyError(w, http.StatusBadRequest, msg)
		return
	}

	newEncrypted, ok := encryptOrError(w, h.logger, "encrypt rotated value", valueToStore)
	if !ok {
		return
	}

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	expiresAt := now.Add(time.Duration(graceSec) * time.Second).Format(time.RFC3339)

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin rotate tx", err)
		return
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			h.logger.Warn("rotate tx rollback", "error", rbErr)
		}
	}()

	// The credential.rotate grant does not reach the workspace judge's own
	// credential: binding it takes OWNER/ADMIN, so replacing it does too. The
	// internal adapter stamps ADMIN, so it passes the caller's real role.
	writeRole := role
	if actual, ok := r.Context().Value(ctxCredentialWriteRole{}).(string); ok {
		writeRole = actual
	}
	if !canRole(writeRole, "manage") && !h.allowGovernanceCredentialWrite(w, r, tx, credID) {
		return
	}

	// #1053: grace_seconds=0 means "no overlap" — the caller explicitly wants
	// no fallback window, so the old ciphertext must not be retained at rest.
	// Store no old value and mark the rotation born-expired, mirroring the
	// terminal shape ExpireGracedRotations writes (status='EXPIRED',
	// old_value=''). Without this the old value would sit encrypted-at-rest
	// until the hourly expiry sweep — a data-retention window (DB backup /
	// key-compromise), even though it is never served as a fallback
	// (fallback requires expires_at>now, which grace=0 already fails). For
	// grace>0 the old value is retained for the fallback window as before.
	oldValStore := oldEncrypted
	rotStatus := "ACTIVE"
	if graceSec == 0 {
		oldValStore = ""
		rotStatus = "EXPIRED"
	}

	rotationID := generateCUID()
	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO credential_rotations (id, credential_id, old_value, grace_seconds, rotated_at, expires_at, rotated_by, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rotationID, credID, oldValStore, graceSec, nowStr, expiresAt, user.ID, rotStatus); err != nil {
		replyInternalError(w, h.logger, "insert rotation row", err)
		return
	}

	// #1062: Rotate reactivates the credential (status='ACTIVE') even if it was
	// REVOKED/EXPIRED (deleted_at NULL) by the OAuth worker or a health check.
	// This is intentional and pinned by TestSecCred_Rotate_ReactivatesRevoked:
	// rotation is the recovery path — supplying a fresh value through the
	// privileged credential.rotate capability is exactly how an operator brings
	// an upstream-revoked credential back. Soft-deleted credentials are already
	// excluded (the load above filters deleted_at IS NULL → 404).
	if _, err := tx.ExecContext(r.Context(), `
		UPDATE credentials SET encrypted_value = ?, status = 'ACTIVE', last_error = NULL,
		                       updated_at = ?
		WHERE id = ?`,
		newEncrypted, nowStr, credID); err != nil {
		replyInternalError(w, h.logger, "update credential value", err)
		return
	}

	// Audit rides the rotate tx (audit reliability): the value swap,
	// the grace-window row, and the ROTATE event commit or roll back
	// together — a rotation can never happen without its timeline row.
	if err := RecordCredentialEventTx(r.Context(), tx, credID, AuditEventRotate, "", clientIP(r),
		map[string]any{"rotation_id": rotationID, "grace_seconds": graceSec, "rotated_by": user.ID}); err != nil {
		h.logger.Error("record rotation audit event", "error", err, "credential_id", credID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit rotate tx", err)
		return
	}

	writeJSON(w, http.StatusOK, rotationResponse{
		ID:           rotationID,
		CredentialID: credID,
		GraceSeconds: graceSec,
		RotatedAt:    nowStr,
		ExpiresAt:    expiresAt,
		RotatedBy:    user.ID,
		Status:       "ACTIVE",
	})
}

// mergeEndpointRotateValue produces the new stored value for an ENDPOINT_URL
// rotation. In full-value mode (no endpoint_* fields) the whole req.Value is
// validated and returned as-is — a bare non-URL is rejected, preserving the S1
// guard. In field-merge mode the existing value is decrypted and parsed, then
// each provided field (baseURL / apiKey / headers) replaces its counterpart
// while unspecified fields are kept, so "rotate just the token" preserves the
// baseURL AND headers (and vice versa). A base URL on a different origin keeps
// neither: see below. Returns (value, "") on success or
// ("", message) with an end-user 400 message.
func mergeEndpointRotateValue(req *credentialRotateRequest, oldEncrypted string) (string, string) {
	if !req.hasEndpointFields() {
		if msg := validateEndpointURLForWrite(req.Value); msg != "" {
			return "", msg
		}
		return req.Value, ""
	}

	base, key, headers, perr := "", "", map[string]string(nil), error(nil)
	if dec, err := encryption.Decrypt(oldEncrypted); err == nil {
		base, key, headers, perr = parseEndpointValue(dec)
	} else {
		perr = err
	}
	// A parse/decrypt failure means we have no existing baseURL to keep. That's
	// only recoverable if the caller supplies a new baseURL in this rotate.
	if perr != nil && req.EndpointBaseURL == nil {
		return "", "cannot merge endpoint fields: the existing value is unreadable; include the base URL (--value) to rewrite it"
	}

	if req.EndpointBaseURL != nil {
		newBase := strings.TrimSpace(*req.EndpointBaseURL)
		// A new host is a new recipient. The stored token and headers were
		// given to the old one, and nobody can read them back, so they never
		// follow the URL: the caller sends them again or clears them.
		if perr == nil && mcpEndpointOrigin(newBase) != mcpEndpointOrigin(base) {
			if key != "" && req.EndpointToken == nil {
				return "", "the new base URL points at a different host, so endpoint_auth_token must be sent in the same request (empty to clear it)"
			}
			if len(headers) > 0 && req.EndpointHeaders == nil {
				return "", "the new base URL points at a different host, so endpoint_headers must be sent in the same request (empty to clear them)"
			}
		}
		base = newBase
	}
	if req.EndpointToken != nil {
		key = *req.EndpointToken
	}
	if req.EndpointHeaders != nil {
		headers = *req.EndpointHeaders
	}

	merged, err := buildEndpointValue(base, key, headers)
	if err != nil {
		return "", "could not build the merged endpoint value"
	}
	if msg := validateEndpointURLForWrite(merged); msg != "" {
		return "", msg
	}
	return merged, ""
}

// ListRotations returns the rotation history for a credential —
// powers the Settings tab in the detail Sheet.
//
// GET /api/v1/credentials/{credentialId}/rotations
func (h *CredentialHandler) ListRotations(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())

	// #1066: apply the same role/visibility filter the credential Get
	// handler uses. Rotation metadata (timestamps/status/rotated_by) is
	// still sensitive, so a member who can't see the credential must not
	// read its history — a non-visible credential 404s exactly like Get.
	visFilter, visArgs := credentialVisibilityFilter(role, user)
	args := append([]any{credID, workspaceID}, visArgs...)

	var exists string
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT c.id FROM credentials c WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL `+visFilter,
		args...).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		replyInternalError(w, h.logger, "rotations: check credential exists", err)
		return
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT id, credential_id, grace_seconds, rotated_at, expires_at, COALESCE(rotated_by, ''), status,
		       (CASE WHEN status IN ('EXPIRED','CANCELLED') THEN 1 ELSE 0 END) AS old_value_gone
		FROM credential_rotations
		WHERE credential_id = ?
		ORDER BY rotated_at DESC`, credID)
	if err != nil {
		replyInternalError(w, h.logger, "list rotations", err)
		return
	}
	defer rows.Close()

	out := []rotationResponse{}
	for rows.Next() {
		var rot rotationResponse
		var oldGone int
		if err := rows.Scan(&rot.ID, &rot.CredentialID, &rot.GraceSeconds, &rot.RotatedAt,
			&rot.ExpiresAt, &rot.RotatedBy, &rot.Status, &oldGone); err != nil {
			replyInternalError(w, h.logger, "list rotations: scan", err)
			return
		}
		rot.OldValueGone = oldGone != 0
		out = append(out, rot)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list rotations: iterate", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CancelRotation ends an ACTIVE grace overlap immediately, scrubbing
// old_value. EXPIRED/CANCELLED rotations are no-ops (idempotent 200).
//
// DELETE /api/v1/credential-rotations/{rotationId}
func (h *CredentialHandler) CancelRotation(w http.ResponseWriter, r *http.Request) {
	rotationID := r.PathValue("rotationId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	callerUserID := ""
	if u := UserFromContext(r.Context()); u != nil {
		callerUserID = u.ID
	}

	// Same layered gate as Rotate: ending a grace window early is part
	// of the rotation lifecycle, so the same credential.rotate
	// capability covers it.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialRotate, "credential.rotation.cancel", "rotation:"+rotationID,
		"manage") {
		return
	}

	// Workspace isolation: walk credential_id back to the workspace
	// before we touch anything. A 404 here also covers the case
	// where rotationID belongs to another workspace.
	var status, rotCredID string
	err := h.db.QueryRowContext(r.Context(), `
		SELECT cr.status, cr.credential_id FROM credential_rotations cr
		JOIN credentials c ON c.id = cr.credential_id
		WHERE cr.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`,
		rotationID, workspaceID).Scan(&status, &rotCredID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Rotation not found")
			return
		}
		replyInternalError(w, h.logger, "read rotation status", err)
		return
	}

	// Already terminal — no-op. Returning 200 here matches the GitLab
	// "already revoked" semantics and avoids racing two cancels.
	if status != "ACTIVE" {
		writeJSON(w, http.StatusOK, map[string]string{"status": status, "message": "rotation already terminal"})
		return
	}

	if _, err := h.db.ExecContext(r.Context(), `
		UPDATE credential_rotations
		SET status = 'CANCELLED', old_value = ''
		WHERE id = ? AND status = 'ACTIVE'`, rotationID); err != nil {
		replyInternalError(w, h.logger, "cancel rotation", err)
		return
	}

	// #1052: ending the grace window early destroys the fallback secret
	// (old_value scrubbed). Rotate records ROTATE and Delete records REVOKE,
	// but cancel wrote nothing — the timeline silently omitted a
	// security-relevant secret destruction. Record it (there is no dedicated
	// CANCEL event type; REVOKE with a rotation_cancelled marker is the
	// closest fit and keeps the forensic "when did the fallback go away"
	// answerable). Best-effort: the cancel already succeeded.
	recordCredentialEventBestEffort(r.Context(), h.db, h.logger, rotCredID, AuditEventRevoke, "", clientIP(r),
		map[string]any{"rotation_id": rotationID, "rotation_cancelled": true, "old_value_scrubbed": true})

	writeJSON(w, http.StatusOK, map[string]string{"status": "CANCELLED"})
}

// ExpireGracedRotations scans for ACTIVE rotations whose expires_at
// has passed and transitions them to EXPIRED, scrubbing old_value.
// Called both by the background worker and (for tests) directly.
//
// Returns the number of rotations transitioned.
func ExpireGracedRotations(ctx context.Context, db *sql.DB, logger *slog.Logger) (int, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := db.ExecContext(ctx, `
		UPDATE credential_rotations
		SET status = 'EXPIRED', old_value = ''
		WHERE status = 'ACTIVE' AND expires_at <= ?`, now)
	if err != nil {
		return 0, fmt.Errorf("expire graced rotations: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 && logger != nil {
		logger.Info("expired graced rotations", "count", n)
	}
	return int(n), nil
}

// StartCredentialRotationExpiryWorker runs ExpireGracedRotations
// every rotationExpiryInterval. Mirrors the StartRegistrySyncWorker
// pattern: graceful shutdown via stop channel + WaitGroup.
//
// Run an immediate pass on startup so any rotations whose grace
// expired while the server was down are scrubbed before we begin
// accepting traffic.
func StartCredentialRotationExpiryWorker(db *sql.DB, logger *slog.Logger, stop <-chan struct{}, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx := context.Background()
		if _, err := ExpireGracedRotations(ctx, db, logger); err != nil {
			logger.Warn("initial rotation expiry pass", "error", err)
		}
		ticker := time.NewTicker(rotationExpiryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if _, err := ExpireGracedRotations(ctx, db, logger); err != nil {
					logger.Warn("rotation expiry tick", "error", err)
				}
			}
		}
	}()
}

// (clientIP lives in nextauth.go; reused here for the audit IP field)
