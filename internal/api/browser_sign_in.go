package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// All tabs of a browser share its cookies, so two sign-ins sent at the same
// time must not both set them: the answer that arrives last would decide who
// the browser is. The browser therefore keeps one random secret (the slot) and
// a number for this address, and sends both with every sign-in. The server
// moves the number by one in the transaction that opens the session. A sign-in
// that started from another number opens nothing and sets no cookie.
//
// The guarantee holds for one database. A database put back to an earlier state
// has other numbers; the page then takes the number it is told (reasonSignInSuperseded).
type browserSignIn struct {
	Slot string `json:"slot"` // 32 random bytes, base64url. A secret: never logged or stored as it is.
	N    int64  `json:"n"`    // The number the browser starts from, 0 at first.
	// Attempt is 32 random bytes for this one sign-in. Withdrawing needs it: after
	// a database was put back, the same number can belong to another sign-in.
	Attempt string `json:"attempt"`
}

const (
	// reasonSignInSuperseded answers a sign-in that started from another number.
	reasonSignInSuperseded = "sign_in_superseded"
	// reasonSignInPageOutdated answers a browser that sent no slot.
	reasonSignInPageOutdated = "sign_in_page_outdated"

	// browserSignInMaxN is the highest number a slot reaches. It is exact in
	// JavaScript. A page makes a new slot long before (lib/browser-sign-in.ts).
	browserSignInMaxN = 1 << 52
	// browserSignInKeep is how long the number outlives a session that ended.
	browserSignInKeep = 30 * 24 * time.Hour
)

// signInSuperseded carries the number the slot has now.
type signInSuperseded struct{ n int64 }

func (*signInSuperseded) Error() string { return "sign-in superseded" }

func signInSecret(value string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(raw) == 32
}

// valid is for a sign-in, which moves the number by one more.
func (b *browserSignIn) valid() bool {
	return signInSecret(b.Slot) && signInSecret(b.Attempt) && b.N >= 0 && b.N < browserSignInMaxN
}

// validWithdrawal is for the number a sign-in moved the slot to.
func (b *browserSignIn) validWithdrawal() bool {
	return signInSecret(b.Slot) && signInSecret(b.Attempt) && b.N > 0 && b.N <= browserSignInMaxN
}

func signInHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (b *browserSignIn) hash() string { return signInHash(b.Slot) }

// parseBrowserSignIn returns nil without an error when the request names none.
func parseBrowserSignIn(raw json.RawMessage) (*browserSignIn, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var b browserSignIn
	if err := json.Unmarshal(raw, &b); err != nil || !b.valid() {
		return nil, errors.New("invalid sign_in")
	}
	return &b, nil
}

// refuseOutdatedSignInPage answers 409 and returns true when a browser signs in
// without a slot, which a page opened before the upgrade does. The headers only
// tell that a browser sent the request. Their absence proves nothing: such a
// request is let through as before and has no guarantee.
func refuseOutdatedSignInPage(w http.ResponseWriter, r *http.Request, b *browserSignIn) bool {
	if b != nil {
		return false
	}
	browser := false
	for _, name := range []string{"Origin", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Referer"} {
		browser = browser || r.Header.Get(name) != ""
	}
	if !browser {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusConflict, map[string]string{"error": "Reload this page to sign in.", "code": reasonSignInPageOutdated})
	return true
}

// writeSignInSuperseded says only which number to start from next time.
func writeSignInSuperseded(w http.ResponseWriter, s *signInSuperseded) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": "The sign-in in this browser has changed. Check who is signed in, or sign in again.",
		"code":  reasonSignInSuperseded,
		"n":     s.n,
	})
}

// claimBrowserSignInTx moves the slot by one and points it at session sid. It
// returns the session the slot named before. tx must already hold the write
// lock, so no other sign-in of this slot can come in between.
func claimBrowserSignInTx(ctx context.Context, tx *sql.Tx, b *browserSignIn, sid string, now time.Time) (*auth.Claims, error) {
	hash, stamp := b.hash(), now.UTC().Format(time.RFC3339)
	var n int64
	var before string
	err := tx.QueryRowContext(ctx, `SELECT n, session_id FROM browser_sign_ins WHERE slot_hash=?`, hash).Scan(&n, &before)
	var res sql.Result
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// A new browser, or one whose row was cleaned up. It goes on from its own number.
		res, err = tx.ExecContext(ctx, `INSERT INTO browser_sign_ins(slot_hash,n,attempt_hash,session_id,updated_at) VALUES(?,?,?,?,?)`, hash, b.N+1, signInHash(b.Attempt), sid, stamp)
	case err != nil:
		return nil, fmt.Errorf("read browser sign-in: %w", err)
	case n != b.N:
		return nil, &signInSuperseded{n: n}
	default:
		res, err = tx.ExecContext(ctx, `UPDATE browser_sign_ins SET n=n+1, attempt_hash=?, session_id=?, updated_at=? WHERE slot_hash=? AND n=?`, signInHash(b.Attempt), sid, stamp, hash, b.N)
	}
	if err != nil {
		return nil, fmt.Errorf("move browser sign-in: %w", err)
	}
	if moved, err := res.RowsAffected(); err != nil || moved != 1 {
		return nil, errors.Join(err, errors.New("browser sign-in not retained"))
	}
	if err := pruneBrowserSignInsTx(ctx, tx, hash, now); err != nil {
		return nil, err
	}
	return browserSignInSessionTx(ctx, tx, before)
}

