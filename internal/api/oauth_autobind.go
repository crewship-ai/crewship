package api

import (
	"context"
	"net/url"
	"strings"
)

// autoBindCredentialToMCPServers finds MCP servers matching the credential's
// name prefix and binds the credential to their agent bindings.
// E.g., credential "linear-oauth-abc12" matches server "linear".
//
// The name alone is not enough: a MANAGER may create a crew server called
// "linear" on a host they control, and an OWNER connecting Linear would then
// hand that server their token with their approval. So a server is bound only
// when its endpoint has the same origin as mcpOrigin, the MCP URL the OAuth
// flow was started for (POST /oauth/auto-connect, carried on the OAuth state).
// A flow started without one (re-authorizing an existing credential through
// /oauth/initiate or /oauth/loopback) binds nothing: its credential is already
// on the bindings it was connected for. Every skipped server is logged and
// audited.
func (h *OAuthHandler) autoBindCredentialToMCPServers(ctx context.Context, credentialID, workspaceID, mcpOrigin string) {
	// Get credential name to derive server name prefix
	var credName string
	if err := h.db.QueryRowContext(ctx,
		"SELECT name FROM credentials WHERE id = ?", credentialID).Scan(&credName); err != nil {
		return
	}
	if mcpOrigin == "" {
		h.logger.Info("auto-bind skipped: the OAuth flow names no MCP server origin", "credential_id", credentialID)
		return
	}

	// The OWNER/ADMIN who connected the account approves the binding
	// (mcp_binding_authz.go). Anyone else's token is served only while it is
	// granted to the agent or its crew.
	var approvedBy any
	var creator, creatorRole string
	if err := h.db.QueryRowContext(ctx, `
		SELECT COALESCE(c.created_by, ''), COALESCE(wm.role, '') FROM credentials c
		LEFT JOIN workspace_members wm ON wm.workspace_id = c.workspace_id AND wm.user_id = c.created_by
		WHERE c.id = ?`, credentialID).Scan(&creator, &creatorRole); err == nil && creator != "" && canRole(creatorRole, "manage") {
		approvedBy = creator
	}

	// Extract server name: "linear-oauth-abc12" → "linear"
	serverName := credName
	if idx := strings.Index(credName, "-oauth"); idx > 0 {
		serverName = credName[:idx]
	}

	// Find matching MCP servers (both crew and workspace scoped)
	type mcpMatch struct {
		serverID string
		scope    string
		crewID   string // only set for crew scope
		endpoint string
	}
	var matches []mcpMatch

	// Crew-scoped servers
	crewRows, err := h.db.QueryContext(ctx, `
		SELECT cs.id, cs.crew_id, COALESCE(cs.endpoint, '') FROM crew_mcp_servers cs
		JOIN crews c ON c.id = cs.crew_id AND c.workspace_id = ?
		WHERE cs.name = ? AND cs.deleted_at IS NULL`, workspaceID, serverName)
	if err != nil {
		h.logger.Warn("auto-bind: find crew MCP servers", "error", err)
	} else {
		for crewRows.Next() {
			var m mcpMatch
			if crewRows.Scan(&m.serverID, &m.crewID, &m.endpoint) == nil {
				m.scope = "crew"
				matches = append(matches, m)
			}
		}
		if err := crewRows.Err(); err != nil {
			h.logger.Warn("auto-bind: iterate crew MCP servers", "error", err)
		}
		crewRows.Close()
	}

	// Workspace-scoped servers
	wsRows, err := h.db.QueryContext(ctx, `
		SELECT id, COALESCE(endpoint, '') FROM workspace_mcp_servers
		WHERE workspace_id = ? AND name = ? AND deleted_at IS NULL`, workspaceID, serverName)
	if err != nil {
		h.logger.Warn("auto-bind: find workspace MCP servers", "error", err)
	} else {
		for wsRows.Next() {
			var m mcpMatch
			if wsRows.Scan(&m.serverID, &m.endpoint) == nil {
				m.scope = "workspace"
				matches = append(matches, m)
			}
		}
		if err := wsRows.Err(); err != nil {
			h.logger.Warn("auto-bind: iterate workspace MCP servers", "error", err)
		}
		wsRows.Close()
	}

	for _, m := range matches {
		if got := mcpEndpointOrigin(m.endpoint); got == "" || got != mcpOrigin {
			h.logger.Warn("auto-bind skipped: server endpoint is not the origin the account was connected for",
				"credential_id", credentialID, "mcp_server_id", m.serverID, "scope", m.scope,
				"server_origin", got, "connected_origin", mcpOrigin)
			recordCredentialEventBestEffort(ctx, h.db, h.logger, credentialID, AuditEventMCPBinding, "", "", map[string]any{
				"outcome":          "skipped",
				"reason":           "origin_mismatch",
				"action":           "oauth_autobind",
				"mcp_server_id":    m.serverID,
				"mcp_server_scope": m.scope,
				"server_origin":    got,
				"connected_origin": mcpOrigin,
			})
			continue
		}
		// Update existing bindings that have no credential
		res, err := h.db.ExecContext(ctx, `
			UPDATE agent_mcp_bindings SET credential_id = ?, cred_type = 'bearer', credential_approved_by = ?
			WHERE mcp_server_id = ? AND mcp_server_scope = ? AND (credential_id IS NULL OR credential_id = '')`,
			credentialID, approvedBy, m.serverID, m.scope)
		if err != nil {
			h.logger.Warn("auto-bind: update existing bindings", "error", err)
			continue
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			h.logger.Info("auto-bound credential to existing bindings",
				"credential_id", credentialID, "server", serverName, "scope", m.scope, "count", affected)
			continue
		}

		// No existing bindings — create bindings for agents in the crew (crew scope only)
		if m.scope != "crew" || m.crewID == "" {
			continue
		}
		agentRows, err := h.db.QueryContext(ctx,
			"SELECT id FROM agents WHERE crew_id = ? AND deleted_at IS NULL", m.crewID)
		if err != nil {
			continue
		}
		var count int
		for agentRows.Next() {
			var agentID string
			if agentRows.Scan(&agentID) != nil {
				continue
			}
			if _, err := h.db.ExecContext(ctx, `
				INSERT OR IGNORE INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, enabled, created_at, credential_approved_by)
				VALUES (?, ?, ?, ?, ?, 'bearer', 1, datetime('now'), ?)`,
				generateCUID(), agentID, m.serverID, m.scope, credentialID, approvedBy); err == nil {
				count++
			}
		}
		if err := agentRows.Err(); err != nil {
			h.logger.Warn("auto-bind: iterate agents", "error", err)
		}
		agentRows.Close()
		if count > 0 {
			h.logger.Info("auto-created bindings with credential",
				"credential_id", credentialID, "server", serverName, "scope", m.scope, "agents", count)
		}
	}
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
