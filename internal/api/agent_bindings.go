package api

import (
	"context"
	"net/http"
	"sort"
	"time"
)

// --- Response types ---

type agentMCPBindingResponse struct {
	ID             string  `json:"id"`
	AgentID        string  `json:"agent_id"`
	MCPServerID    string  `json:"mcp_server_id"`
	MCPServerScope string  `json:"mcp_server_scope"`
	CredentialID   *string `json:"credential_id"`
	CredType       *string `json:"cred_type"`
	CredHeader     *string `json:"cred_header"`
	Enabled        bool    `json:"enabled"`
	ConfigOverride *string `json:"config_override_json"`
	CreatedAt      string  `json:"created_at"`
	ServerName     string  `json:"server_name"`
	ServerDisplay  string  `json:"server_display_name"`
	CredentialName *string `json:"credential_name"`
	// CredentialApproval says whether the bound credential is served to the
	// MCP server (mcp_binding_authz.go): "none" (no credential), "approved"
	// (an OWNER/ADMIN set it, or the pre-upgrade Composio pair), "legacy"
	// (a workspace-server binding made before approvals were recorded;
	// served while the credential is granted to the agent or its crew),
	// "granted" (no approval of its own: served while granted, on a host an
	// OWNER/ADMIN approved for this credential), "needs_admin_approval" (a
	// SEALED credential or provider login without an OWNER/ADMIN approval),
	// "origin_not_approved" (granted, but no OWNER/ADMIN approved this host
	// for the credential) or "not_granted" (no approval and no grant). The
	// last three are refused until an OWNER/ADMIN saves the binding again.
	CredentialApproval string `json:"credential_approval"`
	// CredentialApprovedBy is the approving user's id, "legacy",
	// "legacy-composio", or null.
	CredentialApprovedBy *string `json:"credential_approved_by"`
	// ServerEndpointOrigin is scheme://host[:port] of the MCP server's
	// endpoint: where the credential is sent. Empty for a stdio server.
	ServerEndpointOrigin string `json:"server_endpoint_origin"`
	// AgentName is the bound agent's name.
	AgentName string `json:"agent_name"`
}

// --- Request types ---

type createAgentBindingRequest struct {
	MCPServerID    string  `json:"mcp_server_id"`
	MCPServerScope string  `json:"mcp_server_scope"`
	CredentialID   *string `json:"credential_id"`
	CredType       *string `json:"cred_type"`    // "bearer", "api_key", "basic"
	CredHeader     *string `json:"cred_header"`  // custom header for api_key type
	EnvVarName     *string `json:"env_var_name"` // env var name for stdio credential injection
	Enabled        *bool   `json:"enabled"`
	ConfigOverride *string `json:"config_override_json"`
}

type updateAgentBindingRequest struct {
	CredentialID   *string `json:"credential_id"`
	CredType       *string `json:"cred_type"`
	CredHeader     *string `json:"cred_header"`
	EnvVarName     *string `json:"env_var_name"`
	Enabled        *bool   `json:"enabled"`
	ConfigOverride *string `json:"config_override_json"`
}

// ==========================================
// Agent MCP Bindings
// ==========================================

// ListAgentBindings returns all MCP server bindings for a given agent.
// GET /api/v1/agents/{agentId}/mcp-bindings
func (h *IntegrationHandler) ListAgentBindings(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	canReadSecrets := canReadIntegrationSecrets(RoleFromContext(r.Context()))
	agentID := r.PathValue("agentId")

	// Verify agent
	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "agent exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	results, err := h.queryMCPBindings(r.Context(), canReadSecrets, `b.agent_id = ?`, agentID)
	if err != nil {
		replyInternalError(w, h.logger, "list agent bindings", err)
		return
	}
	if results == nil {
		results = []agentMCPBindingResponse{}
	}
	writeJSON(w, http.StatusOK, results)
}

