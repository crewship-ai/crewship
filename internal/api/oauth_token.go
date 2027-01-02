package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/jitter"
	"github.com/crewship-ai/crewship/internal/ws"
)

// tokenResponse holds the OAuth token exchange response.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

// oauthTokenClient is the prod HTTP client for the token endpoint. It is a
// package-level var (same pattern as discoveryClient in oauth_discovery.go)
// so tests can swap its Transport with httpsafe.RewriteRoundTripper and
// assert on the actual request body — including the RFC 8707 `resource`
// parameter — without weakening the SSRF guard for production traffic.
var oauthTokenClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: outboundEndpointTransport(),
	// A 307/308 would replay the body (client secret, refresh token, code)
	// to wherever the endpoint points, past the approved-hosts check (#5045).
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// exchangeOAuthCode performs the authorization_code token exchange.
//
// resource is the RFC 8707 resource indicator for the MCP server this token
// must be bound to (from the credential's discovered protected-resource
// metadata). An empty resource omits the parameter, so non-MCP OAuth
// credentials are unaffected.
func exchangeOAuthCode(ctx context.Context, tokenURL, clientID, clientSecret, code, redirectURI, codeVerifier, resource string) (*tokenResponse, error) {
	data := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirectURI},
		"client_id":    {clientID},
	}
	if clientSecret != "" {
		data.Set("client_secret", clientSecret)
	}
	if codeVerifier != "" {
		data.Set("code_verifier", codeVerifier)
	}
	if resource != "" {
		data.Set("resource", resource)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := oauthTokenClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token endpoint returned HTTP %d", resp.StatusCode)
	}

	var tokenResp tokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("parse token response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return nil, fmt.Errorf("empty access_token in response")
	}
	return &tokenResp, nil
}

// --- Token Refresh Worker ---

// StartOAuthRefreshWorker runs a background goroutine that refreshes expiring OAuth tokens.
func StartOAuthRefreshWorker(db *sql.DB, hub *ws.Hub, logger *slog.Logger, stop <-chan struct{}, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Spread this loop's phase from the other sweepers started at boot (#1891).
		if !jitter.StartupStop(stop, 5*time.Minute) {
			return
		}
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()

		// Derive a context that cancels when stop is closed
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-stop
			cancel()
		}()

		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				refreshExpiringTokens(ctx, db, hub, logger)
			}
		}
	}()
}

// expiringOAuthToken is one row of the sweep, as read.
type expiringOAuthToken struct {
	workspaceID, clientSecretEnc string
	refresh                      oauthRefreshRequest
}

