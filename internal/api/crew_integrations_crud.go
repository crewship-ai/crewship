package api

// Crew integration CRUD: create / update / delete handlers + the
// createCrewIntegrationRequest payload type. Extracted from
// crew_integrations.go for readability.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

type createCrewIntegrationRequest struct {
	WorkspaceMCPServerID *string `json:"workspace_mcp_server_id"`
	Name                 string  `json:"name"`
	DisplayName          string  `json:"display_name"`
	Transport            string  `json:"transport"`
	Endpoint             *string `json:"endpoint"`
	Command              *string `json:"command"`
	ArgsJSON             *string `json:"args_json"`
	EnvJSON              *string `json:"env_json"`
	ConfigJSON           *string `json:"config_json"`
	Icon                 *string `json:"icon"`
	// DefaultAccess: "all" (default) or "bound-only". See #2072 — the
	// audience is stored, not inferred from how many agents happen to be
	// bound.
	DefaultAccess *string `json:"default_access"`
	// Enabled defaults to true.
	Enabled *bool `json:"enabled"`
}

// ==========================================
// All crew integrations (cross-crew view for Integrations page)
// ==========================================

// ListAllCrewIntegrations returns all MCP server integrations across all crews in the workspace.
// GET /api/v1/integrations/crews — used by the cross-crew integrations overview page.

