package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"golang.org/x/crypto/bcrypt"
)

// Brute-force lockout. Layered on TOP of the per-IP rate limiter — that
// limiter slows down a single IP, but a botnet rotating IPs can still
// hammer one email at full speed. Two counters watch the account itself:
// one per (account, source) that hard-locks the source, and one per
// account that throttles the account without ever refusing the correct
// password outright to every source (see checkAndLockoutOnFailFrom).
//
// Counter-only-on-fail with reset-on-success is the simplest pattern
// that doesn't accidentally lock out legitimate users juggling
// password-managers; it costs O(1) writes per failed attempt and zero
// per success (we just zero the counter when it was non-zero).
const (
	// LockoutThreshold is the number of failed signin attempts from one
	// source before that source is locked out of the account, and the
	// account-wide failure count at which the account starts to be
	// throttled. NIST SP 800-63B suggests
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

	// LockoutDuration is how long a source stays locked after hitting
	// the threshold the first time (each repeat doubles it), and the
	// window over which a throttled account admits LockoutThreshold
	// evaluations at its first stage. Left at five minutes deliberately while the other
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

// checkAndLockoutOnFail is checkAndLockoutOnFailFrom for a caller with no
// client address. Every such call shares one anonymous source, so the
// per-source lock still applies to them as a group.
func checkAndLockoutOnFail(ctx context.Context, db *sql.DB, email, password string, now time.Time) (userID, fullName string, err error) {
	return checkAndLockoutOnFailFrom(ctx, db, email, password, now, "")
}

// checkAndLockoutOnFailFrom consolidates the "look up user, verify
// password, update lockout counters" flow into one function so signin
// and password change can call it without spreading those concerns
// across the handlers. sourceIP is the caller's client address as
// extractIP resolves it (trusted-proxy aware, not spoofable by headers).
//
// Two layers decide whether the password is evaluated at all:
//
//  1. Per (account, source). LockoutThreshold failures from one source
//     lock that source out of that account for LockoutDuration, doubling
//     on each repeat (sourceLockouts). Only that source is locked: the
//     same account from any other address is still evaluated, so one
//     attacker can no longer lock the owner out everywhere.
//  2. Per account. failed_login_count counts failures from every source
//     and is reset only by a successful sign-in, a password reset or an
//     admin unlock. Past the threshold the account is throttled rather
//     than frozen: one password evaluation per interval, the interval
//     doubling with every further threshold's worth of failures (see
//     accountThrottleInterval). The first stage admits the same
//     LockoutThreshold guesses per LockoutDuration that the old hard lock
//     did, and every later stage admits half as many, so a botnet rotating
//     addresses gets strictly fewer guesses than before.
//
// Returns the userID and full_name on success; on failure returns one of
// ErrAccountLocked / ErrInvalidCredentials. Every refusal that does not
// evaluate the real hash still spends one dummy bcrypt compare, so a
// locked or throttled account costs what an unknown email costs and the
// lock cannot be used to tell which addresses have accounts.
func checkAndLockoutOnFailFrom(ctx context.Context, db *sql.DB, email, password string, now time.Time, sourceIP string) (userID, fullName string, err error) {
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
	found, err := lookupUserByEmail(ctx, db,
		`SELECT id, full_name, hashed_password, failed_login_count, locked_until FROM users`,
		email, &userID, &fullNameNS, &hashedPwNS, &failedCount, &lockedUntilNS)
	if err != nil {
		return "", "", fmt.Errorf("lockout: query user: %w", err)
	}
	if !found {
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
	fullName = fullNameNS.String

	// No password set: indistinguishable, to a caller, from an unknown
	// email — same dummy compare, same error, same absence of counter
	// movement, so the two cannot be told apart by timing.
	if !hashedPwNS.Valid || hashedPwNS.String == "" {
		_ = bcryptCompareHashAndPassword(dummyBcryptHash(), password)
		return "", "", ErrInvalidCredentials
	}
	hashedPw := hashedPwNS.String

	threshold, baseDur := lockoutSettings()
	source := lockoutSourceKey(sourceIP)
	sources := sourceLockoutsFor(db)

	// refuse answers without looking at the real hash. The dummy compare
	// is what keeps a locked account as slow as an unknown email.
	refuse := func(countAgainstSource bool) (string, string, error) {
		_ = bcryptCompareHashAndPassword(dummyBcryptHash(), password)
		if countAgainstSource {
			sources.recordFailure(userID, source, now, threshold, baseDur)
		}
		return "", "", ErrAccountLocked
	}

	if sources.locked(userID, source, now) {
		return refuse(false)
	}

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
			// The account is between two evaluations. The refusal counts
			// against this source, so a single address cannot keep the
			// account's evaluation slot to itself: it locks itself out
			// after the same threshold and leaves the slot to others.
			return refuse(true)
		}
	}

	if failedCount >= threshold {
		// Throttled account with an open slot: claim it before the
		// compare. The compare-and-set on the old locked_until value
		// admits exactly one of any number of concurrent attempts; the
		// losers are refused like any other attempt inside the interval.
		next := now.Add(accountThrottleInterval(failedCount, threshold, baseDur)).UTC().Format(time.RFC3339)
		var prev any
		if lockedUntilNS.Valid {
			prev = lockedUntilNS.String
		}
		res, cerr := db.ExecContext(ctx,
			`UPDATE users SET locked_until = ? WHERE id = ? AND locked_until IS ?`, next, userID, prev)
		if cerr != nil {
			return "", "", fmt.Errorf("lockout: claim slot: %w", cerr)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return refuse(true)
		}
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
		//
		// The throttle interval depends on the new count, which is only
		// known after the increment. The statement stamps the interval for
		// the count this request expects (its snapshot + 1); if concurrent
		// failures moved the count past that, the follow-up below stamps
		// the interval for the real one. locked_until only ever moves
		// forward, so concurrent writers never shorten each other's
		// interval.
		expected := failedCount + 1
		expectedUntil := now.Add(accountThrottleInterval(expected, threshold, baseDur)).UTC().Format(time.RFC3339)
		var newCount int
		if scanErr := db.QueryRowContext(ctx, `
			UPDATE users
			   SET failed_login_count = failed_login_count + 1,
			       last_failed_login_at = ?,
			       locked_until = CASE
			           WHEN failed_login_count + 1 >= ? THEN max(COALESCE(locked_until, ''), ?)
			           ELSE locked_until
			       END
			 WHERE id = ?
		 RETURNING failed_login_count`,
			now.UTC().Format(time.RFC3339), threshold, expectedUntil, userID,
		).Scan(&newCount); scanErr != nil {
			return "", "", fmt.Errorf("lockout: bump: %w", scanErr)
		}
		accountThrottled := newCount >= threshold
		if accountThrottled && accountThrottleInterval(newCount, threshold, baseDur) != accountThrottleInterval(expected, threshold, baseDur) {
			until := now.Add(accountThrottleInterval(newCount, threshold, baseDur)).UTC().Format(time.RFC3339)
			if _, ue := db.ExecContext(ctx,
				`UPDATE users SET locked_until = ?
				  WHERE id = ? AND (locked_until IS NULL OR locked_until < ?)`,
				until, userID, until); ue != nil {
				return "", "", fmt.Errorf("lockout: throttle: %w", ue)
			}
		}
		sourceLocked := sources.recordFailure(userID, source, now, threshold, baseDur)
		if accountThrottled || sourceLocked {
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
	sources.forget(userID, source)
	return userID, fullName, nil
}

// lockoutSettings returns the live threshold and base duration. Both are
// runtime-tunable via the admin Rate Limiters console; the package consts
// remain the shipped defaults and a defensive floor if the store ever
// reads a nonsensical value.
func lockoutSettings() (int, time.Duration) {
	threshold := ratelimitcfg.Int(ratelimitcfg.KeyLoginLockoutThresh)
	if threshold < 1 {
		threshold = LockoutThreshold
	}
	dur := ratelimitcfg.Dur(ratelimitcfg.KeyLoginLockoutDurSec)
	if dur <= 0 {
		dur = LockoutDuration
	}
	return threshold, dur
}

// accountThrottleMaxInterval caps the gap between two evaluations of a
// throttled account. An hour still bounds a distributed guesser to a
// couple of dozen guesses a day, and never leaves the owner waiting
// longer than that for a slot.
const accountThrottleMaxInterval = time.Hour

// accountThrottleInterval is the minimum gap between two password
// evaluations on an account with count failures. Below the threshold
// there is none. At the first stage the gap is base/threshold, so the
// account admits exactly the threshold-per-base budget the old hard lock
// did; every further threshold's worth of failures doubles it.
func accountThrottleInterval(count, threshold int, base time.Duration) time.Duration {
	if threshold < 1 || count < threshold {
		return 0
	}
	maxGap := accountThrottleMaxInterval
	if base > maxGap {
		maxGap = base
	}
	gap := base / time.Duration(threshold)
	if gap < time.Second {
		gap = time.Second
	}
	for stage := count / threshold; stage > 1 && gap < maxGap; stage-- {
		gap *= 2
	}
	if gap > maxGap {
		gap = maxGap
	}
	return gap
}

// lookupUserByEmail scans the row for email into dest. Addresses are
// stored lowercased, but accounts created before that was enforced may
// still carry the case they were typed with, so an exact match falls
// back to a case-insensitive one. The fallback only answers when it is
// unambiguous: two legacy rows differing only in case resolve to
// neither, never to whichever sorts first.
func lookupUserByEmail(ctx context.Context, db *sql.DB, selectFrom, email string, dest ...any) (bool, error) {
	err := db.QueryRowContext(ctx, selectFrom+` WHERE email = ?`, email).Scan(dest...)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	rows, err := db.QueryContext(ctx, selectFrom+` WHERE email = ? COLLATE NOCASE LIMIT 2`, strings.TrimSpace(email))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	matches := 0
	for rows.Next() {
		matches++
		if matches > 1 {
			return false, nil
		}
		if err := rows.Scan(dest...); err != nil {
			return false, err
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return matches == 1, nil
}

// Per (account, source) lockout state. Kept in memory: it shapes who is
// refused, while the brute-force bound itself lives in the persistent
// users.failed_login_count above, so losing this map on restart weakens
// nothing. Keyed by database handle so independent databases (tests)
// never share state.
const (
	sourceLockoutMaxDuration = 24 * time.Hour
	sourceLockoutForgetAfter = 24 * time.Hour
	sourceLockoutMaxEntries  = 100_000
)

type sourceLockoutEntry struct {
	fails       int
	locks       int
	lockedUntil time.Time
	lastFail    time.Time
}

type sourceLockouts struct {
	mu      sync.Mutex
	entries map[string]*sourceLockoutEntry
}

var sourceLockoutsByDB sync.Map // *sql.DB -> *sourceLockouts

func sourceLockoutsFor(db *sql.DB) *sourceLockouts {
	if v, ok := sourceLockoutsByDB.Load(db); ok {
		return v.(*sourceLockouts)
	}
	v, _ := sourceLockoutsByDB.LoadOrStore(db, &sourceLockouts{entries: map[string]*sourceLockoutEntry{}})
	return v.(*sourceLockouts)
}

// clearSourceLockouts drops every per-source lock on userID. Called after
// a password reset or an admin unlock, both of which end the lockout.
func clearSourceLockouts(db *sql.DB, userID string) {
	s := sourceLockoutsFor(db)
	prefix := userID + "\x00"
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.entries {
		if strings.HasPrefix(k, prefix) {
			delete(s.entries, k)
		}
	}
}

func sourceLockoutKey(userID, source string) string { return userID + "\x00" + source }

func (s *sourceLockouts) locked(userID, source string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[sourceLockoutKey(userID, source)]
	return e != nil && now.Before(e.lockedUntil)
}

func (s *sourceLockouts) forget(userID, source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, sourceLockoutKey(userID, source))
}

// recordFailure counts one failure from source against userID and reports
// whether it locked the source. Each lock doubles the previous one, up to
// sourceLockoutMaxDuration; a source idle for sourceLockoutForgetAfter
// starts over.
func (s *sourceLockouts) recordFailure(userID, source string, now time.Time, threshold int, base time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sourceLockoutKey(userID, source)
	e := s.entries[key]
	if e != nil && !now.Before(e.lockedUntil) && now.Sub(e.lastFail) > sourceLockoutForgetAfter {
		e = nil
	}
	if e == nil {
		if len(s.entries) >= sourceLockoutMaxEntries {
			s.pruneLocked(now)
			if len(s.entries) >= sourceLockoutMaxEntries {
				// Full of live entries: stop tracking new sources rather
				// than grow without bound. The account-wide throttle
				// still bounds guessing.
				return false
			}
		}
		e = &sourceLockoutEntry{}
		s.entries[key] = e
	}
	e.lastFail = now
	e.fails++
	if e.fails < threshold {
		return false
	}
	dur := base
	for i := 0; i < e.locks && dur < sourceLockoutMaxDuration; i++ {
		dur *= 2
	}
	if dur > sourceLockoutMaxDuration {
		dur = sourceLockoutMaxDuration
	}
	e.locks++
	e.fails = 0
	e.lockedUntil = now.Add(dur)
	return true
}

// pruneLocked drops entries that are neither locked nor recent. Caller
// holds s.mu.
func (s *sourceLockouts) pruneLocked(now time.Time) {
	for k, e := range s.entries {
		if !now.Before(e.lockedUntil) && now.Sub(e.lastFail) > sourceLockoutForgetAfter {
			delete(s.entries, k)
		}
	}
}

// lockoutSourceKey groups client addresses for the per-source lock: an
// IPv4 address stands for itself, an IPv6 address for its /64, because a
// single IPv6 host can rotate through its whole /64 at no cost.
func lockoutSourceKey(ip string) string {
	ip = strings.TrimSpace(ip)
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// bcryptCompareHashAndPassword is a thin wrapper over bcrypt with the
// concrete dependency hidden so tests can inject a stub. (We do not
// stub it currently; the indirection costs nothing and keeps the door
// open for a deterministic test bcrypt later.)
var bcryptCompareHashAndPassword = func(hash, password string) error {
	return bcryptCompareImpl(hash, password)
}
