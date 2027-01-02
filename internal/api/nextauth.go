package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// Path-scope on the refresh cookie keeps the long-lived token out of
// the bulk of the API surface. Only /api/auth/* paths ever receive it
// — that's still the entire NextAuth-compat surface (signin, signout,
// session, csrf, refresh) but excludes /api/v1/* and the WebSocket,
// where a leaked refresh cookie would be most damaging. The slightly
// looser scope (vs. just /api/auth/token/refresh) is what makes
// signOut able to revoke the user_sessions row even when the access
// cookie has expired — without it, the only carrier of session_id
// would be a 15-min-expired access token, leaving a stale row in the
// "Active sessions" list for 30 days after the user idle-logged-out.
const refreshCookiePath = "/api/auth/"

// NextAuthHandler implements the endpoints that next-auth/react client SDK expects.
// This allows the static-exported Next.js frontend to use signIn(), signOut(), useSession().
type NextAuthHandler struct {
	db        *sql.DB
	logger    *slog.Logger
	validator *auth.JWTValidator
	sessions  sessions.Store
}

// NewNextAuthHandler creates a NextAuthHandler for compatibility with the next-auth client SDK.
// sessionsStore must back user_sessions (migration v63); pass *sessions.DBStore in production.
func NewNextAuthHandler(db *sql.DB, logger *slog.Logger, validator *auth.JWTValidator, sessionsStore sessions.Store) *NextAuthHandler {
	return &NextAuthHandler{db: db, logger: logger, validator: validator, sessions: sessionsStore}
}

func (h *NextAuthHandler) csrfCookieName(r *http.Request) string {
	// Single HTTPS-detection source: isHTTPS so that
	// CREWSHIP_FORCE_SECURE_COOKIES (audit M27) flips both the
	// __Host- name prefix and the Secure flag together. Without
	// this, an operator who enables the flag behind a misconfigured
	// proxy would get Secure=true cookies but a non-__Host- name --
	// the flag's mismatched, browser still accepts the cookie, but
	// the __Host- contract (Secure + Path=/ + same-host) isn't
	// asserted at the name layer.
	if isHTTPS(r) {
		return "__Host-authjs.csrf-token"
	}
	return "authjs.csrf-token"
}

func (h *NextAuthHandler) csrfToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("csrfToken: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// sessionCookieName resolves the access-token cookie name for r,
// prefixed with __Secure- when the request is HTTPS so the browser
// enforces the secure-context contract.
func sessionCookieName(r *http.Request) string {
	if isHTTPS(r) {
		return "__Secure-authjs.session-token"
	}
	return "authjs.session-token"
}

// refreshCookieName resolves the refresh-token cookie name for r.
// Pair with refreshCookiePath when issuing — keeps the cookie scoped
// to the refresh endpoint instead of leaking onto every request.
func refreshCookieName(r *http.Request) string {
	if isHTTPS(r) {
		return "__Secure-authjs.refresh-token"
	}
	return "authjs.refresh-token"
}

// setAuthCookies writes both the access + refresh cookies in the
// canonical NextAuth-compatible shape: HttpOnly, SameSite=Lax, Secure
// auto-toggled by TLS, __Secure- prefix over HTTPS, refresh path-scoped
// to refreshCookiePath so it never reaches non-auth handlers.
//
// All three auth entry points (email/password, Google OAuth, the
// NextAuth bridge) used to inline this shape; centralizing it here
// means a flag change lands in one place and the three paths can't
// drift. Callers that want non-default TTLs should construct the
// cookies themselves rather than asking this helper to grow knobs.
func setAuthCookies(w http.ResponseWriter, r *http.Request, access, refresh string) {
	secure := isHTTPS(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName(r),
		Value:    access,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.AccessTokenTTL.Seconds()),
	})
	http.SetCookie(w, &http.Cookie{
		Name:     refreshCookieName(r),
		Value:    refresh,
		Path:     refreshCookiePath,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(auth.RefreshTokenTTL.Seconds()),
	})
}

// forceSecureCookies, when true, makes isHTTPS unconditionally return
// true so every auth cookie minted by this package carries the Secure
// flag regardless of request headers. Read once from
// CREWSHIP_FORCE_SECURE_COOKIES at process start; the audit's M27
// concern is the misconfigured-reverse-proxy case where
// X-Forwarded-Proto is dropped and Secure ends up false even though
// the edge connection is HTTPS, letting an MITM downgrade to HTTP and
// capture the cookie. Operators behind any HTTPS-terminating proxy
// should set this; the default (false) preserves the dev-shell
// behaviour where requests are plain HTTP and Secure=true would make
// the browser drop the cookie.
var forceSecureCookies = parseBoolEnv("CREWSHIP_FORCE_SECURE_COOKIES")

