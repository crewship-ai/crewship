package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
)

// Who may put a credential on an MCP binding, and when it is served.
// Credentials v2 security review, High #3.
//
// An agent MCP binding names a credential and an MCP server. The gateway (and,
// without it, the agent's .mcp.json) sends that credential to the server's
// endpoint. Binding is therefore a choice of where a secret goes, and before
// this a MANAGER could create a crew MCP server on a host they control and bind
// any workspace credential to it — the owner's SEALED API key or a Claude
// subscription login included — which the gateway then sent upstream.
//
// The rule, at binding create and update (authorizeMCPBindingCredential):
//
//   - OWNER/ADMIN may bind any credential of the workspace. They can already
//     see every credential (credentialVisibilityFilter) and are the only roles
//     that may change an MCP server's endpoint (PATCH integrations is
//     roleManage), so the binding records them as the approver
//     (agent_mcp_bindings.credential_approved_by).
//   - Everyone else (MANAGER is the only other role the route admits) may bind
//     only a credential that (1) they can see in GET /credentials, (2) is not
//     sensitive — not SEALED and not a provider login / CLI token — and (3) is
//     already granted to the agent or linked to its crew. The binding then
//     carries no approver and keeps working only while that grant stands.
//
// SEALED and provider logins are reserved to OWNER/ADMIN rather than refused
// outright because SEALED is precisely the class the gateway exists to protect
// (the value never reaches the agent), and it cannot be "granted" instead: an
// agent_credentials row for a SEALED non-LLM secret fails the run. The
// approver is the grant.
//
// At delivery (mcpBindingDeliveryRefusal), the same rule is re-checked for every
// existing binding: a sensitive credential needs an OWNER/ADMIN approval, any
// other credential needs either an approval or a live grant. A refusal names
// its reason in the gateway's refused list and in the credential's audit
// timeline.

const (
	// mcpBindingApprovedLegacy marks a binding that existed before approvals
	// were recorded (see the migration). It counts as approval for an
	// ordinary credential only, never for a sensitive one.
	mcpBindingApprovedLegacy = "legacy"

	// Refusal reasons, as the gateway reports them.
	mcpRefusalCredentialNotGranted   = "credential_not_granted"
	mcpRefusalCredentialNeedsAdmin   = "credential_requires_admin_binding"
	mcpBindingAuditOutcomeAllowed    = "allowed"
	mcpBindingAuditOutcomeRefused    = "refused"
	mcpBindingCredentialNotFoundText = "Credential not found"
)

// mcpBindingCredentialSensitive reports whether only an OWNER/ADMIN may send
// this credential to an MCP server.
func mcpBindingCredentialSensitive(typ, provider, sensitivity string) bool {
	if sensitivity == SensitivitySealed {
		return true
	}
	if typ == string(CredTypeProviderLogin) || typ == string(CredTypeAICLIToken) {
		return true
	}
	return isLoginRow(typ, provider)
}

// mcpBindingCredentialGrantedSQL is true when the credential reaches the agent
// through any grant source of agentDeliveredCredentialsSQL: an explicit
// agent_credentials grant, a credential_bindings row at AGENT, CREW or
// WORKSPACE scope that applies to the agent, or a credential_crews link to the
// agent's crew. Bind order: (agentID, credID) for each of the three arms.
const mcpBindingCredentialGrantedSQL = `
	SELECT EXISTS (
		SELECT 1 FROM agent_credentials ac
		JOIN agents a ON a.id = ac.agent_id AND a.deleted_at IS NULL
		WHERE ac.agent_id = ? AND ac.credential_id = ?
	) OR EXISTS (
		SELECT 1 FROM agents a
		JOIN credential_bindings b ON b.workspace_id = a.workspace_id
		WHERE a.id = ? AND a.deleted_at IS NULL AND b.credential_id = ?
		  AND (   (b.scope = 'AGENT' AND b.agent_id = a.id)
		       OR (b.scope = 'CREW'  AND a.crew_id IS NOT NULL AND b.crew_id = a.crew_id)
		       OR  b.scope = 'WORKSPACE')
	) OR EXISTS (
		SELECT 1 FROM agents a
		JOIN credential_crews cc ON cc.crew_id = a.crew_id
		WHERE a.id = ? AND a.deleted_at IS NULL AND cc.credential_id = ?
	)`

