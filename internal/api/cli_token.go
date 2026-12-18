package api

// CLI token management. Two tiers post-Patch-J:
//
//   - STANDARD ("crewship_cli_"): 256-bit random (was 160-bit), SHA-256
//     hash at rest, optional expiry, last_used_at written at most once a minute.
//     Used by regular humans for their day-to-day CLI work.
//
//   - ADMIN ("crewship_admin_"): 256-bit random, HMAC-SHA256 keyed by
//     CREWSHIP_ADMIN_TOKEN_HMAC_KEY at rest, mandatory expiry ≤ 7 days,
//     synchronous per-use audit row in cli_token_uses, OWNER role
//     required to issue. A DB dump alone cannot offline-crack an ADMIN
//     token because the HMAC key is never persisted in the database.
//
// The validator dispatches on the prefix so every code path that
// presents either token (Bearer header, cookie, etc.) auto-routes to
// the correct verification path. IsCLIToken returns true for either
// tier so callers that only care "is this a CLI token at all" stay
// simple.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/auth"
)

const (
	// cliTokenStandardPrefix marks the regular per-user CLI token. The
	// pre-v99 prefix; existing tokens continue to validate after the
	// migration (their rows backfill to tier='STANDARD').
	cliTokenStandardPrefix = "crewship_cli_"

	// cliTokenAdminPrefix marks the elevated admin tier. Different
	// prefix so a glance at a leaked token tells you "this is the
	// dangerous one" without DB lookup.
	cliTokenAdminPrefix = "crewship_admin_"

	// Legacy alias retained so a grep for cliTokenPrefix still hits
	// the standard tier — referenced by Bootstrap + cli_pair which
	// only mint standard tokens.
	cliTokenPrefix = cliTokenStandardPrefix

	// adminTokenMaxLifetime is the hard ceiling for ADMIN expiry.
	// Operators can request shorter but never longer. 7 days mirrors
	// what GitHub fine-grained PATs default to and balances "rotate
	// regularly" against "ops fatigue".
	adminTokenMaxLifetime = 7 * 24 * time.Hour

	// adminTokenDefaultLifetime is what the handler picks when the
	// caller didn't specify expires_at on creation. 24h matches a
	// typical operator on-call rotation.
	adminTokenDefaultLifetime = 24 * time.Hour

	// guestTokenMaxLifetime caps every CLI token a Guest (an account with a
	// restricted membership) issues, including one that asked for no expiry.
	// A Guest token must not outlive the access it was issued for by more
	// than a day, whatever happens to the membership behind it.
	guestTokenMaxLifetime = 24 * time.Hour

	// cliTokenMaxExpiresInSeconds bounds expires_in_seconds (ten years).
	cliTokenMaxExpiresInSeconds = 10 * 365 * 24 * 60 * 60

	// adminTokenHMACKeyEnv names the env var the operator must set
	// before any ADMIN-tier token can be issued or validated. The
	// key is loaded once at process start; rotation requires a
	// dedicated reencrypt routine which is out of scope for Patch J.
	adminTokenHMACKeyEnv = "CREWSHIP_ADMIN_TOKEN_HMAC_KEY"
)

// errAdminHMACKeyMissing is returned when the ADMIN-tier path is hit
// without an HMAC key configured. We treat this as a deployment bug,
// not a runtime auth failure — the handler returns 503 so the operator
// sees "fix your env" instead of a silent SHA-256 fallback that would
// re-collapse the two tiers into one.
var errAdminHMACKeyMissing = errors.New("ADMIN tier disabled: " + adminTokenHMACKeyEnv + " not set")

// adminHMACKey returns the raw bytes used to HMAC-key ADMIN tokens.
// The env value is hex-encoded for parity with ENCRYPTION_KEY; an
// unset or unparseable value returns errAdminHMACKeyMissing. We
// re-read on every call so a process restart picks up a rotated key
// without redeploying the binary — but the read is cheap (one syscall +
// hex decode of ~32 bytes), and tokens are checked at most a few
// times per second per CLI session.
func adminHMACKey() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv(adminTokenHMACKeyEnv))
	if raw == "" {
		return nil, errAdminHMACKeyMissing
	}
	key, err := hex.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("admin HMAC key: %s must be hex-encoded: %w", adminTokenHMACKeyEnv, err)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("admin HMAC key: %s must be at least 32 bytes (got %d)", adminTokenHMACKeyEnv, len(key))
	}
	return key, nil
}