// parseBoolEnv reads a security-sensitive boolean env var. Treating any
// parse error as `false` would silently downgrade a typo'd
// CREWSHIP_FORCE_SECURE_COOKIES=ture into the insecure-cookie path the
// flag is meant to close. Fail-fast at process start so the operator
// sees the configuration error immediately and restarts with a valid
// value, rather than discovering the regression weeks later when an
// MITM captures a cookie that should have been Secure.
func parseBoolEnv(name string) bool {
	v, ok := os.LookupEnv(name)
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		panic(fmt.Sprintf("%s: invalid boolean value %q (accepted: 1/0, t/f, true/false, T/F, TRUE/FALSE)", name, v))
	}
	return b
}

// isHTTPS decides which cookie names and flags this request uses: the
// __Secure- names and Secure over HTTPS. It is a naming choice, not a trust
// decision. X-Forwarded-Proto is honoured from any peer here, because a
// wrong answer only selects the other cookie name, never grants access.
// Security decisions that depend on the scheme use RequestScheme, which
// trusts X-Forwarded-Proto only from a trusted proxy.
func isHTTPS(r *http.Request) bool {
	if forceSecureCookies {
		return true
	}
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// CSRF returns a CSRF token (GET /api/auth/csrf)
func (h *NextAuthHandler) CSRF(w http.ResponseWriter, r *http.Request) {
	token, err := h.csrfToken()
	if err != nil {
		replyInternalError(w, h.logger, "generate csrf token", err)
		return
	}
	cookieName := h.csrfCookieName(r)
	isSecure := strings.HasPrefix(cookieName, "__Host-")
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecure,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"csrfToken": token})
}

// Providers returns available auth providers (GET /api/auth/providers)
func (h *NextAuthHandler) Providers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"credentials": map[string]interface{}{
			"id":          "credentials",
			"name":        "Credentials",
			"type":        "credentials",
			"signinUrl":   "/api/auth/callback/credentials",
			"callbackUrl": "/api/auth/callback/credentials",
		},
	})
}

// Session returns the current session (GET /api/auth/session). Returns
// an empty object when no valid access cookie is present — this is what
// next-auth/react interprets as "unauthenticated" without showing an
// error. The cookie is also dropped on validation failure so a stale
// token doesn't keep getting sent until 30 days from now.
func (h *NextAuthHandler) Session(w http.ResponseWriter, r *http.Request) {
	cookieName := sessionCookieName(r)
	cookie, err := r.Cookie(cookieName)
	if err != nil || cookie.Value == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{})
		return
	}

	claims, err := h.validator.ValidateAccess(cookie.Value)
	if err != nil {
		// Only the cookie that was read. The refresh cookie may still hold a
		// live session, and the next sign-in has to see it to end it.
		h.clearAccessCookies(w, r)
		writeJSON(w, http.StatusOK, map[string]interface{}{})
		return
	}

	// Session row may have been revoked between this request and the
	// last refresh. Treat that as logged-out, same as missing cookie.
	//
	// But a transient sessions.Get failure must NOT clear cookies —
	// that's the same false-logout trap the middleware fixed: a DB
	// hiccup would evict the user permanently. Only ErrNotFound (row
	// gone) or sess.Active==false (revoked/expired) clear the cookie.
	// Only the access cookie: the refresh cookie can be of another, live
	// session, and refreshing it decides about it.
	// On other errors return 500 and leave the cookies intact so the
	// next /api/auth/session call after recovery proceeds normally.
	if h.sessions != nil && claims.Sid != "" {
		sess, err := h.sessions.Get(r.Context(), claims.Sid)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			h.clearAccessCookies(w, r)
			writeJSON(w, http.StatusOK, map[string]interface{}{})
			return
		case err != nil:
			replyInternalError(w, h.logger, "session lookup in /auth/session", err)
			return
		case !sess.Active(time.Now()):
			h.clearAccessCookies(w, r)
			writeJSON(w, http.StatusOK, map[string]interface{}{})
			return
		}
	}

	expires := time.Unix(claims.Exp, 0).UTC().Format(time.RFC3339)

	// Claims are a snapshot taken when the access token was minted, so an
	// identity edit stays invisible here until the token happens to rotate.
	// This endpoint is the only thing the UI asks "who am I" — the top bar's
	// name and avatar come from nothing else — so answer from the live row.
	// That is what made uploading an avatar look like it had done nothing.
	//
	// A failed lookup falls back to the claims rather than logging anyone
	// out: a DB hiccup must not evict a user, same posture as the revoke
	// check above. full_name and avatar_url are both nullable in the schema,
	// hence NullString for each.
	name, email, avatarURL := claims.Name, claims.Email, ""
	var dbName, dbEmail, dbAvatar sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		"SELECT full_name, email, avatar_url FROM users WHERE id = ?", claims.ID,
	).Scan(&dbName, &dbEmail, &dbAvatar); err == nil {
		name, email, avatarURL = dbName.String, dbEmail.String, dbAvatar.String
	}

	// Whether the Admin console is theirs: instance administration, not any
	// workspace role (instance_admin.go). A lookup failure answers false —
	// the console hides, the API still decides every call on its own.
	instanceAdmin, _, _ := instanceAdminStatus(r.Context(), h.db, claims.ID)

	// Links people send to others start with it, also when the sender is signed
	// in over an internal address. "" when unset or not an http(s) origin.
	publicURL := ""
	if base, err := parsePublicBase(os.Getenv("CREWSHIP_PUBLIC_URL")); err == nil {
		publicURL = base.String()
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"user": map[string]interface{}{
			"id":    claims.ID,
			"name":  name,
			"email": email,
			// Always present, "" when unset, so the client has one shape to
			// parse instead of distinguishing null from absent.
			"avatar_url":        avatarURL,
			"is_instance_admin": instanceAdmin,
		},
		"expires":    expires,
		"public_url": publicURL,
		// Sent back in X-Crewship-Session: which session this page is for.
		"session_tag": h.validator.SessionTag(claims.Sid),
	})
}

