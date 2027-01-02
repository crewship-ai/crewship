package api

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// GoogleAuthHandler handles Google OAuth2 sign-in for users.
type GoogleAuthHandler struct {
	db        *sql.DB
	logger    *slog.Logger
	validator *auth.JWTValidator
	sessions  sessions.Store
	oauthCfg  *oauth2.Config
}

func NewGoogleAuthHandler(db *sql.DB, logger *slog.Logger, validator *auth.JWTValidator, sessionsStore sessions.Store, clientID, clientSecret, baseURL string) *GoogleAuthHandler {
	return &GoogleAuthHandler{
		db:        db,
		logger:    logger,
		validator: validator,
		sessions:  sessionsStore,
		oauthCfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     google.Endpoint,
			RedirectURL:  baseURL + "/api/v1/auth/google/callback",
			Scopes:       []string{"openid", "email", "profile"},
		},
	}
}

// Enabled returns true if Google OAuth is configured.
func (h *GoogleAuthHandler) Enabled() bool {
	return h.oauthCfg.ClientID != "" && h.oauthCfg.ClientSecret != ""
}

// Redirect initiates the Google OAuth flow.
func (h *GoogleAuthHandler) Redirect(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		replyError(w, http.StatusNotFound, "Google sign-in not configured")
		return
	}

	// 32 bytes = 256 bits — leaves a 2x margin over the NIST 128-bit
	// minimum for a CSRF nonce, since this state token is the only
	// thing protecting the OAuth callback from being forged across
	// origins. Audit M22 mitigation.
	//
	// crypto/rand failures are rare but not impossible (kernel entropy
	// pool exhaustion, syscall denial under seccomp). Ignoring the
	// error would leave `b` zero-filled and produce a constant,
	// predictable state token — an attacker who guessed the all-zero
	// shape could forge the OAuth callback. Fail-closed with 500.
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		replyInternalError(w, h.logger, "oauth state random read", err)
		return
	}
	state := base64.URLEncoding.EncodeToString(b)

	// Store state in DB for CSRF protection (single-use, validated on callback)
	redirect := r.URL.Query().Get("redirect")
	if !isSafeRedirect(redirect) {
		redirect = "/"
	}
	_, err := h.db.ExecContext(r.Context(),
		`INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri) VALUES (?, '', '', ?)`,
		state, redirect)
	if err != nil {
		replyInternalError(w, h.logger, "store oauth state", err)
		return
	}

	url := h.oauthCfg.AuthCodeURL(state, oauth2.AccessTypeOffline)
	http.Redirect(w, r, url, http.StatusTemporaryRedirect)
}

// googleUserInfo represents the response from Google's userinfo endpoint.
type googleUserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

