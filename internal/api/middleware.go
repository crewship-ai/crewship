package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// timeNow is wrapped so tests can advance the middleware's clock — for
// example to verify a session is rejected at exactly the expires_at
// boundary. Production code never reassigns it.
var timeNow = time.Now

type contextKey string

const (
	ctxUser        contextKey = "user"
	ctxWorkspaceID contextKey = "workspace_id"
	ctxRole        contextKey = "role"
	// ctxInternalTokenWS carries the workspace a workspace-bound
	// X-Internal-Token is cryptographically bound to (PR-F24). Set by
	// requireInternal after HMAC validation; empty for master-token
	// callers (host-side trusted services). Distinct from
	// ctxWorkspaceID on purpose: this value is derived from the token
	// itself, never from caller-supplied query/body input.
	ctxInternalTokenWS contextKey = "internal_token_workspace"
	// ctxInternalTokenCrew carries the crew a crew-bound X-Internal-Token
	// is cryptographically bound to (#1159). Set by requireInternal for
	// crwv1 tokens (a per-crew sidecar's token); empty for workspace-bound
	// and master-token callers. Like ctxInternalTokenWS it is derived from
	// the token's HMAC — a ?crew_id query cannot forge it, so handlers that
	// scope by crew (credential metadata listing) consult this instead of
	// trusting the query parameter.
	ctxInternalTokenCrew contextKey = "internal_token_crew"
	// ctxInternalTokenMaster is true only when requireInternal authenticated
	// the unbound master token, which is pinned to loopback and held by
	// host-side services only (never by a crew container) (#5336).
	ctxInternalTokenMaster contextKey = "internal_token_master"
	// ctxAuthKind records WHICH credential authenticated the request:
	// AuthKindSession (an interactive user_sessions-backed login) or
	// AuthKindCLIToken (a long-lived bearer token — the PAT analogue an
	// agent, CI job, or script holds).
	//
	// RequireAuth branches on exactly this distinction and, before
	// PRD-CREDENTIALS-V2-2026 §2.6 L9, threw it away: both branches
	// converged on a single ctxUser write, so nothing downstream could
	// tell a human at a keyboard from a token in a container. The
	// closest accidental proxy was AuthUser.SessionID == "", but that is
	// also empty for every internal adapter that synthesizes an AuthUser
	// (internal_credentials_mutate.go and friends), so it conflates
	// "CLI token" with "sidecar".
	//
	// Recording it here rather than re-deriving it per handler is the
	// chokepoint: RequireAuth is the ONE place that knows, so it is the
	// one place that writes it. Absence means the request never went
	// through RequireAuth at all — an internal/sidecar route, or a
	// hand-built context — and every consumer must treat absence as
	// "not interactive". Fail closed, never fail open.
	ctxAuthKind contextKey = "auth_kind"
)

// Auth kinds stored under ctxAuthKind. Only RequireAuth writes them.
const (
	// AuthKindSession — a JWT backed by a live user_sessions row, i.e.
	// a person who signed in with a password and whose session an admin
	// can revoke. The only kind that counts as "interactive human".
	AuthKindSession = "session"
	// AuthKindCLIToken — crewship_cli_… / crewship_admin_… bearer token.
	// Non-interactive by construction: it survives logout, has no
	// session to revoke, and is exactly what a compromised agent or a
	// leaked CI secret would present.
	AuthKindCLIToken = "cli_token"
)

// AuthKindFromContext returns the auth kind recorded by RequireAuth, or ""
// when the request did not pass through it (internal/sidecar routes, or a
// synthesized context). Callers gating on interactivity MUST compare against
// AuthKindSession rather than testing for a specific non-interactive kind —
// the empty string has to deny too.
func AuthKindFromContext(ctx context.Context) string {
	s, _ := ctx.Value(ctxAuthKind).(string)
	return s
}

// Reason codes returned in 401 bodies and WWW-Authenticate. The
// frontend's apiFetch wrapper inspects the body to decide between
// "try refresh" (session_expired) and "give up" (session_revoked /
// session_invalid). Don't add new values without updating that branch.
const (
	reasonSessionExpired = "session_expired"
	reasonSessionRevoked = "session_revoked"
	reasonSessionInvalid = "session_invalid"
	reasonNoCredentials  = "no_credentials"
)

// AuthUser represents an authenticated user extracted from a JWT or CLI token.
// SessionID is empty for CLI-token auth (those don't have user_sessions rows)
// and populated for JWT auth — handlers that need to revoke or rotate the
// caller's session (signOut, refresh) read it from here.
type AuthUser struct {
	ID                  string
	Email               string
	Name                string
	SessionID           string
	TokenID             string
	CredentialExpiresAt time.Time
	OriginalCredential  *auth.OriginalCredential `json:"-"`
}

// UserFromContext returns the authenticated user stored in the request context, or nil if not set.
func UserFromContext(ctx context.Context) *AuthUser {
	u, _ := ctx.Value(ctxUser).(*AuthUser)
	return u
}

// WorkspaceIDFromContext returns the workspace ID stored in the request context, or empty string if not set.
func WorkspaceIDFromContext(ctx context.Context) string {
	s, _ := ctx.Value(ctxWorkspaceID).(string)
	return s
}

