package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
)

type originalCredentialSnapshot struct {
	reference       auth.OriginalCredential
	scopes          sql.NullString
	tokenHash, tier string
	// outlived: the session has expired, and a run it started may still finish.
	outlived bool
}

const originalSessionQuery accessreads.Query = `SELECT s.created_at,s.expires_at,s.revoked_at,CAST(u.authority_revision AS TEXT) FROM user_sessions s JOIN users u ON u.id=s.user_id AND u.suspended_at IS NULL WHERE s.id=? AND s.user_id=?`

// Credential liveness, user identity and the global revocation counter are read
// in one SQL snapshot. A separate later user-counter lookup could refresh an
// already queued action after credential/account revocation and restoration.
func loadOriginalCredential(ctx context.Context, q pageAuthQueryer, user, kind, id string) (originalCredentialSnapshot, error) {
	var result originalCredentialSnapshot
	var created string
	var expires, revoked sql.NullString
	result.reference = auth.OriginalCredential{UserID: user, Kind: kind, ID: id}
	var err error
	switch kind {
	case AuthKindSession:
		err = originalSessionQuery.Row(ctx, q, id, user).Scan(&created, &expires, &revoked, &result.reference.UserAuthorityRevision)
	case AuthKindCLIToken:
		err = q.QueryRowContext(ctx, `SELECT c.created_at,c.expires_at,c.revoked_at,c.token_hash,c.tier,c.scopes,CAST(u.authority_revision AS TEXT) FROM cli_tokens c JOIN users u ON u.id=c.user_id AND u.suspended_at IS NULL WHERE c.id=? AND c.user_id=?`, id, user).Scan(&created, &expires, &revoked, &result.tokenHash, &result.tier, &result.scopes, &result.reference.UserAuthorityRevision)
	default:
		return result, errContentCredentialNotCurrent
	}
	if err != nil {
		return result, err
	}
	if (revoked.Valid && !replacedSessionServes(ctx, q, result.reference)) || created == "" || (kind == AuthKindSession && !expires.Valid) || (kind == AuthKindCLIToken && (result.tokenHash == "" || (result.tier != "STANDARD" && result.tier != "ADMIN"))) {
		return result, errContentCredentialNotCurrent
	}
	if expires.Valid {
		expiry, err := time.Parse(time.RFC3339Nano, expires.String)
		if err != nil {
			return result, errContentCredentialNotCurrent
		}
		if !time.Now().Before(expiry) {
			if kind != AuthKindSession || !artifactRunOutlivesSession(ctx, q, user, id) {
				return result, errContentCredentialNotCurrent
			}
			result.outlived = true
		}
		result.reference.ExpiresAt = expiry.UTC().Format(time.RFC3339Nano)
	}
	// Rotating the ADMIN bearer HMAC key invalidates canonical authentication
	// without changing the stored token row. Preserve that dependency as well.
	keyIdentity := ""
	if kind == AuthKindCLIToken && result.tier == "ADMIN" {
		key, err := adminHMACKey()
		if err != nil {
			return result, errContentCredentialNotCurrent
		}
		digest := sha256.Sum256(key)
		keyIdentity = hex.EncodeToString(digest[:])
	}
	raw, _ := json.Marshal([]string{"crewship.original-credential.v1", kind, id, user, created, result.tier, result.tokenHash, keyIdentity})
	digest := sha256.Sum256(raw)
	result.reference.Binding = "sha256:" + hex.EncodeToString(digest[:])
	if !result.reference.Valid() {
		return result, errContentCredentialNotCurrent
	}
	return result, nil
}

// Called only after signature/bearer authentication, with its original accepted
// horizon. The stored row must still match that exact authenticated credential.
func captureOriginalHumanCredential(ctx context.Context, q pageAuthQueryer, user *AuthUser, kind, bearer string) (*auth.OriginalCredential, error) {
	if user == nil {
		return nil, errContentCredentialNotCurrent
	}
	id := user.SessionID
	if kind == AuthKindCLIToken {
		id = user.TokenID
	}
	snapshot, err := loadOriginalCredential(ctx, q, user.ID, kind, id)
	if err != nil {
		return nil, err
	}
	if kind == AuthKindCLIToken {
		hash, tier, err := contentCLITokenIdentity(bearer)
		if err != nil || hash != snapshot.tokenHash || tier != snapshot.tier {
			return nil, errContentCredentialNotCurrent
		}
	}
	expiry, _ := snapshot.reference.Expiry()
	expiry = earlierExpiry(expiry, user.CredentialExpiresAt)
	if kind == AuthKindSession && user.CredentialExpiresAt.IsZero() {
		return nil, errContentCredentialNotCurrent
	}
	if !expiry.IsZero() {
		if !time.Now().Before(expiry) {
			return nil, errContentCredentialNotCurrent
		}
		snapshot.reference.ExpiresAt = expiry.UTC().Format(time.RFC3339Nano)
	}
	result := snapshot.reference
	return &result, nil
}