// Callback handles the Google OAuth callback.
func (h *GoogleAuthHandler) Callback(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		replyError(w, http.StatusNotFound, "Google sign-in not configured")
		return
	}

	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")

	if state == "" || code == "" {
		replyError(w, http.StatusBadRequest, "Missing state or code")
		return
	}

	stored, err := consumeOAuthState(r.Context(), h.db, state)
	if err != nil {
		replyOAuthStateError(w, h.logger, "Invalid or expired state", err)
		return
	}
	redirectURI := stored.redirectURI

	// Exchange code for token
	token, err := h.oauthCfg.Exchange(r.Context(), code)
	if err != nil {
		h.logger.Error("oauth exchange failed", "error", err)
		replyError(w, http.StatusBadRequest, "Failed to exchange authorization code")
		return
	}

	// Fetch user info
	client := h.oauthCfg.Client(r.Context(), token)
	resp, err := client.Get("https://www.googleapis.com/oauth2/v3/userinfo")
	if err != nil {
		h.logger.Error("fetch google userinfo", "error", err)
		replyError(w, http.StatusBadGateway, "Failed to fetch user info from Google")
		return
	}
	defer resp.Body.Close()

	var userInfo googleUserInfo
	if err := json.NewDecoder(resp.Body).Decode(&userInfo); err != nil {
		h.logger.Error("decode google userinfo", "error", err)
		replyError(w, http.StatusBadGateway, "Failed to decode user info")
		return
	}

	// Find or create user
	userID, err := h.findOrCreateUser(r, userInfo, token)
	if errors.Is(err, errGoogleEmailAmbiguous) {
		// Not a server fault: the person's address is held by several
		// older accounts. Same refusal as any other, which tells them to
		// ask their administrator.
		h.logger.Warn("google sign-in refused: email matches more than one account", "ip", clientIP(r))
		http.Redirect(w, r, "/login?error=signin", http.StatusSeeOther)
		return
	}
	if errors.Is(err, errGoogleAddressTaken) {
		h.logger.Warn("google sign-in refused: address not proven", "ip", clientIP(r))
		http.Redirect(w, r, "/login?error=signin", http.StatusSeeOther)
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "find or create user", err)
		return
	}

	// A suspended account signs in nowhere: the password path refuses it,
	// and so does this one. The answer does not say why — the same
	// "could not sign you in" as any other refusal.
	if accountSuspended(r.Context(), h.db, userID) {
		h.logger.Warn("google sign-in blocked: account suspended", "user_id", userID, "ip", clientIP(r))
		http.Redirect(w, r, "/login?error=signin", http.StatusSeeOther)
		return
	}

	// Mint a fresh user_sessions row + access/refresh cookies, mirroring
	// the credentials path. OAuth callers get the same revocable lifecycle
	// as password sign-in.
	if h.sessions == nil {
		h.logger.Error("google oauth: sessions store not configured")
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	sess, err := h.sessions.Create(r.Context(), userID, r.UserAgent(), clientIP(r), auth.RefreshTokenTTL)
	if err != nil {
		replyInternalError(w, h.logger, "create session row", err)
		return
	}
	// If either Issue* call fails after Create, revoke the row so we
	// don't leave a ghost session the client never got cookies for.
	// Mirror the same pattern that NextAuthHandler.issueSession uses.
	revokeGhost := func(reason string) {
		if rerr := h.sessions.Revoke(r.Context(), sess.ID, sessions.ReasonAdminForce); rerr != nil && !errors.Is(rerr, sessions.ErrNotFound) {
			h.logger.Warn("revoke ghost google-oauth session", "sid", sess.ID, "error", rerr, "after", reason)
		}
	}
	accessTok, err := h.validator.IssueAccessToken(userID, sess.ID, userInfo.Name, userInfo.Email)
	if err != nil {
		h.logger.Error("issue access", "error", err)
		revokeGhost("issue access failure")
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	refreshTok, err := h.validator.IssueRefreshToken(userID, sess.ID)
	if err != nil {
		h.logger.Error("issue refresh", "error", err)
		revokeGhost("issue refresh failure")
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	setAuthCookies(w, r, accessTok, refreshTok)

	// Redirect to dashboard (validate again as defense-in-depth)
	target := "/"
	if redirectURI != "" && isSafeRedirect(redirectURI) {
		target = redirectURI
	}
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

// errGoogleEmailAmbiguous is findOrCreateUser's refusal when the Google
// address is held by several older accounts in different letter case.
var errGoogleEmailAmbiguous = errors.New("google sign-in: email matches more than one account")

// errGoogleAddressTaken is the refusal when the Google address is not
// confirmed, or the account with it has a password and an unproven address.
var errGoogleAddressTaken = errors.New("google sign-in: address not proven")

func (h *GoogleAuthHandler) findOrCreateUser(r *http.Request, info googleUserInfo, token *oauth2.Token) (string, error) {
	ctx := r.Context()
	now := time.Now().UTC().Format(time.RFC3339)

	// Check if account already exists
	var existingUserID string
	err := h.db.QueryRowContext(ctx,
		`SELECT userId FROM accounts WHERE provider = 'google' AND providerAccountId = ?`,
		info.Sub).Scan(&existingUserID)
	if err == nil {
		// Update tokens
		h.db.ExecContext(ctx,
			`UPDATE accounts SET access_token = ?, refresh_token = ?, expires_at = ? WHERE provider = 'google' AND providerAccountId = ?`,
			token.AccessToken, token.RefreshToken, token.Expiry.Unix(), info.Sub)
		return existingUserID, nil
	}

	// From here on the address decides, so Google has to have confirmed it.
	if !info.EmailVerified {
		return "", errGoogleAddressTaken
	}

	// Check if user with same email exists
	email := canonicalEmail(info.Email)
	userID, found, ambiguous, err := lookupUserIDByEmail(ctx, h.db, info.Email)
	if err != nil {
		return "", fmt.Errorf("check user: %w", err)
	}
	if ambiguous {
		// Several older accounts hold this address in different case.
		// Signing in to any of them would be a guess; creating another
		// would add a third. An operator has to resolve them first.
		return "", errGoogleEmailAmbiguous
	}
	if found {
		// Somebody may have chosen the password of this account without ever
		// showing that they read its mail. Joining a Google sign-in to it
		// would let both of them in.
		var unproven bool
		if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(hashed_password,'') NOT IN ('','!') AND COALESCE(email_verified,'')='' FROM users WHERE id=?`, userID).Scan(&unproven); err != nil {
			return "", fmt.Errorf("check user: %w", err)
		}
		if unproven {
			return "", errGoogleAddressTaken
		}
	}
	if !found {
		// Create new user. rand.Read failure here would produce a
		// zero-filled hex ID and collide with any prior user that
		// hit the same failure -- fail-closed instead.
		b := make([]byte, 16)
		if _, rerr := rand.Read(b); rerr != nil {
			return "", fmt.Errorf("generate user id: %w", rerr)
		}
		userID = hex.EncodeToString(b)
		_, err = h.db.ExecContext(ctx,
			`INSERT INTO users (id, email, full_name, avatar_url, email_verified, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			userID, email, info.Name, info.Picture, now, now, now)
		if err != nil {
			return "", fmt.Errorf("create user: %w", err)
		}
	}

	// Link Google account. Same fail-closed contract as the user-id
	// path: zero-filled accID would collide on the accounts table.
	accID := make([]byte, 16)
	if _, rerr := rand.Read(accID); rerr != nil {
		return "", fmt.Errorf("generate account id: %w", rerr)
	}
	_, err = h.db.ExecContext(ctx,
		`INSERT INTO accounts (id, userId, type, provider, providerAccountId, access_token, refresh_token, expires_at, token_type, scope) VALUES (?, ?, 'oauth', 'google', ?, ?, ?, ?, ?, ?)`,
		hex.EncodeToString(accID), userID, info.Sub, token.AccessToken, token.RefreshToken, token.Expiry.Unix(), token.TokenType, "openid email profile")
	if err != nil {
		return "", fmt.Errorf("link account: %w", err)
	}

	return userID, nil
}