// RoleFromContext returns the workspace membership role (e.g. OWNER, ADMIN, MEMBER) from the request context.
func RoleFromContext(ctx context.Context) string {
	s, _ := ctx.Value(ctxRole).(string)
	return s
}

// InternalTokenWorkspaceFromContext returns the workspace the request's
// X-Internal-Token is bound to (PR-F24), or "" when the caller
// authenticated with the unbound master token (host-side trusted
// services) or the request didn't pass requireInternal at all. Unlike
// WorkspaceIDFromContext, this value is derived from the token's HMAC
// — it cannot be forged by query parameters or request bodies.
func InternalTokenWorkspaceFromContext(ctx context.Context) string {
	s, _ := ctx.Value(ctxInternalTokenWS).(string)
	return s
}

// InternalTokenCrewFromContext returns the crew the request's
// X-Internal-Token is cryptographically bound to (#1159), or "" when the
// caller authenticated with a workspace-bound or master token (no crew
// binding) or the request didn't pass requireInternal. Handlers that scope
// by crew (credential metadata listing) use this in preference to the
// forgeable ?crew_id query parameter.
func InternalTokenCrewFromContext(ctx context.Context) string {
	s, _ := ctx.Value(ctxInternalTokenCrew).(string)
	return s
}

// SecurityHeaders is middleware that sets standard security response headers.
// It does NOT set HSTS (the binary may run on plain HTTP). CSP defaults to
// the strict "default-src 'none'" policy because every API route returns
// JSON / SSE / WebSocket — no UI is ever served from the API router, so a
// Content-Type slip-up shouldn't be able to render HTML. The SPA paths get
// a separate, looser CSP from server.securityHeadersMiddleware.
//
// Exception: /exposed/ is mounted on the API router (mux.Handle("/exposed/",
// apiRouter) in internal/server/server.go) and reverse-proxies arbitrary
// upstream apps. We MUST NOT stamp our lockdown CSP on those responses or
// any HTML upstream will break. The skip mirrors the one in the server-
// level middleware — both layers must agree, which is why this CSP rule
// appears twice across two packages.
// VersionHeader stamps every response with X-Crewship-Server-Version so
// clients can detect a version-skewed (usually stale) CLI without an extra
// round-trip — a stale CLI against a newer server is the most common source
// of confusing API errors. Empty version (unset ldflags) omits the header.
func VersionHeader(version string, next http.Handler) http.Handler {
	if version == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Crewship-Server-Version", version)
		next.ServeHTTP(w, r)
	})
}

