package api

// OAuth credential persistence (loadOAuthCredential / storeOAuthTokens
// / storeStateWithPKCE) plus the Discover + AutoConnect endpoints that
// run after a successful flow. Extracted from oauth.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
)

type oauthCredConfig struct {
	ClientID     string
	ClientSecret string // decrypted
	AuthURL      string
	TokenURL     string
	Scopes       string

	// Resource is the RFC 8707 resource indicator recorded for this
	// credential at connect time (from RFC 9728 discovery) — empty for
	// credentials that never went through MCP discovery.
	Resource string
	// Issuer is the RFC 8414 `issuer` recorded for this credential's
	// authorization server, used to validate the RFC 9207 `iss` returned on
	// the authorization response — empty for credentials that never went
	// through MCP discovery.
	Issuer string
}

// generateOAuthState produces a hex-encoded 16-byte random state token.

// loadOAuthCredential reads a credential's OAuth config. A credential that was
// never set up for OAuth has NULL OAuth columns; they load as empty strings so
// the handlers answer "missing OAuth configuration" (400) instead of failing
// the scan with a 500 (#4906).
func (h *OAuthHandler) loadOAuthCredential(ctx context.Context, credID, wsID string) (*oauthCredConfig, error) {
	var clientID, clientSecretEnc, authURL, tokenURL, scopes, resource, issuer string
	err := h.db.QueryRowContext(ctx, `
		SELECT COALESCE(oauth_client_id, ''), COALESCE(oauth_client_secret_enc, ''),
			COALESCE(oauth_auth_url, ''), COALESCE(oauth_token_url, ''), COALESCE(oauth_scopes, ''),
			COALESCE(oauth_resource, ''), COALESCE(oauth_issuer, '')
		FROM credentials WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		credID, wsID).Scan(&clientID, &clientSecretEnc, &authURL, &tokenURL, &scopes, &resource, &issuer)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("credential not found: %w", err)
		}
		return nil, fmt.Errorf("load oauth credential: %w", err)
	}

	clientSecret := ""
	if clientSecretEnc != "" {
		decrypted, decErr := encryption.Decrypt(clientSecretEnc)
		if decErr != nil {
			return nil, fmt.Errorf("decrypt client secret: %w", decErr)
		}
		clientSecret = decrypted
	}

	return &oauthCredConfig{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AuthURL:      authURL,
		TokenURL:     tokenURL,
		Scopes:       scopes,
		Resource:     resource,
		Issuer:       issuer,
	}, nil
}

// oauthFlowCredentialAllowed reports whether the caller may run an OAuth flow
// on the credential. A flow replaces its tokens, so it follows the rule for
// replacing a value: MANAGER and above (within credential visibility). A member
// who only holds credential.create may finish the credentials they created.
func (h *OAuthHandler) oauthFlowCredentialAllowed(ctx context.Context, role string, user *AuthUser, credID, wsID string) (bool, error) {
	filter, args := credentialVisibilityFilter(role, user)
	if !canRole(role, "update") {
		if user == nil || user.ID == "" {
			return false, nil
		}
		filter += " AND c.created_by = ?"
		args = append(args, user.ID)
	}
	var ok bool
	err := h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL`+filter+`)`,
		append([]any{credID, wsID}, args...)...).Scan(&ok)
	return ok, err
}

// requireOAuthFlowCredential answers 404 for a credential the caller may not
// run a flow on, the same as for one that does not exist.
func (h *OAuthHandler) requireOAuthFlowCredential(w http.ResponseWriter, r *http.Request, credID string) bool {
	ok, err := h.oauthFlowCredentialAllowed(r.Context(), RoleFromContext(r.Context()), UserFromContext(r.Context()),
		credID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		h.logger.Error("check OAuth credential access", "error", err, "credential_id", credID)
		replyError(w, http.StatusInternalServerError, "Failed to load credential")
		return false
	}
	if !ok {
		replyError(w, http.StatusNotFound, "Credential not found")
		return false
	}
	return true
}

// storeOAuthTokens encrypts and persists token response fields into the credentials table.