// hashStandard returns the lookup hash for a STANDARD-tier token.
// Plain SHA-256 of the cleartext token is sufficient because the
// cleartext itself is 256-bit random — no rainbow-table preimage
// attack is feasible. Constant-time comparison is provided by the
// DB layer using the hash as an indexed key.
func hashStandard(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// hashAdmin returns the lookup hash for an ADMIN-tier token using
// HMAC-SHA256 with the configured server-side key. An attacker who
// dumps the database without also stealing CREWSHIP_ADMIN_TOKEN_HMAC_KEY
// cannot precompute or brute-force the cleartext (HMAC's keyed
// construction defeats offline preimage attacks even on 32-byte
// cleartext).
func hashAdmin(token string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// CLITokenHandler provides endpoints for creating, listing, validating, and revoking CLI authentication tokens.
type CLITokenHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	streams *auth.StreamCredentials
}

// NewCLITokenHandler creates a CLITokenHandler with the given database and logger.
func NewCLITokenHandler(db *sql.DB, logger *slog.Logger) *CLITokenHandler {
	return &CLITokenHandler{db: db, logger: logger}
}

// createTokenRequest is the wire body for POST /api/v1/cli-tokens.
// tier defaults to STANDARD when omitted so existing CLI clients keep
// working. expires_at is a Unix-seconds integer; passing 0 means
// "default" (STANDARD: no expiry, ADMIN: now + adminTokenDefaultLifetime).
//
// Scopes (Patch M2) optionally narrow the token below the caller's
// full role. An empty list = "no restriction" — the token carries
// the full user role, which is the historical behaviour. A non-empty
// list pins the token to a closed set; the validator copies these
// into ctxTokenScopes on every request the token authenticates so
// downstream handlers can run canScope() in addition to canRole().
type createTokenRequest struct {
	Name             string   `json:"name"`
	Tier             string   `json:"tier,omitempty"`
	ExpiresInSeconds int      `json:"expires_in_seconds,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
}

// knownScopes lists the scope strings the server recognises. The
// validator refuses unknown scopes at issue time so a typo'd
// "agent:write" (missing the s) doesn't silently create a token
// that grants nothing.
//
// Resource:action pattern mirrors GitHub fine-grained PAT scopes
// + Stripe restricted keys. Wildcards (`*` and `<resource>:*`) are
// recognised by canScope but listed here so an operator running
// `crewship cli-token create --scopes <list>` from a tab-complete
// shell sees the menu.
//
// The vocabulary is deliberately limited to scopes that actually gate a
// route today (enforced by TestEveryMintableScopeMapsToARoute — every entry
// here must be satisfiable against at least one recorded mutation route).
// Documents enforce pages:read and pages:write through their live private
// authority. Other families have no `<resource>:read` scopes or `agents:run`:
// reads are not scope-gated in this pass (GET routes register outside the
// mutation chokepoint), and the agent-invocation surface is currently
// ownership-gated (scopeSelf) rather than resource-scoped. Offering those
// scopes would let an operator mint a "restricted" token that silently
// grants or gates nothing. They return when read-scoping / invocation-scoping
// lands and a route requires them — see scopeForRoute in rbac_routes.go.
var knownScopes = map[string]struct{}{
	"pages:read":        {},
	"pages:write":       {},
	"pages:*":           {},
	"*":                 {},
	"agents:*":          {},
	"agents:write":      {},
	"crews:*":           {},
	"crews:write":       {},
	"credentials:*":     {},
	"credentials:write": {},
	"skills:*":          {},
	"skills:write":      {},
	"workspace:*":       {},
	"workspace:admin":   {},
	// instance:admin reaches the instance-gated routes (instance_admin.go).
	// The gate still checks that the token's user IS an instance admin; the
	// scope only lets a restricted token carry that power at all.
	"instance:admin": {},
	"webhooks:*":     {},
	"webhooks:write": {},
}

// scopesPermittedByRole reports whether a caller with the given
// workspace role is allowed to issue a token with the requested
// scope list. The rule: a token can never grant MORE than the
// issuer's role permits. A MANAGER cannot issue a `workspace:admin`
// token — that would let them ladder up.
//
// Conservative defaults: every scope in the current vocabulary is a
// write- or admin-level grant, so MANAGER is the floor for the
// <resource>:write / <resource>:* scopes and ADMIN for workspace:admin /
// workspace:* / "*". MEMBER / VIEWER therefore cannot narrow a token to any
// scope below their own reach — they can still mint an unscoped token, which
// carries their (lower) full role. When read scopes return they belong here
// with a MEMBER/VIEWER floor.
//
// Returns the offending scope (or "" on success) so the API error
// can name it directly instead of a generic "denied".
func scopesPermittedByRole(role string, scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	rank := roleRank[role]
	for _, s := range scopes {
		switch s {
		case "*", "workspace:admin", "workspace:*", "instance:admin":
			// workspace:* grants workspace:admin via canScope's
			// resource-wildcard, so it needs the same ADMIN gate.
			if rank < roleRank["ADMIN"] {
				return s
			}
		case "agents:write", "crews:write", "credentials:write",
			"skills:write", "webhooks:write",
			"agents:*", "crews:*", "credentials:*", "skills:*", "webhooks:*":
			if rank < roleRank["MANAGER"] {
				return s
			}
		}
	}
	return ""
}

// Create generates a new CLI token for the authenticated user and returns the plaintext token.
// POST /api/v1/cli-tokens — the token is only returned once; only the SHA-256 hash is stored.
//
// Tier dispatch:
//
//   - tier omitted or "STANDARD" → 32-byte random, SHA-256 hashed,
//     no expiry unless the caller specifies one.
//   - tier == "ADMIN" → 32-byte random, HMAC-SHA256 hashed, mandatory
//     expiry (capped at adminTokenMaxLifetime). Requires OWNER role
//     and CREWSHIP_ADMIN_TOKEN_HMAC_KEY to be configured.
func (h *CLITokenHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	// A narrowed credential cannot mint a full-role successor or manufacture
	// a separate credential lifetime. Full credentials retain self-service.
	if AuthKindFromContext(r.Context()) == AuthKindCLIToken && limitedChatToken(r.Context()) {
		replyError(w, http.StatusForbidden, "Tokens with limited scopes cannot create other tokens. Sign in to Settings to create a token.")
		return
	}

	var body createTokenRequest
	if err := readJSON(r, &body); err != nil {
		body.Name = "CLI token"
	}
	if body.Name == "" {
		body.Name = "CLI token"
	}
	tier := strings.ToUpper(strings.TrimSpace(body.Tier))
	if tier == "" {
		tier = "STANDARD"
	}
	if tier != "STANDARD" && tier != "ADMIN" {
		replyError(w, http.StatusBadRequest, "tier must be STANDARD or ADMIN")
		return
	}
	// Bounded so the duration below can neither overflow into a negative
	// (never-expiring or already-expired) value nor be absurdly long.
	if body.ExpiresInSeconds < 0 || body.ExpiresInSeconds > cliTokenMaxExpiresInSeconds {
		replyError(w, http.StatusBadRequest, "expires_in_seconds must be between 0 and 315360000 (ten years)")
		return
	}
	guest, err := (access.Store{DB: h.db}).HasRestrictedMembership(r.Context(), user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "cli_token: resolve guest ceiling", err)
		return
	}
	if guest && tier == "ADMIN" {
		replyError(w, http.StatusForbidden, "Guest accounts cannot hold ADMIN-tier tokens")
		return
	}

	// Normalise + validate the scope list. Unknown scopes get a clean
	// 400 with the offending value; over-privileged scopes get a 403
	// naming the specific scope so the operator sees why.
	normalisedScopes := make([]string, 0, len(body.Scopes))
	for _, s := range body.Scopes {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := knownScopes[s]; !ok {
			replyError(w, http.StatusBadRequest, "unknown scope: "+s)
			return
		}
		normalisedScopes = append(normalisedScopes, s)
	}

	// Patch M2: role-vs-scope check only fires when the caller asked
	// for explicit scopes. An unscoped token carries the user's full
	// role implicitly — no need to consult the membership table at
	// all, which keeps the legacy "create a basic token" path working
	// even in unit-test setups that didn't seed workspace_members.
	// instance:admin follows the instance role, not a workspace role: an
	// instance admin may be a MEMBER somewhere, or in no workspace at all,
	// and still has exactly that power to narrow a token to (review R7).
	// It is taken out of the workspace check below; everything else still
	// has to fit the caller's best workspace role.
	roleScopes := normalisedScopes
	if slices.Contains(normalisedScopes, "instance:admin") && isInstanceAdmin(r, h.db) {
		roleScopes = slices.DeleteFunc(slices.Clone(normalisedScopes), func(s string) bool { return s == "instance:admin" })
	}
	if len(roleScopes) > 0 {
		var callerRole string
		if err := h.db.QueryRowContext(r.Context(), `
			SELECT role FROM workspace_members
			WHERE user_id = ?
			ORDER BY
				CASE role
					WHEN 'OWNER' THEN 5
					WHEN 'ADMIN' THEN 4
					WHEN 'MANAGER' THEN 3
					WHEN 'MEMBER' THEN 2
					WHEN 'VIEWER' THEN 1
					ELSE 0
				END DESC
			LIMIT 1
		`, user.ID).Scan(&callerRole); err != nil {
			if err == sql.ErrNoRows {
				replyError(w, http.StatusForbidden,
					"issuing user has no workspace membership; cannot grant scoped token")
				return
			}
			replyInternalError(w, h.logger, "cli_token: lookup caller role", err)
			return
		}
		if denied := scopesPermittedByRole(callerRole, roleScopes); denied != "" {
			h.logger.Warn("cli_token: scope exceeds caller role",
				"user_id", user.ID, "role", callerRole, "scope", denied)
			replyError(w, http.StatusForbidden,
				"scope "+denied+" exceeds your workspace role")
			return
		}
	}
	var scopesJSON sql.NullString
	if len(normalisedScopes) > 0 {
		buf, err := json.Marshal(normalisedScopes)
		if err != nil {
			replyInternalError(w, h.logger, "marshal scopes", err)
			return
		}
		scopesJSON = sql.NullString{String: string(buf), Valid: true}
	}

	now := time.Now().UTC()
	var expiresAt sql.NullString

	// 32 bytes = 256-bit entropy. Pre-Patch-J standard tokens were 20
	// bytes (160-bit) which is fine but unnecessarily lower margin
	// than the rest of the codebase's secrets (session ids etc.).
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		replyInternalError(w, h.logger, "generate token", err)
		return
	}

	var token, tokenHash string
	switch tier {
	case "STANDARD":
		token = cliTokenStandardPrefix + hex.EncodeToString(buf)
		tokenHash = hashStandard(token)
		ttl := time.Duration(body.ExpiresInSeconds) * time.Second
		if guest && (ttl <= 0 || ttl > guestTokenMaxLifetime) {
			ttl = guestTokenMaxLifetime
		}
		if ttl > 0 {
			expiresAt = sql.NullString{
				String: now.Add(ttl).Format(time.RFC3339),
				Valid:  true,
			}
		}
	case "ADMIN":
		// ADMIN issuance is OWNER-only and requires the HMAC key.
		// We deliberately check the role inside the handler instead
		// of via middleware so the error message matches the actual
		// reason — middleware would 403 with a generic "Forbidden"
		// without explaining tier semantics.
		if !userIsWorkspaceOwner(r.Context(), h.db, user.ID) {
			h.logger.Warn("ADMIN tier issuance refused: caller is not OWNER",
				"user_id", user.ID, "remote_addr", r.RemoteAddr)
			replyError(w, http.StatusForbidden, "ADMIN-tier tokens require workspace OWNER role")
			return
		}
		key, err := adminHMACKey()
		if err != nil {
			h.logger.Error("ADMIN tier issuance refused: HMAC key not configured", "error", err)
			replyError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		ttl := adminTokenDefaultLifetime
		if body.ExpiresInSeconds > 0 {
			ttl = time.Duration(body.ExpiresInSeconds) * time.Second
		}
		if ttl > adminTokenMaxLifetime {
			ttl = adminTokenMaxLifetime
		}
		if ttl < time.Minute {
			replyError(w, http.StatusBadRequest, "ADMIN token TTL must be at least 60 seconds")
			return
		}
		token = cliTokenAdminPrefix + hex.EncodeToString(buf)
		tokenHash = hashAdmin(token, key)
		expiresAt = sql.NullString{
			String: now.Add(ttl).Format(time.RFC3339),
			Valid:  true,
		}
	}

	id := generateCUID()
	nowStr := now.Format(time.RFC3339)

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "create cli token: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	tokenResult, err := tx.ExecContext(r.Context(),
		`INSERT INTO cli_tokens (id, user_id, name, token_hash, tier, expires_at, scopes, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, user.ID, body.Name, tokenHash, tier, expiresAt, scopesJSON, nowStr)
	if err != nil {
		h.logger.Error("insert cli_token", "error", err, "tier", tier)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if err := auditCLITokenTx(r.Context(), tx, user.ID, id, "auth.cli_token_created"); err != nil {
		replyInternalError(w, h.logger, "create cli token: audit", err)
		return
	}
	if err := ackCLITokenMutationTx(r.Context(), tx, tokenResult, id, user.ID, nil); err != nil {
		replyInternalError(w, h.logger, "create cli token: acknowledge", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "create cli token: commit", err)
		return
	}

	resp := map[string]interface{}{
		"token":      token,
		"id":         id,
		"name":       body.Name,
		"tier":       tier,
		"created_at": nowStr,
	}
	if expiresAt.Valid {
		resp["expires_at"] = expiresAt.String
	}
	if len(normalisedScopes) > 0 {
		resp["scopes"] = normalisedScopes
	}
	writeJSON(w, http.StatusOK, resp)
}

// userIsWorkspaceOwner reports whether the user owns at least one
// workspace. ADMIN tier is workspace-scoped in spirit (the token
// authorizes operations within a single workspace) but the CLI token
// itself is user-scoped — so we treat "owner of at least one
// workspace" as the issuance gate. A SUPER_ADMIN platform role check
// would slot in here if/when the platform gains one.
func userIsWorkspaceOwner(ctx context.Context, db *sql.DB, userID string) bool {
	var count int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM workspace_members WHERE user_id = ? AND role = 'OWNER'`,
		userID).Scan(&count)
	return err == nil && count > 0
}

// Validate confirms the current CLI token is valid and returns the associated user info.
// POST /api/v1/cli-tokens/validate
func (h *CLITokenHandler) Validate(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"valid":      true,
		"user_id":    user.ID,
		"user_email": user.Email,
	})
}

// List returns all CLI tokens for the authenticated user (without the plaintext token values).
// GET /api/v1/cli-tokens
func (h *CLITokenHandler) List(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	rows, err := h.db.QueryContext(r.Context(),
		`SELECT id, name, tier, expires_at, created_at, last_used_at, revoked_at, scopes
		 FROM cli_tokens WHERE user_id = ? ORDER BY created_at DESC`, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "list cli_tokens", err)
		return
	}
	defer rows.Close()

	var tokens []map[string]interface{}
	for rows.Next() {
		var id, name, tier, createdAt string
		var expiresAt, lastUsedAt, revokedAt, scopesRaw sql.NullString
		if err := rows.Scan(&id, &name, &tier, &expiresAt, &createdAt, &lastUsedAt, &revokedAt, &scopesRaw); err != nil {
			continue
		}
		t := map[string]interface{}{
			"id":         id,
			"name":       name,
			"tier":       tier,
			"created_at": createdAt,
		}
		if expiresAt.Valid {
			t["expires_at"] = expiresAt.String
		}
		if lastUsedAt.Valid {
			t["last_used_at"] = lastUsedAt.String
		}
		if revokedAt.Valid {
			t["revoked_at"] = revokedAt.String
		}
		// Scopes narrow the token below the user's role. Without them in the
		// list, a narrowed token looked exactly like an unrestricted one on the
		// screen meant for auditing live access. Omitted when unrestricted,
		// matching the create response.
		if scopes := parseScopes(scopesRaw.String); len(scopes) > 0 {
			list := make([]string, 0, len(scopes))
			for s := range scopes {
				list = append(list, s)
			}
			sort.Strings(list)
			t["scopes"] = list
		}
		tokens = append(tokens, t)
	}
	if tokens == nil {
		tokens = []map[string]interface{}{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"data": tokens})
}

// Revoke marks a CLI token as revoked so it can no longer be used for authentication.
// DELETE /api/v1/cli-tokens/{tokenId}
func (h *CLITokenHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	tokenID := r.PathValue("tokenId")
	now := time.Now().UTC().Format(time.RFC3339)

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "revoke cli token: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	result, err := tx.ExecContext(r.Context(),
		"UPDATE cli_tokens SET revoked_at = ? WHERE id = ? AND user_id = ?",
		now, tokenID, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "revoke cli_token", err)
		return
	}

	rows, err := result.RowsAffected()
	if err != nil {
		replyInternalError(w, h.logger, "revoke cli token: count", err)
		return
	}
	if rows == 0 {
		replyError(w, http.StatusNotFound, "Token not found")
		return
	}

	if err := auditCLITokenTx(withSecurityAuditFallback(r.Context()), tx, user.ID, tokenID, "auth.cli_token_revoked"); err != nil {
		replyInternalError(w, h.logger, "revoke cli token: audit", err)
		return
	}
	if err := ackCLITokenMutationTx(r.Context(), tx, result, tokenID, user.ID, &now); err != nil {
		replyInternalError(w, h.logger, "revoke cli token: acknowledge", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "revoke cli token: commit", err)
		return
	}

	if h.streams != nil {
		h.streams.NotifyTokenRevoked(tokenID)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

// IsCLIToken returns true if the token has either tier's prefix.
// Both tiers are CLI-style bearer tokens from the validator's point
// of view — the tier-specific verification happens inside
// ValidateCLIToken.
func IsCLIToken(token string) bool {
	return strings.HasPrefix(token, cliTokenStandardPrefix) ||
		strings.HasPrefix(token, cliTokenAdminPrefix)
}

// ValidateCLIToken validates a CLI token (either tier) against the
// database. Dispatch is on the prefix:
//
//   - crewship_cli_…  → SHA-256 lookup against tier='STANDARD'
//   - crewship_admin_… → HMAC-SHA256 lookup against tier='ADMIN'
//
// Expiry, revocation, and tier-mismatch checks all live here so a
// caller that holds a leaked / expired / revoked token sees the same
// "invalid CLI token" error and cannot oracle which condition fired.
//
// Returns (userID, email, name, error). The error wraps a generic
// "invalid CLI token" for all non-success paths; specific reasons go
// to the logger so an operator can audit without leaking them to the
// caller.
// ValidateCLITokenResult captures the user identity AND the token's
// scope set so callers (the AuthMiddleware) can stash both in the
// request context. Pre-Patch-M2 the function returned just the
// three identity strings — scopes ride alongside without breaking
// callers that don't care.
type ValidateCLITokenResult struct {
	TokenID   string
	ExpiresAt time.Time
	UserID    string
	Email     string
	Name      string
	Scopes    stringSet // nil = unrestricted token (pre-v100 or no scopes set)
}

// errInvalidCLIToken is the sentinel every genuinely-invalid-token path
// in lookupCLIToken returns: unknown prefix, missing HMAC key, no row,
// tier mismatch, revoked, expired. RequireAuth (middleware.go) matches
// on it with errors.Is to answer 401 session_invalid; anything else —
// a query/scan/driver error such as the NULL-full_name bug in #2259 —
// is NOT this sentinel, so it falls through to a 500 instead of being
// misreported as an invalid session.
var errInvalidCLIToken = errors.New("invalid CLI token")

// lookupCLIToken resolves a CLI token to its row via hash + tier match +
// revocation + expiry checks. Read-only — no audit insert, no last_used_at
// touch. Both ValidateCLITokenFull (real auth, which layers those side
// effects on top) and IsValidCLIToken (a side-effect-free validity check for
// the rate limiter's exemption decision, #1333) call this so the
// security-sensitive hash/tier/expiry logic lives in exactly one place.
func lookupCLIToken(ctx context.Context, db *sql.DB, token string, expiryOut ...*time.Time) (tokenID, userID, email, name, tier string, scopes stringSet, err error) {
	var (
		tokenHash    string
		expectedTier string
	)
	switch {
	case strings.HasPrefix(token, cliTokenAdminPrefix):
		key, keyErr := adminHMACKey()
		if keyErr != nil {
			return "", "", "", "", "", nil, errInvalidCLIToken
		}
		tokenHash = hashAdmin(token, key)
		expectedTier = "ADMIN"
	case strings.HasPrefix(token, cliTokenStandardPrefix):
		tokenHash = hashStandard(token)
		expectedTier = "STANDARD"
	default:
		return "", "", "", "", "", nil, errInvalidCLIToken
	}

	var (
		expiresAt, revokedAt sql.NullString
		scopesRaw, createdAt sql.NullString
		guest                bool
	)
	// u.full_name is nullable (migrate_consts_v01_init.go) and
	// `workspace member invite` creates the user row without one — an
	// invited MEMBER/MANAGER/ADMIN has no name until they set one.
	// COALESCE to '' here, matching the idiom auth_recovery.go already
	// uses for this exact column, so Scan into a bare string doesn't
	// fail with "converting NULL to string is unsupported" and turn
	// every such user's CLI calls into a 401 (#2259).
	dbErr := db.QueryRowContext(ctx, `
		SELECT ct.id, ct.user_id, u.email, COALESCE(u.full_name, ''), ct.tier, ct.expires_at, ct.revoked_at, ct.scopes,
		       ct.created_at, EXISTS(SELECT 1 FROM workspace_members g WHERE g.user_id = u.id AND g.access_mode = 'restricted')
		FROM cli_tokens ct
		JOIN users u ON u.id = ct.user_id
		WHERE ct.token_hash = ? AND u.suspended_at IS NULL
	`, tokenHash).Scan(&tokenID, &userID, &email, &name, &tier, &expiresAt, &revokedAt, &scopesRaw, &createdAt, &guest)
	if dbErr != nil {
		if dbErr == sql.ErrNoRows {
			return "", "", "", "", "", nil, errInvalidCLIToken
		}
		return "", "", "", "", "", nil, fmt.Errorf("validate CLI token: %w", dbErr)
	}

	// Belt-and-braces: refuse if the row's stored tier disagrees with
	// the tier we deduced from the prefix. The collision is implausible
	// (different hash functions, no shared keyspace) but the check is
	// free and defends against a future bug that lets a STANDARD token
	// row's hash match an ADMIN computation or vice versa.
	if tier != expectedTier {
		return "", "", "", "", "", nil, errInvalidCLIToken
	}

	if revokedAt.Valid {
		return "", "", "", "", "", nil, errInvalidCLIToken
	}
	var expiry time.Time
	if expiresAt.Valid {
		t, perr := time.Parse(time.RFC3339, expiresAt.String)
		if perr != nil {
			return "", "", "", "", "", nil, errInvalidCLIToken
		}
		expiry = t
	}
	if guest {
		// A Guest's token lives at most guestTokenMaxLifetime from its
		// creation, whenever and however it was issued: before the cap,
		// before the account became a Guest, or with no expiry at all. A
		// Guest never holds the ADMIN tier.
		created, ok := parseCLITokenCreatedAt(createdAt)
		if !ok || tier != "STANDARD" {
			return "", "", "", "", "", nil, errInvalidCLIToken
		}
		if capped := created.Add(guestTokenMaxLifetime); expiry.IsZero() || capped.Before(expiry) {
			expiry = capped
		}
	}
	if !expiry.IsZero() {
		if len(expiryOut) > 0 {
			*expiryOut[0] = expiry
		}
		if !time.Now().UTC().Before(expiry) {
			return "", "", "", "", "", nil, errInvalidCLIToken
		}
	}

	if scopesRaw.Valid {
		scopes = parseScopes(scopesRaw.String)
	}

	return tokenID, userID, email, name, tier, scopes, nil
}

// parseCLITokenCreatedAt reads cli_tokens.created_at, written as RFC 3339 by
// the issuer and as SQLite datetime() text by older paths.
func parseCLITokenCreatedAt(v sql.NullString) (time.Time, bool) {
	if !v.Valid {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, v.String); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// IsValidCLIToken reports whether token is a currently-valid (correctly
// hashed, non-revoked, non-expired) CLI token of either tier, WITHOUT the
// side effects ValidateCLITokenFull carries — no ADMIN audit insert, no
// last_used_at touch. The rate limiter (#1333) uses this to decide whether a
// request qualifies for the authenticated-CLI exemption from the per-IP
// bucket; the request still goes through the real ValidateCLITokenFull
// (with its audit trail) exactly once, downstream in RequireAuth. Calling
// this does NOT double-count a CLI token's per-use audit trail.
func IsValidCLIToken(ctx context.Context, db *sql.DB, token string) bool {
	_, _, _, _, _, _, err := lookupCLIToken(ctx, db, token)
	return err == nil
}

// ValidateCLITokenFull is the post-Patch-M2 entrypoint that also
// returns the token's scope set. ValidateCLIToken keeps the legacy
// three-string signature for callers that don't care about scopes;
// it now delegates to this one.
func ValidateCLITokenFull(ctx context.Context, db *sql.DB, token string, audit ValidateAuditContext) (ValidateCLITokenResult, error) {
	var expiry time.Time
	tokenID, userID, email, name, dbTier, scopes, err := lookupCLIToken(ctx, db, token, &expiry)
	if err != nil {
		return ValidateCLITokenResult{}, err
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)

	// ADMIN audit is SYNCHRONOUS — the PR description promises a
	// per-use trail an incident responder can rely on, so the row
	// must hit disk before we tell the caller the token validated.
	// Cost is one extra ExecContext on the auth hot path, only for
	// crewship_admin_* tokens which are rare by design (OWNER-only
	// issuance, max 7d lifetime). Failure of the audit insert is
	// fatal to the auth result — we'd rather 500 the caller than
	// silently grant access without a trail.
	//
	// last_used_at below stays best-effort: it is just a UX breadcrumb
	// on the settings page; missing one update because SQLite was
	// momentarily wedged is acceptable, missing an audit row for an
	// ADMIN action is not.
	if dbTier == "ADMIN" {
		useID := generateCUID()
		if _, auditErr := db.ExecContext(ctx,
			`INSERT INTO cli_token_uses (id, token_id, used_at, remote_addr, user_agent, path)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			useID, tokenID, nowStr,
			nullIfBlank(audit.RemoteAddr),
			nullIfBlank(audit.UserAgent),
			nullIfBlank(cliUseAuditPath(audit.Path)),
		); auditErr != nil {
			return ValidateCLITokenResult{}, fmt.Errorf("audit insert: %w", auditErr)
		}
	}

	// last_used_at is a best-effort UX breadcrumb on the settings page. It is
	// queued, at most once per token per interval in this process, and written
	// off the request path by cliTokenTouches (cli_token_touch.go): a write on
	// the caller made authentication wait whenever another writer held SQLite's
	// lock (#4847).
	cliTokenTouches.touch(db, tokenID, nowStr)

	return ValidateCLITokenResult{
		TokenID: tokenID, ExpiresAt: expiry,
		UserID: userID,
		Email:  email,
		Name:   name,
		Scopes: scopes,
	}, nil
}

