package api

// Central refresh of provider logins — docs/prd/provider-logins.md §5.3,
// §10.4 (#2428).
//
// The server owns the login and renews it; a container only ever holds an
// access token with an expiry. Refresh tokens ROTATE (each refresh returns a
// new one and kills the old), which is why this is a state machine with a
// lock and not a helper: two refreshes of one login in the same second are
// one working login and one dead one. The rules below implement a
// single-flight claim with rotation to prevent this race:
//
//   - single-flight per login: provider_login_refresh.in_progress_until is
//     claimed with one conditional UPDATE; a second caller sees 0 rows and
//     backs off (ErrRefreshInFlight, 409 on the API).
//   - proactive: the monitor refreshes ≥ 24 h before expiry; a run start
//     refreshes at < 48 h so a 10-day token never expires mid-run.
//   - backoff: 5 min after a failure, 1 min pending. After MaxFailures
//     consecutive failures — or one the provider calls permanent — the login
//     is needs_relogin, leaves the due scan, and admins are told through
//     the inbox. The credential row stays ACTIVE and assigned: the verdict
//     is on the login's refresh state, and a re-import clears it.
//   - after a success the file is re-rendered into every running container
//     of a Codex agent the login pays for. Codex reads auth.json at process
//     start, so a running exec finishes on the old token — fine for a
//     10-day token — and the next one starts on the new.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/jitter"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// ErrRefreshInFlight: another refresh of this login holds the claim.
var ErrRefreshInFlight = errors.New("a refresh of this login is already in flight")

// ErrRefreshUnsupported: the login has no refresh flow (a setup-token, an
// API key) or no sealed refresh token to run it with.
var ErrRefreshUnsupported = errors.New("this login has no refresh flow")

var errRefreshConfiguration = errors.New(providerlogin.GoogleOAuthConfigurationRequired)

var errRefreshSuperseded = errors.New("login changed while refresh was in flight; retry with the current login")

// errNeedsRelogin: the login is past repair by refresh.
var errNeedsRelogin = errors.New("login needs a re-login: the stored refresh token no longer works")

// providerLoginExpiredError: the login's access token has expired and the
// server could not renew it before a run. The run cannot use the login;
// NeedsRelogin says whether only a new login fixes it (a dead refresh
// token) or a later refresh may (the token endpoint was unavailable).
type providerLoginExpiredError struct {
	NeedsRelogin bool
	cause        error
}

func (e *providerLoginExpiredError) Error() string {
	return "provider login cannot be renewed before run: " + e.cause.Error()
}

func (e *providerLoginExpiredError) Unwrap() error { return e.cause }

// ProviderLoginRefresher runs the refresh state machine for one process.
type ProviderLoginRefresher struct {
	db        *sql.DB
	logger    *slog.Logger
	container provider.ContainerProvider
	now       func() time.Time

	mu            sync.Mutex
	refresh       map[string]providerlogin.TokenRefresher // by provider
	interval      time.Duration
	identityProof *providerlogin.CodexProofStore
	// afterRefresh runs after a successful refresh: it wakes chat messages
	// waiting for a model credential (B9), which may be waiting for this one.
	afterRefresh func()
}

// NewProviderLoginRefresher wires the production token endpoints. ctr may be
// nil (tests, --no-docker): the re-render then no-ops like the revoke
// reconcile does.
func NewProviderLoginRefresher(db *sql.DB, logger *slog.Logger, ctr provider.ContainerProvider) *ProviderLoginRefresher {
	if logger == nil {
		logger = slog.Default()
	}
	refresher := &ProviderLoginRefresher{
		db: db, logger: logger, container: ctr, now: func() time.Time { return time.Now().UTC() },
		refresh: map[string]providerlogin.TokenRefresher{
			"OPENAI": providerlogin.NewOpenAIRefresher(nil),
		},
		interval:      time.Minute,
		identityProof: providerlogin.NewCodexProofStore(db, nil),
	}
	if google := providerlogin.NewGoogleRefresher(nil); google != nil {
		refresher.refresh["GOOGLE"] = google
	}
	return refresher
}

// SetTokenRefresher replaces the endpoint for one provider — tests point it
// at a fake; a future Google refresher registers here.
func (r *ProviderLoginRefresher) SetTokenRefresher(provider string, tr providerlogin.TokenRefresher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh[providerlogin.Canonical(provider)] = tr
}

func (r *ProviderLoginRefresher) refresherFor(provider string) (providerlogin.TokenRefresher, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tr, ok := r.refresh[providerlogin.Canonical(provider)]
	return tr, ok
}