// A reference is provenance, never public authentication. Callers first bind it
// to the authenticated human or immutable host run admission, then use this
// function inside the protected writer transaction. Scope is CURRENT policy.
func validateOriginalHumanCredential(ctx context.Context, q pageAuthQueryer, original auth.OriginalCredential, requiredScope string) (time.Time, error) {
	if !original.Valid() || requiredScope == "" {
		return time.Time{}, errContentCredentialNotCurrent
	}
	if requiredScope != scopeSelf {
		if _, known := knownScopes[requiredScope]; !known {
			return time.Time{}, errContentCredentialScope
		}
	}
	current, err := loadOriginalCredential(ctx, q, original.UserID, original.Kind, original.ID)
	if err != nil {
		return time.Time{}, err
	}
	if current.reference.UserAuthorityRevision != original.UserAuthorityRevision || current.reference.Binding != original.Binding {
		return time.Time{}, errContentCredentialNotCurrent
	}
	if original.Kind == AuthKindCLIToken && requiredScope != scopeSelf {
		set, err := originalCredentialScopes(current.scopes)
		if err != nil {
			return time.Time{}, err
		}
		if set != nil && !canScope(context.WithValue(ctx, ctxTokenScopes, set), requiredScope) {
			return time.Time{}, errContentCredentialScope
		}
	}
	originalExpiry, _ := original.Expiry()
	if limit, ok := artifactRunSignInLimit(ctx, q, original); ok {
		originalExpiry = limit
	}
	currentExpiry, _ := current.reference.Expiry()
	if current.outlived {
		currentExpiry = time.Time{} // the run's own limit remains
	}
	expiry := earlierExpiry(originalExpiry, currentExpiry)
	if !expiry.IsZero() && !time.Now().Before(expiry) {
		return time.Time{}, errContentCredentialNotCurrent
	}
	return expiry, nil
}

// artifactRunSignInKey marks the context of a call made by an authenticated
// agent run that acts for a person. Only withArtifactRunSignIn sets it, once
// the run is established; nothing in a request can.
type artifactRunSignInKey struct{}

type artifactRunSignIn struct{ runID, userID string }

func withArtifactRunSignIn(ctx context.Context, a *artifactRunAuthority) context.Context {
	if a == nil || a.Unattended || a.RunID == "" || a.HumanUserID == "" {
		return ctx
	}
	return context.WithValue(ctx, artifactRunSignInKey{}, artifactRunSignIn{runID: a.RunID, userID: a.HumanUserID})
}

// sessionSignIn is the same where no run is recorded yet: exactly this
// credential of this person, for as long as its session lasts. Only server code
// that holds the person's recorded credential sets it.
type sessionSignInKey struct{}

func withSessionSignIn(ctx context.Context, source auth.OriginalCredential) context.Context {
	if source.Kind != AuthKindSession {
		return ctx
	}
	return context.WithValue(ctx, sessionSignInKey{}, source)
}

// artifactRunSignInLimit is how long the session that started the marked run
// serves it: the run's own limit, in place of the short access token the
// message was sent with. It holds only for exactly the session recorded for
// that run and its person. Everything else about the session (signed out,
// expired, account changed) is checked by the caller.
func artifactRunSignInLimit(ctx context.Context, q pageAuthQueryer, original auth.OriginalCredential) (time.Time, bool) {
	if original.Kind != AuthKindSession {
		return time.Time{}, false
	}
	if limit, ok := recordedRunSignInLimit(ctx, q, original); ok {
		return limit, true
	}
	// No limit of its own: the caller still ends it with the session.
	given, ok := ctx.Value(sessionSignInKey{}).(auth.OriginalCredential)
	return time.Time{}, ok && original == given
}