// ValidateCLIToken keeps the pre-Patch-M2 three-string signature so
// callers that don't care about scopes (most existing tests) don't
// have to be rewritten in lockstep. Internally delegates to
// ValidateCLITokenFull and discards the scope set — the production
// AuthMiddleware uses the Full variant so the scope info reaches
// the request context.
func ValidateCLIToken(ctx context.Context, db *sql.DB, token string, audit ValidateAuditContext) (string, string, string, error) {
	res, err := ValidateCLITokenFull(ctx, db, token, audit)
	if err != nil {
		return "", "", "", err
	}
	return res.UserID, res.Email, res.Name, nil
}

// ValidateAuditContext carries the request metadata an admin-tier
// validation should attach to its cli_token_uses row. Callers that
// don't have an HTTP request in hand (CLI commands, tests) pass the
// zero value; the audit insert handles empty fields by writing NULL
// rather than empty strings so queries can distinguish "we didn't
// know" from "the value was the empty string".
type ValidateAuditContext struct {
	RemoteAddr string
	UserAgent  string
	Path       string
}

// nullIfBlank returns a sql.NullString that's NOT valid when the
// input is empty / whitespace. Used by the admin-tier audit insert
// so missing fields land as NULL instead of empty TEXT, which a
// future analyst can distinguish via SQL `IS NULL`.
func nullIfBlank(s string) sql.NullString {
	if strings.TrimSpace(s) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// Waitpoint routes historically carried a bearer token where the public ID
// appears today. Record the operation without persisting the path credential.
func cliUseAuditPath(path string) string {
	for _, route := range []string{"/pipelines/waitpoints/", "/inbox/"} {
		prefix, tail, ok := strings.Cut(path, route)
		if !ok {
			continue
		}
		id, op, hasOp := strings.Cut(tail, "/")
		if route == "/inbox/" && !strings.HasPrefix(id, "ibx_") {
			continue
		}
		clean := prefix + route + "{id}"
		if hasOp {
			clean += "/" + op
		}
		return clean
	}
	return path
}