func mcpBindingCredentialGranted(ctx context.Context, db *sql.DB, agentID, credID string) (bool, error) {
	var granted bool
	err := db.QueryRowContext(ctx, mcpBindingCredentialGrantedSQL,
		agentID, credID, agentID, credID, agentID, credID).Scan(&granted)
	return granted, err
}

// mcpBindingAuthzError is a refused binding: the HTTP status and message to
// return (the reason itself goes to the audit timeline).
type mcpBindingAuthzError struct {
	status  int
	message string
}

// authorizeMCPBindingCredential decides whether the caller may put credID on
// agentID's MCP binding. It returns the approver to store (nil when the caller
// is not OWNER/ADMIN), or a refusal. Every decision on an existing credential
// is audited.
func authorizeMCPBindingCredential(r *http.Request, db *sql.DB, logger *slog.Logger, workspaceID, agentID, serverID, credID, action string) (*string, *mcpBindingAuthzError, error) {
	ctx := r.Context()
	role := RoleFromContext(ctx)
	user := UserFromContext(ctx)

	var credWS, typ, provider, sensitivity string
	err := db.QueryRowContext(ctx, `SELECT workspace_id, COALESCE(type, ''), COALESCE(provider, ''), COALESCE(sensitivity, '')
		FROM credentials WHERE id = ? AND deleted_at IS NULL`, credID).Scan(&credWS, &typ, &provider, &sensitivity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &mcpBindingAuthzError{http.StatusBadRequest, mcpBindingCredentialNotFoundText}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if credWS != workspaceID {
		return nil, &mcpBindingAuthzError{http.StatusBadRequest, "Credential belongs to a different workspace"}, nil
	}

	audit := func(outcome, reason string) {
		meta := map[string]any{
			"outcome":       outcome,
			"reason":        reason,
			"action":        action,
			"role":          role,
			"agent":         agentID,
			"mcp_server_id": serverID,
		}
		if user != nil {
			meta["user_id"] = user.ID
		}
		recordCredentialEventBestEffort(ctx, db, logger, credID, AuditEventMCPBinding, agentID, "", meta)
	}

	// An approval must name someone: an admin context without a user binds
	// as a non-admin would.
	if canRole(role, "manage") && user != nil && user.ID != "" {
		approver := user.ID
		audit(mcpBindingAuditOutcomeAllowed, "admin_approved")
		return &approver, nil, nil
	}

	// Visibility first, with the same answer as a missing credential: a
	// MANAGER must not learn that a hidden provider login exists.
	filter, fargs := credentialVisibilityFilter(role, user)
	var visible int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM credentials c WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`+filter,
		append([]any{credID, workspaceID}, fargs...)...).Scan(&visible)
	if err != nil {
		return nil, nil, err
	}
	if visible == 0 {
		audit(mcpBindingAuditOutcomeRefused, "not_visible")
		return nil, &mcpBindingAuthzError{http.StatusBadRequest, mcpBindingCredentialNotFoundText}, nil
	}
	if mcpBindingCredentialSensitive(typ, provider, sensitivity) {
		audit(mcpBindingAuditOutcomeRefused, mcpRefusalCredentialNeedsAdmin)
		return nil, &mcpBindingAuthzError{http.StatusForbidden,
			"Only an owner or admin can bind a SEALED credential or a provider login to an integration"}, nil
	}
	granted, err := mcpBindingCredentialGranted(ctx, db, agentID, credID)
	if err != nil {
		return nil, nil, err
	}
	if !granted {
		audit(mcpBindingAuditOutcomeRefused, mcpRefusalCredentialNotGranted)
		return nil, &mcpBindingAuthzError{http.StatusForbidden,
			"Grant the credential to this agent or its crew before binding it to an integration"}, nil
	}
	audit(mcpBindingAuditOutcomeAllowed, "granted")
	return nil, nil, nil
}

// mcpBindingDeliveryRefusal re-checks an existing binding at delivery. It
// returns "" when the bound credential may be served to the agent's MCP
// server, or the refusal reason. typ/provider/sensitivity are the
// credential's, already loaded by the caller.
func mcpBindingDeliveryRefusal(ctx context.Context, db *sql.DB, agentID, credID, approvedBy, typ, provider, sensitivity string) (string, error) {
	if mcpBindingCredentialSensitive(typ, provider, sensitivity) {
		if approvedBy == "" || approvedBy == mcpBindingApprovedLegacy {
			return mcpRefusalCredentialNeedsAdmin, nil
		}
		return "", nil
	}
	if approvedBy != "" {
		return "", nil
	}
	granted, err := mcpBindingCredentialGranted(ctx, db, agentID, credID)
	if err != nil {
		return "", err
	}
	if !granted {
		return mcpRefusalCredentialNotGranted, nil
	}
	return "", nil
}

// Values of agentMCPBindingResponse.CredentialApproval.
const (
	mcpBindingApprovalNone       = "none"
	mcpBindingApprovalApproved   = "approved"
	mcpBindingApprovalLegacy     = "legacy"
	mcpBindingApprovalGranted    = "granted"
	mcpBindingApprovalNeedsAdmin = "needs_admin_approval"
	mcpBindingApprovalNotGranted = "not_granted"
)

// mcpBindingApprovalState is the approval state of one binding, from the same
// rule the delivery applies (mcpBindingDeliveryRefusal), so the list never
// says a binding works when the next run would refuse it.
func mcpBindingApprovalState(ctx context.Context, db *sql.DB, agentID, credID, approvedBy, typ, provider, sensitivity string) (string, error) {
	if credID == "" {
		return mcpBindingApprovalNone, nil
	}
	refusal, err := mcpBindingDeliveryRefusal(ctx, db, agentID, credID, approvedBy, typ, provider, sensitivity)
	if err != nil {
		return "", err
	}
	switch {
	case refusal == mcpRefusalCredentialNeedsAdmin:
		return mcpBindingApprovalNeedsAdmin, nil
	case refusal != "":
		return mcpBindingApprovalNotGranted, nil
	case approvedBy == mcpBindingApprovedLegacy:
		return mcpBindingApprovalLegacy, nil
	case approvedBy != "":
		return mcpBindingApprovalApproved, nil
	}
	return mcpBindingApprovalGranted, nil
}

// auditMCPBindingDeliveryRefusal writes a refused delivery to the credential's
// timeline, once per (agent, credential, reason) and hour when dedup is set.
func auditMCPBindingDeliveryRefusal(ctx context.Context, db *sql.DB, logger *slog.Logger, dedup *credDeliveryAuditDedup, agentID, credID, serverID, consumer, reason string) {
	if logger != nil {
		logger.Warn("MCP binding credential withheld", "agent_id", agentID, "credential_id", credID,
			"mcp_server_id", serverID, "reason", reason)
	}
	if db == nil || !dedup.first(agentID+"\x00"+credID+"\x00mcp_binding\x00"+consumer+"\x00"+reason) {
		return
	}
	recordCredentialEventBestEffort(ctx, db, logger, credID, AuditEventDeliveryDecision, agentID, "", map[string]any{
		"outcome":       "refused",
		"mode":          "refused",
		"reason":        reason,
		"part":          "value",
		"consumer":      consumer,
		"purpose":       "agent_run",
		"agent":         agentID,
		"mcp_server_id": serverID,
		"enforced":      true,
	})
}
