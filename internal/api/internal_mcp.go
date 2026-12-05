package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// ---------------------------------------------------------------------------
// MCP credential auto-resolution
// ---------------------------------------------------------------------------

// reservedMCPEnvVarPrefixes are env var prefixes that MUST NOT be auto-resolved
// from MCP configs. An agent (or anyone with MCP-edit permission) could
// otherwise drop ${INTERNAL_TOKEN} or ${ENCRYPTION_KEY} into a config and the
// auto-resolver would happily look up a workspace credential of that name and
// hand the plaintext to the MCP server process, which may be a third-party
// binary we don't control. The defense is a deny-list at the resolver entry
// point — even if a credential with one of these names somehow exists, MCP
// configs cannot reach it.
//
// This is the H4 audit fix; pair it with operator hygiene (don't name regular
// credentials with these prefixes — they would be unusable from MCP anyway).
var reservedMCPEnvVarPrefixes = []string{
	"INTERNAL_",   // sidecar / X-Internal-Token
	"NEXTAUTH_",   // session JWT secret
	"ENCRYPTION_", // credential encryption key
	"CREWSHIP_",   // crewshipd-internal config
	"JWT_",        // any JWT signing key
	"DATABASE_",   // DB connection strings
	"OLLAMA_",     // model server (local LLM)
}

// isReservedMCPEnvVar reports whether the given env var name is in a
// reserved namespace that auto-resolve must refuse to look up.
func isReservedMCPEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	for _, p := range reservedMCPEnvVarPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	return false
}

// autoResolveMCPCredentials parses MCP config JSONs for ${VAR} env references
// and finds workspace credentials whose name matches the derived prefix.
// This bridges the gap between the MCP config editor (which stores env var
// references like ${GOOGLE_ACCESS_TOKEN}) and the credential system (which
// stores credentials with names like "google-access-token-oauth-abc123").
//
// For OAUTH2 credentials, it also maps:
//   - *_CLIENT_ID env vars → oauth_client_id field (plaintext)
//   - *_CLIENT_SECRET env vars → oauth_client_secret_enc field (decrypted)
//   - *_ACCESS_TOKEN env vars → encrypted_value (with auto-refresh)
//
// References whose name matches reservedMCPEnvVarPrefixes are rejected with
// a WARN log — those namespaces are owned by crewshipd-internal config and
// must not be exfiltrated through MCP server env injection.
// Scope (credentials v2, matrix row A2): a reference resolves only to a
// credential the agent actually receives (scope.granted — the delivered set of
// agentDeliveredCredentialsSQL, which already applies grants, leases, ACTIVE
// and the host-bound gate), only while it is ACTIVE, and only after the
// delivery gate allowed the part. The lookup used to run `name LIKE` across the
// whole workspace and accept PENDING rows.
func autoResolveMCPCredentials(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	scope mcpRefScope,
	existing []mcpCredEntry,
	configs ...string,
) []mcpCredEntry {
	workspaceID := scope.workspaceID
	// Collect ${VAR} references from MCP configs.
	refs := collectMCPEnvVarRefs(configs...)
	if len(refs) == 0 {
		return existing
	}

	// Remove refs already covered by explicit agent_credentials.
	coveredVars := make(map[string]bool)
	for _, c := range existing {
		coveredVars[c.EnvVar] = true
	}
	var missing []string
	for envVar := range refs {
		if coveredVars[envVar] {
			continue
		}
		if isReservedMCPEnvVar(envVar) {
			logger.Warn("auto-resolve MCP credential refused: reserved namespace",
				"env_var", envVar, "workspace_id", workspaceID)
			continue
		}
		missing = append(missing, envVar)
	}
	if len(missing) == 0 {
		return existing
	}

	for _, envVar := range missing {
		entry, ok := resolveOneEnvVar(ctx, db, logger, scope, envVar)
		if ok {
			existing = append(existing, entry)
		}
	}

	return existing
}