// Run is the standalone loop, for a deployment without a CredentialMonitor
// (LLM proxy off). With the monitor present its tick calls RefreshDue
// instead, so the two never run side by side.
func (r *ProviderLoginRefresher) Run(ctx context.Context) {
	r.RefreshDue(ctx)
	// The first refresh stays immediate; only the ticker's phase is spread
	// from the other sweepers started at boot (#1891).
	if !jitter.Startup(ctx, r.interval) {
		return
	}
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.RefreshDue(ctx)
		}
	}
}

// dueLogin is one row of the due scan.
type dueLogin struct {
	ID        string
	Provider  string
	ExpiresAt string
	Status    sql.NullString
	NextAt    sql.NullString
	InFlight  sql.NullString
}

// RefreshDue refreshes every login whose access token is inside RefreshLead
// of expiry (or whose expiry is unknown), honouring backoff, single-flight
// and needs_relogin. One pass; errors are recorded per login, never fatal.
func (r *ProviderLoginRefresher) RefreshDue(ctx context.Context) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT c.id, c.provider,
		       COALESCE((SELECT value FROM credential_fields f WHERE f.credential_id = c.id AND f.key = ?), ''),
		       s.status, s.next_at, s.in_progress_until
		FROM credentials c
		JOIN credential_fields m ON m.credential_id = c.id AND m.key = ? AND m.value = ?
		JOIN credential_fields rt ON rt.credential_id = c.id AND rt.key = ?
		LEFT JOIN provider_login_refresh s ON s.credential_id = c.id
		WHERE c.type = ? AND c.deleted_at IS NULL AND c.status = 'ACTIVE'`,
		providerlogin.PartExpiresAt, providerlogin.PartMode, providerlogin.ModeSubscription,
		providerlogin.PartRefreshToken, CredTypeProviderLogin)
	if err != nil {
		r.logger.Warn("provider login refresh: scan", "error", err)
		return
	}
	var due []dueLogin
	for rows.Next() {
		var d dueLogin
		if err := rows.Scan(&d.ID, &d.Provider, &d.ExpiresAt, &d.Status, &d.NextAt, &d.InFlight); err != nil {
			rows.Close()
			r.logger.Warn("provider login refresh: scan row", "error", err)
			return
		}
		due = append(due, d)
	}
	rows.Close()

	now := r.now()
	for _, d := range due {
		if d.Status.Valid && d.Status.String == providerlogin.StatusNeedsRelogin {
			continue
		}
		if _, ok := r.refresherFor(d.Provider); !ok {
			continue
		}
		var exp time.Time
		if d.ExpiresAt != "" {
			exp, _ = time.Parse(time.RFC3339, d.ExpiresAt)
		}
		if !providerlogin.Due(exp, now, providerlogin.RefreshLeadFor(d.Provider)) {
			continue
		}
		if d.Status.Valid && d.Status.String == providerlogin.StatusFailed {
			if next, ok := parseNullTime(d.NextAt); ok && next.After(now) {
				continue // backoff after a failure
			}
		}
		if _, err := r.Refresh(ctx, d.ID, false); err != nil && !errors.Is(err, ErrRefreshInFlight) {
			r.logger.Warn("provider login refresh failed", "credential_id", d.ID, "provider", d.Provider, "error", err)
		}
	}
}

func parseNullTime(s sql.NullString) (time.Time, bool) {
	if !s.Valid || s.String == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s.String)
	return t, err == nil
}

// EnsureFreshForRun is the run-start hook (§10.4): refresh when less than
// RunStartLead remains. Returns the NEW ciphertext of the access token when a
// refresh happened, so the caller can deliver it without a second read. A
// failed refresh allows a still-valid token, even when the refresh token
// requires a new login. Expired tokens and unknown expiry fail closed with a
// providerLoginExpiredError.
//
// A login that cannot be renewed at all (no refresh token or refresh flow, no
// approved token host, no server configuration) and whose token expired is
// marked needs_relogin, so the run, the chat preflight and the CLI agree. A
// refresh already in flight for the same login is waited for briefly.
func (r *ProviderLoginRefresher) EnsureFreshForRun(ctx context.Context, credID string) (string, error) {
	var provider, expiresAt string
	var hasRefresh bool
	var status sql.NullString
	err := r.db.QueryRowContext(ctx, `
		SELECT c.provider,
		       COALESCE((SELECT value FROM credential_fields f WHERE f.credential_id = c.id AND f.key = ?), ''),
		       EXISTS (SELECT 1 FROM credential_fields rt WHERE rt.credential_id = c.id AND rt.key = ? AND COALESCE(rt.encrypted_value, '') <> ''),
		       s.status
		FROM credentials c
		JOIN credential_fields m ON m.credential_id = c.id AND m.key = ? AND m.value = ?
		LEFT JOIN provider_login_refresh s ON s.credential_id = c.id
		WHERE c.id = ? AND c.type = ? AND c.deleted_at IS NULL`,
		providerlogin.PartExpiresAt, providerlogin.PartRefreshToken, providerlogin.PartMode, providerlogin.ModeSubscription,
		credID, CredTypeProviderLogin).Scan(&provider, &expiresAt, &hasRefresh, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil // not a subscription login, or gone
	}
	if err != nil {
		return "", fmt.Errorf("check provider login freshness: %w", err)
	}
	var exp time.Time
	if expiresAt != "" {
		exp, _ = time.Parse(time.RFC3339, expiresAt)
	}
	expired := func() bool { return exp.IsZero() || !exp.After(r.now()) }
	if status.Valid && status.String == providerlogin.StatusNeedsRelogin {
		if !expired() {
			return "", nil // the stored access token can run until it expires
		}
		return "", &providerLoginExpiredError{NeedsRelogin: true, cause: errNeedsRelogin}
	}
	if !hasRefresh {
		// Nothing can renew it (an Anthropic subscription token, for one).
		// An unknown expiry is the token's own business; a past one is final.
		if exp.IsZero() || exp.After(r.now()) {
			return "", nil
		}
		r.markNeedsRelogin(ctx, credID)
		return "", &providerLoginExpiredError{NeedsRelogin: true, cause: ErrRefreshUnsupported}
	}
	if !providerlogin.Due(exp, r.now(), providerlogin.RunStartLeadFor(provider)) {
		return "", nil
	}
	enc, err := r.Refresh(ctx, credID, false)
	if err == nil {
		return enc, nil
	}
	if !expired() {
		if !errors.Is(err, ErrRefreshInFlight) {
			r.logger.Warn("provider login refresh before run start failed; starting on the stored token",
				"credential_id", credID, "error", err)
		}
		return "", nil
	}
	if errors.Is(err, ErrRefreshInFlight) {
		if r.waitForRefresh(ctx, credID) {
			return "", nil // renewed by the other refresh; the caller re-reads it
		}
		return "", &providerLoginExpiredError{cause: err}
	}
	cannotRenew := errors.Is(err, ErrRefreshUnsupported) || errors.Is(err, errRefreshConfiguration) || errors.Is(err, errRefreshHostNotApproved)
	if cannotRenew {
		r.markNeedsRelogin(ctx, credID)
	}
	relogin := cannotRenew || errors.Is(err, errNeedsRelogin) || providerlogin.IsPermanent(err)
	return "", &providerLoginExpiredError{NeedsRelogin: relogin, cause: err}
}

// refreshWaitLimit bounds how long a run start waits for another holder's
// refresh of the same login; refreshWaitStep is how often it looks.
var refreshWaitLimit, refreshWaitStep = 20 * time.Second, 250 * time.Millisecond

// waitForRefresh waits for a refresh another caller holds on credID and
// reports whether it left a token that has not expired.
func (r *ProviderLoginRefresher) waitForRefresh(ctx context.Context, credID string) bool {
	deadline := time.Now().Add(refreshWaitLimit)
	for {
		var expiresAt string
		var inFlight sql.NullString
		err := r.db.QueryRowContext(ctx, `
			SELECT COALESCE((SELECT value FROM credential_fields WHERE credential_id = ? AND key = ?), ''),
			       (SELECT in_progress_until FROM provider_login_refresh WHERE credential_id = ?)`,
			credID, providerlogin.PartExpiresAt, credID).Scan(&expiresAt, &inFlight)
		if err != nil {
			return false
		}
		if exp, perr := time.Parse(time.RFC3339, expiresAt); perr == nil && exp.After(r.now()) {
			return true
		}
		if until, ok := parseNullTime(inFlight); !ok || !until.After(r.now()) {
			return false // the other refresh finished without a usable token
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(refreshWaitStep):
		}
	}
}

// markNeedsRelogin records that only a new login (or an administrator's fix
// followed by a manual refresh) can make this login usable again.
func (r *ProviderLoginRefresher) markNeedsRelogin(ctx context.Context, credID string) {
	nowS := r.now().Format(time.RFC3339)
	if _, err := r.db.ExecContext(ctx,
		`INSERT INTO provider_login_refresh (credential_id, status, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(credential_id) DO UPDATE SET status = excluded.status, updated_at = excluded.updated_at`,
		credID, providerlogin.StatusNeedsRelogin, nowS); err != nil {
		r.logger.Warn("provider login: record needs_relogin", "credential_id", credID, "error", err)
	}
}

// Refresh renews one login now. force skips the failure backoff (an operator
// clicked Refresh); it never skips the single-flight claim. Returns the new
// access token's ciphertext.
func (r *ProviderLoginRefresher) Refresh(ctx context.Context, credID string, force bool) (string, error) {
	// Once a provider rotates a token, cancellation of the initiating HTTP
	// request must not discard it. Bound the whole operation below the lease.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	now := r.now()

	var provider, wsID, name, allowedHosts string
	var refreshEnc sql.NullString
	err := r.db.QueryRowContext(ctx, `
		SELECT c.provider, c.workspace_id, c.name, COALESCE(c.allowed_hosts, '[]'),
		       (SELECT encrypted_value FROM credential_fields f WHERE f.credential_id = c.id AND f.key = ?)
		FROM credentials c
		WHERE c.id = ? AND c.type = ? AND c.deleted_at IS NULL
		  AND EXISTS (SELECT 1 FROM credential_fields m WHERE m.credential_id = c.id AND m.key = ? AND m.value = ?)`,
		providerlogin.PartRefreshToken, credID, CredTypeProviderLogin, providerlogin.PartMode, providerlogin.ModeSubscription).
		Scan(&provider, &wsID, &name, &allowedHosts, &refreshEnc)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!refreshEnc.Valid || refreshEnc.String == "")) {
		return "", ErrRefreshUnsupported
	}
	if err != nil {
		return "", fmt.Errorf("load login: %w", err)
	}
	tr, ok := r.refresherFor(provider)
	if !ok {
		if providerlogin.Canonical(provider) == "GOOGLE" {
			return "", errRefreshConfiguration
		}
		return "", ErrRefreshUnsupported
	}
	if !loginRefreshPermitted(allowedHosts, tr) {
		return "", errRefreshHostNotApproved
	}

	// The claim. One statement decides who refreshes: the row is created if
	// missing, and the UPDATE only lands when nobody holds it and — unless
	// forced — the backoff has passed.
	if _, err := r.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO provider_login_refresh (credential_id, status) VALUES (?, ?)`, credID, providerlogin.StatusOK); err != nil {
		return "", fmt.Errorf("refresh state: %w", err)
	}
	nowS := now.Format(time.RFC3339)
	claimUntil := now.Add(providerlogin.PendingBackoff).Format(time.RFC3339)
	// next_at is a schedule on a healthy login and a BACKOFF after a
	// failure; only the second holds an unforced refresh back.
	backoffClause := ""
	if !force {
		backoffClause = " AND (status != 'failed' OR next_at IS NULL OR next_at <= ?)"
	}
	args := []any{claimUntil, nowS, credID, nowS, force}
	if !force {
		args = append(args, nowS)
	}
	res, err := r.db.ExecContext(ctx,
		`UPDATE provider_login_refresh SET in_progress_until = ?, updated_at = ?
		 WHERE credential_id = ? AND (in_progress_until IS NULL OR in_progress_until < ?)
		   AND (status != 'needs_relogin' OR ?)`+backoffClause, args...)
	if err != nil {
		return "", fmt.Errorf("claim refresh: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var status string
		var inFlight, nextAt sql.NullString
		_ = r.db.QueryRowContext(ctx, `SELECT status, in_progress_until, next_at FROM provider_login_refresh WHERE credential_id = ?`, credID).
			Scan(&status, &inFlight, &nextAt)
		if status == providerlogin.StatusNeedsRelogin && !force {
			return "", errNeedsRelogin
		}
		if until, ok := parseNullTime(inFlight); ok && until.After(now) {
			return "", ErrRefreshInFlight
		}
		return "", fmt.Errorf("refresh is backing off until %s", nextAt.String)
	}
	release := func() {
		_, _ = r.db.ExecContext(context.WithoutCancel(ctx),
			`UPDATE provider_login_refresh SET in_progress_until = NULL WHERE credential_id = ? AND in_progress_until = ?`, credID, claimUntil)
	}

	// Read rotating material AFTER winning the claim: a previous holder may
	// have replaced it since the eligibility query above.
	if err := r.db.QueryRowContext(ctx, `SELECT encrypted_value FROM credential_fields WHERE credential_id = ? AND key = ?`,
		credID, providerlogin.PartRefreshToken).Scan(&refreshEnc); err != nil {
		release()
		return "", fmt.Errorf("load claimed refresh token: %w", err)
	}
	refreshToken, err := encryption.Decrypt(refreshEnc.String)
	if err != nil {
		release()
		return "", fmt.Errorf("decrypt refresh token: %w", err)
	}
	result, rerr := tr.Refresh(ctx, refreshToken)
	if rerr != nil {
		r.recordFailure(ctx, credID, wsID, name, refreshEnc.String, rerr, now)
		release()
		return "", rerr
	}

	// The expiry the token itself states wins over anything the endpoint
	// said; an endpoint that said nothing still yields a schedule.
	if result.ExpiresAt.IsZero() {
		if exp, ok := codexauth.AccessTokenExpiry(result.AccessToken); ok {
			result.ExpiresAt = exp
		}
	}
	enc, err := r.storeRotated(ctx, credID, refreshEnc.String, result, now)
	if err != nil {
		release()
		return "", err
	}
	release()
	r.logger.Info("provider login refreshed", "credential_id", credID, "provider", provider,
		"expires_at", result.ExpiresAt.Format(time.RFC3339))
	r.reRender(ctx, credID, wsID)
	if r.afterRefresh != nil {
		r.afterRefresh()
	}
	return enc, nil
}

