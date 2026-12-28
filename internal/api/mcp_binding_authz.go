package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"

	"github.com/crewship-ai/crewship/internal/database"
)

// Who may put a credential on an MCP binding, and when it is served.
// Credentials v2 security review, High #3 and the second review's #4 and #8.
//
// An agent MCP binding names a credential and an MCP server. The gateway (and,
// without it, the agent's .mcp.json) sends that credential to the server's
// endpoint. Binding is therefore a choice of where a secret goes. A MANAGER
// may create a crew MCP server on any host, so a binding a MANAGER makes must
// not be able to send a credential anywhere an OWNER/ADMIN has not agreed to.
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
//     sensitive — not SEALED and not a provider login / CLI token — (3) is
//     already granted to the agent or linked to its crew, and (4) an
//     OWNER/ADMIN has already approved for the server's endpoint origin: some
//     admin-approved binding of the same credential points at a server with
//     the same scheme://host[:port] (mcpBindingOriginApproved). A grant alone
//     is not enough: a workspace-scope credential is "granted" to every agent,
//     including one the MANAGER just created next to their own collector. The
//     binding then carries no approver and keeps working only while both the
//     grant and the origin approval stand. A server without an http(s)
//     endpoint (stdio) has no origin, so only an OWNER/ADMIN can put a
//     credential on it.
//
// MANAGERs may still create servers and bindings without a credential.
//
// SEALED and provider logins are reserved to OWNER/ADMIN rather than refused
// outright because SEALED is precisely the class the gateway exists to protect
// (the value never reaches the agent), and it cannot be "granted" instead: an
// agent_credentials row for a SEALED non-LLM secret fails the run. The
// approver is the grant. An origin approval never extends to them.
//
// At delivery (mcpBindingDeliveryRefusal), the same rule is re-checked for every
// existing binding against the endpoint actually served: a sensitive
// credential needs an OWNER/ADMIN approval on this binding; any other
// credential needs either that approval, or a live grant plus a live origin
// approval. Removing the admin's binding (or moving its server elsewhere)
// withdraws the origin approval from every binding that relied on it. A
// refusal names its reason in the gateway's refused list and in the
// credential's audit timeline.