func (h *IntegrationHandler) CreateCrewIntegration(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	crewID := r.PathValue("crewId")
	// Verify crew
	found, err := crewExists(r.Context(), h.db, crewID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}

	var req createCrewIntegrationRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Name == "" {
		replyError(w, http.StatusBadRequest, "name is required")
		return
	}
	if rejectRedactedIntegrationWrite(w, req.EnvJSON, req.ConfigJSON, req.ArgsJSON) || rejectRedactedEndpointWrite(w, req.Endpoint) {
		return
	}
	if h.rejectGitHubTokenIntegration(w, r, workspaceID, req.EnvJSON, req.ConfigJSON, req.ArgsJSON, req.Endpoint) {
		return
	}
	if req.DisplayName == "" {
		req.DisplayName = req.Name
	}
	if req.Transport == "" {
		req.Transport = "streamable-http"
	}
	if req.Transport != "streamable-http" && req.Transport != "stdio" {
		replyError(w, http.StatusBadRequest, "transport must be 'streamable-http' or 'stdio'")
		return
	}
	if req.Transport == "streamable-http" && (req.Endpoint == nil || *req.Endpoint == "") {
		replyError(w, http.StatusBadRequest, "endpoint is required for streamable-http transport")
		return
	}
	if req.Transport == "stdio" && (req.Command == nil || *req.Command == "") {
		replyError(w, http.StatusBadRequest, "command is required for stdio transport")
		return
	}
	// SSRF guard: http(s) endpoints must not target internal/loopback/link-local hosts.
	if req.Transport == "streamable-http" && req.Endpoint != nil {
		if _, err := httpsafe.ValidateURL(*req.Endpoint, "http", "https"); err != nil {
			replyError(w, http.StatusBadRequest, "endpoint is not allowed: "+err.Error())
			return
		}
	}

	// If linking to workspace server, verify it exists and belongs to same workspace
	if req.WorkspaceMCPServerID != nil && *req.WorkspaceMCPServerID != "" {
		var wsServerWS string
		if err := h.db.QueryRowContext(r.Context(),
			"SELECT workspace_id FROM workspace_mcp_servers WHERE id = ?",
			*req.WorkspaceMCPServerID).Scan(&wsServerWS); err != nil {
			replyError(w, http.StatusBadRequest, "Referenced workspace integration not found")
			return
		}
		if wsServerWS != workspaceID {
			replyError(w, http.StatusBadRequest, "Workspace integration belongs to a different workspace")
			return
		}
	}

	access := accessAll
	if req.DefaultAccess != nil && *req.DefaultAccess != "" {
		normalized, ok := normalizeDefaultAccess(*req.DefaultAccess)
		if !ok {
			replyError(w, http.StatusBadRequest, errDefaultAccessVocabulary)
			return
		}
		access = normalized
	}

	// The name is checked and taken in one write transaction.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin create integration", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// The integration would run in place of the JSON server of its name.
	if !canRole(role, "manage") {
		used, err := mcpJSONNameUsed(r.Context(), tx, workspaceID, crewID, req.Name)
		if err != nil {
			replyInternalError(w, h.logger, "check integration name", err)
			return
		}
		if used {
			replyError(w, http.StatusForbidden, fmt.Sprintf("The JSON MCP config of this crew or of one of its agents has a server named %q. Ask an OWNER or ADMIN to create the integration, or give it another name.", req.Name))
			return
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	id := generateCUID()
	enabled := req.Enabled == nil || *req.Enabled

	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO crew_mcp_servers (id, crew_id, workspace_mcp_server_id, name, display_name, transport,
			endpoint, command, args_json, env_json, config_json, icon, enabled, default_access, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, crewID, req.WorkspaceMCPServerID, req.Name, req.DisplayName, req.Transport,
		req.Endpoint, req.Command, req.ArgsJSON, req.EnvJSON, req.ConfigJSON, req.Icon, enabled, access, now, now)
	if isUniqueViolationOn(err, "crew_mcp_servers.crew_id", "crew_mcp_servers.name") {
		replyError(w, http.StatusConflict, "Integration with this name already exists in this crew")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "create crew integration", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit create integration", err)
		return
	}

	h.broadcastEvent("integration.created", workspaceID, map[string]string{
		"id": id, "name": req.Name, "scope": "crew", "crew_id": crewID,
	})

	created := crewMCPServerResponse{
		ID: id, CrewID: crewID, WorkspaceMCPServerID: req.WorkspaceMCPServerID,
		Name: req.Name, DisplayName: req.DisplayName, Transport: req.Transport,
		Endpoint: req.Endpoint, Command: req.Command,
		ArgsJSON: req.ArgsJSON, EnvJSON: req.EnvJSON, ConfigJSON: req.ConfigJSON,
		Icon: req.Icon, Enabled: enabled, DefaultAccess: access, CreatedAt: now, UpdatedAt: now,
	}
	// A MANAGER may create (roleCreate) but not read secret values back.
	redactCrewMCPServer(role, &created)
	writeJSON(w, http.StatusCreated, created)
}

// UpdateCrewIntegration modifies an existing MCP server integration on a crew.
// PATCH /api/v1/crews/{crewId}/integrations/{integrationId}

func (h *IntegrationHandler) UpdateCrewIntegration(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	crewID := r.PathValue("crewId")
	id := r.PathValue("integrationId")

	var req updateIntegrationRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if rejectRedactedIntegrationWrite(w, req.EnvJSON, req.ConfigJSON, req.ArgsJSON) || rejectRedactedEndpointWrite(w, req.Endpoint) {
		return
	}
	if h.rejectGitHubTokenIntegration(w, r, workspaceID, req.EnvJSON, req.ConfigJSON, req.ArgsJSON, req.Endpoint) {
		return
	}

	// Verify crew + server exist and are not soft-deleted
	var exists string
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT cs.id FROM crew_mcp_servers cs
		JOIN crews c ON c.id = cs.crew_id
		WHERE cs.id = ? AND cs.crew_id = ? AND c.workspace_id = ?
			AND cs.deleted_at IS NULL AND c.deleted_at IS NULL`,
		id, crewID, workspaceID).Scan(&exists); err != nil {
		replyError(w, http.StatusNotFound, "Crew integration not found")
		return
	}

	u := newUpdate()
	if req.DisplayName != nil {
		u.Set("display_name", *req.DisplayName)
	}
	if req.Transport != nil {
		if *req.Transport != "streamable-http" && *req.Transport != "stdio" {
			replyError(w, http.StatusBadRequest, "transport must be 'streamable-http' or 'stdio'")
			return
		}
		u.Set("transport", *req.Transport)
	}
	if req.Endpoint != nil {
		// SSRF guard: reject internal/loopback/link-local http(s) endpoints.
		if *req.Endpoint != "" {
			if _, err := httpsafe.ValidateURL(*req.Endpoint, "http", "https"); err != nil {
				replyError(w, http.StatusBadRequest, "endpoint is not allowed: "+err.Error())
				return
			}
		}
		u.Set("endpoint", *req.Endpoint)
	}
	if req.Command != nil {
		u.Set("command", *req.Command)
	}
	if req.ArgsJSON != nil {
		u.Set("args_json", *req.ArgsJSON)
	}
	if req.EnvJSON != nil {
		u.Set("env_json", *req.EnvJSON)
	}
	if req.ConfigJSON != nil {
		u.Set("config_json", *req.ConfigJSON)
	}
	if req.Icon != nil {
		u.Set("icon", *req.Icon)
	}
	if req.Enabled != nil {
		enabled := 0
		if *req.Enabled {
			enabled = 1
		}
		u.Set("enabled", enabled)
	}
	if req.DefaultAccess != nil {
		normalized, ok := normalizeDefaultAccess(*req.DefaultAccess)
		if !ok {
			replyError(w, http.StatusBadRequest, errDefaultAccessVocabulary)
			return
		}
		u.Set("default_access", normalized)
	}

	// Validate transport/field combination against merged final state
	if req.Transport != nil {
		var existingEndpoint, existingCommand sql.NullString
		if err := h.db.QueryRowContext(r.Context(),
			"SELECT endpoint, command FROM crew_mcp_servers WHERE id = ?", id).
			Scan(&existingEndpoint, &existingCommand); err != nil {
			h.logger.Error("load existing crew integration", "id", id, "error", err)
		}

		finalEndpoint := existingEndpoint.String
		if req.Endpoint != nil {
			finalEndpoint = *req.Endpoint
		}
		finalCommand := existingCommand.String
		if req.Command != nil {
			finalCommand = *req.Command
		}

		if *req.Transport == "streamable-http" && finalEndpoint == "" {
			replyError(w, http.StatusBadRequest, "endpoint is required for streamable-http transport")
			return
		}
		if *req.Transport == "stdio" && finalCommand == "" {
			replyError(w, http.StatusBadRequest, "command is required for stdio transport")
			return
		}
	}

	query, args := u.Build("crew_mcp_servers", "id = ?", id)
	if _, err := h.db.ExecContext(r.Context(), query, args...); err != nil {
		replyInternalError(w, h.logger, "update crew integration", err)
		return
	}

	h.broadcastEvent("integration.updated", workspaceID, map[string]string{
		"id": id, "scope": "crew", "crew_id": crewID,
	})

	// Return updated
	var s crewMCPServerResponse
	var enabled int
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT id, crew_id, workspace_mcp_server_id, name, display_name, transport,
			endpoint, command, args_json, env_json, config_json, icon, enabled, default_access,
			created_at, updated_at,
			(SELECT COUNT(*) FROM agent_mcp_bindings WHERE mcp_server_id = crew_mcp_servers.id AND mcp_server_scope = 'crew')
		FROM crew_mcp_servers WHERE id = ?`, id).Scan(
		&s.ID, &s.CrewID, &s.WorkspaceMCPServerID, &s.Name, &s.DisplayName, &s.Transport,
		&s.Endpoint, &s.Command, &s.ArgsJSON, &s.EnvJSON, &s.ConfigJSON,
		&s.Icon, &enabled, &s.DefaultAccess, &s.CreatedAt, &s.UpdatedAt, &s.AgentBindCount); err != nil {
		replyInternalError(w, h.logger, "fetch updated crew integration", err)
		return
	}
	s.Enabled = enabled == 1
	writeJSON(w, http.StatusOK, s)
}

// DeleteCrewIntegration removes an MCP server integration from a crew and its agent bindings.
// DELETE /api/v1/crews/{crewId}/integrations/{integrationId}

func (h *IntegrationHandler) DeleteCrewIntegration(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	crewID := r.PathValue("crewId")
	id := r.PathValue("integrationId")

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	defer tx.Rollback()

	// Collect credential IDs from bindings — retire OAuth credentials
	// that were created specifically for this integration (auto-connect flow).
	var credIDs []string
	rows, err := tx.QueryContext(r.Context(),
		`SELECT DISTINCT ab.credential_id FROM agent_mcp_bindings ab
		 JOIN credentials c ON c.id = ab.credential_id
		 WHERE ab.mcp_server_id = ? AND ab.mcp_server_scope = 'crew'
		   AND c.type = 'OAUTH2' AND c.name LIKE '%oauth%' AND c.deleted_at IS NULL AND c.workspace_id = ?`,
		id, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "list integration credentials", err)
		return
	}
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "read integration credential", err)
			return
		}
		credIDs = append(credIDs, cid)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		replyInternalError(w, h.logger, "read integration credentials", err)
		return
	}

	// Delete agent bindings for this crew server
	if _, err := tx.ExecContext(r.Context(),
		"DELETE FROM agent_mcp_bindings WHERE mcp_server_id = ? AND mcp_server_scope = 'crew'", id); err != nil {
		tx.Rollback()
		replyInternalError(w, h.logger, "delete agent bindings for crew server", err)
		return
	}

	// Retire OAuth credentials only if no other bindings reference them
	for _, cid := range credIDs {
		var remaining int
		if err := tx.QueryRowContext(r.Context(),
			"SELECT COUNT(*) FROM agent_mcp_bindings WHERE credential_id = ?", cid).Scan(&remaining); err != nil {
			replyInternalError(w, h.logger, "check credential bindings", err)
			return
		}
		if remaining > 0 {
			continue // still referenced elsewhere
		}
		res, err := tx.ExecContext(r.Context(),
			"UPDATE credentials SET deleted_at = ?, updated_at = ? WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL", time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339), cid, workspaceID)
		if err != nil {
			replyInternalError(w, h.logger, "retire OAuth credential", err)
			return
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			replyInternalError(w, h.logger, "retire OAuth credential", fmt.Errorf("retirement not acknowledged: affected=%d error=%v", n, err))
			return
		}
		if err := RecordCredentialEventTx(r.Context(), tx, cid, AuditEventRevoke, "", clientIP(r), map[string]any{"soft_delete": true, "reason": "integration_deleted", "crew_id": crewID}); err != nil {
			replyInternalError(w, h.logger, "audit OAuth credential retirement", err)
			return
		}
		var erased bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM credentials
		 WHERE id=? AND workspace_id=? AND deleted_at IS NOT NULL AND
            `+retiredCredentialErasedMaterialSQL+`) AND NOT EXISTS(SELECT 1 FROM credential_fields WHERE credential_id=?) AND NOT EXISTS(SELECT 1 FROM oauth_states WHERE credential_id=?)`, cid, workspaceID, cid, cid).Scan(&erased); err != nil || !erased {
			replyInternalError(w, h.logger, "verify retired OAuth credential", fmt.Errorf("retirement postcondition failed: %v", err))
			return
		}
		// Retain the historical row, but release the live assignments and slot
		// claims that the former hard-delete cascade removed.
		for _, query := range []string{
			"DELETE FROM agent_credentials WHERE credential_id = ?",
			"DELETE FROM credential_bindings WHERE credential_id = ?",
			"DELETE FROM credential_crews WHERE credential_id = ?",
		} {
			if _, err := tx.ExecContext(r.Context(), query, cid); err != nil {
				tx.Rollback()
				replyInternalError(w, h.logger, "release retired credential assignments", err)
				return
			}
		}
	}

	result, err := tx.ExecContext(r.Context(), `
		DELETE FROM crew_mcp_servers WHERE id = ? AND crew_id = ? AND crew_id IN
		(SELECT id FROM crews WHERE workspace_id = ?)`, id, crewID, workspaceID)
	if err != nil {
		tx.Rollback()
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		tx.Rollback()
		replyError(w, http.StatusNotFound, "Crew integration not found")
		return
	}
	if err := tx.Commit(); err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	h.broadcastEvent("integration.deleted", workspaceID, map[string]string{
		"id": id, "scope": "crew", "crew_id": crewID,
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// ---------------------------------------------------------------------------
// JSON blob → integration table migration
// ---------------------------------------------------------------------------

// parsedMCPServer holds the parsed fields for a single MCP server entry
// extracted from an mcp_config_json blob.
