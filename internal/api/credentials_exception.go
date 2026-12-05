package api

// Admin-approved plaintext exception for agent delivery (credentials PRD 1.0
// §1 "Výjimka", D3, M-03, M-04).
//
// PUT    /api/v1/credentials/{credentialId}/agent-delivery/exception  {"reason": "..."}
// DELETE /api/v1/credentials/{credentialId}/agent-delivery/exception
//
// An exception says: this credential has no protected path, and an admin
// accepts that the agent's process receives it in plaintext, for the stated
// reason. It is the only way a REFUSED credential becomes deliverable to an
// agent env, file or stdio MCP server once delivery v2 is enforced.
//
// WHO. OWNER or ADMIN (route declared roleManage, re-checked here), acting as
// a person: a run token, a scoped CLI token or an internal token cannot
// approve an exception for itself.
//
// WHAT IS REFUSED. A SEALED credential can never become an exception (M-03):
// 422. A handle_only credential is by definition never delivered as a value:
// 422. A missing or blank reason: 400.
//
// AUDIT. Setting, changing and clearing write a credential_audit row in the
// same transaction as the change (an unrecordable change is refused) and an
// audit_logs row after commit. A write that changes nothing is not an event.

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// agentDeliveryReasonMax bounds the stored reason; it is shown in lists.
const agentDeliveryReasonMax = 1000

type agentDeliveryExceptionRequest struct {
	Reason *string `json:"reason"`
}

type agentDeliveryExceptionResponse struct {
	CredentialID   string `json:"credential_id"`
	AgentDelivery  string `json:"agent_delivery"`
	Reason         string `json:"reason"`
	ApprovedBy     string `json:"approved_by"`
	ApprovedAt     string `json:"approved_at"`
	DeliveryMode   string `json:"delivery_mode"`
	DeliveryReason string `json:"delivery_reason"`
}

// agentDeliveryExceptionGate runs the checks shared by set and clear. It
// writes the error response and returns false when the caller may not act.
func (h *CredentialHandler) agentDeliveryExceptionGate(w http.ResponseWriter, r *http.Request, credID string) bool {
	ctx := r.Context()
	callerID := ""
	if u := UserFromContext(ctx); u != nil {
		callerID = u.ID
	}
	if !requireRoleOrForbid(w, h.logger, callerID, RoleFromContext(ctx), "credential.agent_delivery", "credential:"+credID, "manage") {
		return false
	}
	if !humanOperatorRequest(r) {
		h.logger.Warn("credential agent_delivery change refused: caller is not a human operator",
			"credential_id", credID, "user_id", callerID, "auth_kind", AuthKindFromContext(ctx))
		replyError(w, http.StatusForbidden, "An agent delivery exception can only be approved by a signed-in person or an unrestricted operator token")
		return false
	}
	return true
}

type agentDeliveryState struct {
	sensitivity string
	handleOnly  bool
	delivery    string
	reason      string
	by          string
	at          string
}