const (
	// mcpBindingApprovedLegacy marks a binding to a workspace-scope server
	// (whose endpoint only an OWNER/ADMIN can set) that existed before
	// approvals were recorded (see the migration). It is not an approval: the
	// credential is served only while it is granted to the agent or its crew,
	// never when it is sensitive, and it approves no origin for other
	// bindings.
	mcpBindingApprovedLegacy = "legacy"
	// mcpBindingApprovedLegacyComposio marks a pre-upgrade binding of the
	// Composio managed key to a Composio server. Only the roleManage Composio
	// routes create that pair, so it counts as an OWNER/ADMIN approval for
	// that ordinary credential (never for a sensitive one).
	mcpBindingApprovedLegacyComposio = "legacy-composio"

	// Refusal reasons, as the gateway reports them.
	mcpRefusalCredentialNotGranted = "credential_not_granted"
	mcpRefusalCredentialNeedsAdmin = "credential_requires_admin_binding"
	// The credential is granted, but no OWNER/ADMIN has approved sending it
	// to this server's endpoint origin.
	mcpRefusalCredentialOriginNotApproved = "credential_origin_not_approved"
	mcpBindingAuditOutcomeAllowed         = "allowed"
	mcpBindingAuditOutcomeRefused         = "refused"
	mcpBindingCredentialNotFoundText      = "Credential not found"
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

// mcpBindingAdminApproved reports whether approvedBy is an OWNER/ADMIN
// approval of the binding (legacy markers are not, except Composio's for an
// ordinary credential, which the caller handles).
func mcpBindingAdminApproved(approvedBy string) bool {
	return approvedBy != "" && approvedBy != mcpBindingApprovedLegacy && approvedBy != mcpBindingApprovedLegacyComposio
}

// mcpServerEndpoint is the stored endpoint of a live MCP server, "" when the
// server has none (stdio) or does not exist.
func mcpServerEndpoint(ctx context.Context, db *sql.DB, serverID, scope string) (string, error) {
	q := `SELECT COALESCE(endpoint, '') FROM workspace_mcp_servers WHERE id = ? AND deleted_at IS NULL`
	if scope == "crew" {
		q = `SELECT COALESCE(endpoint, '') FROM crew_mcp_servers WHERE id = ? AND deleted_at IS NULL`
	}
	var endpoint string
	err := db.QueryRowContext(ctx, q, serverID).Scan(&endpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return endpoint, err
}

// mcpBindingOriginApproved reports whether an OWNER/ADMIN has approved credID
// for the origin of endpoint: some binding of credID that carries an admin
// approval (not a legacy marker), held by a live agent, points at a live
// server whose endpoint has the same origin. An endpoint without an http(s)
// origin is never approved this way.
func mcpBindingOriginApproved(ctx context.Context, db *sql.DB, credID, endpoint string) (bool, error) {
	origin := mcpEndpointOrigin(endpoint)
	if origin == "" {
		return false, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(ws.endpoint, cs.endpoint, '')
		FROM agent_mcp_bindings b
		JOIN agents a ON a.id = b.agent_id AND a.deleted_at IS NULL
		LEFT JOIN workspace_mcp_servers ws ON b.mcp_server_scope = 'workspace' AND ws.id = b.mcp_server_id AND ws.deleted_at IS NULL
		LEFT JOIN crew_mcp_servers cs ON b.mcp_server_scope = 'crew' AND cs.id = b.mcp_server_id AND cs.deleted_at IS NULL
		WHERE b.credential_id = ?
		  AND COALESCE(b.credential_approved_by, '') NOT IN ('', ?)`, credID, mcpBindingApprovedLegacy)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var approvedEndpoint string
		if err := rows.Scan(&approvedEndpoint); err != nil {
			return false, err
		}
		if mcpEndpointOrigin(approvedEndpoint) == origin {
			return true, nil
		}
	}
	return false, rows.Err()
}

// mcpBindingAuthzError is a refused binding: the HTTP status and message to
// return (the reason itself goes to the audit timeline).
type mcpBindingAuthzError struct {
	status  int
	message string
}

// mcpBindingCallerApproves reports whether the caller's binding change counts
// as an OWNER/ADMIN approval. An approval must name someone: an admin context
// without a user binds as a non-admin would.
func mcpBindingCallerApproves(r *http.Request) bool {
	user := UserFromContext(r.Context())
	return canRole(RoleFromContext(r.Context()), "manage") && user != nil && user.ID != ""
}

// authorizeMCPBindingCredential decides whether the caller may put credID on
// agentID's MCP binding. It returns the approver to store (nil when the caller
// is not OWNER/ADMIN), or a refusal. Every decision on an existing credential
// is audited.
func authorizeMCPBindingCredential(r *http.Request, db *sql.DB, logger *slog.Logger, gateway bool, workspaceID, agentID, serverID, serverScope, credID, action string) (*string, *mcpBindingAuthzError, error) {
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
	if suspended, err := credentialSuspended(ctx, db, credID); err != nil {
		return nil, nil, err
	} else if suspended {
		return nil, &mcpBindingAuthzError{http.StatusConflict, database.ComposioKeyOriginUnknown}, nil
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

	refusedByBroker, err := githubBrokerRefusesBinding(ctx, db, gateway, typ, provider, credID, serverID, serverScope)
	if err != nil {
		return nil, nil, err
	}
	if refusedByBroker && mcpBindingCallerApproves(r) {
		audit(mcpBindingAuditOutcomeRefused, "github_broker")
		return nil, &mcpBindingAuthzError{http.StatusUnprocessableEntity, errGitHubBrokerMCP}, nil
	}
	if mcpBindingCallerApproves(r) {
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
	if refusedByBroker { // After the visibility check, whose answer must not change.
		audit(mcpBindingAuditOutcomeRefused, "github_broker")
		return nil, &mcpBindingAuthzError{http.StatusUnprocessableEntity, errGitHubBrokerMCP}, nil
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
	endpoint, err := mcpServerEndpoint(ctx, db, serverID, serverScope)
	if err != nil {
		return nil, nil, err
	}
	approved, err := mcpBindingOriginApproved(ctx, db, credID, endpoint)
	if err != nil {
		return nil, nil, err
	}
	if !approved {
		audit(mcpBindingAuditOutcomeRefused, mcpRefusalCredentialOriginNotApproved)
		return nil, &mcpBindingAuthzError{http.StatusForbidden,
			"Only an owner or admin can send this credential to this integration's host; ask one to bind it"}, nil
	}
	audit(mcpBindingAuditOutcomeAllowed, "granted_origin_approved")
	return nil, nil, nil
}

// mcpBindingDeliveryRefusal re-checks an existing binding at delivery. It
// returns "" when the bound credential may be served to the agent's MCP
// server at endpoint (the endpoint actually served), or the refusal reason.
// typ/provider/sensitivity are the credential's, already loaded by the caller.
func mcpBindingDeliveryRefusal(ctx context.Context, db *sql.DB, agentID, credID, approvedBy, endpoint, typ, provider, sensitivity string) (string, error) {
	if mcpBindingCredentialSensitive(typ, provider, sensitivity) {
		if !mcpBindingAdminApproved(approvedBy) {
			return mcpRefusalCredentialNeedsAdmin, nil
		}
		return "", nil
	}
	if approvedBy != "" && approvedBy != mcpBindingApprovedLegacy {
		return "", nil // an OWNER/ADMIN approval (or the Composio pair)
	}
	granted, err := mcpBindingCredentialGranted(ctx, db, agentID, credID)
	if err != nil {
		return "", err
	}
	if !granted {
		return mcpRefusalCredentialNotGranted, nil
	}
	if approvedBy == mcpBindingApprovedLegacy {
		return "", nil // pre-upgrade, admin-chosen endpoint: the live grant suffices
	}
	approved, err := mcpBindingOriginApproved(ctx, db, credID, endpoint)
	if err != nil {
		return "", err
	}
	if !approved {
		return mcpRefusalCredentialOriginNotApproved, nil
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
	// The credential is granted, but no OWNER/ADMIN approved sending it to
	// this server's endpoint origin (a crew server's binding after the
	// upgrade, or a MANAGER's binding to a new host).
	mcpBindingApprovalOriginNotApproved = "origin_not_approved"
)

// mcpBindingApprovalState is the approval state of one binding, from the same
// rule the delivery applies (mcpBindingDeliveryRefusal, against the server's
// endpoint), so the list never says a binding works when the next run would
// refuse it.
func mcpBindingApprovalState(ctx context.Context, db *sql.DB, agentID, credID, approvedBy, endpoint, typ, provider, sensitivity string) (string, error) {
	if credID == "" {
		return mcpBindingApprovalNone, nil
	}
	refusal, err := mcpBindingDeliveryRefusal(ctx, db, agentID, credID, approvedBy, endpoint, typ, provider, sensitivity)
	if err != nil {
		return "", err
	}
	switch {
	case refusal == mcpRefusalCredentialNeedsAdmin:
		return mcpBindingApprovalNeedsAdmin, nil
	case refusal == mcpRefusalCredentialOriginNotApproved:
		return mcpBindingApprovalOriginNotApproved, nil
	case refusal != "":
		return mcpBindingApprovalNotGranted, nil
	case approvedBy == mcpBindingApprovedLegacy:
		return mcpBindingApprovalLegacy, nil
	case approvedBy != "":
		return mcpBindingApprovalApproved, nil // an admin, or the Composio pair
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