// artifactRunOutlivesSession reports whether the marked run was started with
// this session of this person. Such a run may finish after the session has
// expired; only signing out (or any other revocation) ends it. A new run is not
// recorded yet, so it cannot start with an expired session.
func artifactRunOutlivesSession(ctx context.Context, q pageAuthQueryer, user, session string) bool {
	run, ok := ctx.Value(artifactRunSignInKey{}).(artifactRunSignIn)
	if !ok || run.userID != user {
		return false
	}
	var started bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_run_principals WHERE run_id=? AND human_user_id=? AND source_credential_kind=? AND source_credential_id=?)`,
		run.runID, user, AuthKindSession, session).Scan(&started)
	return err == nil && started
}

// replacedSessionServes reports whether a revoked session still carries the work
// this context is marked for: the run or the waiting message it started, while
// the sign-in that replaced it in the same browser stands. Everywhere else a
// replaced session is as good as signed out.
func replacedSessionServes(ctx context.Context, q pageAuthQueryer, source auth.OriginalCredential) bool {
	if source.Kind != AuthKindSession {
		return false
	}
	waiting, ok := ctx.Value(sessionSignInKey{}).(auth.OriginalCredential)
	if (!ok || waiting.Kind != source.Kind || waiting.ID != source.ID || waiting.UserID != source.UserID) && !artifactRunOutlivesSession(ctx, q, source.UserID, source.ID) {
		return false
	}
	stands, err := chataudience.SourceStands(ctx, q, source)
	return err == nil && stands
}

// sessionStartsRun refuses a new run for a message whose session has ended,
// also by running out while the message waited. The short access token the
// message was sent with does not count, and neither does a run already
// recorded: callers ask before the first record only.
func sessionStartsRun(ctx context.Context, q pageAuthQueryer, receipt *chataudience.Receipt) error {
	source := receipt.OriginalCredential()
	if source.Kind != AuthKindSession || !source.Valid() {
		return nil
	}
	_, err := validateOriginalHumanCredential(withSessionSignIn(ctx, source), q, source, scopeSelf)
	return err
}

func recordedRunSignInLimit(ctx context.Context, q pageAuthQueryer, original auth.OriginalCredential) (time.Time, bool) {
	run, ok := ctx.Value(artifactRunSignInKey{}).(artifactRunSignIn)
	if !ok || original.UserID != run.userID {
		return time.Time{}, false
	}
	var until string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(approval_expires_at,''),expires_at) FROM artifact_run_principals
 WHERE run_id=? AND human_user_id=? AND source_credential_kind=? AND source_credential_id=? AND source_credential_binding=? AND user_authority_revision=?`,
		run.runID, run.userID, original.Kind, original.ID, original.Binding, original.UserAuthorityRevision).Scan(&until)
	if err != nil {
		return time.Time{}, false
	}
	limit, err := time.Parse(time.RFC3339Nano, until)
	return limit, err == nil && !limit.IsZero()
}

// The legacy bearer parser intentionally tolerates corrupt policy. New scoped
// Mooring admission must fail closed while retaining canonical unrestricted
// SQL NULL, empty text and empty-array policy. Scope matching stays canonical.
func originalCredentialScopes(value sql.NullString) (stringSet, error) {
	raw := strings.TrimSpace(value.String)
	if !value.Valid || raw == "" {
		return nil, nil
	}
	var entries []json.RawMessage
	if raw[0] != '[' || json.Unmarshal([]byte(raw), &entries) != nil {
		return nil, errContentCredentialScope
	}
	if len(entries) == 0 {
		return nil, nil
	}
	set := make(stringSet)
	for _, entry := range entries {
		var scope string
		if json.Unmarshal(entry, &scope) != nil {
			return nil, errContentCredentialScope
		}
		scope = strings.TrimSpace(scope)
		if _, known := knownScopes[scope]; !known {
			return nil, errContentCredentialScope
		}
		set[scope] = struct{}{}
	}
	return set, nil
}

func originalCredentialAdmissionError(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, errContentCredentialNotCurrent) || errors.Is(err, errInvalidCLIToken)
}

// Only the host-authenticated resolve-human IPC calls this. The supplied source
// was signed at the original HTTP/socket authentication; it is never inferred
// from a user id, current run token or a later resume request.
func (h *InternalHandler) originalHumanChatReceipt(ctx context.Context, chat, user string, expected *chataudience.Receipt, source *auth.OriginalCredential) (*chataudience.Receipt, error) {
	if h.db == nil || (expected != nil && source != nil) {
		return nil, errContentCredentialNotCurrent
	}
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ctx = auth.WithOriginalCredential(ctx, auth.OriginalCredential{})
	// Initial authentication must still be exact and current. A generic
	// queued resume instead preserves its immutable expected receipt and
	// revalidates its original user/member/chat fences below, and the session
	// itself. Original JWT expiry is a strict Mooring admission limit, not a
	// legacy run deadline.
	if source != nil {
		if source.UserID != user {
			return nil, nil
		}
		if _, err := validateOriginalHumanCredential(ctx, tx, *source, scopeSelf); err != nil {
			if originalCredentialAdmissionError(err) {
				return nil, nil
			}
			return nil, err
		}
		ctx = auth.WithOriginalCredential(ctx, *source)
	}
	receipt, err := chataudience.CaptureTrustedQuery(ctx, tx, chat, user, expected)
	if err != nil || receipt == nil {
		return receipt, err
	}
	if err := sessionStartsRun(ctx, tx, receipt); err != nil {
		if originalCredentialAdmissionError(err) {
			return nil, nil
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return receipt, nil
}