// callbackCredentialsMaxBodyBytes caps the auth POST body. An email
// (max 254 chars per RFC), a password (typically < 128 chars), a
// csrfToken (~64 chars), and a callbackUrl (~2 KB max in practice) fit
// comfortably in 16 KiB. Anything larger is malformed or hostile -- an
// unbounded `r.ParseForm()` against application/x-www-form-urlencoded
// reads the full body into memory and would otherwise let a single
// client DoS the auth endpoint with a multi-megabyte POST.
const callbackCredentialsMaxBodyBytes = 16 * 1024

// CallbackCredentials handles login (POST /api/auth/callback/credentials)
func (h *NextAuthHandler) CallbackCredentials(w http.ResponseWriter, r *http.Request) {
	csrfCookie, _ := r.Cookie(h.csrfCookieName(r))
	if csrfCookie == nil || csrfCookie.Value == "" {
		replyError(w, http.StatusForbidden, "Missing CSRF token")
		return
	}

	// Bound the body BEFORE any parse. Both the JSON branch (readJSON's
	// own 1 MB cap) and the form branch (previously unbounded) read
	// through this wrapped Body; MaxBytesReader makes the unbounded
	// ParseForm() path safe.
	r.Body = http.MaxBytesReader(w, r.Body, callbackCredentialsMaxBodyBytes)

	isJSON := strings.Contains(r.Header.Get("Content-Type"), "json")

	var email, password, csrfToken string
	var browser *browserSignIn
	if isJSON {
		var body map[string]interface{}
		if err := readJSON(r, &body); err != nil {
			replyError(w, http.StatusBadRequest, "Invalid request")
			return
		}
		if v, ok := body["email"].(string); ok {
			email = v
		}
		if v, ok := body["password"].(string); ok {
			password = v
		}
		if v, ok := body["csrfToken"].(string); ok {
			csrfToken = v
		}
		if v, ok := body["sign_in"]; ok {
			raw, err := json.Marshal(v)
			if err == nil {
				browser, err = parseBrowserSignIn(raw)
			}
			if err != nil {
				replyError(w, http.StatusBadRequest, "Invalid request")
				return
			}
		}
	} else {
		if err := r.ParseForm(); err != nil {
			// ParseForm returns the MaxBytesReader overflow error when
			// the body exceeds the cap; same shape as other malformed
			// requests so we don't enumerate the rejection reason.
			replyError(w, http.StatusBadRequest, "Invalid request")
			return
		}
		email = r.FormValue("email")
		password = r.FormValue("password")
		csrfToken = r.FormValue("csrfToken")
	}

	wantJSON := isJSON ||
		r.FormValue("json") == "true" ||
		r.FormValue("redirect") == "false"

	if subtle.ConstantTimeCompare([]byte(csrfToken), []byte(csrfCookie.Value)) != 1 {
		replyError(w, http.StatusForbidden, "Invalid CSRF token")
		return
	}

	if refuseOutdatedSignInPage(w, r, browser) {
		return
	}

	if email == "" || password == "" {
		h.respondCredentialsError(w, r, wantJSON)
		return
	}

	// Lockout-aware credentials check. Distinguishes locked-account
	// from invalid-credentials internally for logging, but the wire
	// response is the same generic CredentialsSignin so an attacker
	// can't use the response to enumerate which emails exist or
	// which are currently locked.
	now := time.Now()
	var accessTok, refreshTok, credential string
	var issueErr error
	var announceEnded func()
	userID, _, err := verifySignin(r.Context(), h.db, email, password, now, signinOriginFor(r, h.validator, now),
		func(tx *sql.Tx, identity signinIdentity) error {
			credential = identity.credential
			accessTok, refreshTok, announceEnded, issueErr = h.openBrowserSessionTx(r, tx, identity, browser, now)
			return issueErr
		})
	// First: a superseded sign-in whose place could not be handed back is an
	// outage, not an answer about the slot.
	if errors.Is(err, errSigninUnavailable) {
		h.logger.Error("sign in", "error", err)
		replyError(w, http.StatusServiceUnavailable, "Sign-in is not available right now. Try again.")
		return
	}
	if superseded := (*signInSuperseded)(nil); errors.As(err, &superseded) {
		writeSignInSuperseded(w, superseded)
		return
	}
	if issueErr != nil {
		replyInternalError(w, h.logger, "issue session", issueErr)
		return
	}
	if err != nil {
		if errors.Is(err, ErrAccountLocked) {
			h.logger.Warn("login blocked by lockout",
				"email", email, "ip", extractIP(r))
		} else if errors.Is(err, ErrAccountSuspended) {
			h.logger.Warn("login blocked: account suspended",
				"email", email, "ip", extractIP(r))
			// Only somebody with the right password gets here, so this tells
			// nobody else that the account exists.
			respondSigninError(w, r, wantJSON, "AccountSuspended")
			return
		} else if !errors.Is(err, ErrInvalidCredentials) {
			h.logger.Error("login lockout check", "error", err, "email", email)
		}
		h.respondCredentialsError(w, r, wantJSON)
		return
	}

	announceEnded()

	// Only the committed session and the password version that earned it
	// may reach the browser. A later reset retires both.
	setAuthCookies(w, r, accessTok, refreshTok)
	if err := setVerifiedLoginDeviceCookie(w, r, h.validator, userID, credential, now); err != nil {
		h.logger.Warn("login device cookie not issued", "user_id", userID, "error", err)
	}

	callbackUrl := r.FormValue("callbackUrl")
	if callbackUrl == "" {
		callbackUrl = "/"
	}
	// V-06: Prevent open redirect. isSafeRedirect closes the
	// "/\\evil.com" and embedded-backslash bypasses that the bare
	// HasPrefix check would miss (CodeQL go/bad-redirect-check).
	if !isSafeRedirect(callbackUrl) {
		callbackUrl = "/"
	}

	if wantJSON {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":     true,
			"url":    callbackUrl,
			"status": 200,
		})
	} else {
		http.Redirect(w, r, callbackUrl, http.StatusFound)
	}
}