// resolveOneEnvVar finds a credential for a single ${VAR} reference.
func resolveOneEnvVar(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	scope mcpRefScope,
	envVar string,
) (mcpCredEntry, bool) {
	workspaceID := scope.workspaceID
	if len(scope.granted) == 0 {
		return mcpCredEntry{}, false
	}
	grantedIDs := make([]string, 0, len(scope.granted))
	for id := range scope.granted {
		grantedIDs = append(grantedIDs, id)
	}
	sort.Strings(grantedIDs)
	grantedSQL := " AND c.id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(grantedIDs)), ",") + ")"
	grantedArgs := make([]interface{}, len(grantedIDs))
	for i, id := range grantedIDs {
		grantedArgs[i] = id
	}
	prefix := strings.ToLower(strings.ReplaceAll(envVar, "_", "-"))

	// For CLIENT_ID/CLIENT_SECRET env vars, also search OAUTH2 credentials
	// that have the matching oauth_client_id field (not just by name prefix).
	isClientID := strings.HasSuffix(envVar, "_CLIENT_ID")
	isClientSecret := strings.HasSuffix(envVar, "_CLIENT_SECRET")

	// Derive the provider prefix from the env var name.
	// E.g. "GOOGLE_CLIENT_ID" → "google", "SLACK_CLIENT_SECRET" → "slack"
	oauthNamePrefix := ""
	if isClientID {
		oauthNamePrefix = strings.ToLower(strings.TrimSuffix(envVar, "_CLIENT_ID"))
	} else if isClientSecret {
		oauthNamePrefix = strings.ToLower(strings.TrimSuffix(envVar, "_CLIENT_SECRET"))
	}
	oauthNamePrefix = strings.ReplaceAll(oauthNamePrefix, "_", "-")

	var query string
	var queryArgs []interface{}
	if isClientID || isClientSecret {
		// Scope the OAUTH2 fallback to credentials whose name matches the provider prefix,
		// not any arbitrary OAUTH2 credential in the workspace.
		query = `
			SELECT ` + credDeliveryMetaColumns + `, c.encrypted_value,
				c.oauth_client_id, c.oauth_client_secret_enc, c.oauth_token_url,
				c.oauth_refresh_token_enc, c.oauth_token_expires_at, COALESCE(c.oauth_resource, '')
			FROM credentials c
			WHERE c.workspace_id = ? AND c.deleted_at IS NULL AND c.status = 'ACTIVE'
			  AND (c.name LIKE ? OR (c.type = 'OAUTH2' AND c.name LIKE ? AND c.oauth_client_id != '' AND c.oauth_client_id IS NOT NULL))` + grantedSQL + `
			ORDER BY c.created_at DESC LIMIT 1`
		queryArgs = append([]interface{}{workspaceID, prefix + "%", oauthNamePrefix + "%"}, grantedArgs...)
	} else {
		query = `
			SELECT ` + credDeliveryMetaColumns + `, c.encrypted_value,
				c.oauth_client_id, c.oauth_client_secret_enc, c.oauth_token_url,
				c.oauth_refresh_token_enc, c.oauth_token_expires_at, COALESCE(c.oauth_resource, '')
			FROM credentials c
			WHERE c.workspace_id = ? AND c.name LIKE ? AND c.deleted_at IS NULL
			  AND c.status = 'ACTIVE'` + grantedSQL + `
			ORDER BY c.created_at DESC LIMIT 1`
		queryArgs = append([]interface{}{workspaceID, prefix + "%"}, grantedArgs...)
	}

	row := db.QueryRowContext(ctx, query, queryArgs...)

	var encValue string
	var oaClientID, oaSecretEnc, oaTokenURL, oaRefreshEnc, oaExpiresAt, oaResource sql.NullString
	meta, err := scanCredDeliveryMeta(row, &encValue,
		&oaClientID, &oaSecretEnc, &oaTokenURL, &oaRefreshEnc, &oaExpiresAt, &oaResource)
	id, credType := meta.ID, meta.Type
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			logger.Warn("auto-resolve MCP credential", "env_var", envVar, "error", err)
		}
		return mcpCredEntry{}, false
	}

	// For OAUTH2 credentials, map env var names to the correct fields.
	valueDecided := false
	if credType == "OAUTH2" {
		if isClientID && oaClientID.Valid && oaClientID.String != "" {
			logger.Debug("auto-resolved MCP credential (oauth_client_id)", "env_var", envVar, "credential_id", id)
			return meta.annotate(mcpCredEntry{ID: id, EnvVar: envVar, Value: oaClientID.String, Type: credType}), true
		}
		if isClientSecret && oaSecretEnc.Valid && oaSecretEnc.String != "" {
			// The client secret is refresh material: Decide refuses it for the
			// agent's environment (warned only while delivery_v2 is off).
			if !scope.gate.allowDelivery(ctx, meta, creddelivery.PartRefreshToken, creddelivery.ConsumerAgentEnv) {
				return mcpCredEntry{}, false
			}
			dec, err := encryption.Decrypt(oaSecretEnc.String)
			if err != nil {
				logger.Warn("decrypt oauth_client_secret", "id", id, "error", err)
				return mcpCredEntry{}, false
			}
			logger.Debug("auto-resolved MCP credential (oauth_client_secret)", "env_var", envVar, "credential_id", id)
			return meta.annotate(mcpCredEntry{ID: id, EnvVar: envVar, Value: dec, Type: credType}), true
		}
		// The access token is the credential's value: decide before the
		// pre-run refresh, so a refused token is not refreshed either.
		if !scope.gate.allowDelivery(ctx, meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv) {
			return mcpCredEntry{}, false
		}
		valueDecided = true
		// For access token env vars, refresh if needed.
		if oaRefreshEnc.Valid && oaRefreshEnc.String != "" && oaTokenURL.Valid {
			encValue = ensureFreshOAuthToken(ctx, db, logger, id, encValue,
				oaClientID.String, oaSecretEnc.String, oaTokenURL.String,
				oaRefreshEnc.String, oaExpiresAt.String, oaResource.String)
		}
	}

	if !valueDecided && !scope.gate.allowDelivery(ctx, meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv) {
		return mcpCredEntry{}, false
	}
	dec, err := encryption.Decrypt(encValue)
	if err != nil {
		logger.Warn("decrypt auto-resolved MCP credential", "id", id, "error", err)
		return mcpCredEntry{}, false
	}

	logger.Debug("auto-resolved MCP credential", "env_var", envVar, "credential_id", id)
	// The three returns above and this one all omit AgentIDs, so these entries
	// are crew-wide (#2052). That is correct for what they are — an MCP server's
	// ${VAR} reference, resolved into the agent's own environment rather than
	// into the sidecar's CredStore — but it is worth stating, because
	// resolveAgentCredentials is not the only producer of mcpCredEntry and a
	// reader who assumes it is will conclude every entry carries ownership.
	entry := meta.annotate(mcpCredEntry{ID: id, EnvVar: envVar, Value: dec, Type: credType})
	if credType == "AI_CLI_TOKEN" {
		// M-03: a legacy subscription login's value is the CLI's whole login
		// (a Codex auth.json or Gemini oauth_creds.json carries the real
		// refresh token). The orchestrator tells those file-delivered logins
		// from a Claude setup-token by provider, and keeps them out of the
		// env only when it can.
		entry.Provider = meta.Provider
	}
	return entry, true
}