// storeRotated writes the new access / refresh / id tokens and the expiry in
// one transaction, and clears the failure state. The old refresh token is
// dead the moment the endpoint answered; a half-written row is a login that
// can never refresh again, so all-or-nothing is the only acceptable shape.
func (r *ProviderLoginRefresher) storeRotated(ctx context.Context, credID, expectedRefreshEnc string, res providerlogin.RefreshResult, now time.Time) (string, error) {
	proof, err := r.identityProof.PrepareRotation(ctx, credID, expectedRefreshEnc, res)
	if err != nil {
		return "", err
	}
	if proof != nil {
		res.ExpiresAt = proof.AccessExpiry()
	}
	accessEnc, err := encryption.Encrypt(res.AccessToken)
	if err != nil {
		return "", fmt.Errorf("encrypt access token: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	nowS := now.Format(time.RFC3339)
	expS := ""
	if !res.ExpiresAt.IsZero() {
		expS = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	// The operator may have re-imported or revoked this login during the
	// remote call. Ciphertext identity is an exact generation check, unlike
	// a second-resolution updated_at timestamp.
	updated, err := tx.ExecContext(ctx,
		`UPDATE credentials SET encrypted_value = ?, token_expires_at = NULLIF(?, ''), updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL
		 AND EXISTS (SELECT 1 FROM credential_fields f WHERE f.credential_id = credentials.id AND f.key = ? AND f.encrypted_value = ?)`,
		accessEnc, expS, nowS, credID, providerlogin.PartRefreshToken, expectedRefreshEnc)
	if err != nil {
		return "", fmt.Errorf("store access token: %w", err)
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return "", errRefreshSuperseded
	}
	upsertSecret := func(key, value string) error {
		if value == "" {
			return nil
		}
		enc, err := encryption.Encrypt(value)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO credential_fields (credential_id, key, value, encrypted_value, is_secret, ordinal)
			VALUES (?, ?, NULL, ?, 1, COALESCE((SELECT MAX(ordinal)+1 FROM credential_fields WHERE credential_id = ?), 0))
			ON CONFLICT(credential_id, key) DO UPDATE SET value = NULL, encrypted_value = excluded.encrypted_value, is_secret = 1,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`, credID, key, enc, credID)
		return err
	}
	if err := upsertSecret(providerlogin.PartRefreshToken, res.RefreshToken); err != nil {
		return "", fmt.Errorf("store refresh token: %w", err)
	}
	if err := upsertSecret(providerlogin.PartIDToken, res.IDToken); err != nil {
		return "", fmt.Errorf("store id token: %w", err)
	}
	if expS != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO credential_fields (credential_id, key, value, encrypted_value, is_secret, ordinal)
			VALUES (?, ?, ?, NULL, 0, COALESCE((SELECT MAX(ordinal)+1 FROM credential_fields WHERE credential_id = ?), 0))
			ON CONFLICT(credential_id, key) DO UPDATE SET value = excluded.value, encrypted_value = NULL, is_secret = 0,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`, credID, providerlogin.PartExpiresAt, expS, credID); err != nil {
			return "", fmt.Errorf("store expiry: %w", err)
		}
	}
	nextAt := ""
	if !res.ExpiresAt.IsZero() {
		var p string
		if err := tx.QueryRowContext(ctx, `SELECT provider FROM credentials WHERE id = ?`, credID).Scan(&p); err != nil {
			return "", err
		}
		nextAt = res.ExpiresAt.Add(-providerlogin.RefreshLeadFor(p)).UTC().Format(time.RFC3339)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE provider_login_refresh SET status = ?, last_at = ?, next_at = NULLIF(?, ''), error = NULL, failures = 0, updated_at = ?
		WHERE credential_id = ?`, providerlogin.StatusOK, nowS, nextAt, nowS, credID); err != nil {
		return "", fmt.Errorf("store refresh state: %w", err)
	}
	if err := RecordCredentialEventTx(ctx, tx, credID, AuditEventRefresh, "", "",
		map[string]any{"outcome": "ok", "expires_at": expS}); err != nil {
		return "", fmt.Errorf("audit refresh: %w", err)
	}
	if err := r.identityProof.CommitRotation(ctx, tx, credID, proof); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return accessEnc, nil
}

// recordFailure bumps the failure count, sets the backoff, and after
// MaxFailures — or a permanent error — marks the login needs_relogin and
// tells the workspace administrators.
func (r *ProviderLoginRefresher) recordFailure(ctx context.Context, credID, wsID, name, expectedRefreshEnc string, rerr error, now time.Time) {
	r.recordFailureForRecipient(ctx, credID, wsID, name, expectedRefreshEnc, rerr, now, "")
}

func (r *ProviderLoginRefresher) recordFailureForRecipient(ctx context.Context, credID, wsID, name, expectedRefreshEnc string, rerr error, now time.Time, recipient string) {
	msg := rerr.Error()
	if len(msg) > 500 {
		msg = msg[:500]
	}
	nowS := now.Format(time.RFC3339)
	nextAt := now.Add(providerlogin.FailureBackoff).Format(time.RFC3339)
	var failures int
	_ = r.db.QueryRowContext(ctx, `SELECT failures FROM provider_login_refresh WHERE credential_id = ?`, credID).Scan(&failures)
	failures++
	status := providerlogin.StatusFailed
	if failures >= providerlogin.MaxFailures || providerlogin.IsPermanent(rerr) {
		status = providerlogin.StatusNeedsRelogin
	}
	updated, err := r.db.ExecContext(ctx, `
		UPDATE provider_login_refresh SET status = ?, next_at = ?, error = ?, failures = ?, updated_at = ?
		WHERE credential_id = ? AND EXISTS (
		 SELECT 1 FROM credentials c WHERE c.id=? AND c.deleted_at IS NULL AND
		 ((?<>'' AND EXISTS(SELECT 1 FROM credential_fields f WHERE f.credential_id=c.id AND f.key=? AND f.encrypted_value=?))
		  OR (?='' AND c.status='EXPIRED' AND c.encrypted_value='' AND NOT EXISTS(SELECT 1 FROM credential_fields f WHERE f.credential_id=c.id AND f.key=?)))
		)`, status, nextAt, msg, failures, nowS, credID, credID, expectedRefreshEnc, providerlogin.PartRefreshToken, expectedRefreshEnc, expectedRefreshEnc, providerlogin.PartRefreshToken)
	if err != nil {
		r.logger.Warn("provider login refresh: record failure", "credential_id", credID, "error", err)
		return
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return // a stale failure must not poison a newly imported login
	}
	recordCredentialEventBestEffort(ctx, r.db, r.logger, credID, AuditEventRefresh, "", "",
		map[string]any{"outcome": status, "failures": failures, "error": msg})
	if status != providerlogin.StatusNeedsRelogin {
		return
	}
	r.logger.Warn("provider login needs a re-login", "credential_id", credID, "failures", failures, "error", msg)
	item := inbox.Item{
		WorkspaceID: wsID,
		Kind:        inbox.KindMessage,
		SourceID:    "provider-login-relogin:" + credID,
		// Role-only targeting keeps the persisted message admin-only even
		// after its creator is demoted. A personal target bypasses role
		// restrictions in the inbox's OR-based audience predicate.
		TargetRole:     "ADMIN",
		Title:          "Provider login \"" + name + "\" needs a re-login",
		BodyMD:         "Crewship could not renew the access token of **" + name + "** (" + msg + "). Agents paying with this login will stop authenticating when the current token expires. Re-import the login under Credentials → Providers.",
		SenderType:     "system",
		SenderName:     "Crewship",
		Priority:       "high",
		AttentionClass: inbox.AttentionRepair,
		Payload:        map[string]interface{}{"credential_id": credID, "action": "relogin"},
	}
	if recipient != "" {
		item.TargetRole = ""
		item.TargetUserID = recipient
	}
	if err := inbox.Upsert(ctx, r.db, r.logger, item); err != nil {
		r.logger.Warn("provider login: notify administrators", "credential_id", credID, "error", err)
	}
}

// reRender writes the refreshed file into the running container of every
// Codex agent the login pays for. Best-effort, like the revoke reconcile: a
// stopped container gets the file at its next run start anyway.
func (r *ProviderLoginRefresher) reRender(ctx context.Context, credID, wsID string) {
	if r.container == nil {
		return
	}
	// Held before anything below reads the login, so a delete or revoke that
	// commits meanwhile is either seen by the delivery query (deleted, or not
	// ACTIVE: nothing is written) or waits for the writes and removes them.
	release, err := orchestrator.HoldCredentialDelivery(ctx, []string{credID})
	if err != nil {
		r.logger.Warn("provider login re-render: wait for removal", "credential_id", credID, "error", err)
		return
	}
	defer release()
	// Every agent the login reaches, by the same sources the delivery query
	// uses, narrowed to the one adapter that reads a file.
	rows, err := r.db.QueryContext(ctx, `
		SELECT DISTINCT a.id, a.slug, cr.id, cr.slug, a.cli_adapter FROM agents a
		JOIN crews cr ON cr.id = a.crew_id AND cr.deleted_at IS NULL
		WHERE a.workspace_id = ? AND a.deleted_at IS NULL AND a.cli_adapter IN ('CODEX_CLI', 'GEMINI_CLI')
		  AND (
		    EXISTS (SELECT 1 FROM agent_credentials ac WHERE ac.agent_id = a.id AND ac.credential_id = ?)
		    OR EXISTS (SELECT 1 FROM credential_bindings b WHERE b.credential_id = ? AND
		               ((b.scope = 'AGENT' AND b.agent_id = a.id) OR (b.scope = 'CREW' AND b.crew_id = a.crew_id) OR b.scope = 'WORKSPACE'))
		    OR EXISTS (SELECT 1 FROM credential_crews cc WHERE cc.credential_id = ? AND cc.crew_id = a.crew_id)
		  )`, wsID, credID, credID, credID)
	if err != nil {
		r.logger.Warn("provider login re-render: query agents", "credential_id", credID, "error", err)
		return
	}
	type target struct{ agentID, agentSlug, crewID, crewSlug, adapter string }
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.agentID, &t.agentSlug, &t.crewID, &t.crewSlug, &t.adapter); err != nil {
			rows.Close()
			return
		}
		targets = append(targets, t)
	}
	rows.Close()
	if len(targets) == 0 {
		return
	}
	for _, t := range targets {
		// The agent's own delivery, so the file matches what its next run
		// start would write (slot, parts, lease) rather than a re-derivation.
		delivered, _, err := loadDeliveredCredentials(ctx, r.db, t.agentID)
		if err != nil {
			r.logger.Warn("provider login re-render: delivery", "agent_id", t.agentID, "error", err)
			continue
		}
		gate := newCredDeliveryGate(r.db, r.logger, processCredentialDeliveryV2.Load(), t.agentID, "provider_login_rerender")
		gate.dedup = rerenderAuditDedup
		login := rerenderLoginCredential(ctx, gate, delivered, credID)
		if login == nil {
			continue
		}
		containerID := r.container.CrewContainerName(t.crewID, t.crewSlug)
		if err := orchestrator.DeliverProviderLogin(ctx, r.container, containerID, t.agentSlug, t.adapter, *login, r.logger); err != nil {
			// Overwhelmingly "container not running": the next run start
			// writes the file. Debug, like the revoke reconcile.
			r.logger.Debug("provider login re-render skipped", "agent_slug", t.agentSlug, "crew_id", t.crewID, "error", err)
		}
	}
}

// ---------------------------------------------------------------------------
// Run-start hook (§10.4): loadDeliveredCredentials asks it about every
// PROVIDER_LOGIN row it is about to deliver.
// ---------------------------------------------------------------------------

// runStartRefresher belongs to a router and is injected into its handlers
// before they serve traffic. It must never be process-global: independent
// routers can use different databases. nil means "deliver what is stored".
type runStartRefresher interface {
	EnsureFreshForRun(ctx context.Context, credID string) (string, error)
}

// expiredProviderLogin is a provider login a run could not use: its access
// token has expired and could not be renewed. It names the login, never a
// value.
type expiredProviderLogin struct {
	CredentialID string `json:"credential_id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	// NeedsRelogin: only a new login fixes it. False when the token endpoint
	// was unavailable and a later refresh may still succeed.
	NeedsRelogin bool `json:"needs_relogin"`
}

// loadDeliveredCredentialsForRun is the mutating boot/delegation loader.
// Metadata views and refresh-file reconciliation use the read-only loader;
// opening a Providers tab must never rotate credentials.
//
// A login whose access token expired and could not be renewed is left out
// of the delivered set and returned in expired: the run goes on without it,
// so a chat can keep the person's message and wait for a new login (B9)
// instead of failing the whole resolution.
func loadDeliveredCredentialsForRun(ctx context.Context, db *sql.DB, agentID string, hook runStartRefresher) (delivered []deliveredCredential, notices []deliveredSlotNotice, expired []expiredProviderLogin, err error) {
	delivered, notices, err = loadDeliveredCredentials(ctx, db, agentID)
	if err != nil {
		return nil, nil, nil, err
	}
	if hook == nil {
		return delivered, notices, nil, nil
	}
	seen := map[string]bool{}
	dropped := map[string]bool{}
	for i := range delivered {
		if delivered[i].Type != CredTypeProviderLogin || delivered[i].HandleOnly {
			continue
		}
		if seen[delivered[i].ID] {
			continue
		}
		seen[delivered[i].ID] = true
		if _, err := hook.EnsureFreshForRun(ctx, delivered[i].ID); err != nil {
			var gone *providerLoginExpiredError
			if !errors.As(err, &gone) {
				return nil, nil, nil, fmt.Errorf("credential %s: %w", delivered[i].ID, err)
			}
			dropped[delivered[i].ID] = true
			expired = append(expired, expiredProviderLogin{
				CredentialID: delivered[i].ID, Name: delivered[i].Name,
				Provider: delivered[i].Provider, NeedsRelogin: gone.NeedsRelogin,
			})
		}
	}
	// Refresh rotates multiple parts atomically. Re-read the complete set,
	// including access ciphertext, instead of replacing just one field.
	delivered, notices, err = loadDeliveredCredentials(ctx, db, agentID)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(dropped) > 0 {
		kept := delivered[:0]
		for _, d := range delivered {
			if !dropped[d.ID] {
				kept = append(kept, d)
			}
		}
		delivered = kept
	}
	return delivered, notices, expired, nil
}

// ---------------------------------------------------------------------------
// POST /api/v1/credentials/{credentialId}/refresh (§10.3)
// ---------------------------------------------------------------------------

// SetLoginRefresher wires the refresher the Refresh route uses.
func (h *CredentialHandler) SetLoginRefresher(r *ProviderLoginRefresher) { h.loginRefresher = r }

// Refresh forces a refresh now. 409 while another is in flight; 400 for a
// login with no refresh flow. Role floor is update, like test-stored: a
// refresh rotates the stored secret.
func (h *CredentialHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	if !canRole(role, "update") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	visFilter, visArgs := credentialVisibilityFilter(role, user)
	args := append([]any{credID, workspaceID}, visArgs...)
	var one int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM credentials c WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL `+visFilter, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, msgCredentialNotFound)
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "refresh: lookup", err)
		return
	}
	if h.loginRefresher == nil {
		replyError(w, http.StatusServiceUnavailable, "provider login refresh is not available on this server")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	_, err = h.loginRefresher.Refresh(ctx, credID, true)
	switch {
	case err == nil:
	case errors.Is(err, ErrRefreshInFlight), errors.Is(err, errRefreshSuperseded):
		replyError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, errRefreshHostNotApproved):
		replyError(w, http.StatusConflict, errRefreshHostNotApproved.Error())
		return
	case errors.Is(err, errRefreshConfiguration):
		replyError(w, http.StatusServiceUnavailable, errRefreshConfiguration.Error())
		return
	case errors.Is(err, ErrRefreshUnsupported):
		replyError(w, http.StatusBadRequest, "this login has no refresh flow: only a supported subscription login with a stored refresh token can be refreshed")
		return
	default:
		// The failure is recorded on the login; the response says so and
		// carries the login so the client shows the new state.
		h.logger.Warn("provider login refresh requested and failed", "credential_id", credID, "error", err)
	}
	login, _, lerr := loadLoginView(r.Context(), h.db, h.logger, credID)
	if lerr != nil {
		replyInternalError(w, h.logger, "refresh: reload login", lerr)
		return
	}
	auditFromRequest(r, h.db, "credential.refresh", "CREDENTIAL", credID, map[string]interface{}{
		"outcome": map[bool]string{true: "ok", false: "failed"}[err == nil],
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "refresh failed: " + strings.TrimSpace(err.Error()), "login": login})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"login": login})
}

// rerenderAuditDedup keeps a login refreshed every hour from writing one
// delivery audit row per refresh per agent.
var rerenderAuditDedup = newCredDeliveryAuditDedup()

// rerenderLoginCredential opens the refreshed login for one agent's re-render,
// under the delivery gate: the login file is an agent-readable file, so the
// decision is taken before decryption and refused parts (the refresh token —
// the server refreshes, the agent never needs it) are left out. Best-effort
// like the re-render itself: a refusal writes nothing and fails no run.
func rerenderLoginCredential(ctx context.Context, gate *credDeliveryGate, delivered []deliveredCredential, credID string) *orchestrator.Credential {
	gate.withholdOnly = true
	for _, d := range delivered {
		if d.ID != credID || d.HandleOnly {
			continue
		}
		consumer := gate.consumerFor(d)
		if !gate.allowDelivery(ctx, d.deliveryMeta(), creddelivery.PartValue, consumer) {
			return nil
		}
		d = gate.gateDeliveredFields(ctx, d, consumer)
		dec, err := encryption.Decrypt(d.EncryptedValue)
		if err != nil {
			return nil
		}
		c := d.orchestratorCredential()
		c.PlainValue = dec
		fields, err := decryptDeliveredFields(d, encryption.Decrypt)
		if err != nil {
			return nil
		}
		for _, f := range fields {
			c.Fields = append(c.Fields, orchestrator.CredentialField{Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret})
		}
		return &c
	}
	return nil
}