func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-XSS-Protection", "0")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if strings.HasPrefix(r.URL.Path, "/exposed/") {
			// Port-exposed apps need a policy that lets their HTML run,
			// but only inside a sandbox with an opaque origin (see
			// ExposedContentSecurityPolicy).
			h.Set("Content-Security-Policy", ExposedContentSecurityPolicy)
		} else {
			h.Set("Content-Security-Policy",
				"default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

// maxAPIBodyBytes is the global ceiling on the size of a request body the
// authed API router will buffer or decode. Many POST handlers decode
// r.Body with an unbounded json.NewDecoder (pipelines, skills bulk
// import, eval, inbox, agent learning, …); without a cap a single 2 GB
// POST can drive the process into an OOM. 16 MiB is comfortably above any
// legitimate JSON manifest or bundle import while killing the OOM vector.
// Handlers that need a STRICTER limit keep their own MaxBytesReader — it
// re-wraps the already-capped body, so the tighter limit still wins.
const maxAPIBodyBytes int64 = 16 << 20 // 16 MiB

// BodyCap returns middleware that bounds the request body to max bytes.
//
//   - A request that announces an oversized Content-Length is rejected up
//     front with 413 (RFC 7807), before any handler reads it.
//   - Bodies that lie about (chunked) or omit their length are bounded by
//     a MaxBytesReader backstop, so a streaming upload still cannot exhaust
//     memory — the read simply errors past the limit.
//
// Applied to the authed API surface (see NewRouter). Internal sidecar IPC
// routes bypass this — they have their own per-handler caps and may carry
// larger trusted payloads.
func BodyCap(max int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bodyCapExempt(r) {
				next.ServeHTTP(w, r)
				return
			}
			limit := max
			if fileSaveUpload(r) {
				limit = uploadLimit(r)
			}
			if r.ContentLength > limit {
				writeProblem(w, r, http.StatusRequestEntityTooLarge,
					"Request body too large")
				return
			}
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// bodyCapExempt names the streaming routes that enforce their own, larger
// limit while reading the body. Chat uploads spill to disk, files for an artifact go there directly. The encrypted backup
// upload accepts archives up to 64 GiB, a Word or Sheet package 512 MiB. An
// attachment of an issue takes 25 MiB, a memory import 32 MiB and a version of
// an artifact project 36 MiB.
func bodyCapExempt(r *http.Request) bool {
	if artifactProjectSave(r) {
		return true
	}
	return r.Method == http.MethodPost && (issueAttachmentUpload(r) || r.URL.Path == memoryImportPath || r.URL.Path == instanceBackupUploadPath || craftPackageUploadPath(r.URL.Path) || craftNativeLargeBodyPath(r.URL.Path) || chatMultipartUpload(r) || entryPhotoUpload(r) || artifactFilesUpload(r))
}

const memoryImportPath = "/api/v1/memory/import"

// artifactProjectSave names the two requests that carry a whole project.
func artifactProjectSave(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return r.URL.Path == "/api/v1/pages/artifacts"
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1/pages/")
	slug, ok2 := strings.CutSuffix(rest, "/project")
	return r.Method == http.MethodPut && ok && ok2 && slug != "" && !strings.Contains(slug, "/")
}

// The import, initialize and save handlers enforce their own limits after
// authorization. Only workbook profiles admit raw Excel files. Reconcile
// carries no document and remains subject to the ordinary API cap.
func craftNativeLargeBodyPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/v1/pages/")
	if !ok {
		return false
	}
	slug, tail, ok := strings.Cut(rest, "/craft/")
	if !ok || slug == "" || strings.Contains(slug, "/") {
		return false
	}
	switch tail {
	case "import", "initialize", "document/save":
		return true
	}
	return false
}

// AuthMiddleware provides HTTP middleware for JWT and CLI token authentication.
// The sessions store is consulted on every JWT-auth request to enforce
// server-side revocation; pass a no-op store only in tests that exercise
// pure CLI-token paths.
type AuthMiddleware struct {
	validator *auth.JWTValidator
	sessions  sessions.Store
	db        *sql.DB
	logger    *slog.Logger
	streams   *auth.StreamCredentials
	// observeSession, when set, sees every request a sign-in session
	// authenticated (never a CLI token), after authentication and before
	// the handler, with the user's ID and a lookup (a database query, so
	// call it only when needed) of whether the user administers the
	// instance. It must not block or change the request.
	observeSession func(r *http.Request, userID string, isInstanceAdmin func() bool)
}

// NewAuthMiddleware creates an AuthMiddleware. sessionsStore must back
// the user_sessions table (migration v63); pass *sessions.DBStore in
// production.
func NewAuthMiddleware(validator *auth.JWTValidator, sessionsStore sessions.Store, db *sql.DB, logger *slog.Logger) *AuthMiddleware {
	return &AuthMiddleware{validator: validator, sessions: sessionsStore, db: db, logger: logger, streams: &auth.StreamCredentials{}}
}

// RequireAuth returns middleware that validates the request's Bearer token or CLI token
// and stores the authenticated user in the request context.
func (m *AuthMiddleware) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		epoch := m.streams.Epoch() // Capture BEFORE authoritative credential validation.
		defer m.streams.ReleaseEpoch(epoch)
		token := extractToken(r)
		if token == "" {
			writeAuthError(w, http.StatusUnauthorized, reasonNoCredentials)
			return
		}

		var user *AuthUser
		// authKind is decided by the branch below and stored on the
		// context alongside the user — this is the only place in the
		// process that can tell the two credential shapes apart.
		var authKind string

		if IsCLIToken(token) {
			authKind = AuthKindCLIToken
			// Pass the request ctx so the SELECT lookup respects the
			// caller's deadline; the audit metadata feeds the per-use
			// row written for ADMIN tokens so an incident responder
			// can answer "what did this admin token touch from where".
			// RemoteAddr is the resolved client IP (trusted proxies only),
			// not the raw hop: behind a local reverse proxy the hop is
			// always loopback, and a direct caller's own X-Forwarded-For
			// must not be what the audit row records.
			audit := ValidateAuditContext{
				RemoteAddr: clientIP(r),
				UserAgent:  r.Header.Get("User-Agent"),
				Path:       r.URL.Path,
			}
			// Patch M2: validate full result so we get the token's
			// scope set into the request context. Handler-side
			// canScope checks read it from there.
			res, err := ValidateCLITokenFull(r.Context(), m.db, token, audit)
			if err != nil {
				// errInvalidCLIToken is the sentinel for a genuinely
				// bad token (unknown, revoked, expired, tier
				// mismatch, missing HMAC key) — that's the only case
				// that should read as "your session is invalid".
				// Anything else here is a query/scan/driver failure
				// (the NULL-full_name bug in #2259 was exactly this:
				// every lookup error, including ones that had
				// nothing to do with the token itself, collapsed
				// into the same 401 and pointed the user at their
				// session instead of the real cause). Log it
				// distinctly and 500 instead of lying about why the
				// request failed.
				if errors.Is(err, errInvalidCLIToken) {
					m.logger.Debug("CLI token auth failed", "error", err)
					writeAuthError(w, http.StatusUnauthorized, reasonSessionInvalid)
					return
				}
				replyInternalError(w, m.logger, "CLI token validation failed (not an invalid-token case)", err)
				return
			}
			user = &AuthUser{ID: res.UserID, Email: res.Email, Name: res.Name, TokenID: res.TokenID, CredentialExpiresAt: res.ExpiresAt}
			if res.Scopes != nil {
				// Stash the scope set; later RequireAuth ctx mutation
				// merges it with the user context. Storing as the
				// concrete stringSet keeps canScope's lookup O(1).
				ctx := context.WithValue(r.Context(), ctxTokenScopes, res.Scopes)
				r = r.WithContext(ctx)
			}
		} else {
			authKind = AuthKindSession
			claims, err := m.validator.ValidateAccess(token)
			if err != nil {
				m.logger.Debug("auth failed", "error", err)
				writeAuthError(w, http.StatusUnauthorized, reasonForJWTErr(err))
				return
			}

			// Tokens MUST carry a session id. Empty sid means either
			// (a) a token minted before migration v63 ever ran, or
			// (b) a hand-crafted token from a non-issuer code path.
			// Either way it bypasses the user_sessions revocation
			// check — i.e. signOut, password-change, admin force-
			// logout would all fail to invalidate it. Refuse it.
			if claims.Sid == "" {
				m.logger.Warn("rejected access token without sid",
					"user_id", claims.ID, "jti", claims.Jti)
				writeAuthError(w, http.StatusUnauthorized, reasonSessionInvalid)
				return
			}

			// Only a cookie is shared between tabs. A session token sent as
			// Bearer was chosen by the caller for this very request.
			if r.Header.Get("Authorization") == "" && refuseOtherSession(w, r, m.validator, claims.Sid) {
				return
			}

			// JWT signed by us and not yet expired — but the session
			// may have been revoked since this token was minted.
			// user_sessions is the source of truth for "is this
			// session still valid"; the JWT exp is just an upper
			// bound on revocation latency.
			//
			// Critically: a transient store failure (DB timeout,
			// momentary unavailability) MUST NOT 401 the user.
			// 401 makes the frontend's apiFetch try refresh, fail
			// the same way, and bounce to /login — every backend
			// hiccup turns into a forced logout. We return 500
			// instead so the access cookie survives until the
			// store is reachable again.
			if m.sessions == nil {
				m.logger.Error("auth middleware: sessions store not configured")
				replyError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			sess, err := m.sessions.Get(r.Context(), claims.Sid)
			if err != nil {
				if errors.Is(err, sessions.ErrNotFound) {
					writeAuthError(w, http.StatusUnauthorized, reasonSessionRevoked)
					return
				}
				replyInternalError(w, m.logger, "session lookup failed", err)
				return
			}
			if !sess.Active(timeNow()) {
				reason := reasonSessionRevoked
				if sess.RevokedAt == nil {
					reason = reasonSessionExpired
				}
				writeAuthError(w, http.StatusUnauthorized, reason)
				return
			}
			// Best-effort touch — failures here are logged but
			// don't block the request. The whole point of the
			// throttle is that a transient SQLite error on one
			// touch shouldn't 500 a happy-path API call.
			if err := m.sessions.TouchLastUsed(r.Context(), claims.Sid); err != nil {
				m.logger.Debug("touch last_used failed", "error", err)
			}

			user = &AuthUser{
				ID:        claims.ID,
				Email:     claims.Email,
				Name:      claims.Name,
				SessionID: claims.Sid,
				// ValidateAccess accepts integer Unix seconds through Exp+5 inclusive.
				CredentialExpiresAt: earlierExpiry(sess.ExpiresAt, time.Unix(claims.Exp+6, 0)),
			}
		}

		tracked, release := m.streams.Track(r.Context(), epoch, user.ID, user.SessionID, user.TokenID, user.CredentialExpiresAt, m.persistedSessionValidator(user.ID, user.SessionID))
		defer release()
		if m.db != nil {
			// Preserve the audience-aware retry outcome when this exact credential
			// changed after its authoritative read. The additional original-source
			// snapshot must never turn that race into a forced-login response.
			if !auth.StreamCredentialCurrent(tracked) {
				replyError(w, http.StatusServiceUnavailable, "credential state changed; retry the request")
				return
			}
			original, err := captureOriginalHumanCredential(r.Context(), m.db, user, authKind, token)
			if err != nil {
				if !auth.StreamCredentialCurrent(tracked) {
					replyError(w, http.StatusServiceUnavailable, "credential state changed; retry the request")
					return
				}
				if originalCredentialAdmissionError(err) {
					writeAuthError(w, http.StatusUnauthorized, reasonSessionInvalid)
				} else {
					replyInternalError(w, m.logger, "original credential snapshot unavailable", err)
				}
				return
			}
			user.OriginalCredential = original
		}
		// Revocation may also race the snapshot itself; never deliver its result
		// through a lease that became invalid while the SQL read was in flight.
		if !auth.StreamCredentialCurrent(tracked) {
			replyError(w, http.StatusServiceUnavailable, "credential state changed; retry the request")
			return
		}
		ctx := context.WithValue(tracked, ctxUser, user)
		if user.OriginalCredential != nil {
			ctx = auth.WithOriginalCredential(ctx, *user.OriginalCredential)
		}
		ctx = context.WithValue(ctx, ctxAuthKind, authKind)
		r = r.WithContext(ctx)
		if !m.restrictedRequest(w, r, user.ID) {
			return
		}
		if authKind == AuthKindSession && m.observeSession != nil {
			m.observeSession(r, user.ID, func() bool { return m.db != nil && isInstanceAdmin(r, m.db) })
		}
		next.ServeHTTP(w, r)
	})
}