// SignOut handles logout (POST /api/auth/signout). Revokes the session
// row server-side AND clears both cookies — once a logged-out cookie
// is somehow replayed it'll fail at the middleware's session lookup
// with reasonSessionRevoked, not just be absent.
//
// Looks at BOTH the access and refresh cookie to find the session id:
// if the access token has already expired (15 min default), the user
// can still hit signOut (browsers send refresh cookie too — the path
// scope only restricts where it's sent, /api/auth covers the refresh
// AND signout endpoint paths). Without the refresh-fallback, a tab
// that idled past access expiry would clear cookies but leave a stale
// active row in user_sessions, polluting the "Active sessions" list.
func (h *NextAuthHandler) SignOut(w http.ResponseWriter, r *http.Request) {
	// Both cookies are cleared below, so both have to be the page's own. With no
	// session in them there is nobody else's to end, and signing out works.
	sids := h.browserSessionIDs(r)
	if len(sids) > 0 && refuseOtherSession(w, r, h.validator, sids...) {
		return
	}
	// Whatever loses its cookie here ends, so no late answer can bring it back.
	// A session that goes on must not be reported as signed out.
	if len(sids) > 0 && h.sessions != nil {
		if err := h.endSessions(r.Context(), h.browserSessions(r), sessions.ReasonLogout); err != nil {
			h.logger.Error("sign out", "error", err)
			replyError(w, http.StatusServiceUnavailable, "Sign-out could not be completed. Try again.")
			return
		}
	}

	h.clearAuthCookies(w, r)

	isJSON := strings.Contains(r.Header.Get("Accept"), "json") ||
		strings.Contains(r.Header.Get("Content-Type"), "json")

	if isJSON || r.Method == "POST" {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"url": "/login",
		})
	} else {
		http.Redirect(w, r, "/login", http.StatusFound)
	}
}

// SignIn redirects to the login page (GET /api/auth/signin)
func (h *NextAuthHandler) SignIn(w http.ResponseWriter, r *http.Request) {
	callbackUrl := r.URL.Query().Get("callbackUrl")
	if callbackUrl == "" {
		callbackUrl = "/"
	}
	// V-06: Prevent open redirect. isSafeRedirect closes the
	// "/\\evil.com" and embedded-backslash bypasses that the bare
	// HasPrefix check would miss (CodeQL go/bad-redirect-check).
	if !isSafeRedirect(callbackUrl) {
		callbackUrl = "/"
	}
	http.Redirect(w, r, "/login?callbackUrl="+url.QueryEscape(callbackUrl), http.StatusFound)
}