// mcpRefScope is what a ${VAR} reference may resolve against: the workspace,
// the credential ids the agent receives, and the run's delivery gate.
type mcpRefScope struct {
	workspaceID string
	granted     map[string]bool
	gate        *credDeliveryGate
}

// collectMCPEnvVarRefs extracts ${VAR} references from the "env" blocks of
// MCP config JSON strings.
func collectMCPEnvVarRefs(configs ...string) map[string]bool {
	refs := make(map[string]bool)
	for _, cfg := range configs {
		if cfg == "" {
			continue
		}
		var wrapper struct {
			MCPServers map[string]struct {
				Env map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(cfg), &wrapper); err != nil {
			continue
		}
		for _, srv := range wrapper.MCPServers {
			for _, val := range srv.Env {
				if strings.HasPrefix(val, "${") && strings.HasSuffix(val, "}") {
					varName := val[2 : len(val)-1]
					if varName != "" {
						refs[varName] = true
					}
				}
			}
		}
	}
	return refs
}

// ensureFreshOAuthToken checks whether an OAUTH2 credential's access token is
// about to expire and refreshes it if needed.  Returns the (possibly updated)
// encrypted access token value.
func ensureFreshOAuthToken(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	credID string,
	currentEncValue string,
	clientID, clientSecretEnc, tokenURL, refreshTokenEnc, expiresAt, resource string,
) string {
	// Check if token expires within the next 5 minutes.
	if expiresAt != "" {
		expiry, err := time.Parse(time.RFC3339, expiresAt)
		if err == nil && time.Until(expiry) > 5*time.Minute {
			return currentEncValue // Still fresh.
		}
	}

	// The refresh runs inside crewshipd (the value never leaves it), which
	// Decide allows for any credential; asked anyway so this decrypt site is
	// registered with the delivery decision like every other one.
	if !creddelivery.Decide(creddelivery.Input{CredentialID: credID, Type: CredTypeOAuth2,
		Part: creddelivery.PartRefreshToken, Consumer: creddelivery.ConsumerOAuthRefresh, Purpose: "pre_run_refresh"}).Allow {
		return currentEncValue
	}
	// Decrypt client secret (may be empty for public/PKCE OAuth clients).
	clientSecret := ""
	if clientSecretEnc != "" {
		var err error
		clientSecret, err = encryption.Decrypt(clientSecretEnc)
		if err != nil {
			logger.Warn("decrypt client secret for token refresh", "credential_id", credID, "error", err)
			return currentEncValue
		}
	}
	refreshToken, err := encryption.Decrypt(refreshTokenEnc)
	if err != nil {
		logger.Warn("decrypt refresh token", "credential_id", credID, "error", err)
		return currentEncValue
	}

	if !oauthTokenEndpointPermitted(ctx, db, credID, tokenURL) {
		logger.Warn("OAuth token not refreshed: token endpoint is not an approved host", "credential_id", credID)
		return currentEncValue
	}

	// Call the token endpoint.
	tokenResp, err := refreshOAuthToken(ctx, tokenURL, clientID, clientSecret, refreshToken, resource)
	if err != nil {
		logger.Warn("refresh OAuth token before exec", "credential_id", credID, "error", err)
		return currentEncValue
	}

	// Encrypt and persist the new access token.
	newEnc, err := encryption.Encrypt(tokenResp.AccessToken)
	if err != nil {
		logger.Warn("encrypt refreshed token", "credential_id", credID, "error", err)
		return currentEncValue
	}

	newExpiry := time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)

	// Update refresh token only if a new one was issued.
	if tokenResp.RefreshToken != "" && tokenResp.RefreshToken != refreshToken {
		newRefreshEnc, err := encryption.Encrypt(tokenResp.RefreshToken)
		if err != nil {
			logger.Warn("encrypt refreshed refresh token", "credential_id", credID, "error", err)
			return currentEncValue
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE credentials SET
				encrypted_value = ?, oauth_token_expires_at = ?,
				oauth_refresh_token_enc = ?, status = 'ACTIVE', updated_at = datetime('now')
			WHERE id = ?`, newEnc, newExpiry, newRefreshEnc, credID); err != nil {
			logger.Error("persist refreshed OAuth tokens", "credential_id", credID, "error", err)
			return currentEncValue
		}
	} else {
		if _, err := db.ExecContext(ctx, `
			UPDATE credentials SET
				encrypted_value = ?, oauth_token_expires_at = ?,
				status = 'ACTIVE', updated_at = datetime('now')
			WHERE id = ?`, newEnc, newExpiry, credID); err != nil {
			logger.Error("persist refreshed OAuth token", "credential_id", credID, "error", err)
			return currentEncValue
		}
	}

	logger.Info("refreshed OAuth token before agent exec", "credential_id", credID, "new_expiry", newExpiry)
	return newEnc
}