// workspaceRefSubquery resolves a workspace reference (its id or its slug)
// to one live workspace id. It takes the reference three times. An id match
// always wins over a slug match: a slug is chosen by whoever creates the
// workspace, so a slug spelled like another workspace's id must never
// resolve to the workspace that owns the slug instead of the one with the id.
const workspaceRefSubquery = `SELECT w.id FROM workspaces w
	 WHERE (w.id = ? OR w.slug = ?) AND w.deleted_at IS NULL
	 ORDER BY (w.id = ?) DESC LIMIT 1`

// pathAndQueryWorkspaceAgree refuses a request whose ?workspace_id= and
// {workspaceId} path segment name different workspaces. The query wins the
// membership check, so without this the URL would name one workspace while
// the handler answered for another. Both may name the same workspace in
// different spellings (id and slug). It writes the 404 itself and reports
// false when the request must stop.
func (m *AuthMiddleware) pathAndQueryWorkspaceAgree(w http.ResponseWriter, r *http.Request) bool {
	query, path := r.URL.Query().Get("workspace_id"), r.PathValue("workspaceId")
	if query == "" || path == "" || query == path {
		return true
	}
	resolve := func(ref string) (string, error) {
		var id string
		err := m.db.QueryRowContext(r.Context(), workspaceRefSubquery, ref, ref, ref).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return id, err
	}
	queryID, err := resolve(query)
	if err == nil {
		var pathID string
		if pathID, err = resolve(path); err == nil && queryID != "" && queryID == pathID {
			return true
		}
	}
	if err != nil {
		replyInternalError(w, m.logger, "resolve workspace reference", err)
		return false
	}
	// Same answer as a workspace the caller is not a member of: the request
	// names no single workspace it may use, and the reply says nothing about
	// which of the two exists.
	replyError(w, http.StatusNotFound, "Workspace not found")
	return false
}