// browserSignInSessionTx names session sid with its account, or nil when it is gone.
func browserSignInSessionTx(ctx context.Context, tx *sql.Tx, sid string) (*auth.Claims, error) {
	if sid == "" {
		return nil, nil
	}
	claims := &auth.Claims{Sid: sid}
	err := tx.QueryRowContext(ctx, `SELECT user_id FROM user_sessions WHERE id=?`, sid).Scan(&claims.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the browser's last session: %w", err)
	}
	return claims, nil
}

// pruneBrowserSignInsTx removes numbers nobody used for browserSignInKeep. A row
// that names a live session stays: it is how the next sign-in ends that session.
func pruneBrowserSignInsTx(ctx context.Context, tx *sql.Tx, keep string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM browser_sign_ins WHERE slot_hash IN (
		SELECT b.slot_hash FROM browser_sign_ins b LEFT JOIN user_sessions s ON s.id=b.session_id
		 WHERE b.updated_at < ? AND b.slot_hash <> ?
		   AND (s.id IS NULL OR s.revoked_at IS NOT NULL OR s.expires_at <= ?)
		 LIMIT 100)`,
		now.Add(-browserSignInKeep).UTC().Format(time.RFC3339), keep, now.UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("remove old browser sign-ins: %w", err)
	}
	return nil
}

// openBrowserSessionTx opens the session of a sign-in and ends the ones this
// browser had: those its cookies name and the one its slot names. A nil b opens
// it without a slot. Call the returned function after the commit.
func (h *NextAuthHandler) openBrowserSessionTx(r *http.Request, tx *sql.Tx, identity signinIdentity, b *browserSignIn, now time.Time) (access, refresh string, announce func(), err error) {
	sid, access, refresh, err := h.issueSessionTx(r, tx, identity)
	if err != nil {
		return "", "", nil, err
	}
	ending := h.browserSessions(r)
	if b != nil {
		before, err := claimBrowserSignInTx(r.Context(), tx, b, sid, now)
		if err != nil {
			return "", "", nil, err
		}
		if before != nil {
			ending = append(ending, before)
		}
	}
	for _, old := range ending {
		// The same person goes on, so what they started before may go on too.
		if old.ID != identity.userID || old.Sid == sid {
			continue
		}
		if _, err := tx.ExecContext(r.Context(), `UPDATE user_sessions SET replaced_by=? WHERE id=? AND user_id=? AND revoked_at IS NULL`, sid, old.Sid, old.ID); err != nil {
			return "", "", nil, fmt.Errorf("record the new sign-in: %w", err)
		}
	}
	announce, err = h.endSessionsTx(r.Context(), tx, ending, sessions.ReasonNewSignIn)
	if err != nil {
		return "", "", nil, err
	}
	return access, refresh, announce, nil
}

// WithdrawSignIn ends the session of exactly one sign-in: the attempt that moved
// this slot to n. Asked again, it answers the same. The page asks for it when the browser lost the slot before the
// answer came. It reads and expires no cookie, because the browser may be signed
// in by somebody else by now. The slot is the authority; without it nothing ends.
// POST /api/auth/signin/withdraw
func (h *NextAuthHandler) WithdrawSignIn(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, callbackCredentialsMaxBodyBytes)
	var b browserSignIn
	if err := readJSON(r, &b); err != nil || !b.validWithdrawal() {
		replyError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if err := h.withdrawSignIn(r.Context(), &b); err != nil {
		h.logger.Error("withdraw sign-in", "error", err)
		replyError(w, http.StatusServiceUnavailable, "The sign-in could not be withdrawn. Try again.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *NextAuthHandler) withdrawSignIn(ctx context.Context, b *browserSignIn) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after the commit
	// Written first, so that the row read below cannot move before the commit.
	var sid string
	err = tx.QueryRowContext(ctx, `UPDATE browser_sign_ins SET n=n WHERE slot_hash=? AND n=? AND attempt_hash=? RETURNING session_id`, b.hash(), b.N, signInHash(b.Attempt)).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Not this attempt: a later sign-in took the slot and ended this session with it, or the database was put back.
	}
	if err != nil {
		return err
	}
	session, err := browserSignInSessionTx(ctx, tx, sid)
	if err != nil || session == nil {
		return err
	}
	announce, err := h.endSessionsTx(ctx, tx, []*auth.Claims{session}, sessions.ReasonLogout)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	announce()
	return nil
}
