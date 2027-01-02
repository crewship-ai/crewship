package api

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
)

// oauthBindTarget is the MCP server an OAuth flow was started for, carried on
// the OAuth state from POST /oauth/auto-connect to the callback. Origin is
// the origin of the MCP URL the account was connected for.
type oauthBindTarget struct {
	origin   string
	serverID string
	scope    string // "crew" or "workspace"
}

// autoBindCredentialToMCPServers puts a freshly connected OAuth credential on
// the bindings of the one MCP server the flow was started for.
//
// Matching servers by name, or even by name and origin, made the OWNER's
// connect a confused deputy: a MANAGER could create a crew server called
// "linear" on Linear's real host (or an empty binding to the workspace
// "linear" server) and every agent of their crew would then act as the OWNER
// in Linear, with the OWNER's approval stamped on the binding (second review,
// #5). So the rule is the narrowest that still serves the UI and the CLI:
//
//   - Only the server named on the flow (auto-connect's mcp_server_id), and
//     only while its endpoint still has the origin the account was connected
//     for.
//   - Only a crew server, and only for agents of that server's crew: their
//     empty bindings are filled, or, when none exists, every crew agent gets
//     one. That is what the crew integration panels show the admin when they
//     click Connect.
//   - A workspace server binds nothing here. It has no crew boundary, so any
//     binding filled server-side would sit in some crew the admin did not
//     look at; the admin binds the agents explicitly (the integration panel
//     PATCHes each binding it lists, or `crewship agents integrations`).
//   - A flow without a server (re-authorizing through /oauth/initiate or
//     /oauth/loopback, or an older client) binds nothing: its credential is
//     already on the bindings it was connected for.
//
// Every skipped target is logged and audited.
func (h *OAuthHandler) autoBindCredentialToMCPServers(ctx context.Context, credentialID, workspaceID string, target oauthBindTarget) {
	if target.origin == "" || target.serverID == "" {
		h.logger.Info("auto-bind skipped: the OAuth flow names no MCP server", "credential_id", credentialID)
		return
	}
	skip := func(reason, serverOrigin string) {
		h.logger.Warn("auto-bind skipped", "reason", reason, "credential_id", credentialID,
			"mcp_server_id", target.serverID, "scope", target.scope,
			"server_origin", serverOrigin, "connected_origin", target.origin)
		recordCredentialEventBestEffort(ctx, h.db, h.logger, credentialID, AuditEventMCPBinding, "", "", map[string]any{
			"outcome":          "skipped",
			"reason":           reason,
			"action":           "oauth_autobind",
			"mcp_server_id":    target.serverID,
			"mcp_server_scope": target.scope,
			"server_origin":    serverOrigin,
			"connected_origin": target.origin,
		})
	}
	if target.scope != "crew" {
		skip("workspace_server_needs_explicit_binding", "")
		return
	}

	var crewID, endpoint string
	err := h.db.QueryRowContext(ctx, `
		SELECT cs.crew_id, COALESCE(cs.endpoint, '') FROM crew_mcp_servers cs
		JOIN crews c ON c.id = cs.crew_id AND c.workspace_id = ? AND c.deleted_at IS NULL
		WHERE cs.id = ? AND cs.deleted_at IS NULL`, workspaceID, target.serverID).Scan(&crewID, &endpoint)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			h.logger.Warn("auto-bind: load MCP server", "error", err)
		}
		skip("server_not_found", "")
		return
	}
	if got := mcpEndpointOrigin(endpoint); got == "" || got != target.origin {
		skip("origin_mismatch", got)
		return
	}

	// The OWNER/ADMIN who connected the account approves the binding
	// (mcp_binding_authz.go). Anyone else's token is served only while it is
	// granted to the agent or its crew and its origin is approved.
	var approvedBy any
	var creator, creatorRole string
	if err := h.db.QueryRowContext(ctx, `
		SELECT COALESCE(c.created_by, ''), COALESCE(wm.role, '') FROM credentials c
		LEFT JOIN workspace_members wm ON wm.workspace_id = c.workspace_id AND wm.user_id = c.created_by
		WHERE c.id = ?`, credentialID).Scan(&creator, &creatorRole); err == nil && creator != "" && canRole(creatorRole, "manage") {
		approvedBy = creator
	}

	// Fill the crew's empty bindings to this server.
	res, err := h.db.ExecContext(ctx, `
		UPDATE agent_mcp_bindings SET credential_id = ?, cred_type = 'bearer', credential_approved_by = ?
		WHERE mcp_server_id = ? AND mcp_server_scope = 'crew' AND (credential_id IS NULL OR credential_id = '')
		  AND agent_id IN (SELECT id FROM agents WHERE crew_id = ? AND deleted_at IS NULL)`,
		credentialID, approvedBy, target.serverID, crewID)
	if err != nil {
		h.logger.Warn("auto-bind: update existing bindings", "error", err)
		return
	}
	if affected, _ := res.RowsAffected(); affected > 0 {
		h.logger.Info("auto-bound credential to existing bindings",
			"credential_id", credentialID, "mcp_server_id", target.serverID, "count", affected)
		return
	}

	// No existing bindings: create one for every agent of the crew.
	agentRows, err := h.db.QueryContext(ctx,
		"SELECT id FROM agents WHERE crew_id = ? AND deleted_at IS NULL", crewID)
	if err != nil {
		return
	}
	defer agentRows.Close()
	var agentIDs []string
	for agentRows.Next() {
		var agentID string
		if agentRows.Scan(&agentID) == nil {
			agentIDs = append(agentIDs, agentID)
		}
	}
	if err := agentRows.Err(); err != nil {
		h.logger.Warn("auto-bind: iterate agents", "error", err)
	}
	var count int
	for _, agentID := range agentIDs {
		if _, err := h.db.ExecContext(ctx, `
			INSERT OR IGNORE INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, enabled, created_at, credential_approved_by)
			VALUES (?, ?, ?, 'crew', ?, 'bearer', 1, datetime('now'), ?)`,
			generateCUID(), agentID, target.serverID, credentialID, approvedBy); err == nil {
			count++
		}
	}
	if count > 0 {
		h.logger.Info("auto-created bindings with credential",
			"credential_id", credentialID, "mcp_server_id", target.serverID, "agents", count)
	}
}