// RequireWorkspace returns middleware that verifies the authenticated user is a member
// of the requested workspace and stores the workspace ID and role in the context.
func (m *AuthMiddleware) RequireWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Draft recovery must distinguish a proven membership removal from
		// an unavailable authority store. Its handler checks membership under
		// the writer fence; this narrow resolver never grants Page access.
		if r.Pattern == "POST /api/v1/pages/{slug}/draft-key" {
			m.localDraftWorkspace(next).ServeHTTP(w, r)
			return
		}
		user := UserFromContext(r.Context())
		if user == nil {
			writeAuthError(w, http.StatusUnauthorized, reasonNoCredentials)
			return
		}

		// Source order: ?workspace_id= (query) → {workspaceId} (path) →
		// X-Workspace-ID (header). Query/path keep priority so the ~150
		// existing callers behave byte-for-byte as before; the header is a
		// fallback for surfaces that pass workspace out-of-band (the agent
		// Memory tab, crew policy controls, privacy section). All three
		// sources are attacker-controllable and equally validated against
		// workspace membership below, so the header is a source of input,
		// not of trust — reading it can't escalate privilege.
		workspaceID := r.URL.Query().Get("workspace_id")
		if workspaceID == "" {
			workspaceID = r.PathValue("workspaceId")
		}
		if workspaceID == "" {
			workspaceID = r.Header.Get("X-Workspace-ID")
		}
		if workspaceID == "" {
			replyError(w, http.StatusBadRequest, "workspace_id is required")
			return
		}
		if !m.pathAndQueryWorkspaceAgree(w, r) {
			return
		}

		// Membership lookup accepts EITHER the workspace id (CUID) OR its
		// slug as workspace_id, and always resolves to the canonical id for
		// downstream handlers. The CLI client only rewrites a bare slug to a
		// CUID when it injects workspace_id itself; commands that set the
		// query param explicitly (e.g. `crewship inbox …`) pass whatever the
		// user configured — often a slug — which the old id-only lookup never
		// matched, 403-ing a legitimate OWNER on those routes while crews/
		// routines (where the client injects the resolved id) worked. Matching
		// on slug too closes that gap; the resolved id is stored in context so
		// handlers that filter by workspace_id never see a slug.
		var resolvedID, role string
		err := m.db.QueryRowContext(r.Context(),
			`SELECT wm.workspace_id, wm.role
			   FROM workspace_members wm
			  WHERE wm.user_id = ?
			    AND wm.workspace_id = (`+workspaceRefSubquery+`)
			  LIMIT 1`,
			user.ID, workspaceID, workspaceID, workspaceID,
		).Scan(&resolvedID, &role)
		if errors.Is(err, sql.ErrNoRows) {
			noteUploadRefusal(r, uploadRefusedNotMember)
			replyErrorCode(w, http.StatusForbidden, "Not a member of this workspace", errCodeNotWorkspaceMember, "")
			return
		}
		if err != nil {
			replyInternalError(w, m.logger, "look up workspace membership", err)
			return
		}
		noteUploadByMember(r)

		ctx := context.WithValue(r.Context(), ctxWorkspaceID, resolvedID)
		ctx = context.WithValue(ctx, ctxRole, role)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequireWorkspaceOrInstanceAdmin is RequireWorkspace for the admin console,
