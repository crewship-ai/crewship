package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"golang.org/x/crypto/bcrypt"
)

// Per-account brute-force lockout. Layered on TOP of the per-IP rate
// limiter — that limiter slows down a single IP, but a botnet rotating
// IPs can still hammer one email at full speed. The lockout watches the
// account itself and freezes signin attempts after N consecutive
// failures regardless of where they come from.
//
// Counter-only-on-fail with reset-on-success is the simplest pattern
// that doesn't accidentally lock out legitimate users juggling
// password-managers; it costs O(1) writes per failed attempt and zero
// per success (we just zero the counter when it was non-zero).
const (
	// LockoutThreshold is the number of consecutive failed signin
	// attempts before the account is locked. NIST SP 800-63B suggests
	// "no fewer than 100" for online attacks at 1-per-min throughput.
	// 50 leaves room for a person who genuinely cannot remember which
	// password they used, while still ending a single-IP dictionary run
	// long before it gets anywhere — the per-IP auth bucket is throttling
	// the attempt rate underneath this anyway.
	//
	// This is the FALLBACK used when no ratelimitcfg store is installed;
	// the live value is ratelimitcfg.KeyLoginLockoutThresh and must match,
	// or a store-less path quietly enforces a different rule.
	LockoutThreshold = 50

	// LockoutDuration is how long an account stays locked after hitting
	// the threshold. Left at five minutes deliberately while the other
	// limits were loosened: this one only bites AFTER 50 consecutive wrong
	// passwords, so an honest user essentially never meets it, whereas
	// shortening it would hand a dictionary run five times the windows.
	// The room for human error belongs in the threshold, not here.
	// Fallback for ratelimitcfg.KeyLoginLockoutDurSec — keep in step.
	LockoutDuration = 5 * time.Minute
)

// ErrAccountLocked is the typed error returned by signin when the
// account in question has hit the lockout threshold and is in its
// cooldown window. Differs from ErrInvalidCredentials so the handler
// can return a clearer 423 Locked response, but the response body
// deliberately doesn't leak which it is — both surface as the same
// "CredentialsSignin" string to the client. We log the lock distinctly.
var ErrAccountLocked = errors.New("account locked")

// ErrInvalidCredentials wraps wrong password / unknown email so the
// signin handler can react without leaking which one it was.
var ErrInvalidCredentials = errors.New("invalid credentials")

// dummyBcryptHash equalises the cost of "email doesn't exist" with
// "email exists, wrong password". Without this, an attacker can walk a
// list of email guesses and clock the response time: rows that don't
// exist return immediately, rows that do return after the bcrypt
// compare (~250ms at cost=12), exposing which addresses have accounts.
//
// The hash itself is the bcrypt of an arbitrary string the production
// signin path will never produce; its cost is bcryptCost — the same
// number the signup/bootstrap/recovery paths hash with — because the
// equalisation only holds while the dummy compare costs what a real
// compare costs. Reading the shared var, rather than repeating the
// literal, is what keeps those two in step (#2031).
//
// Generated lazily on first use (memoized), NOT at package init: the
// full crewship binary links this package into the same entry point
// as the CLI, so an eager generation charged ~290 ms of bcrypt to
// every invocation — `crewship version` included — before main() even
// ran (issue #967 part 4; the cost was misattributed to cobra
// command-tree registration, which measures at <1 ms). NewRouter
// warms it in the background at server construction so the
// timing-equalisation property holds from the server's first signin;
// a CLI process that never builds a Router never pays it.
var dummyBcryptHash = sync.OnceValue(mustGenerateDummyBcryptHash)

func mustGenerateDummyBcryptHash() string {
	h, err := bcrypt.GenerateFromPassword([]byte("crewship-timing-equalizer-not-a-real-credential"), bcryptCost)
	if err != nil {
		panic("lockout: pre-generate dummy bcrypt hash: " + err.Error())
	}
	return string(h)
}