// queryMCPBindings lists agent MCP bindings matching where (on the bindings
// table, alias b, and the agent, alias a), each with its credential approval
// state, the server's endpoint origin and the agent's name.
func (h *IntegrationHandler) queryMCPBindings(ctx context.Context, canReadSecrets bool, where string, args ...any) ([]agentMCPBindingResponse, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT b.id, b.agent_id, b.mcp_server_id, b.mcp_server_scope,
			b.credential_id, b.cred_type, b.cred_header, b.enabled, b.config_override_json, b.created_at,
			CASE
				WHEN b.mcp_server_scope = 'workspace' THEN COALESCE(ws.name, '')
				WHEN b.mcp_server_scope = 'crew' THEN COALESCE(cs.name, '')
			END AS server_name,
			CASE
				WHEN b.mcp_server_scope = 'workspace' THEN COALESCE(ws.display_name, '')
				WHEN b.mcp_server_scope = 'crew' THEN COALESCE(cs.display_name, '')
			END AS server_display,
			c.name AS credential_name,
			b.credential_approved_by,
			COALESCE(c.type, ''), COALESCE(c.provider, ''), COALESCE(c.sensitivity, ''),
			CASE
				WHEN b.mcp_server_scope = 'workspace' THEN COALESCE(ws.endpoint, '')
				WHEN b.mcp_server_scope = 'crew' THEN COALESCE(cs.endpoint, '')
			END AS server_endpoint,
			COALESCE(a.name, '')
		FROM agent_mcp_bindings b
		JOIN agents a ON a.id = b.agent_id
		LEFT JOIN workspace_mcp_servers ws ON b.mcp_server_id = ws.id AND b.mcp_server_scope = 'workspace'
		LEFT JOIN crew_mcp_servers cs ON b.mcp_server_id = cs.id AND b.mcp_server_scope = 'crew'
		LEFT JOIN credentials c ON b.credential_id = c.id
		WHERE `+where+`
		ORDER BY b.created_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type pendingApproval struct {
		b                                                        agentMCPBindingResponse
		credID, approvedBy, endpoint, typ, provider, sensitivity string
	}
	var bindings []pendingApproval
	for rows.Next() {
		var b agentMCPBindingResponse
		var enabled int
		var credType, credProvider, credSensitivity, endpoint string
		if err := rows.Scan(&b.ID, &b.AgentID, &b.MCPServerID, &b.MCPServerScope,
			&b.CredentialID, &b.CredType, &b.CredHeader, &enabled, &b.ConfigOverride, &b.CreatedAt,
			&b.ServerName, &b.ServerDisplay, &b.CredentialName,
			&b.CredentialApprovedBy, &credType, &credProvider, &credSensitivity, &endpoint, &b.AgentName); err != nil {
			h.logger.Error("scan agent binding", "error", err)
			continue
		}
		b.Enabled = enabled == 1
		b.ServerEndpointOrigin = mcpEndpointOrigin(endpoint)
		credID, approvedBy := "", ""
		if b.CredentialID != nil {
			credID = *b.CredentialID
		}
		if b.CredentialApprovedBy != nil {
			approvedBy = *b.CredentialApprovedBy
		}
		bindings = append(bindings, pendingApproval{b: b, credID: credID, approvedBy: approvedBy, endpoint: endpoint,
			typ: credType, provider: credProvider, sensitivity: credSensitivity})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	// The approval state re-checks grants with their own queries: after the
	// rows are closed, so a single-connection pool cannot deadlock.
	results := make([]agentMCPBindingResponse, 0, len(bindings))
	for _, p := range bindings {
		b := p.b
		state, err := mcpBindingApprovalState(ctx, h.db, b.AgentID, p.credID, p.approvedBy, p.endpoint, p.typ, p.provider, p.sensitivity)
		if err != nil {
			return nil, err
		}
		b.CredentialApproval = state
		if !canReadSecrets {
			// config_override_json replaces the server's config_json
			// (its headers) for this agent, so it is as secret.
			b.ConfigOverride = redactIntegrationJSON(b.ConfigOverride)
		}
		results = append(results, b)
	}
	return results, nil
}

// ListMCPBindingApprovals lists every agent MCP binding of the workspace that
// carries a credential, with its approval state, the agent and where the
// credential goes, so an OWNER or ADMIN finds the bindings the upgrade left
// unapproved (needs_admin_approval, origin_not_approved) without opening
// each agent. Bindings that
// need an approval sort first. OWNER/ADMIN only: approving is theirs, and the
// list names credentials a MANAGER may not see.
// GET /api/v1/integrations/binding-approvals
func (h *IntegrationHandler) ListMCPBindingApprovals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	role := RoleFromContext(ctx)
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	results, err := h.queryMCPBindings(ctx, canReadIntegrationSecrets(role),
		`a.workspace_id = ? AND a.deleted_at IS NULL AND COALESCE(b.credential_id, '') <> ''`, WorkspaceIDFromContext(ctx))
	if err != nil {
		replyInternalError(w, h.logger, "list binding approvals", err)
		return
	}
	rank := func(s string) int {
		switch s {
		case mcpBindingApprovalNeedsAdmin, mcpBindingApprovalOriginNotApproved:
			return 0
		case mcpBindingApprovalNotGranted:
			return 1
		case mcpBindingApprovalLegacy:
			return 2
		}
		return 3
	}
	sort.SliceStable(results, func(i, j int) bool { return rank(results[i].CredentialApproval) < rank(results[j].CredentialApproval) })
	writeJSON(w, http.StatusOK, results)
}