func (h *OAuthHandler) storeOAuthTokens(ctx context.Context, credID string, resp *tokenResponse) error {
	encAccessToken, err := encryption.Encrypt(resp.AccessToken)
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}

	var encRefreshToken string
	if resp.RefreshToken != "" {
		encRefreshToken, err = encryption.Encrypt(resp.RefreshToken)
		if err != nil {
			return fmt.Errorf("encrypt refresh token: %w", err)
		}
	}

	expiresAt := ""
	if resp.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	}

	// An OAuth grant can finish after the credential was bound as the governance
	// model. The condition sits in the UPDATE so the check and the write are one
	// step; a person's OAuth flow never replaces that value (#5024).
	res, err := h.db.ExecContext(ctx, `
		UPDATE credentials SET
			encrypted_value = ?,
			oauth_refresh_token_enc = CASE WHEN ? != '' THEN ? ELSE oauth_refresh_token_enc END,
			oauth_token_expires_at = ?,
			status = 'ACTIVE',
			updated_at = datetime('now')
		WHERE id = ?
		  AND NOT EXISTS (SELECT 1 FROM keeper_governance_settings g
		                   WHERE g.gov_model_credential_id = credentials.id)`,
		encAccessToken, encRefreshToken, encRefreshToken, expiresAt, credID)
	if err != nil {
		return fmt.Errorf("update credentials: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		if bound, err := credentialGovernanceBound(ctx, h.db, credID); err != nil || bound {
			return errors.New("the governance model credential cannot be replaced through OAuth")
		}
	}
	return nil
}

// oauthStateTTL is how long a stored OAuth state may be used.
const oauthStateTTL = 15 * time.Minute

var (
	errOAuthStateExpired   = errors.New("OAuth state expired")
	errOAuthStateTimestamp = errors.New("OAuth state timestamp is unreadable")
)

// checkOAuthStateAge refuses a state older than oauthStateTTL or one whose
// created_at cannot be read. The column default has had two spellings:
// datetime('now') in the original schema and an ISO 8601 strftime since.
func checkOAuthStateAge(createdAt string, now time.Time) error {
	t, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		if t, err = time.Parse(time.DateTime, createdAt); err != nil {
			return fmt.Errorf("%w: %v", errOAuthStateTimestamp, err)
		}
	}
	if now.Sub(t) > oauthStateTTL {
		return errOAuthStateExpired
	}
	return nil
}

// storedOAuthState is one consumed oauth_states row.
type storedOAuthState struct {
	credentialID string
	workspaceID  string
	redirectURI  string
	codeVerifier string // encrypted
	target       oauthBindTarget
}

// consumeOAuthState deletes the state and returns its row, so a state is used
// at most once whatever happens next. It is the only reader of oauth_states
// in a sign-in or connect flow: every caller gets the same age check. An
// unknown or already used state is sql.ErrNoRows.
func consumeOAuthState(ctx context.Context, db *sql.DB, state string) (storedOAuthState, error) {
	var s storedOAuthState
	var createdAt string
	if err := db.QueryRowContext(ctx,
		`DELETE FROM oauth_states WHERE state = ?
		RETURNING credential_id, workspace_id, redirect_uri, code_verifier, created_at, mcp_origin, mcp_server_id, mcp_server_scope`, state).
		Scan(&s.credentialID, &s.workspaceID, &s.redirectURI, &s.codeVerifier, &createdAt,
			&s.target.origin, &s.target.serverID, &s.target.scope); err != nil {
		return storedOAuthState{}, err
	}
	if err := checkOAuthStateAge(createdAt, time.Now()); err != nil {
		return storedOAuthState{}, err
	}
	return s, nil
}

// replyOAuthStateError answers a consumeOAuthState failure; invalidMsg is the
// endpoint's documented message for a state it does not accept.
func replyOAuthStateError(w http.ResponseWriter, logger *slog.Logger, invalidMsg string, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusBadRequest, invalidMsg)
	case errors.Is(err, errOAuthStateExpired):
		replyError(w, http.StatusBadRequest, "OAuth state expired")
	case errors.Is(err, errOAuthStateTimestamp):
		logger.Warn("OAuth state refused", "error", err)
		replyError(w, http.StatusBadRequest, invalidMsg)
	default:
		replyInternalError(w, logger, "consume OAuth state", err)
	}
}