// Error shows auth error (GET /api/auth/error)
func (h *NextAuthHandler) Error(w http.ResponseWriter, r *http.Request) {
	errType := r.URL.Query().Get("error")
	if errType == "" {
		errType = "Default"
	}
	msg := fmt.Sprintf("Authentication error: %s", errType)
	writeJSON(w, http.StatusOK, map[string]string{"error": errType, "message": msg})
}

// RefreshToken handles POST /api/auth/token/refresh.
//
// CSRF defense (layered):
//   - Path-scoped refresh cookie + SameSite=Lax — cross-site POST
//     never sends the cookie at all (browser policy).
//   - POST-only — GET-embed CSRF can't reach this handler.
//   - Origin/Referer same-origin check below — defence-in-depth.
//
// Token-theft defense — refresh-token rotation with reuse detection
// (OWASP ASVS V7.4.4 / V3.7.4):
//   - Each refresh token has a unique JTI.
//   - The session row tracks current_refresh_jti.
//   - Successful refresh CAS-rotates: old jti → new jti.
//   - A request carrying an old jti (i.e. one we've already rotated
//     past) is the theft signal: revoke the entire session and 401.
//   - One exception, the reuse grace (sessions.RefreshReuseGrace): the
//     jti the LAST rotation consumed, presented again within a few
//     seconds by the same client, is two tabs (or a replaced page)
//     racing on one shared cookie, not theft. It is answered with a
//     refresh token for the session's current jti — the chain position
//     the first request got — and nothing is rotated. Older tokens,
//     later reuse and other clients still trigger revocation on an
//     active session. Revoked and expired sessions stay inactive.
//
// On any failure both cookies are cleared so the client doesn't keep
// resending dead tokens.
func (h *NextAuthHandler) RefreshToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		replyError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}

	if !h.sameOriginRefresh(r) {
		writeAuthError(w, http.StatusForbidden, reasonSessionInvalid)
		return
	}

	// Only the name this request would be issued is read. Over HTTPS that
	// is the __Secure- cookie; an unprefixed refresh cookie there was not
	// set by this server, so it must not choose the session. (The legacy
	// unprefixed fallback for HTTPS has been retired.)
	cookie, err := r.Cookie(refreshCookieName(r))
	if err != nil || cookie.Value == "" {
		// No refresh cookie at all: a visitor who never signed in (or
		// cleared the cookies) — nothing expired, so the frontend must
		// not say it did.
		writeAuthError(w, http.StatusUnauthorized, reasonNoCredentials)
		return
	}

	// Before anything below clears a cookie or rotates the token: they may be
	// of a session that began in another tab.
	if sids := h.browserSessionIDs(r); len(sids) > 0 && refuseOtherSession(w, r, h.validator, sids...) {
		return
	}

	claims, err := h.validator.ValidateRefresh(cookie.Value)
	if err != nil {
		// It names no session, so it says nothing about the access cookie's.
		h.clearRefreshCookies(w, r)
		writeAuthError(w, http.StatusUnauthorized, reasonSessionExpired)
		return
	}

	if h.sessions == nil {
		h.logger.Error("refresh: sessions store not configured")
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Distinguish "session is gone" (clear cookies, 401) from
	// "store is temporarily unreachable" (preserve cookies, 500).
	// The frontend's tryRefresh treats 5xx as retryable_failed and
	// won't fire session-expired — see lib/api-fetch.ts. Without
	// this split, every transient DB blip on the refresh endpoint
	// would evict every authenticated user.
	sess, err := h.sessions.Get(r.Context(), claims.Sid)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		h.clearCookiesOf(w, r, claims.Sid)
		writeAuthError(w, http.StatusUnauthorized, reasonSessionRevoked)
		return
	case err != nil:
		h.logger.Error("refresh: session lookup", "error", err, "sid", claims.Sid)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	case !sess.Active(time.Now()):
		h.clearCookiesOf(w, r, claims.Sid)
		reason := reasonSessionExpired
		if sess.RevokedAt != nil {
			reason = reasonSessionRevoked
		}
		writeAuthError(w, http.StatusUnauthorized, reason)
		return
	}

	// Two live sessions in one browser: nothing here says which one the person
	// means, and renewing would quietly choose. End both; they sign in again.
	for _, other := range h.browserSessions(r) {
		if other.Sid == claims.Sid {
			continue
		}
		row, err := h.sessions.Get(r.Context(), other.Sid)
		if errors.Is(err, sessions.ErrNotFound) || (err == nil && !row.Active(time.Now())) {
			continue
		}
		if err == nil {
			err = h.endSessions(r.Context(), []*auth.Claims{other, claims}, sessions.ReasonNewSignIn)
		}
		if err != nil {
			h.logger.Error("refresh: end two sessions of one browser", "error", err)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		h.clearAuthCookies(w, r)
		writeAuthError(w, http.StatusUnauthorized, reasonSessionExpired)
		return
	}

	// Look up name/email to bake into the new access token. If the
	// user was deleted out from under us, the JOIN-fk in user_sessions
	// would have CASCADE-deleted the session — but defend anyway.
	// full_name is nullable — a provisioned account has none until the
	// person picks one. Scanning it into a bare string turned every token
	// rotation for those users into "your session was revoked by an
	// administrator", which is both false and unfixable from their side.
	// A suspended account (Admin › People) gets no new access token: the
	// same answer as a deleted one.
	var fullNameNS, emailNS sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		"SELECT full_name, email FROM users WHERE id = ? AND suspended_at IS NULL", claims.ID,
	).Scan(&fullNameNS, &emailNS); errors.Is(err, sql.ErrNoRows) {
		h.endRefusedRefresh(w, r, claims.Sid)
		return
	} else if err != nil {
		h.logger.Error("refresh: account lookup", "error", err, "sid", claims.Sid)
		replyError(w, http.StatusServiceUnavailable, "The session could not be renewed. Try again.")
		return
	}
	fullName, email := fullNameNS.String, emailNS.String

	// Mint the new tokens FIRST so we have the new refresh JTI to
	// CAS-rotate against. If anything below fails after this point we
	// have not yet committed the rotation, so the original cookie is
	// still valid and the client can simply retry.
	access, err := h.validator.IssueAccessToken(claims.ID, claims.Sid, fullName, email)
	if err != nil {
		replyInternalError(w, h.logger, "issue access on refresh", err)
		return
	}
	refresh, err := h.validator.IssueRefreshToken(claims.ID, claims.Sid)
	if err != nil {
		replyInternalError(w, h.logger, "issue refresh on refresh", err)
		return
	}
	newClaims, err := h.validator.ValidateRefresh(refresh)
	if err != nil {
		replyInternalError(w, h.logger, "validate freshly-issued refresh", err)
		return
	}

	// CAS rotate. Mismatch == replay attempt — somebody else used a
	// previous refresh in this chain and we already rotated past
	// claims.Jti. Revoke the entire session: the rightful client is
	// going to find their next request 401'd, which is correct given
	// we cannot tell rightful from impostor at this point. The store's
	// reuse grace answers the one benign race (see the doc comment)
	// before it would report a mismatch.
	// Use the same trusted-proxy policy for the decision and its audit events.
	ip := extractIP(r)
	client := sessions.RefreshClientFingerprint(r.UserAgent(), ip)
	outcome, err := sessions.RotateRefresh(r.Context(), h.sessions, claims.Sid, claims.Jti, newClaims.Jti, client)
	if err == nil && outcome.GraceJti != "" {
		// The proposed new jti was not stored. Hand out the current one
		// so this copy converges with the request that rotated.
		refresh, err = h.validator.ReissueRefreshToken(claims.ID, claims.Sid, outcome.GraceJti)
		if err != nil {
			replyInternalError(w, h.logger, "reissue refresh in reuse grace", err)
			return
		}
		// Distinct, greppable event: the grace path is the only way a
		// consumed refresh token is honoured, so every use is recorded
		// here and counted in user_sessions.refresh_grace_uses.
		h.logger.Warn("refresh token reuse within grace window — reissued current token, session kept",
			"event", "refresh_reuse_grace",
			"sid", claims.Sid, "user_id", claims.ID, "ip", ip,
			"grace_uses", outcome.GraceUses, "grace_window", sessions.RefreshReuseGrace.String())
	}
	if err != nil {
		if errors.Is(err, sessions.ErrJTIMismatch) {
			h.logger.Warn("refresh token replay detected — revoking session", "event", "refresh_replay_revoke",
				"sid", claims.Sid, "user_id", claims.ID, "ip", ip)
			h.endRefusedRefresh(w, r, claims.Sid)
			return
		}
		if errors.Is(err, sessions.ErrNotFound) {
			h.clearCookiesOf(w, r, claims.Sid)
			writeAuthError(w, http.StatusUnauthorized, reasonSessionExpired)
			return
		}
		// The store failed, which says nothing about the session.
		h.logger.Error("rotate refresh jti", "error", err, "sid", claims.Sid)
		replyError(w, http.StatusServiceUnavailable, "The session could not be renewed. Try again.")
		return
	}

	setAuthCookies(w, r, access, refresh)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":      true,
		"expires": time.Now().Add(auth.AccessTokenTTL).UTC().Format(time.RFC3339),
	})
}