func (h *CredentialHandler) loadAgentDeliveryState(r *http.Request, credID string) (agentDeliveryState, error) {
	var s agentDeliveryState
	var handleOnly int
	err := h.db.QueryRowContext(r.Context(), `
		SELECT COALESCE(sensitivity,'STANDARD'), COALESCE(handle_only,0), COALESCE(agent_delivery,''),
			COALESCE(agent_delivery_reason,''), COALESCE(agent_delivery_by,''), COALESCE(agent_delivery_at,'')
		FROM credentials WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		credID, WorkspaceIDFromContext(r.Context())).Scan(&s.sensitivity, &handleOnly, &s.delivery, &s.reason, &s.by, &s.at)
	s.handleOnly = handleOnly != 0
	return s, err
}

// SetAgentDeliveryException handles PUT /api/v1/credentials/{credentialId}/agent-delivery/exception.
func (h *CredentialHandler) SetAgentDeliveryException(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	credID := r.PathValue("credentialId")
	if !h.agentDeliveryExceptionGate(w, r, credID) {
		return
	}
	var body agentDeliveryExceptionRequest
	if err := readJSON(r, &body); err != nil || body.Reason == nil {
		replyError(w, http.StatusBadRequest, `Body must be {"reason": "..."}: an exception needs a reason`)
		return
	}
	reason := strings.TrimSpace(*body.Reason)
	if reason == "" {
		replyError(w, http.StatusBadRequest, "reason is required: say why the agent must receive this credential in plaintext")
		return
	}
	if utf8.RuneCountInString(reason) > agentDeliveryReasonMax {
		replyError(w, http.StatusBadRequest, "reason is too long (max 1000 characters)")
		return
	}

	prev, err := h.loadAgentDeliveryState(r, credID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, msgCredentialNotFound)
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "agent delivery: load", err)
		return
	}
	if prev.sensitivity == creddelivery.SensitivitySealed {
		replyError(w, http.StatusUnprocessableEntity,
			"A SEALED credential can never be delivered to an agent in plaintext; it reaches agents only through the sidecar")
		return
	}
	if prev.handleOnly {
		replyError(w, http.StatusUnprocessableEntity,
			"A handle-only credential is never delivered as a value; clear handle-only first if the agent must hold it")
		return
	}

	if prev.delivery == agentDeliveryException && prev.reason == reason {
		h.writeAgentDeliveryState(w, r, credID)
		return
	}

	callerID := ""
	if u := UserFromContext(ctx); u != nil {
		callerID = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	action := "set"
	if prev.delivery == agentDeliveryException {
		action = "changed"
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "agent delivery: begin", err)
		return
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE credentials SET agent_delivery = ?, agent_delivery_reason = ?, agent_delivery_by = ?, agent_delivery_at = ?, updated_at = ?
		WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		agentDeliveryException, reason, callerID, now, now, credID, WorkspaceIDFromContext(ctx)); err != nil {
		_ = tx.Rollback()
		replyInternalError(w, h.logger, "agent delivery: write", err)
		return
	}
	if err := RecordCredentialEventTx(ctx, tx, credID, AuditEventAgentDeliveryException, "", clientIP(r), map[string]any{
		"action":          action,
		"reason":          reason,
		"previous_reason": prev.reason,
		"changed_by":      callerID,
		"actor_role":      RoleFromContext(ctx),
		"auth_kind":       AuthKindFromContext(ctx),
	}); err != nil {
		_ = tx.Rollback()
		replyInternalError(w, h.logger, "agent delivery: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "agent delivery: commit", err)
		return
	}
	auditFromRequest(r, h.db, "credential.agent_delivery_exception", "CREDENTIAL", credID, map[string]interface{}{
		"action": action, "reason": reason, "previous_reason": prev.reason,
	})
	h.writeAgentDeliveryState(w, r, credID)
}

// ClearAgentDeliveryException handles DELETE /api/v1/credentials/{credentialId}/agent-delivery/exception.
func (h *CredentialHandler) ClearAgentDeliveryException(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	credID := r.PathValue("credentialId")
	if !h.agentDeliveryExceptionGate(w, r, credID) {
		return
	}
	prev, err := h.loadAgentDeliveryState(r, credID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, msgCredentialNotFound)
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "agent delivery: load", err)
		return
	}
	if prev.delivery == "" && prev.reason == "" {
		h.writeAgentDeliveryState(w, r, credID)
		return
	}
	callerID := ""
	if u := UserFromContext(ctx); u != nil {
		callerID = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "agent delivery: begin", err)
		return
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE credentials SET agent_delivery = '', agent_delivery_reason = '', agent_delivery_by = '', agent_delivery_at = '', updated_at = ?
		WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		now, credID, WorkspaceIDFromContext(ctx)); err != nil {
		_ = tx.Rollback()
		replyInternalError(w, h.logger, "agent delivery: clear", err)
		return
	}
	if err := RecordCredentialEventTx(ctx, tx, credID, AuditEventAgentDeliveryException, "", clientIP(r), map[string]any{
		"action":          "cleared",
		"previous_reason": prev.reason,
		"previous_by":     prev.by,
		"changed_by":      callerID,
		"actor_role":      RoleFromContext(ctx),
		"auth_kind":       AuthKindFromContext(ctx),
	}); err != nil {
		_ = tx.Rollback()
		replyInternalError(w, h.logger, "agent delivery: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "agent delivery: commit", err)
		return
	}
	auditFromRequest(r, h.db, "credential.agent_delivery_exception", "CREDENTIAL", credID, map[string]interface{}{
		"action": "cleared", "previous_reason": prev.reason,
	})
	h.writeAgentDeliveryState(w, r, credID)
}

// writeAgentDeliveryState answers with the stored exception and the mode it
// now produces.
func (h *CredentialHandler) writeAgentDeliveryState(w http.ResponseWriter, r *http.Request, credID string) {
	rows, err := loadCredentialModeRows(r.Context(), h.db, []string{credID}, "")
	if err != nil {
		replyInternalError(w, h.logger, "agent delivery: reload", err)
		return
	}
	resp := agentDeliveryExceptionResponse{CredentialID: credID}
	if row, ok := rows[credID]; ok {
		resp.AgentDelivery = row.facts.AgentDelivery
		if row.exception != nil {
			resp.Reason, resp.ApprovedBy, resp.ApprovedAt = row.exception.Reason, row.exception.ApprovedBy, row.exception.ApprovedAt
		}
		m := computeCredentialDeliveryMode(row.facts, h.mcpGatewayV1)
		resp.DeliveryMode, resp.DeliveryReason = string(m.Mode), m.Reason
	}
	writeJSON(w, http.StatusOK, resp)
}