func listExpiringOAuthTokens(ctx context.Context, db *sql.DB) ([]expiringOAuthToken, error) {
	// Find tokens expiring within 10 minutes
	threshold := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	rows, err := db.QueryContext(ctx, `
		SELECT id, workspace_id, encrypted_value, COALESCE(oauth_client_id, ''), COALESCE(oauth_client_secret_enc, ''),
			COALESCE(oauth_token_url, ''), oauth_refresh_token_enc, COALESCE(oauth_resource, '')
		FROM credentials
		WHERE type = 'OAUTH2' AND status = 'ACTIVE'
			AND oauth_token_expires_at != '' AND oauth_token_expires_at < ?
			AND oauth_refresh_token_enc != '' AND deleted_at IS NULL`, threshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []expiringOAuthToken
	for rows.Next() {
		var t expiringOAuthToken
		if err := rows.Scan(&t.refresh.credentialID, &t.workspaceID, &t.refresh.accessEnc, &t.refresh.clientID, &t.clientSecretEnc,
			&t.refresh.tokenURL, &t.refresh.refreshEnc, &t.refresh.resource); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func refreshExpiringTokens(ctx context.Context, db *sql.DB, hub *ws.Hub, logger *slog.Logger) {
	// Read to the end first: each refresh waits for a remote endpoint, and an
	// open cursor would hold a connection for all of them.
	expiring, err := listExpiringOAuthTokens(ctx, db)
	if err != nil {
		logger.Error("query expiring OAuth tokens", "error", err)
		return
	}

	for _, t := range expiring {
		if ctx.Err() != nil {
			return
		}
		req := t.refresh
		id := req.credentialID
		if t.clientSecretEnc != "" {
			d, decErr := encryption.Decrypt(t.clientSecretEnc)
			if decErr != nil {
				logger.Error("decrypt OAuth client secret during refresh", "credential_id", id, "error", decErr)
				continue
			}
			req.clientSecret = d
		}
		refreshToken, err := encryption.Decrypt(req.refreshEnc)
		if err != nil {
			logger.Error("decrypt OAuth refresh token during refresh", "credential_id", id, "error", err)
			if _, dbErr := expireOAuthCredential(ctx, db, req); dbErr != nil {
				logger.Error("mark credential expired", "credential_id", id, "error", dbErr)
			}
			continue
		}
		if refreshToken == "" {
			continue
		}
		req.refreshToken = refreshToken

		var rejected *oauthRefreshRejectedError
		_, refreshed, err := refreshOAuthCredential(ctx, db, req)
		switch {
		case errors.Is(err, errTokenEndpointNotApproved):
			logger.Warn("OAuth token not refreshed: token endpoint is not an approved host", "credential_id", id)
		case errors.Is(err, errOAuthCredentialChanged):
			logger.Info("OAuth token refresh dropped: credential changed meanwhile", "credential_id", id)
		case errors.As(err, &rejected):
			logger.Error("OAuth token refresh rejected", "credential_id", id, "error", err)
			expired, dbErr := expireOAuthCredential(ctx, db, req)
			if dbErr != nil {
				logger.Error("mark credential expired", "credential_id", id, "error", dbErr)
			}
			if expired {
				broadcastWorkspaceEvent(hub, t.workspaceID, "credential.expired",
					map[string]string{"credential_id": id, "reason": "OAuth token refresh failed"})
			}
		case err != nil:
			// Stays ACTIVE, so the next sweep tries again.
			logger.Warn("OAuth token refresh failed, will retry", "credential_id", id, "error", err)
		case refreshed:
			logger.Info("OAuth token refreshed", "credential_id", id)
		}
	}
}

// errOAuthCredentialChanged: the credential was reconnected, revoked or
// deleted while its refresh was running, so the result was not stored.
var errOAuthCredentialChanged = errors.New("credential changed while its OAuth token was being refreshed")

// oauthRefreshRequest is one refresh of one credential. accessEnc and
// refreshEnc are the stored ciphertexts the caller read; they identify the
// generation of tokens the refresh belongs to.
type oauthRefreshRequest struct {
	credentialID, accessEnc, refreshEnc                      string
	clientID, clientSecret, tokenURL, refreshToken, resource string
}

// oauthRefreshInFlight has an entry per credential being refreshed. The sweep
// and the pre-run refresh both run in the server process, so this is where
// they meet; the conditional writes below do not depend on it.
var (
	oauthRefreshMu       sync.Mutex
	oauthRefreshInFlight = map[string]chan struct{}{}
)

// lockOAuthRefresh waits until no other refresh of the credential is running.
func lockOAuthRefresh(ctx context.Context, credID string) (unlock func(), err error) {
	for {
		oauthRefreshMu.Lock()
		running, busy := oauthRefreshInFlight[credID]
		if !busy {
			done := make(chan struct{})
			oauthRefreshInFlight[credID] = done
			oauthRefreshMu.Unlock()
			return func() {
				oauthRefreshMu.Lock()
				delete(oauthRefreshInFlight, credID)
				oauthRefreshMu.Unlock()
				close(done)
			}, nil
		}
		oauthRefreshMu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// refreshOAuthCredential refreshes one credential, one refresh at a time, and
// returns the ciphertext of the access token to use. When the stored tokens
// are no longer the ones the caller read, somebody else has just replaced
// them: the stored token is returned and the endpoint is not called
// (refreshed is false). No connection is held during the call.
func refreshOAuthCredential(ctx context.Context, db *sql.DB, req oauthRefreshRequest) (accessEnc string, refreshed bool, err error) {
	unlock, err := lockOAuthRefresh(ctx, req.credentialID)
	if err != nil {
		return "", false, err
	}
	defer unlock()

	access, refresh, err := currentOAuthTokens(ctx, db, req.credentialID)
	if err != nil {
		return "", false, err
	}
	if access != req.accessEnc || refresh != req.refreshEnc {
		return access, false, nil
	}
	if !oauthTokenEndpointPermitted(ctx, db, req.credentialID, req.tokenURL) {
		return "", false, errTokenEndpointNotApproved
	}

	// Once the endpoint rotates the token the submitted one is dead, so a
	// caller that goes away must not stop the new one from being stored.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	resp, err := refreshOAuthToken(ctx, req.tokenURL, req.clientID, req.clientSecret, req.refreshToken, req.resource)
	if err != nil {
		return "", false, err
	}

	newAccess, err := encryption.Encrypt(resp.AccessToken)
	if err != nil {
		return "", false, fmt.Errorf("encrypt refreshed access token: %w", err)
	}
	// The refresh token changes only if a new one was issued.
	newRefresh := req.refreshEnc
	if resp.RefreshToken != "" && resp.RefreshToken != req.refreshToken {
		if newRefresh, err = encryption.Encrypt(resp.RefreshToken); err != nil {
			return "", false, fmt.Errorf("encrypt refreshed refresh token: %w", err)
		}
	}
	expiresAt := ""
	if resp.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	}
	return storeRefreshedOAuthTokens(ctx, db, req, newAccess, newRefresh, expiresAt)
}

// storeRefreshedOAuthTokens writes a refresh result unless the credential moved
// on during the call. The stored ciphertext alone does not tell: re-encryption
// under a new key changes it and keeps the token, and dropping the result then
// would lose the only refresh token the provider still accepts.
func storeRefreshedOAuthTokens(ctx context.Context, db *sql.DB, req oauthRefreshRequest, newAccess, newRefresh, expiresAt string) (accessEnc string, refreshed bool, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("store refreshed tokens: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	access, refresh, err := currentOAuthTokens(ctx, tx, req.credentialID)
	if err != nil {
		return "", false, err
	}
	if !sameOAuthSecret(refresh, req.refreshEnc) {
		return access, false, nil // reconnected
	}
	if newRefresh == req.refreshEnc {
		newRefresh = refresh
	}
	if sameOAuthSecret(access, req.accessEnc) {
		_, err = tx.ExecContext(ctx, `
			UPDATE credentials SET encrypted_value = ?, oauth_refresh_token_enc = ?, oauth_token_expires_at = ?, updated_at = datetime('now')
			WHERE id = ?`, newAccess, newRefresh, expiresAt, req.credentialID)
		access, refreshed = newAccess, true
	} else {
		// Somebody stored a newer access token and kept the refresh token,
		// which this refresh may have spent: keep theirs, store the successor.
		_, err = tx.ExecContext(ctx, `
			UPDATE credentials SET oauth_refresh_token_enc = ?, updated_at = datetime('now') WHERE id = ?`,
			newRefresh, req.credentialID)
	}
	if err != nil {
		return "", false, fmt.Errorf("store refreshed tokens: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("store refreshed tokens: %w", err)
	}
	return access, refreshed, nil
}

// sameOAuthSecret reports whether two stored values hold the same token.
func sameOAuthSecret(a, b string) bool {
	if a == b {
		return true
	}
	x, errX := encryption.Decrypt(a)
	y, errY := encryption.Decrypt(b)
	return errX == nil && errY == nil && x == y
}

// currentOAuthTokens reads the stored ciphertexts of a credential that may
// still be refreshed, or errOAuthCredentialChanged.
func currentOAuthTokens(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, credID string) (accessEnc, refreshEnc string, err error) {
	err = q.QueryRowContext(ctx, `
		SELECT encrypted_value, COALESCE(oauth_refresh_token_enc, '') FROM credentials
		WHERE id = ? AND status = 'ACTIVE' AND deleted_at IS NULL`, credID).Scan(&accessEnc, &refreshEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", errOAuthCredentialChanged
	}
	if err != nil {
		return "", "", fmt.Errorf("read OAuth tokens: %w", err)
	}
	return accessEnc, refreshEnc, nil
}

// expireOAuthCredential marks the credential EXPIRED if it still holds the
// tokens the failed refresh was made with, and reports whether it did.
func expireOAuthCredential(ctx context.Context, db *sql.DB, req oauthRefreshRequest) (bool, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE credentials SET status = 'EXPIRED', updated_at = datetime('now')
		WHERE id = ? AND status = 'ACTIVE' AND deleted_at IS NULL
		  AND oauth_refresh_token_enc = ? AND encrypted_value = ?`,
		req.credentialID, req.refreshEnc, req.accessEnc)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// oauthRefreshRejectedError is the authorization server's verdict that this
// refresh token or client will not work again. Every other failure may pass.
type oauthRefreshRejectedError struct{ msg string }

func (e *oauthRefreshRejectedError) Error() string { return e.msg }

// classifyOAuthRefreshFailure turns a token endpoint answer without a token
// into an error. Only known protocol codes are repeated in the message: an
// endpoint may reflect the submitted token in its error text.
func classifyOAuthRefreshFailure(status int, body []byte) error {
	var answer struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	msg := fmt.Sprintf("refresh endpoint returned HTTP %d without a token", status)

	if status == http.StatusTooManyRequests || status >= 500 {
		return errors.New(msg)
	}
	switch answer.Error {
	case "temporarily_unavailable", "server_error", "slow_down":
		return errors.New(msg + ": " + answer.Error)
	case "invalid_grant", "invalid_client", "unauthorized_client", "unsupported_grant_type",
		// Not in RFC 6749; sent by providers that answer a rejection with 200.
		"bad_refresh_token", "invalid_refresh_token", "incorrect_client_credentials",
		"invalid_client_id", "bad_client_secret", "token_revoked", "token_expired":
		return &oauthRefreshRejectedError{msg + ": " + answer.Error}
	}
	// RFC 6749 section 5.2 answers a refused grant with 400 or 401. 410 says the
	// endpoint is gone for good. Anything else is not a verdict on the token: a
	// proxy's 403, a 404 during a deployment, or an unknown code sent with 200,
	// which is also how some providers report their own outage.
	switch {
	case status == http.StatusBadRequest, status == http.StatusUnauthorized, status == http.StatusGone:
		return &oauthRefreshRejectedError{msg}
	}
	return errors.New(msg)
}

func refreshOAuthToken(ctx context.Context, tokenURL, clientID, clientSecret, refreshToken, resource string) (*tokenResponse, error) {
	data := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}
	if clientSecret != "" {
		data.Set("client_secret", clientSecret)
	}
	if resource != "" {
		data.Set("resource", resource)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := oauthTokenClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("refresh request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read refresh response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, classifyOAuthRefreshFailure(resp.StatusCode, body)
	}

	var tokenResp tokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("parse refresh response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return nil, classifyOAuthRefreshFailure(resp.StatusCode, body)
	}
	return &tokenResp, nil
}