// where an instance administrator need not belong to what they administer:
//
//   - a member of the named workspace is resolved exactly as RequireWorkspace
//     does, role and all;
//   - an instance admin who names no workspace goes on without one — the
//     handler answers for the whole instance, or 400s if it needs one;
//   - an instance admin who names a live workspace they are not a member of
//     goes on with that workspace and no workspace role; a workspace that
//     does not exist is a 404.
//
// Either instance path marks the request (ctxInstanceAdmin), which is what
// requireAdminFloorMW and canAdministerInstance read. Anyone else gets what
// RequireWorkspace gives: 400 without a workspace, 403 outside theirs.
//
// optional says whether the route can answer an instance admin with no
// workspace at all. A route that edits or reads one workspace's data passes
// false, and such a request gets 400 "choose a workspace".
func (m *AuthMiddleware) RequireWorkspaceOrInstanceAdmin(isAdmin func(*http.Request) bool, optional bool, next http.Handler) http.Handler {
	withWorkspace := m.RequireWorkspace(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := UserFromContext(r.Context())
		if user == nil {
			writeAuthError(w, http.StatusUnauthorized, reasonNoCredentials)
			return
		}
		workspaceID := r.URL.Query().Get("workspace_id")
		if workspaceID == "" {
			workspaceID = r.PathValue("workspaceId")
		}
		if workspaceID == "" {
			workspaceID = r.Header.Get("X-Workspace-ID")
		}
		if workspaceID == "" {
			if isAdmin(r) {
				if !optional {
					replyError(w, http.StatusBadRequest, "choose a workspace: this page shows one workspace's data (workspace_id)")
					return
				}
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxInstanceAdmin, true)))
				return
			}
			withWorkspace.ServeHTTP(w, r)
			return
		}
		if !m.pathAndQueryWorkspaceAgree(w, r) {
			return
		}
		var member int
		if err := m.db.QueryRowContext(r.Context(), `
			SELECT COUNT(*) FROM workspace_members wm
			 WHERE wm.user_id = ? AND wm.workspace_id = (`+workspaceRefSubquery+`)`,
			user.ID, workspaceID, workspaceID, workspaceID).Scan(&member); err == nil && member > 0 {
			withWorkspace.ServeHTTP(w, r)
			return
		}
		if !isAdmin(r) {
			withWorkspace.ServeHTTP(w, r)
			return
		}
		var resolvedID string
		err := m.db.QueryRowContext(r.Context(), workspaceRefSubquery,
			workspaceID, workspaceID, workspaceID).Scan(&resolvedID)
		if err != nil {
			replyError(w, http.StatusNotFound, "workspace not found")
			return
		}
		ctx := context.WithValue(r.Context(), ctxWorkspaceID, resolvedID)
		ctx = context.WithValue(ctx, ctxRole, "")
		ctx = context.WithValue(ctx, ctxInstanceAdmin, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// OptionalWorkspaceRole resolves the caller's workspace + role from the same
// sources as RequireWorkspace (?workspace_id / {workspaceId} / X-Workspace-ID)
// and stamps them into the context WHEN resolvable, but never fails: a missing
// workspace_id or a non-membership leaves the context untouched and the request
// proceeds. It is for endpoints that are reachable without a workspace but want
// to vary their response by role when one is available — e.g. /system/runtime,
// which returns a bare availability flag to anyone but full host detail
// (versions, socket paths) only to ADMIN+ (#865). Must wrap a handler that runs
// after RequireAuth so the user is present; with no user it is a no-op.
func (m *AuthMiddleware) OptionalWorkspaceRole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := UserFromContext(r.Context())
		if user == nil || m.db == nil {
			next.ServeHTTP(w, r)
			return
		}
		workspaceID := r.URL.Query().Get("workspace_id")
		if workspaceID == "" {
			workspaceID = r.PathValue("workspaceId")
		}
		if workspaceID == "" {
			workspaceID = r.Header.Get("X-Workspace-ID")
		}
		if workspaceID == "" {
			next.ServeHTTP(w, r)
			return
		}
		// A URL that names two workspaces is refused here too, rather than
		// proceeding with the role of one of them.
		if !m.pathAndQueryWorkspaceAgree(w, r) {
			return
		}
		var resolvedID, role string
		err := m.db.QueryRowContext(r.Context(),
			`SELECT wm.workspace_id, wm.role
			   FROM workspace_members wm
			  WHERE wm.user_id = ?
			    AND wm.workspace_id = (`+workspaceRefSubquery+`)
			  LIMIT 1`,
			user.ID, workspaceID, workspaceID, workspaceID,
		).Scan(&resolvedID, &role)
		if err != nil {
			// Not a member / unknown workspace — proceed unprivileged rather
			// than 403; the handler decides what a role-less caller may see.
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), ctxWorkspaceID, resolvedID)
		ctx = context.WithValue(ctx, ctxRole, role)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}

	// Over HTTPS the server only ever issues the __Secure- cookie, and the
	// browser accepts that name only from a secure origin. An unprefixed
	// session cookie on an HTTPS request was set by someone else (a sibling
	// subdomain, or a plain-HTTP response on the path), so it must not pick
	// the session. Plain HTTP keeps the old order.
	names := []string{"authjs.session-token", "__Secure-authjs.session-token"}
	if isHTTPS(r) {
		names = []string{"__Secure-authjs.session-token"}
	}
	for _, name := range names {
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			return c.Value
		}
	}

	return ""
}

