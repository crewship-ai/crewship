package api

// OAuth flow handlers — Initiate / Callback / Exchange / Loopback +
// runLoopbackServer. Extracted from oauth.go for readability; the
// shared handler struct, provider table, and crypto helpers stay
// in the main file.

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"html"

	"github.com/crewship-ai/crewship/internal/encryption"
)

func (h *OAuthHandler) Initiate(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Tier alignment (#1034): the OAuth connect flow lands the same OAUTH2
	// credential row that POST /credentials creates, so it uses the same
	// layered gate — MANAGER+ via role, or an explicit credential.create
	// capability grant. Previously ADMIN+ only, which broke the /credentials
	// entry point for a MANAGER: they could create the OAUTH2 row but the
	// authorize step 403'd.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialCreate, "oauth.initiate", "workspace:"+workspaceID,
		"create") {
		return
	}

	var req struct {
		CredentialID string `json:"credential_id"`
		RedirectURI  string `json:"redirect_uri"`
	}
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	if req.CredentialID == "" {
		replyError(w, http.StatusBadRequest, "credential_id is required")
		return
	}
	if !h.requireOAuthFlowCredential(w, r, req.CredentialID) {
		return
	}

	// Load credential OAuth config
	cred, err := h.loadOAuthCredential(r.Context(), req.CredentialID, workspaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "OAuth credential not found")
		} else {
			h.logger.Error("load OAuth credential", "error", err)
			replyError(w, http.StatusInternalServerError, "Failed to load credential")
		}
		return
	}
	if cred.ClientID == "" || cred.AuthURL == "" {
		replyError(w, http.StatusBadRequest, "Credential missing oauth_client_id or oauth_auth_url")
		return
	}

	// Generate state token
	state, err := generateOAuthState()
	if err != nil {
		h.logger.Error("generate OAuth state", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to generate state token")
		return
	}

	// Default redirect URI = Crewship backend callback
	redirectURI := req.RedirectURI
	if redirectURI == "" {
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
		redirectURI = fmt.Sprintf("%s://%s/api/v1/oauth/callback", scheme, host)
	}

	// Generate PKCE
	codeVerifier, codeChallenge, err := generatePKCE()
	if err != nil {
		h.logger.Error("generate PKCE", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to generate PKCE")
		return
	}

	// Store state + PKCE verifier for CSRF validation and token exchange
	if err := h.storeStateWithPKCE(r.Context(), state, req.CredentialID, workspaceID, redirectURI, codeVerifier, oauthBindTarget{}); err != nil {
		h.logger.Error("store OAuth state", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to store OAuth state")
		return
	}

	// Build auth URL with PKCE
	fullURL := buildOAuthURL(cred.AuthURL, cred.ClientID, redirectURI, state, codeChallenge, cred.Scopes, cred.Resource)

	writeJSON(w, http.StatusOK, map[string]string{
		"auth_url": fullURL,
		"state":    state,
	})
}

// Callback handles the OAuth provider callback after user consent.

func (h *OAuthHandler) Callback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	errParam := r.URL.Query().Get("error")
	// RFC 9207: the authorization server MAY echo its issuer identifier back
	// on the redirect. Validated below, once the credential (and therefore
	// its expected issuer) has been loaded.
	issParam := r.URL.Query().Get("iss")

	if errParam != "" {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("OAuth error: %s", errParam))
		return
	}
	if code == "" || state == "" {
		replyError(w, http.StatusBadRequest, "Missing code or state parameter")
		return
	}

	stored, err := consumeOAuthState(r.Context(), h.db, state)
	if err != nil {
		replyOAuthStateError(w, h.logger, "Invalid or expired state token", err)
		return
	}
	credentialID, workspaceID, redirectURI := stored.credentialID, stored.workspaceID, stored.redirectURI
	codeVerifier, target := stored.codeVerifier, stored.target

	// V-14: Decrypt PKCE code_verifier
	if codeVerifier != "" {
		decrypted, decErr := encryption.Decrypt(codeVerifier)
		if decErr != nil {
			h.logger.Error("decrypt code_verifier", "error", decErr)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		codeVerifier = decrypted
	}

	// Load credential OAuth config for token exchange
	cred, loadErr := h.loadOAuthCredential(r.Context(), credentialID, workspaceID)
	if loadErr != nil {
		if errors.Is(loadErr, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
		} else {
			h.logger.Error("load OAuth credential in callback", "error", loadErr)
			replyError(w, http.StatusInternalServerError, "Internal server error")
		}
		return
	}

	// RFC 9207 mix-up defence: reject before ever exchanging the code if the
	// authorization response's issuer doesn't match the one this credential
	// was bound to at connect time.
	if issErr := validateIssuer(cred.Issuer, issParam); issErr != nil {
		h.logger.Warn("OAuth issuer validation failed", "error", issErr, "credential_id", credentialID)
		replyError(w, http.StatusBadRequest, "Issuer validation failed")
		return
	}

	// Exchange code for tokens (with PKCE verifier if present)
	tokenResp, err := exchangeOAuthCodeGated(r.Context(), h.db, credentialID, cred.TokenURL, cred.ClientID, cred.ClientSecret, code, redirectURI, codeVerifier, cred.Resource)
	if errors.Is(err, errTokenEndpointNotApproved) {
		replyError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("OAuth token exchange failed", "error", err, "credential_id", credentialID)
		replyError(w, http.StatusBadGateway, "Token exchange failed")
		return
	}

	// Encrypt and store tokens
	if err := h.storeOAuthTokens(r.Context(), credentialID, tokenResp); err != nil {
		h.logger.Error("store OAuth tokens", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to store tokens")
		return
	}

	h.logger.Info("OAuth tokens stored", "credential_id", credentialID)

	// Auto-bind the credential to the one MCP server the flow was started
	// for (oauth_autobind.go).
	h.autoBindCredentialToMCPServers(r.Context(), credentialID, workspaceID, target)

	// Redirect to frontend credentials page
	w.Header().Set("Content-Type", "text/html")
	fmt.Fprintf(w, `<html><body><script>window.close(); window.opener && window.opener.location.reload();</script><p>Authorization successful! You can close this window.</p></body></html>`)
}

// Exchange handles manual code exchange — for when the automatic callback
// doesn't work (private IP, firewall, etc.). The frontend collects the
// authorization code and POSTs it here.

func (h *OAuthHandler) Exchange(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Same layered gate as Initiate (#1034) — manual code exchange is just
	// the fallback leg of the same connect flow.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialCreate, "oauth.exchange", "workspace:"+workspaceID,
		"create") {
		return
	}

	var req struct {
		CredentialID string `json:"credential_id"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirect_uri"`
		CodeVerifier string `json:"code_verifier"`
		State        string `json:"state"`
	}
	if err := readJSON(r, &req); err != nil || req.CredentialID == "" || req.Code == "" {
		replyError(w, http.StatusBadRequest, "credential_id and code are required")
		return
	}
	if !h.requireOAuthFlowCredential(w, r, req.CredentialID) {
		return
	}

	// PKCE source. A request must carry a state from Initiate or Loopback, a
	// code_verifier of its own, or both:
	//   - state: the stored row is consumed (single use, oauthStateTTL) and
	//     its verifier is used. A code_verifier sent alongside must equal the
	//     stored one; a different verifier is refused and the state is spent.
	//   - code_verifier only: for a flow Crewship did not start (the CLI's
	//     --code-verifier), used as sent.
	//   - neither: refused, so no exchange runs without a PKCE verifier.
	codeVerifier := req.CodeVerifier
	redirectURI := req.RedirectURI
	if req.State == "" && req.CodeVerifier == "" {
		replyError(w, http.StatusBadRequest, "state or code_verifier is required")
		return
	}
	if req.State != "" {
		stored, err := consumeOAuthState(r.Context(), h.db, req.State)
		if err != nil {
			replyOAuthStateError(w, h.logger, "Invalid or expired OAuth state", err)
			return
		}
		// Validate that the state belongs to this credential
		if stored.credentialID != req.CredentialID {
			replyError(w, http.StatusBadRequest, "OAuth state does not match credential")
			return
		}
		// V-14: Decrypt stored PKCE verifier
		storedVerifier := ""
		if stored.codeVerifier != "" {
			decrypted, decErr := encryption.Decrypt(stored.codeVerifier)
			if decErr != nil {
				replyError(w, http.StatusInternalServerError, "Failed to decrypt state")
				return
			}
			storedVerifier = decrypted
		}
		if req.CodeVerifier != "" && subtle.ConstantTimeCompare([]byte(req.CodeVerifier), []byte(storedVerifier)) != 1 {
			replyError(w, http.StatusBadRequest, "code_verifier does not match the OAuth state")
			return
		}
		codeVerifier = storedVerifier
		if redirectURI == "" {
			redirectURI = stored.redirectURI
		}
	}

	// Load credential OAuth config
	cred, err := h.loadOAuthCredential(r.Context(), req.CredentialID, workspaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Credential not found")
		} else {
			h.logger.Error("load OAuth credential in exchange", "error", err)
			replyError(w, http.StatusInternalServerError, "Failed to load credential")
		}
		return
	}
	if cred.ClientID == "" || cred.TokenURL == "" {
		replyError(w, http.StatusBadRequest, "Credential missing OAuth configuration")
		return
	}

	// Exchange code for tokens with the PKCE verifier chosen above
	//
	// NOTE: this manual fallback (used when the automatic redirect can't
	// reach Crewship — private IP, firewall) has no `iss` to validate: the
	// frontend only extracts `code` from the pasted redirect URL, so RFC
	// 9207 validation is only enforced on the Callback/Loopback paths that
	// see the full authorization response. Documented as a known gap in the
	// PR rather than silently declared fixed.
	tokenResp, err := exchangeOAuthCodeGated(r.Context(), h.db, req.CredentialID, cred.TokenURL, cred.ClientID, cred.ClientSecret, req.Code, redirectURI, codeVerifier, cred.Resource)
	if errors.Is(err, errTokenEndpointNotApproved) {
		replyError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("OAuth manual code exchange failed", "error", err, "credential_id", req.CredentialID)
		replyError(w, http.StatusBadGateway, "Token exchange failed")
		return
	}

	// Encrypt and store tokens
	if err := h.storeOAuthTokens(r.Context(), req.CredentialID, tokenResp); err != nil {
		h.logger.Error("store OAuth tokens from exchange", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to store tokens")
		return
	}

	h.logger.Info("OAuth tokens stored via manual exchange", "credential_id", req.CredentialID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "credential_id": req.CredentialID})
}

// Loopback starts an OAuth flow using a temporary loopback HTTP server.
// This is the same approach as `gh auth login`, `gcloud auth login`, etc.
// Works on localhost without any domain or public IP — the browser and
// server are on the same machine.

func (h *OAuthHandler) Loopback(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Same layered gate as Initiate (#1034) — loopback is the localhost /
	// private-IP leg of the same connect flow.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialCreate, "oauth.loopback", "workspace:"+workspaceID,
		"create") {
		return
	}

	var req struct {
		CredentialID string `json:"credential_id"`
	}
	if err := readJSON(r, &req); err != nil || req.CredentialID == "" {
		replyError(w, http.StatusBadRequest, "credential_id is required")
		return
	}
	if !h.requireOAuthFlowCredential(w, r, req.CredentialID) {
		return
	}

	// Load credential OAuth config
	cred, err := h.loadOAuthCredential(r.Context(), req.CredentialID, workspaceID)
	if err != nil {
		replyError(w, http.StatusNotFound, "OAuth credential not found")
		return
	}
	if cred.ClientID == "" || cred.AuthURL == "" || cred.TokenURL == "" {
		replyError(w, http.StatusBadRequest, "Credential missing OAuth configuration")
		return
	}

	// Find a free port for the loopback server
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.logger.Error("find free port for OAuth loopback", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to start loopback server")
		return
	}
	port := listener.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	// Generate state token
	state, err := generateOAuthState()
	if err != nil {
		listener.Close()
		replyError(w, http.StatusInternalServerError, "Failed to generate state")
		return
	}

	// Generate PKCE
	codeVerifier, codeChallenge, err := generatePKCE()
	if err != nil {
		listener.Close()
		replyError(w, http.StatusInternalServerError, "Failed to generate PKCE")
		return
	}

	// Store state + PKCE verifier as Initiate does. The loopback listener
	// keeps its own copy, but a browser that cannot reach the API host's
	// 127.0.0.1 finishes through POST /oauth/exchange with this state, and
	// that path takes the verifier from the stored row.
	if err := h.storeStateWithPKCE(r.Context(), state, req.CredentialID, workspaceID, redirectURI, codeVerifier, oauthBindTarget{}); err != nil {
		listener.Close()
		h.logger.Error("store OAuth loopback state", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to store OAuth state")
		return
	}

	// Build auth URL with PKCE
	fullAuthURL := buildOAuthURL(cred.AuthURL, cred.ClientID, redirectURI, state, codeChallenge, cred.Scopes, cred.Resource)

	// Start loopback callback server in background
	credID := req.CredentialID
	go h.runLoopbackServer(listener, state, credID, workspaceID, cred.ClientID, cred.ClientSecret, cred.TokenURL, redirectURI, codeVerifier, cred.Resource, cred.Issuer)

	h.logger.Info("OAuth loopback started", "port", port, "credential_id", credID)

	writeJSON(w, http.StatusOK, map[string]any{
		"auth_url":      fullAuthURL,
		"loopback_port": port,
		"state":         state,
	})
}

// runLoopbackServer handles the OAuth callback on a temporary loopback server.

func (h *OAuthHandler) runLoopbackServer(
	listener net.Listener,
	expectedState string,
	credentialID string,
	workspaceID string,
	clientID string,
	clientSecret string,
	tokenURL string,
	redirectURI string,
	codeVerifier string,
	resource string,
	expectedIssuer string,
) {
	defer listener.Close()

	done := make(chan struct{})
	mux := http.NewServeMux()

	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		defer close(done)

		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		errParam := r.URL.Query().Get("error")

		if errParam != "" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<html><body><h2>Authorization failed</h2><p>%s</p><p>You can close this window.</p></body></html>`, html.EscapeString(errParam))
			return
		}

		if code == "" || state != expectedState {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h2>Invalid callback</h2><p>Missing code or invalid state. You can close this window.</p></body></html>`)
			return
		}

		// RFC 9207 mix-up defence — same check as the Callback handler.
		if issErr := validateIssuer(expectedIssuer, r.URL.Query().Get("iss")); issErr != nil {
			h.logger.Warn("OAuth loopback issuer validation failed", "error", issErr, "credential_id", credentialID)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h2>Issuer validation failed</h2><p>You can close this window.</p></body></html>`)
			return
		}

		// Spend the stored state so the same flow cannot also finish
		// through POST /oauth/exchange, and so a flow already finished
		// there is not run a second time here.
		if _, err := consumeOAuthState(r.Context(), h.db, state); err != nil {
			h.logger.Warn("OAuth loopback state refused", "error", err, "credential_id", credentialID)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h2>Authorization already used or expired</h2><p>You can close this window.</p></body></html>`)
			return
		}

		// Exchange code for tokens (with PKCE verifier)
		tokenResp, err := exchangeOAuthCodeGated(r.Context(), h.db, credentialID, tokenURL, clientID, clientSecret, code, redirectURI, codeVerifier, resource)
		if err != nil {
			h.logger.Error("OAuth loopback token exchange", "error", err, "credential_id", credentialID)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h2>Token exchange failed</h2><p>Please check the server logs for details.</p><p>You can close this window.</p></body></html>`)
			return
		}

		// Encrypt and store
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		if err := h.storeOAuthTokens(ctx, credentialID, tokenResp); err != nil {
			h.logger.Error("store loopback tokens", "error", err)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><h2>Failed to store token</h2><p>You can close this window.</p></body></html>`)
			return
		}

		h.logger.Info("OAuth loopback completed", "credential_id", credentialID)
		// Loopback re-authorizes an existing credential: no MCP server, so
		// nothing new is bound (oauth_autobind.go).
		h.autoBindCredentialToMCPServers(ctx, credentialID, workspaceID, oauthBindTarget{})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><script>window.close()</script><h2>Authorization successful!</h2><p>You can close this window.</p></body></html>`)
	})

	server := &http.Server{Handler: mux}
	go func() {
		select {
		case <-done:
			// Give browser time to receive the response
			time.Sleep(500 * time.Millisecond)
		case <-time.After(120 * time.Second):
			h.logger.Warn("OAuth loopback timed out", "credential_id", credentialID)
		}
		server.Close()
	}()

	server.Serve(listener)
}

// Discover handles OAuth metadata discovery for an MCP server URL.
// Returns auth_url, token_url, registration_endpoint, and capabilities.
