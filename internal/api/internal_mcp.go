package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/providerlogin"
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
	if scope.consumers == nil {
		scope.consumers = collectMCPEnvVarRefConsumers(configs...)
	}
	// A reference that names a row the run already delivers is resolved by
	// the orchestrator from that row's value, into the agent env. Decide it
	// here for that consumer too, so the audit and the mode match what the
	// orchestrator does (it re-decides and withholds; nothing is decrypted or
	// failed here).
	scope.auditDeliveredRefs(ctx, logger, existing)
	if len(refs) == 0 {
		return existing
	}

	// Remove refs already covered by explicit agent_credentials.
	coveredVars := make(map[string]bool)
	for _, c := range existing {
		coveredVars[c.EnvVar] = true
		for _, f := range c.Fields {
			coveredVars[f.EnvVar] = true
		}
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

// mcpRefExactName matches a credential named like the variable itself, with
// dashes or underscores. It goes before a name that only starts that way.
const mcpRefExactName = `(REPLACE(LOWER(c.name), '_', '-') = ?)`

// resolveOneEnvVar finds a credential for a single ${VAR} reference: one of
// exactly that name, or else the newest whose name starts with it. Nothing
// stands in for a credential the name or the variable already belongs to
// (noteMissingRef).
func resolveOneEnvVar(
	ctx context.Context,
	db *sql.DB,
	logger *slog.Logger,
	scope mcpRefScope,
	envVar string,
) (mcpCredEntry, bool) {
	workspaceID := scope.workspaceID
	if len(scope.granted) == 0 {
		scope.noteMissingRef(ctx, db, logger, envVar)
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
			  AND (` + mcpRefExactName + ` OR c.name LIKE ? OR (c.type = 'OAUTH2' AND c.name LIKE ? AND c.oauth_client_id != '' AND c.oauth_client_id IS NOT NULL))` + grantedSQL + `
			ORDER BY ` + mcpRefExactName + ` DESC, c.created_at DESC LIMIT 1`
		queryArgs = append([]interface{}{workspaceID, prefix, prefix + "%", oauthNamePrefix + "%"}, append(grantedArgs, prefix)...)
	} else {
		query = `
			SELECT ` + credDeliveryMetaColumns + `, c.encrypted_value,
				c.oauth_client_id, c.oauth_client_secret_enc, c.oauth_token_url,
				c.oauth_refresh_token_enc, c.oauth_token_expires_at, COALESCE(c.oauth_resource, '')
			FROM credentials c
			WHERE c.workspace_id = ? AND (` + mcpRefExactName + ` OR c.name LIKE ?) AND c.deleted_at IS NULL
			  AND c.status = 'ACTIVE'` + grantedSQL + `
			ORDER BY ` + mcpRefExactName + ` DESC, c.created_at DESC LIMIT 1`
		queryArgs = append([]interface{}{workspaceID, prefix, prefix + "%"}, append(grantedArgs, prefix)...)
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
		} else {
			scope.noteMissingRef(ctx, db, logger, envVar)
		}
		return mcpCredEntry{}, false
	}
	exact := strings.ReplaceAll(strings.ToLower(meta.Name), "_", "-") == prefix
	if !exact && scope.noteMissingRef(ctx, db, logger, envVar) {
		return mcpCredEntry{}, false
	}

	// Credentials v2 (security review 2, finding 2): an LLM key is never
	// resolved into an MCP config or env, by any part; decided before any
	// decrypt.
	if mcpRefLLMKey(meta, envVar) {
		scope.refuseLLMKeyRef(ctx, logger, meta, envVar)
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
			if !scope.allowDelivery(ctx, meta, creddelivery.PartRefreshToken, envVar) {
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
		if !scope.allowDelivery(ctx, meta, creddelivery.PartValue, envVar) {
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

	if !valueDecided && !scope.allowDelivery(ctx, meta, creddelivery.PartValue, envVar) {
		return mcpCredEntry{}, false
	}
	dec, err := encryption.Decrypt(encValue)
	if err != nil {
		logger.Warn("decrypt auto-resolved MCP credential", "id", id, "error", err)
		return mcpCredEntry{}, false
	}

	logger.Debug("auto-resolved MCP credential", "env_var", envVar, "credential_id", id)
	// An OAuth credential is named after its server on purpose.
	if !exact && credType != "OAUTH2" {
		scope.gate.note(fmt.Sprintf("MCP servers ask for ${%s}. This agent has no credential of that name, so they get credential %s, whose name only starts the same. The next release stops doing this: if it is the right credential, assign it to the agent as %s.", envVar, id, envVar))
	}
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
	// consumers is, per referenced name, where its value goes: the env of a
	// stdio MCP server or, for an HTTP server, the agent env the CLI expands
	// it from (collectMCPEnvVarRefConsumers). A name without an entry is the
	// agent env.
	consumers map[string]map[creddelivery.Consumer]bool
}

// noteMissingRef reports whether a reference belongs to a credential this agent
// cannot use, and then tells the user that the variable is missing: one of the
// workspace has exactly that name, or the variable is assigned or bound for
// this agent; <variable>_<FIELD> belongs to it the same way. Another credential must not stand in for it, or taking one away
// would hand out another. A deleted credential counts: its row and its name
// stay until a new one takes the name. If it cannot be checked, it belongs.
func (s mcpRefScope) noteMissingRef(ctx context.Context, db *sql.DB, logger *slog.Logger, envVar string) bool {
	agentID := ""
	if s.gate != nil {
		agentID = s.gate.agentID
	}
	var taken bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM (
			SELECT c.id AS credential_id, c.name AS variable FROM credentials c WHERE c.workspace_id = ?1
			UNION ALL
			SELECT ac.credential_id, ac.env_var_name FROM agent_credentials ac WHERE ac.agent_id = ?3
			UNION ALL
			SELECT b.credential_id, b.slot FROM credential_bindings b LEFT JOIN agents a ON a.id = ?3
			WHERE b.workspace_id = ?1
			  AND (b.scope = 'WORKSPACE' OR (b.scope = 'CREW' AND b.crew_id = a.crew_id) OR (b.scope = 'AGENT' AND b.agent_id = a.id))
		) v
		WHERE REPLACE(LOWER(v.variable), '_', '-') = ?2
		   OR EXISTS (SELECT 1 FROM credential_fields f WHERE f.credential_id = v.credential_id
				AND REPLACE(LOWER(v.variable || '_' || f.key), '_', '-') = ?2))`,
		s.workspaceID, strings.ToLower(strings.ReplaceAll(envVar, "_", "-")), agentID).Scan(&taken)
	if err != nil {
		logger.Warn("check who an MCP reference belongs to", "env_var", envVar, "error", err)
		return true
	}
	if taken {
		s.gate.note(fmt.Sprintf("MCP servers ask for ${%s}, but the credential for it is not available to this agent, so the variable is missing. Check that the credential is valid and assigned to the agent.", envVar))
	}
	return taken
}

// refConsumers lists the consumers of one reference, sorted.
func (s mcpRefScope) refConsumers(envVar string) []creddelivery.Consumer {
	set := s.consumers[envVar]
	if len(set) == 0 {
		return []creddelivery.Consumer{creddelivery.ConsumerAgentEnv}
	}
	out := make([]creddelivery.Consumer, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// allowDelivery asks the gate about part for every consumer of the reference; all
// must allow it.
func (s mcpRefScope) allowDelivery(ctx context.Context, meta credDeliveryMeta, part creddelivery.Part, envVar string) bool {
	ok := true
	for _, c := range s.refConsumers(envVar) {
		if !s.gate.allowDelivery(ctx, meta, part, c) {
			ok = false
		}
	}
	return ok
}

// loginMode is a delivered provider login's cleartext mode part ("" for
// every other credential, and for a login delivered without it).
func (e mcpCredEntry) loginMode() string {
	if e.Type != providerlogin.Type {
		return ""
	}
	for _, f := range e.Fields {
		if f.Key == providerlogin.PartMode && !f.IsSecret {
			return f.Value
		}
	}
	return ""
}

// mcpRefLLMKey reports whether a ${VAR} reference resolves to an LLM key
// (orchestrator.LLMShapedKey, the rule the orchestrator applies before it
// writes a referenced value into the agent env).
func mcpRefLLMKey(meta credDeliveryMeta, envVar string) bool {
	return orchestrator.LLMShapedKey(classificationCredential(meta.ID, meta.Type, providerlogin.Canonical(meta.Provider), envVar, meta.LoginMode))
}

// refuseLLMKeyRef logs and audits an LLM key withheld from an MCP reference.
// It never fails the run: the key keeps working through the sidecar.
func (s mcpRefScope) refuseLLMKeyRef(ctx context.Context, logger *slog.Logger, meta credDeliveryMeta, envVar string) {
	if logger != nil {
		logger.Warn("LLM key referenced by MCP config withheld: the sidecar holds it, no MCP server gets it",
			"credential_id", meta.ID, "env_var", envVar)
	}
	g := s.gate
	if g == nil || g.db == nil || meta.ID == "" {
		return
	}
	for _, c := range s.refConsumers(envVar) {
		if !g.dedup.first(strings.Join([]string{g.agentID, meta.ID, "mcp_ref", string(c), orchestrator.ReasonLLMKeyMCPReference}, "\x00")) {
			continue
		}
		agentID := g.agentID
		var one int
		if agentID != "" && g.db.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id = ?`, agentID).Scan(&one) != nil {
			agentID = ""
		}
		recordCredentialEventBestEffort(ctx, g.db, logger, meta.ID, AuditEventDeliveryDecision, agentID, "", map[string]any{
			"outcome":  "withheld",
			"mode":     string(creddelivery.ModeRefused),
			"reason":   orchestrator.ReasonLLMKeyMCPReference,
			"part":     string(creddelivery.PartValue),
			"consumer": string(c),
			"purpose":  g.purpose,
			"agent":    g.agentID,
			"env_var":  envVar,
			"enforced": true,
		})
	}
}

// auditDeliveredRefs decides, for the audit only, every reference that names
// an already-delivered entry: an LLM key is recorded as withheld, anything
// else is decided for the reference's consumers as a withhold (never a run
// failure). The orchestrator applies the same rule before it writes the
// value into the agent env.
func (s mcpRefScope) auditDeliveredRefs(ctx context.Context, logger *slog.Logger, existing []mcpCredEntry) {
	if s.gate == nil || len(s.consumers) == 0 {
		return
	}
	audit := *s.gate
	audit.withholdOnly = true
	audit.refused = nil
	view := s
	view.gate = &audit
	seen := map[string]bool{}
	for _, e := range existing {
		if e.ID == "" || e.Value == "" || seen[e.EnvVar] {
			continue
		}
		if _, ok := s.consumers[e.EnvVar]; !ok {
			continue
		}
		seen[e.EnvVar] = true
		meta := credDeliveryMeta{ID: e.ID, Type: e.Type, Provider: e.Provider, Sensitivity: e.Sensitivity, HandleOnly: e.HandleOnly,
			LoginMode: e.loginMode()}
		if e.AgentDeliveryException {
			meta.AgentDelivery = credAgentDeliveryException
		}
		if mcpRefLLMKey(meta, e.EnvVar) {
			view.refuseLLMKeyRef(ctx, logger, meta, e.EnvVar)
			continue
		}
		view.allowDelivery(ctx, meta, creddelivery.PartValue, e.EnvVar)
	}
}

// collectMCPEnvVarRefConsumers lists, per ${VAR} named anywhere in the MCP
// configs (env, headers, url, httpUrl), the consumers its value reaches: the
// env of a stdio server, otherwise the agent env the CLI expands it from.
func collectMCPEnvVarRefConsumers(configs ...string) map[string]map[creddelivery.Consumer]bool {
	out := map[string]map[creddelivery.Consumer]bool{}
	for _, cfg := range configs {
		if cfg == "" {
			continue
		}
		var wrapper struct {
			MCPServers map[string]struct {
				Command   string            `json:"command"`
				Type      string            `json:"type"`
				Transport string            `json:"transport"`
				Env       map[string]string `json:"env"`
				Headers   map[string]string `json:"headers"`
				URL       string            `json:"url"`
				HTTPURL   string            `json:"httpUrl"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(cfg), &wrapper); err != nil {
			continue
		}
		for _, srv := range wrapper.MCPServers {
			c := creddelivery.ConsumerAgentEnv
			switch t := firstNonEmptyOf(srv.Type, srv.Transport); {
			case t != "":
				if strings.EqualFold(t, "stdio") {
					c = creddelivery.ConsumerStdioMCP
				}
			case srv.Command != "" && srv.URL == "" && srv.HTTPURL == "":
				c = creddelivery.ConsumerStdioMCP
			}
			vals := []string{srv.URL, srv.HTTPURL}
			for _, v := range srv.Env {
				vals = append(vals, v)
			}
			for _, v := range srv.Headers {
				vals = append(vals, v)
			}
			for _, v := range vals {
				for _, m := range mcpRefNameRE.FindAllStringSubmatch(v, -1) {
					name := firstNonEmptyOf(m[1], m[2], m[3])
					if out[name] == nil {
						out[name] = map[creddelivery.Consumer]bool{}
					}
					out[name][c] = true
				}
			}
		}
	}
	return out
}

// mcpRefNameRE matches ${env:VAR}, ${VAR} and $VAR, as the orchestrator's
// envRefScanRE does.
var mcpRefNameRE = regexp.MustCompile(`\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}|\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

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

	// A rejected refresh does not expire the credential here; that verdict is
	// the sweep's, which also announces it.
	newEnc, refreshed, err := refreshOAuthCredential(ctx, db, oauthRefreshRequest{
		credentialID: credID, accessEnc: currentEncValue, refreshEnc: refreshTokenEnc,
		clientID: clientID, clientSecret: clientSecret, tokenURL: tokenURL,
		refreshToken: refreshToken, resource: resource,
	})
	if err != nil {
		logger.Warn("refresh OAuth token before exec", "credential_id", credID, "error", err)
		return currentEncValue
	}
	if refreshed {
		logger.Info("refreshed OAuth token before agent exec", "credential_id", credID)
	}
	return newEnc
}

func firstNonEmptyOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