// sameOriginRefresh enforces that POST /api/auth/token/refresh comes
// from a page hosted on the same origin as the request. Fetch always
// sends an Origin header on cross-origin requests; same-origin POSTs
// either omit Origin (older Safari) or set it to the page origin.
// We require either no Origin, or Origin matching the request Host.
//
// Defense-in-depth on top of the SameSite=Lax cookie + Path-scope.
// Returns true if the request looks legitimate or if both Origin and
// Referer are absent (curl, mobile native clients) — those still need
// the refresh cookie which they wouldn't have unless they obtained it
// through a same-origin signIn.
func (h *NextAuthHandler) sameOriginRefresh(r *http.Request) bool {
	host := r.Host
	if host == "" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return false
		}
		// Strip port for comparison; dev-server proxies and SSH
		// tunnels frequently swap the port.
		oh := u.Hostname()
		rh := host
		if h, _, err := net.SplitHostPort(host); err == nil {
			rh = h
		}
		return oh == rh
	}
	// No Origin header: also accept Referer same-host. Some Safari
	// versions strip Origin on same-origin same-method POSTs.
	if ref := r.Header.Get("Referer"); ref != "" {
		u, err := url.Parse(ref)
		if err != nil {
			return false
		}
		oh := u.Hostname()
		rh := host
		if h, _, err := net.SplitHostPort(host); err == nil {
			rh = h
		}
		return oh == rh
	}
	// Neither header present — accept; the cookie still has to be
	// valid which is the harder gate.
	return true
}