// writeAuthError writes a 401 JSON body together with a WWW-Authenticate
// header carrying the same reason code, so XHR clients can read it from
// either side. The header form follows RFC 6750 §3.
func writeAuthError(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="%s"`, reason))
	writeJSON(w, status, map[string]string{"error": reason})
}

// reasonForJWTErr maps a JWT validator error into the wire reason code
// the frontend's apiFetch wrapper expects.
func reasonForJWTErr(err error) string {
	switch {
	case errors.Is(err, auth.ErrTokenExpired):
		return reasonSessionExpired
	case errors.Is(err, auth.ErrInvalidToken), errors.Is(err, auth.ErrWrongKind):
		return reasonSessionInvalid
	default:
		return reasonSessionInvalid
	}
}

// assertInternalTokenWorkspace rejects an internal-auth request whose
// body-declared workspace disagrees with the workspace bound to the
// caller's X-Internal-Token (PR-F24). requireInternal can only see
// query parameters; handlers that scope by a workspace_id carried in
// the JSON body (cost record, journal emit, pipeline save) call this
// after decoding so a captured sidecar token can't write rows into a
// foreign tenant either. No-op for master-token callers — those have
// no binding in context by design (host-side trusted services).
//
// Returns false (after writing the 403) when the values disagree —
// caller should immediately `return`.
func assertInternalTokenWorkspace(w http.ResponseWriter, r *http.Request, bodyWS string) bool {
	bound := InternalTokenWorkspaceFromContext(r.Context())
	if bound == "" || bound == bodyWS {
		return true
	}
	replyError(w, http.StatusForbidden,
		"workspace_id does not match the workspace bound to the internal token")
	return false
}

// assertBoundCrewWorkspaceDB rejects an internal-auth request when any of
// the supplied crew IDs does not resolve (via the crews table) to the
// workspace the caller's X-Internal-Token is bound to (PR-F24 foreign-ID
// closure). assertInternalTokenWorkspace already proves the body's
// workspace_id matches the binding; this closes the gap where a handler
// then keeps going with additional body-carried crew references that
// were never proven to live in that same workspace.
//
// #1186: when the caller's token is additionally crew-bound (crwv1 — a
// per-crew sidecar's token), a workspace-membership check alone is not
// enough. Without this, a crew-bound token could attribute a cost row /
// journal entry / created agent to any SIBLING crew in the same
// workspace, defeating the very isolation crwv1 tokens exist to enforce
// (the residual gap #1159/#1178 left open). So a crew-bound caller must
// match its OWN crew exactly — checked against the token's cryptographic
// binding, not the DB, so it can't be satisfied by a crew that merely
// happens to share the workspace. A workspace-bound (wsv1, no crew) or
// master-token caller is unaffected: they fall through to the existing
// workspace-membership check below, unchanged.
//
// #1222: for a crew-bound caller the crew fields are also WRITTEN — an
// omitted (empty) crew field is filled in with the token's bound crew,
// mirroring how requireInternal injects the bound workspace_id into the
// query. Without this, a crew-bound token could omit the field entirely
// and land a cost row / journal entry / MCP-tool-call audit row / saved
// pipeline with NO crew attribution ("own crew, or no crew" instead of
// "own crew"). Callers therefore pass pointers into their decoded body,
// and after a true return every supplied crew field of a crew-bound
// caller is guaranteed to equal the token's crew — handlers can never
// see an unattributed request. Workspace-bound (wsv1) and master-token
// callers keep the old semantics: empty fields stay empty (genuinely
// optional), nothing is injected.
//
// No-op for master-token callers (no binding in context). Unknown crew
// IDs are rejected with the same 403 so the check is not an existence
// oracle. Empty IDs are skipped for non-crew-bound callers (optional
// fields). Returns false after writing the 403 — caller must return
// immediately.
func assertBoundCrewWorkspaceDB(w http.ResponseWriter, r *http.Request, db *sql.DB, logger *slog.Logger, crewIDs ...*string) bool {
	bound := InternalTokenWorkspaceFromContext(r.Context())
	if bound == "" {
		return true
	}
	boundCrew := InternalTokenCrewFromContext(r.Context())
	for _, crewID := range crewIDs {
		if crewID == nil {
			continue
		}
		if boundCrew != "" {
			if *crewID == "" {
				// #1222: omitted crew field on a crew-bound token —
				// inject the token's own crew so the write is attributed
				// instead of landing crew-less.
				*crewID = boundCrew
				continue
			}
			if *crewID != boundCrew {
				if logger != nil {
					logger.Warn("internal API cross-crew request refused (crew-bound token)",
						"path", r.URL.Path, "remote_addr", r.RemoteAddr,
						"token_crew", boundCrew, "requested_crew", *crewID)
				}
				replyError(w, http.StatusForbidden,
					"crew does not match the crew bound to the internal token")
				return false
			}
			continue
		}
		if *crewID == "" {
			continue
		}
		var wsID string
		err := db.QueryRowContext(r.Context(),
			`SELECT workspace_id FROM crews WHERE id = ?`, *crewID).Scan(&wsID)
		if err != nil || wsID != bound {
			if err != nil && !errors.Is(err, sql.ErrNoRows) && logger != nil {
				logger.Error("resolve crew workspace for token binding", "crew_id", *crewID, "error", err)
			}
			replyError(w, http.StatusForbidden,
				"crew does not belong to the workspace bound to the internal token")
			return false
		}
	}
	return true
}

// assertAssignmentTargetCrewDB checks the TARGET crew of an internal
// assignment against the token's workspace binding. Unlike
// assertBoundCrewWorkspaceDB it does not require a crew-bound caller to name
// its own crew: crossing a crew link is the point of a cross-crew /assign, and
// Create enforces the caller's crew and the link separately (#4845). An
// unknown or foreign crew gets the same 403, so this is not an existence
// oracle. No-op for master-token callers.
func assertAssignmentTargetCrewDB(w http.ResponseWriter, r *http.Request, db *sql.DB, logger *slog.Logger, crewID string) bool {
	bound := InternalTokenWorkspaceFromContext(r.Context())
	if bound == "" {
		return true
	}
	var wsID string
	err := db.QueryRowContext(r.Context(), `SELECT workspace_id FROM crews WHERE id = ?`, crewID).Scan(&wsID)
	if err != nil || wsID != bound {
		if err != nil && !errors.Is(err, sql.ErrNoRows) && logger != nil {
			logger.Error("resolve target crew workspace for token binding", "crew_id", crewID, "error", err)
		}
		replyError(w, http.StatusForbidden,
			"crew does not belong to the workspace bound to the internal token")
		return false
	}
	return true
}

// effectiveCrewFilter returns the crew filter an internal read/list
// endpoint should apply when it accepts an OPTIONAL ?crew_id (#1186
// remainder: crew-connections, issues list, mission lookups). For a
// crew-bound (crwv1) caller the token's cryptographic binding is
// authoritative and CONSTRAINS the result: an omitted ?crew_id no longer
// means workspace-wide — the bound crew is used instead, mirroring the
// credential-metadata listing (#1159/#1178). An explicit ?crew_id that
// disagrees with the binding was already 403'd by requireInternal before
// the handler ran, so context and query can only agree here; preferring
// the context value keeps the guarantee even if the middleware chain is
// ever reordered (the round-8 lesson: never assume the other middleware
// ran). Workspace-bound (wsv1) and master-token callers have no crew
// binding and keep the query-driven optional-filter semantics unchanged.
func effectiveCrewFilter(r *http.Request) string {
	if boundCrew := InternalTokenCrewFromContext(r.Context()); boundCrew != "" {
		return boundCrew
	}
	return r.URL.Query().Get("crew_id")
}

// assertBoundChatWorkspaceDB is the chat-table analogue of
// assertBoundCrewWorkspaceDB: it rejects an internal-auth request whose
// body-carried chat ID does not resolve to the token's bound workspace
// (PR-F24 foreign-ID closure). No-op for master-token callers; unknown
// chat IDs are rejected with the same 403 so it is not an existence
// oracle. Returns false after writing the 403.
func assertBoundChatWorkspaceDB(w http.ResponseWriter, r *http.Request, db *sql.DB, logger *slog.Logger, chatID string) bool {
	bound := InternalTokenWorkspaceFromContext(r.Context())
	if bound == "" || chatID == "" {
		return true
	}
	var wsID string
	err := db.QueryRowContext(r.Context(),
		`SELECT workspace_id FROM chats WHERE id = ?`, chatID).Scan(&wsID)
	if err != nil || wsID != bound {
		if err != nil && !errors.Is(err, sql.ErrNoRows) && logger != nil {
			logger.Error("resolve chat workspace for token binding", "chat_id", chatID, "error", err)
		}
		replyError(w, http.StatusForbidden,
			"chat does not belong to the workspace bound to the internal token")
		return false
	}
	return true
}

// internalWsCtx extracts workspace_id from query params and sets it in context.
// Used for internal routes called by sidecar (no JWT auth, just X-Internal-Token).
//
// PR-F24: when the request authenticated with a workspace-bound token,
// the query value must agree with the token's binding. requireInternal
// already rejects the mismatch upstream; the re-check here keeps the
// gate even if the middleware chain is ever reordered or a route gets
// wired with internalWsCtx but a different auth wrapper (the round-8
// lesson: never assume the other middleware ran).
func internalWsCtx(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsID := r.URL.Query().Get("workspace_id")
		if wsID == "" {
			replyError(w, http.StatusBadRequest, "workspace_id query parameter required")
			return
		}
		if bound := InternalTokenWorkspaceFromContext(r.Context()); bound != "" && bound != wsID {
			replyError(w, http.StatusForbidden,
				"workspace_id does not match the workspace bound to the internal token")
			return
		}
		ctx := context.WithValue(r.Context(), ctxWorkspaceID, wsID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// internalTokenIsMaster reports a request authenticated by the host-side
// master internal token (see ctxInternalTokenMaster).
func internalTokenIsMaster(ctx context.Context) bool {
	v, _ := ctx.Value(ctxInternalTokenMaster).(bool)
	return v
}