// checkAndLockoutOnFail consolidates the "look up user, verify password,
// update lockout counters" flow into one function so signin can call
// it without spreading those concerns across the handler.
//
// Returns the userID and full_name on success; on failure returns one
// of ErrAccountLocked / ErrInvalidCredentials. The DB row's lockout
// state is checked BEFORE password verification — that means a locked
// account fails fast without burning a bcrypt cycle on every attacker
// guess (which is the whole point of locking).
func checkAndLockoutOnFail(ctx context.Context, db *sql.DB, email, password string, now time.Time) (userID, fullName string, err error) {
	var (
		// hashed_password is nullable, and NULL is the normal state for a
		// provisioned account that has not been set up yet (and was for
		// every OAuth-only account before Google sign-in was switched off).
		// Scanning it into a bare string sent those attempts down the
		// generic-error branch, which skips the failed-count bookkeeping AND
		// the dummy-bcrypt compare — returning measurably faster than either
		// "wrong password" or "unknown email", a timing oracle for "this
		// address exists but has no password". It also logged an ERROR on
		// what is ordinary traffic.
		hashedPwNS    sql.NullString
		failedCount   int
		lockedUntilNS sql.NullString
		// full_name is nullable and a provisioned account starts with no
		// name at all. Scanning it into a bare string made every such login
		// fail with "converting NULL to string", which the caller reports as
		// CredentialsSignin — a permanent lockout indistinguishable from a
		// wrong password, on accounts that had only just been created.
		fullNameNS sql.NullString
	)
	// Addresses compare without regard to case (canonicalEmail). On an
	// install whose older accounts still collide by case (the
	// users_email_nocase migration reports them), the exact spelling wins.
	row := db.QueryRowContext(ctx,
		`SELECT id, full_name, hashed_password, failed_login_count, locked_until
		   FROM users
		  WHERE lower(email) = lower(?)
		  ORDER BY email = ? DESC
		  LIMIT 1`, strings.TrimSpace(email), strings.TrimSpace(email),
	)
	if err := row.Scan(&userID, &fullNameNS, &hashedPwNS, &failedCount, &lockedUntilNS); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Unknown email path. We deliberately do NOT advance
			// any counter (no row to advance, and storing per-
			// email-string failure counts for non-existing emails
			// would let an attacker learn email enumeration data
			// just by attempting the same string twice). But we
			// DO burn one bcrypt comparison against a precomputed
			// dummy hash so the response timing is indistinguishable
			// from "exists, wrong password". Without this, the
			// generic "CredentialsSignin" error message is useless
			// — the latency leaks the answer.
			_ = bcryptCompareHashAndPassword(dummyBcryptHash(), password)
			return "", "", ErrInvalidCredentials
		}
		return "", "", fmt.Errorf("lockout: query user: %w", err)
	}
	fullName = fullNameNS.String

	// No password set: indistinguishable, to a caller, from an unknown
	// email — same dummy compare, same error, same absence of counter
	// movement, so the two cannot be told apart by timing.
	if !hashedPwNS.Valid || hashedPwNS.String == "" {
		_ = bcryptCompareHashAndPassword(dummyBcryptHash(), password)
		return "", "", ErrInvalidCredentials
	}
	hashedPw := hashedPwNS.String

	if lockedUntilNS.Valid && lockedUntilNS.String != "" {
		lockedUntil, perr := time.Parse(time.RFC3339, lockedUntilNS.String)
		if perr != nil {
			// Malformed timestamp in users.locked_until is row corruption,
			// not a benign zero-time. Failing closed prevents an attacker
			// who can write garbage into that column (or a buggy migration
			// that produces it) from turning the lockout into a bypass.
			return "", "", fmt.Errorf("lockout: parse locked_until %q: %w", lockedUntilNS.String, perr)
		}
		if now.Before(lockedUntil) {
			return "", "", ErrAccountLocked
		}
		// Lock window has expired; clear the lock and the counter so
		// the legitimate user gets a fresh slate. We don't advance
		// the counter here — the password check below will take it
		// to 1 if they get it wrong again.
		if _, ce := db.ExecContext(ctx,
			`UPDATE users SET locked_until = NULL, failed_login_count = 0 WHERE id = ?`,
			userID,
		); ce != nil {
			return "", "", fmt.Errorf("lockout: clear expired: %w", ce)
		}
		failedCount = 0
	}

	if compareErr := bcryptCompareHashAndPassword(hashedPw, password); compareErr != nil {
		// Distinguish "wrong password" from "the bcrypt comparison
		// itself failed" (corrupt hash, malformed prefix, hash too
		// short to be valid bcrypt). Only the first kind should
		// advance the lockout counter — locking a user out because
		// their stored hash got truncated by a botched DB migration
		// is a denial-of-service against the legitimate owner.
		if !errors.Is(compareErr, bcrypt.ErrMismatchedHashAndPassword) {
			return "", "", fmt.Errorf("lockout: bcrypt compare: %w", compareErr)
		}

		// Wrong password. Update the counter atomically — the previous
		// read-modify-write was racy: two concurrent bad-password
		// attempts could both read failedCount=N, both write N+1, and
		// the lockout would advance by 1 instead of 2. Under the exact
		// parallel attack pattern this code is meant to stop, that
		// keeps the threshold artificially out of reach.
		//
		// SQLite supports `UPDATE ... RETURNING` since 3.35 (modernc
		// driver carries it). One round-trip + one row written.
		const q = `
			UPDATE users
			   SET failed_login_count = failed_login_count + 1,
			       last_failed_login_at = ?,
			       locked_until = CASE
			           WHEN failed_login_count + 1 >= ? THEN ?
			           ELSE locked_until
			       END
			 WHERE id = ?
		 RETURNING failed_login_count, locked_until`
		// Threshold and duration are runtime-tunable via the admin Rate
		// Limiters console; the package consts remain the shipped defaults
		// and a defensive floor if the store ever reads a nonsensical value.
		threshold := ratelimitcfg.Int(ratelimitcfg.KeyLoginLockoutThresh)
		if threshold < 1 {
			threshold = LockoutThreshold
		}
		lockoutDur := ratelimitcfg.Dur(ratelimitcfg.KeyLoginLockoutDurSec)
		if lockoutDur <= 0 {
			lockoutDur = LockoutDuration
		}
		lockedUntilStr := now.Add(lockoutDur).UTC().Format(time.RFC3339)
		var newCount int
		var newLockedUntil sql.NullString
		if scanErr := db.QueryRowContext(ctx, q,
			now.UTC().Format(time.RFC3339), threshold, lockedUntilStr, userID,
		).Scan(&newCount, &newLockedUntil); scanErr != nil {
			return "", "", fmt.Errorf("lockout: bump: %w", scanErr)
		}
		if newCount >= threshold {
			return "", "", ErrAccountLocked
		}
		return "", "", ErrInvalidCredentials
	}

	// Successful login: clear failed_login_count and locked_until.
	// The branch deliberately does NOT key off the pre-bcrypt
	// `failedCount` snapshot: a concurrent bad-password attempt could
	// have bumped the row between SELECT and now, and gating the
	// reset on a stale 0 would leave the counter intact across a
	// success.
	//
	// The WHERE clause keeps the happy path write-free (no row matches
	// when count is already 0 and lock is NULL), so the cost of being
	// concurrent-safe is one extra UPDATE per login that follows a
	// race-window failure. Cheap.
	if _, re := db.ExecContext(ctx,
		`UPDATE users
		    SET failed_login_count = 0,
		        locked_until = NULL
		  WHERE id = ?
		    AND (failed_login_count <> 0 OR locked_until IS NOT NULL)`, userID,
	); re != nil {
		return "", "", fmt.Errorf("lockout: reset: %w", re)
	}
	return userID, fullName, nil
}

// bcryptCompareHashAndPassword is a thin wrapper over bcrypt with the
// concrete dependency hidden so tests can inject a stub. (We do not
// stub it currently; the indirection costs nothing and keeps the door
// open for a deterministic test bcrypt later.)
var bcryptCompareHashAndPassword = func(hash, password string) error {
	return bcryptCompareImpl(hash, password)
}