// issueSessionTx uses the stored spelling of the email resolved by the
// verifier. Failure to mint either token rolls back the session with it.
func (h *NextAuthHandler) issueSessionTx(r *http.Request, tx *sql.Tx, identity signinIdentity) (sid, access, refresh string, err error) {
	writer, ok := h.sessions.(sessions.TransactionCreator)
	if !ok {
		return "", "", "", errors.New("session store does not support atomic creation")
	}
	sess, err := writer.CreateTx(r.Context(), tx, identity.userID, r.UserAgent(), clientIP(r), auth.RefreshTokenTTL)
	if err != nil {
		return "", "", "", fmt.Errorf("create session: %w", err)
	}
	access, err = h.validator.IssueAccessToken(identity.userID, sess.ID, identity.fullName, identity.email)
	if err != nil {
		return "", "", "", fmt.Errorf("issue access: %w", err)
	}
	refresh, err = h.validator.IssueRefreshToken(identity.userID, sess.ID)
	if err != nil {
		return "", "", "", fmt.Errorf("issue refresh: %w", err)
	}
	return sess.ID, access, refresh, nil
}

// browserSessions returns the verified claims of every session the request's
// cookies name: usually one, two when the access and the refresh cookie are of
// different sessions. Both cookies reach /api/auth/ (refreshCookiePath), so a
// session is found also after its access cookie ran out.
func (h *NextAuthHandler) browserSessions(r *http.Request) []*auth.Claims {
	var found []*auth.Claims
	add := func(claims *auth.Claims, err error) {
		if err != nil || claims.Sid == "" || claims.ID == "" {
			return
		}
		for _, known := range found {
			if known.Sid == claims.Sid {
				return
			}
		}
		found = append(found, claims)
	}
	prefixes := []string{"__Secure-"}
	if !isHTTPS(r) { // An unprefixed cookie over HTTPS is not this server's.
		prefixes = append(prefixes, "")
	}
	for _, prefix := range prefixes {
		for _, c := range r.CookiesNamed(prefix + "authjs.session-token") {
			add(h.validator.ValidateAccess(c.Value))
		}
		for _, c := range r.CookiesNamed(prefix + "authjs.refresh-token") {
			add(h.validator.ValidateRefresh(c.Value))
		}
	}
	return found
}

func (h *NextAuthHandler) browserSessionIDs(r *http.Request) []string {
	var sids []string
	for _, claims := range h.browserSessions(r) {
		sids = append(sids, claims.Sid)
	}
	return sids
}

// endRefusedRefresh ends session sid and then its cookies. While the session
// goes on, neither the answer nor the cookies may say that it ended.
func (h *NextAuthHandler) endRefusedRefresh(w http.ResponseWriter, r *http.Request, sid string) {
	if err := h.sessions.Revoke(r.Context(), sid, sessions.ReasonAdminForce); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		h.logger.Error("refresh: end the session", "error", err, "sid", sid)
		replyError(w, http.StatusServiceUnavailable, "The session could not be renewed. Try again.")
		return
	}
	h.clearCookiesOf(w, r, sid)
	writeAuthError(w, http.StatusUnauthorized, reasonSessionRevoked)
}