// CreateAgentBinding binds an MCP server to an agent with optional credential and configuration.
// POST /api/v1/agents/{agentId}/mcp-bindings
func (h *IntegrationHandler) CreateAgentBinding(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	agentID := r.PathValue("agentId")
	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "agent exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	var req createAgentBindingRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if rejectRedactedIntegrationWrite(w, req.ConfigOverride) {
		return
	}
	if h.rejectGitHubTokenIntegration(w, r, workspaceID, req.ConfigOverride) {
		return
	}
	if req.MCPServerID == "" {
		replyError(w, http.StatusBadRequest, "mcp_server_id is required")
		return
	}
	if req.MCPServerScope != "workspace" && req.MCPServerScope != "crew" {
		replyError(w, http.StatusBadRequest, "mcp_server_scope must be 'workspace' or 'crew'")
		return
	}

	// Verify MCP server exists
	switch req.MCPServerScope {
	case "workspace":
		var wsID string
		if err := h.db.QueryRowContext(r.Context(),
			"SELECT workspace_id FROM workspace_mcp_servers WHERE id = ?",
			req.MCPServerID).Scan(&wsID); err != nil {
			replyError(w, http.StatusBadRequest, "Workspace integration not found")
			return
		}
		if wsID != workspaceID {
			replyError(w, http.StatusBadRequest, "Integration belongs to a different workspace")
			return
		}
	case "crew":
		var crewWS string
		if err := h.db.QueryRowContext(r.Context(), `
			SELECT c.workspace_id FROM crew_mcp_servers cs
			JOIN crews c ON c.id = cs.crew_id
			WHERE cs.id = ?`, req.MCPServerID).Scan(&crewWS); err != nil {
			replyError(w, http.StatusBadRequest, "Crew integration not found")
			return
		}
		if crewWS != workspaceID {
			replyError(w, http.StatusBadRequest, "Integration belongs to a different workspace")
			return
		}
	}

	// Binding a credential chooses where it is sent: the caller must be
	// allowed to (mcp_binding_authz.go).
	var approvedBy *string
	if req.CredentialID != nil && *req.CredentialID != "" {
		var refusal *mcpBindingAuthzError
		approvedBy, refusal, err = authorizeMCPBindingCredential(r, h.db, h.logger, h.mcpGatewayV1, workspaceID, agentID, req.MCPServerID, req.MCPServerScope, *req.CredentialID, "create")
		if err != nil {
			replyInternalError(w, h.logger, "authorize binding credential", err)
			return
		}
		if refusal != nil {
			replyError(w, refusal.status, refusal.message)
			return
		}
	}

	id := generateCUID()
	now := time.Now().UTC().Format(time.RFC3339)
	enabled := 1
	if req.Enabled != nil && !*req.Enabled {
		enabled = 0
	}

	credType := "bearer"
	if req.CredType != nil {
		credType = *req.CredType
	}
	if credType != "bearer" && credType != "api_key" && credType != "basic" {
		replyError(w, http.StatusBadRequest, "cred_type must be 'bearer', 'api_key', or 'basic'")
		return
	}

	_, err = h.db.ExecContext(r.Context(), `
		INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope,
			credential_id, cred_type, cred_header, env_var_name, enabled, config_override_json, created_at,
			credential_approved_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, agentID, req.MCPServerID, req.MCPServerScope,
		req.CredentialID, credType, req.CredHeader, req.EnvVarName, enabled, req.ConfigOverride, now,
		approvedBy)
	if err != nil {
		h.logger.Error("create agent binding", "error", err)
		replyError(w, http.StatusConflict, "Agent already has a binding for this integration")
		return
	}

	override := req.ConfigOverride
	if !canReadIntegrationSecrets(role) {
		override = redactIntegrationJSON(override)
	}
	// The create was authorized just now: an OWNER/ADMIN approved it, anyone
	// else bound a granted credential on a host an OWNER/ADMIN approved for it.
	approval := mcpBindingApprovalNone
	switch {
	case approvedBy != nil:
		approval = mcpBindingApprovalApproved
	case req.CredentialID != nil && *req.CredentialID != "":
		approval = mcpBindingApprovalGranted
	}
	writeJSON(w, http.StatusCreated, agentMCPBindingResponse{
		ID: id, AgentID: agentID, MCPServerID: req.MCPServerID,
		MCPServerScope: req.MCPServerScope, CredentialID: req.CredentialID,
		CredType: &credType, CredHeader: req.CredHeader,
		Enabled: enabled == 1, ConfigOverride: override, CreatedAt: now,
		CredentialApproval: approval, CredentialApprovedBy: approvedBy,
	})
}

// UpdateAgentBinding modifies an existing agent MCP server binding.
// PATCH /api/v1/agents/{agentId}/mcp-bindings/{bindingId}
func (h *IntegrationHandler) UpdateAgentBinding(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	agentID := r.PathValue("agentId")
	id := r.PathValue("integrationId")

	var req updateAgentBindingRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if rejectRedactedIntegrationWrite(w, req.ConfigOverride) {
		return
	}
	if h.rejectGitHubTokenIntegration(w, r, workspaceID, req.ConfigOverride) {
		return
	}

	// Verify binding exists and agent belongs to workspace
	var serverID, serverScope, curCredType, curCredHeader, curEnvVar string
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT b.mcp_server_id, b.mcp_server_scope, COALESCE(b.cred_type, ''), COALESCE(b.cred_header, ''), COALESCE(b.env_var_name, '')
		FROM agent_mcp_bindings b
		JOIN agents a ON a.id = b.agent_id
		WHERE b.id = ? AND b.agent_id = ? AND a.workspace_id = ?`,
		id, agentID, workspaceID).Scan(&serverID, &serverScope, &curCredType, &curCredHeader, &curEnvVar); err != nil {
		replyError(w, http.StatusNotFound, "Agent binding not found")
		return
	}

	ub := newUpdate()
	if req.CredentialID != nil {
		var approvedBy *string
		if *req.CredentialID != "" {
			var (
				refusal *mcpBindingAuthzError
				err     error
			)
			approvedBy, refusal, err = authorizeMCPBindingCredential(r, h.db, h.logger, h.mcpGatewayV1, workspaceID, agentID, serverID, serverScope, *req.CredentialID, "update")
			if err != nil {
				replyInternalError(w, h.logger, "authorize binding credential", err)
				return
			}
			if refusal != nil {
				replyError(w, refusal.status, refusal.message)
				return
			}
		}
		ub.Set("credential_id", req.CredentialID)
		// The approval belongs to whoever set this credential; a
		// non-admin rebind (or clearing it) drops an earlier one.
		if approvedBy != nil {
			ub.Set("credential_approved_by", *approvedBy)
		} else {
			ub.SetNull("credential_approved_by")
		}
	}
	if req.Enabled != nil {
		enabled := 0
		if *req.Enabled {
			enabled = 1
		}
		ub.Set("enabled", enabled)
	}
	if req.CredType != nil {
		if *req.CredType != "bearer" && *req.CredType != "api_key" && *req.CredType != "basic" {
			replyError(w, http.StatusBadRequest, "cred_type must be 'bearer', 'api_key', or 'basic'")
			return
		}
		ub.Set("cred_type", *req.CredType)
	}
	if req.CredHeader != nil {
		ub.Set("cred_header", *req.CredHeader)
	}
	if req.EnvVarName != nil {
		if *req.EnvVarName == "" {
			ub.SetNull("env_var_name")
		} else {
			ub.Set("env_var_name", *req.EnvVarName)
		}
	}
	if req.ConfigOverride != nil {
		ub.Set("config_override_json", *req.ConfigOverride)
	}
	// cred_type, cred_header and env_var_name decide how the bound credential
	// is presented (which header, which env var without the gateway). An
	// OWNER/ADMIN approval covers the binding as the approver left it, so a
	// non-admin change to any of them drops it (third security review, #9):
	// the binding then serves only while granted on an admin-approved origin,
	// like any MANAGER binding. A re-save with the same values keeps it.
	if req.CredentialID == nil && !mcpBindingCallerApproves(r) &&
		(bindingFieldChanged(req.CredType, curCredType) || bindingFieldChanged(req.CredHeader, curCredHeader) || bindingFieldChanged(req.EnvVarName, curEnvVar)) {
		ub.SetNull("credential_approved_by")
	}

	if ub.Empty() {
		replyError(w, http.StatusBadRequest, "No fields to update")
		return
	}

	// agent_mcp_bindings has no updated_at column: drop the clause newUpdate
	// always starts with, or every PATCH fails (a re-save is how an admin
	// re-approves a binding, mcp_binding_authz.go).
	ub.sets, ub.args = ub.sets[1:], ub.args[1:]
	query, args := ub.Build("agent_mcp_bindings", "id = ?", id)
	if _, err := h.db.ExecContext(r.Context(), query, args...); err != nil {
		replyInternalError(w, h.logger, "update agent binding", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

// bindingFieldChanged reports whether a PATCH field is present and differs
// from the stored value.
func bindingFieldChanged(req *string, current string) bool {
	return req != nil && *req != current
}

// DeleteAgentBinding removes an MCP server binding from an agent.
// DELETE /api/v1/agents/{agentId}/mcp-bindings/{bindingId}
func (h *IntegrationHandler) DeleteAgentBinding(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	agentID := r.PathValue("agentId")
	id := r.PathValue("integrationId")

	result, err := h.db.ExecContext(r.Context(), `
		DELETE FROM agent_mcp_bindings WHERE id = ? AND agent_id = ? AND agent_id IN
		(SELECT id FROM agents WHERE workspace_id = ? AND deleted_at IS NULL)`, id, agentID, workspaceID)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		replyError(w, http.StatusNotFound, "Agent binding not found")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