// storeStateWithPKCE persists the OAuth state, credential context, and PKCE verifier.
// V-14: The code_verifier is encrypted before storage for defense-in-depth.
//
// target is the MCP server the flow was started for and the origin of its MCP
// URL (zero when the flow re-authorizes an existing credential); the callback
// auto-binds the credential only to that server (oauth_autobind.go).
func (h *OAuthHandler) storeStateWithPKCE(ctx context.Context, state, credID, wsID, redirectURI, codeVerifier string, target oauthBindTarget) error {
	encVerifier, err := encryption.Encrypt(codeVerifier)
	if err != nil {
		return fmt.Errorf("encrypt code_verifier: %w", err)
	}
	// V-13: Clean up expired states (oauthStateTTL). julianday reads both
	// created_at spellings; a text comparison does not order them. A row it
	// cannot read is one no flow accepts.
	if _, err := h.db.ExecContext(ctx, `DELETE FROM oauth_states
		WHERE julianday(created_at) IS NULL OR julianday(created_at) < julianday('now', '-15 minutes')`); err != nil {
		h.logger.Warn("clean up expired OAuth states", "error", err)
	}

	_, err = h.db.ExecContext(ctx,
		`INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier, mcp_origin, mcp_server_id, mcp_server_scope)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		state, credID, wsID, redirectURI, encVerifier, target.origin, target.serverID, target.scope)
	return err
}

// ListProviders returns pre-configured OAuth providers.

func (h *OAuthHandler) Discover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MCPURL string `json:"mcp_url"`
	}
	if err := readJSON(r, &req); err != nil || req.MCPURL == "" {
		replyError(w, http.StatusBadRequest, "mcp_url is required")
		return
	}

	discovered, err := discoverOAuthFromMCPURL(r.Context(), req.MCPURL)
	if err != nil {
		h.logger.Debug("OAuth discovery failed, trying known providers", "url", req.MCPURL, "error", err)
		// Fallback: check if URL matches a known provider
		if provider := matchKnownProvider(req.MCPURL); provider != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"auth_url":      provider.AuthURL,
				"token_url":     provider.TokenURL,
				"scopes":        provider.DefaultScopes,
				"supports_dcr":  false,
				"supports_pkce": true,
				"source":        "known_provider",
			})
			return
		}
		h.logger.Warn("OAuth discovery failed", "error", err)
		replyError(w, http.StatusNotFound, "Could not discover OAuth endpoints for this issuer")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"auth_url":              discovered.AuthURL,
		"token_url":             discovered.TokenURL,
		"registration_endpoint": discovered.RegistrationEndpoint,
		"scopes":                discovered.Scopes,
		"supports_dcr":          discovered.SupportsDCR,
		"supports_pkce":         discovered.SupportsPKCE,
		"source":                "discovery",
	})
}

// AutoConnect performs the OAuth auto-connect flow for an MCP server:
// 1. Discover OAuth endpoints (or use known provider)
// 2. Dynamic Client Registration (if supported)
// 3. Create OAUTH2 credential in PENDING state
// 4. Return auth URL for browser redirect (uses backend /api/v1/oauth/callback)

func (h *OAuthHandler) AutoConnect(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var req struct {
		MCPURL            string `json:"mcp_url"`
		MCPServerID       string `json:"mcp_server_id"`
		ServerName        string `json:"server_name"`
		ProviderHint      string `json:"provider_hint"`
		OAuthClientID     string `json:"oauth_client_id"`
		OAuthClientSecret string `json:"oauth_client_secret"`
	}
	if err := readJSON(r, &req); err != nil || req.MCPURL == "" {
		replyError(w, http.StatusBadRequest, "mcp_url is required")
		return
	}
	if req.ServerName == "" {
		req.ServerName = "mcp-server"
	}
	// The server the account is connected for: the callback binds the token
	// to that server only (oauth_autobind.go). Without one nothing is bound.
	target := oauthBindTarget{origin: mcpEndpointOrigin(req.MCPURL), serverID: strings.TrimSpace(req.MCPServerID)}
	if target.serverID != "" {
		scope, err := oauthTargetScope(r.Context(), h.db, workspaceID, target.serverID)
		if err != nil {
			replyInternalError(w, h.logger, "resolve MCP server", err)
			return
		}
		if scope == "" {
			replyError(w, http.StatusBadRequest, "MCP server not found")
			return
		}
		target.scope = scope
	}
	req.OAuthClientID = strings.TrimSpace(req.OAuthClientID)
	if req.OAuthClientID == "" && req.OAuthClientSecret != "" {
		replyError(w, http.StatusBadRequest, "oauth_client_id is required when oauth_client_secret is provided")
		return
	}

	// Step 1: Resolve OAuth endpoints
	var authURL, tokenURL, scopes string
	var registrationEndpoint string
	// resource/issuer stay empty unless RFC 9728/8414 discovery actually
	// found them — a provider hint or the hardcoded known-provider fallback
	// has no canonical resource identifier to bind to, so neither must be
	// invented for those paths.
	var resource, issuer string

	if req.ProviderHint != "" {
		if p, ok := OAuthProviders[req.ProviderHint]; ok {
			authURL = p.AuthURL
			tokenURL = p.TokenURL
			scopes = p.DefaultScopes
		}
	}
	if authURL == "" {
		discovered, err := discoverOAuthFromMCPURL(r.Context(), req.MCPURL)
		if err != nil {
			if provider := matchKnownProvider(req.MCPURL); provider != nil {
				authURL = provider.AuthURL
				tokenURL = provider.TokenURL
				scopes = provider.DefaultScopes
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": "Cannot discover OAuth for this URL. This provider may require a Personal API Key instead.",
				})
				return
			}
		} else {
			authURL = discovered.AuthURL
			tokenURL = discovered.TokenURL
			scopes = discovered.Scopes
			registrationEndpoint = discovered.RegistrationEndpoint
			resource = discovered.Resource
			issuer = discovered.Issuer
		}
	}

	// Step 2: Build redirect URI from request host (backend callback)
	scheme := "http"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	redirectURI := fmt.Sprintf("%s://%s/api/v1/oauth/callback", scheme, host)

	// Step 3: Dynamic Client Registration (if available)
	clientID, clientSecret := req.OAuthClientID, req.OAuthClientSecret
	if clientID != "" {
		h.logger.Info("using operator-supplied OAuth client", "client_id", clientID, "server", req.ServerName)
	} else if registrationEndpoint != "" {
		dcr, err := dynamicClientRegister(r.Context(), registrationEndpoint, redirectURI)
		if err != nil {
			h.logger.Warn("DCR failed, returning needs_client_id", "error", err)
			writeJSON(w, http.StatusOK, map[string]any{
				"status":       "needs_client_id",
				"auth_url":     authURL,
				"token_url":    tokenURL,
				"scopes":       scopes,
				"redirect_uri": redirectURI,
				"message":      "Automatic registration not available. Please create an OAuth app and provide Client ID.",
			})
			return
		}
		clientID = dcr.ClientID
		clientSecret = dcr.ClientSecret
		h.logger.Info("DCR succeeded", "client_id", clientID, "server", req.ServerName)
	} else {
		// No DCR — return info so frontend can ask for Client ID
		writeJSON(w, http.StatusOK, map[string]any{
			"status":       "needs_client_id",
			"auth_url":     authURL,
			"token_url":    tokenURL,
			"scopes":       scopes,
			"redirect_uri": redirectURI,
			"message":      "This provider requires a Client ID. Create an OAuth app in the provider's settings.",
		})
		return
	}

	// Step 4: Create OAUTH2 credential in PENDING state
	credID := generateCUID()
	// Use a unique name to avoid conflicts with previous OAuth attempts
	credName := fmt.Sprintf("%s-oauth-%s", req.ServerName, credID[len(credID)-5:])
	user := UserFromContext(r.Context())

	var encSecret string
	if clientSecret != "" {
		var err error
		encSecret, err = encryption.Encrypt(clientSecret)
		if err != nil {
			replyError(w, http.StatusInternalServerError, "Failed to encrypt client secret")
			return
		}
	}

	if _, err := h.db.ExecContext(r.Context(), `
		INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status,
			oauth_client_id, oauth_client_secret_enc, oauth_auth_url, oauth_token_url, oauth_scopes,
			oauth_resource, oauth_issuer,
			created_by, created_at, updated_at)
		VALUES (?, ?, ?, 'OAUTH2', '', 'PENDING', ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'), datetime('now'))`,
		credID, workspaceID, credName, clientID, encSecret, authURL, tokenURL, scopes, resource, issuer, user.ID); err != nil {
		h.logger.Error("create auto-connect credential", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to create credential")
		return
	}

	// Step 5: Store CSRF state + PKCE
	state, err := generateOAuthState()
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to generate state")
		return
	}

	codeVerifier, codeChallenge, err := generatePKCE()
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to generate PKCE")
		return
	}

	if err := h.storeStateWithPKCE(r.Context(), state, credID, workspaceID, redirectURI, codeVerifier, target); err != nil {
		h.logger.Error("store OAuth state", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to store state")
		return
	}

	// Step 6: Build auth URL with PKCE
	fullAuthURL := buildOAuthURL(authURL, clientID, redirectURI, state, codeChallenge, scopes, resource)

	h.logger.Info("OAuth auto-connect ready", "server", req.ServerName, "credential_id", credID)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "authorize",
		"auth_url":      fullAuthURL,
		"credential_id": credID,
	})
}