// Which answer may expire which cookie. Everything else leaves both.
//
//	/session, access unreadable or expired, or its session missing or ended  access
//	refresh, refresh cookie unreadable or expired                            refresh
//	refresh, its session missing or ended, account gone or suspended,        refresh, and access unless
//	  or a used refresh token presented again                                it is of another session
//	refresh, two live sessions                                               both, once both have ended
//	sign-out                                                                 both, once their sessions ended
//	sign-in                                                                  none; it replaces them
//	X-Crewship-Session names another session (409), store failure (5xx)      none
//
// What each read of the store takes for "not there"; any other error is a
// failure, which answers 5xx, ends no session and expires no cookie.
//
//	/session      session: ErrNotFound. Account and admin flag: a failure falls
//	              back to the token's name and to "not an admin"
//	refresh       either cookie's session: ErrNotFound. Account: ErrNoRows.
//	              Rotation: ErrNotFound; ErrJTIMismatch is a token used before.
//	              Failing to end a session is a failure too
//	sign-out      session to end: ErrNotFound
//	sign-in       account: no row, answered like a wrong password. So is a failure
//	              that only an existing address can meet (errSigninUnavailable)
//	RequireAuth   CLI token: errInvalidCLIToken. Session: ErrNotFound. Credential
//	              snapshot: originalCredentialAdmissionError. It sets no cookie
//
// clearCookiesOf expires the cookies after the refresh of session sid failed.
// An access cookie of another session stays: that session has not failed.
func (h *NextAuthHandler) clearCookiesOf(w http.ResponseWriter, r *http.Request, sid string) {
	if c, err := r.Cookie(sessionCookieName(r)); err == nil {
		if claims, err := h.validator.ValidateAccess(c.Value); err == nil && claims.Sid != sid {
			h.clearRefreshCookies(w, r)
			return
		}
	}
	h.clearAuthCookies(w, r)
}

func (h *NextAuthHandler) clearRefreshCookies(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{"authjs.refresh-token", "__Secure-authjs.refresh-token"} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: refreshCookiePath, HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
}

// endSessions ends all of them or none.
func (h *NextAuthHandler) endSessions(ctx context.Context, ending []*auth.Claims, reason string) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after the commit
	announce, err := h.endSessionsTx(ctx, tx, ending, reason)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	announce()
	return nil
}

func (h *NextAuthHandler) endSessionsTx(ctx context.Context, tx *sql.Tx, ending []*auth.Claims, reason string) (func(), error) {
	var notify []func()
	for _, old := range ending {
		store, ok := h.sessions.(sessions.SingleTransactionRevoker)
		if !ok {
			return nil, errors.New("session store does not support atomic revocation")
		}
		_, tell, err := store.RevokeSessionTx(ctx, tx, old.ID, old.Sid, reason)
		if errors.Is(err, sessions.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("end session: %w", err)
		}
		if tell != nil {
			notify = append(notify, tell)
		}
	}
	return func() {
		for _, tell := range notify {
			tell()
		}
	}, nil
}

// clearAccessCookies expires the access cookie and leaves the refresh cookie.
func (h *NextAuthHandler) clearAccessCookies(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{"authjs.session-token", "__Secure-authjs.session-token"} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode, MaxAge: -1})
	}
}

// clearAuthCookies expires both cookies. Called on signOut, refresh
// failure, and detected stale cookies on /api/auth/session — the
// browser shouldn't keep sending dead tokens for 30 days.
func (h *NextAuthHandler) clearAuthCookies(w http.ResponseWriter, r *http.Request) {
	for _, c := range []struct {
		name string
		path string
	}{
		{sessionCookieName(r), "/"},
		{"authjs.session-token", "/"},
		{"__Secure-authjs.session-token", "/"},
		{refreshCookieName(r), refreshCookiePath},
		{"authjs.refresh-token", refreshCookiePath},
		{"__Secure-authjs.refresh-token", refreshCookiePath},
	} {
		http.SetCookie(w, &http.Cookie{
			Name:     c.name,
			Value:    "",
			Path:     c.path,
			HttpOnly: true,
			Secure:   isHTTPS(r),
			SameSite: http.SameSiteLaxMode,
			MaxAge:   -1,
		})
	}
}

func (h *NextAuthHandler) respondCredentialsError(w http.ResponseWriter, r *http.Request, wantJSON bool) {
	respondSigninError(w, r, wantJSON, "CredentialsSignin")
}

func respondSigninError(w http.ResponseWriter, r *http.Request, wantJSON bool, code string) {
	if wantJSON {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"error": code,
			"ok":    false,
			"url":   "/api/auth/error?error=" + code,
		})
	} else {
		http.Redirect(w, r, "/login?error="+code, http.StatusFound)
	}
}

// clientIP is the caller IP recorded in audit rows (user_sessions.ip, the
// credential and instance audit trails, login log lines). It is extractIP:
// X-Forwarded-For and X-Real-IP count only when the hop that sent them is a
// trusted proxy (CREWSHIP_TRUSTED_PROXY_CIDRS, loopback by default), read
// right to left, exactly as the rate limiter reads them. Anyone else's
// forwarding headers are ignored, so a caller cannot choose the address the
// audit trail records for them.
//
// net.SplitHostPort (inside extractIP) handles bracketed IPv6 ("[::1]:8080"
// → "::1"); an address it cannot split is kept verbatim rather than dropped.
func clientIP(r *http.Request) string {
	return extractIP(r)
}