// oauthTargetScope returns the scope ("crew" or "workspace") of a live MCP
// server of the workspace, or "" when there is none with that id.
func oauthTargetScope(ctx context.Context, db *sql.DB, workspaceID, serverID string) (string, error) {
	var scope string
	err := db.QueryRowContext(ctx, `
		SELECT 'workspace' FROM workspace_mcp_servers WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL
		UNION ALL
		SELECT 'crew' FROM crew_mcp_servers cs JOIN crews c ON c.id = cs.crew_id AND c.deleted_at IS NULL
		WHERE cs.id = ? AND c.workspace_id = ? AND cs.deleted_at IS NULL
		LIMIT 1`, serverID, workspaceID, serverID, workspaceID).Scan(&scope)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return scope, err
}

// matchKnownProvider checks if an MCP server URL matches a known OAuth provider.
func matchKnownProvider(mcpURL string) *OAuthProvider {
	urlPatterns := map[string]string{
		"linear.app":     "linear",
		"gitlab.com":     "gitlab",
		"cloudflare.com": "cloudflare",
		"stripe.com":     "stripe",
		"notion.com":     "notion",
		"github.com":     "github",
		"googleapis.com": "google",
	}
	lower := strings.ToLower(mcpURL)
	for domain, providerKey := range urlPatterns {
		if strings.Contains(lower, domain) {
			if p, ok := OAuthProviders[providerKey]; ok {
				return &p
			}
		}
	}
	return nil
}

// mcpEndpointOrigin is scheme://host[:port] of an MCP endpoint, lowercased and
// without a default port, or "" when it is not an absolute http(s) URL.
func mcpEndpointOrigin(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}
