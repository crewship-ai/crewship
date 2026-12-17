package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
// hammer one email at full speed. Counters watch the account itself: one
// per (account, address or login device) that locks that source out, and
// a draining per-account bucket that slows guessing across all addresses
// without shutting out a device the owner has signed in from before (see
// checkAndLockoutOnFailFrom).
//
// Counter-only-on-fail with reset-on-success is the simplest pattern
// that doesn't accidentally lock out legitimate users juggling
// password-managers; it costs O(1) writes per failed attempt and zero
// per success (we just zero the counter when it was non-zero).
const (
	// LockoutThreshold is the number of failed signin attempts from one
	// address or device before it is locked out of the account, and the
	// size of the account-wide bucket. NIST SP 800-63B suggests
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

	// LockoutDuration is how long an address or device stays locked after
	// hitting the threshold the first time (each repeat doubles it), and
	// the time the account-wide bucket takes to drain from full. Left at five minutes deliberately while the other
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

// signinOrigin identifies where a sign-in attempt comes from.
type signinOrigin struct {
	// IP is the client address as extractIP resolves it (trusted-proxy
	// aware, not spoofable by headers). "" groups the caller with every
	// other caller that has no address.
	IP string
	// Device returns the id of a valid login-device cookie the request
	// carries for userID (auth.JWTValidator.LoginDeviceID), or "". Nil
	// means the caller has no device cookie to offer.
	Device func(userID string) string
}

// checkAndLockoutOnFail is checkAndLockoutOnFailFrom for a caller with no
// client address and no device cookie. Every such call shares one
// anonymous source, so the per-source lock still applies to them as a
// group.
func checkAndLockoutOnFail(ctx context.Context, db *sql.DB, email, password string, now time.Time) (userID, fullName string, err error) {
	return checkAndLockoutOnFailFrom(ctx, db, email, password, now, signinOrigin{})
}

// checkAndLockoutOnFailFrom consolidates the "look up user, verify
// password, update lockout counters" flow into one function so signin
// and password change can call it without spreading those concerns
// across the handlers.
//
// Three rules decide whether the password is checked at all:
//
//  1. Known device. An attempt carrying a valid login-device cookie for
//     this account (see auth/device.go) comes from a browser that signed
//     in to it before. It skips rules 2 and 3 and is limited only by its
//     own failure count: LockoutThreshold failures lock that device out
//     of the account, the same way rule 2 locks an address. Someone
//     guessing passwords has no such cookie, so they cannot lock the owner
//     out of a device the owner already uses.
//  2. Per (account, address). LockoutThreshold failures from one address
//     lock that address out of the account for LockoutDuration, doubling
//     on each repeat up to a day. Other addresses are unaffected.
//  3. Per account, a leaky bucket. failed_login_count is the bucket level:
//     each failed check adds one and it drains by one every
//     LockoutDuration/LockoutThreshold (6 s by default). While the level
//     is at LockoutThreshold, checks without a device cookie are refused.
//     So across all addresses the account admits at most LockoutThreshold
//     guesses at once and then LockoutThreshold per LockoutDuration — the
//     same budget as the old hard lock — and the bucket always drains: an
//     owner without a device cookie is never shut out for longer than one
//     drain step once the guessing stops, and keeping the bucket full
//     costs an attacker one request per drain step, as the old lock did.
//
// A refusal never counts against the address or device it came from: the
// password was not checked, so it is not a failed guess, and counting it
// would let an owner who keeps retrying lock their own address.
//
// Returns the userID and full_name on success; on failure returns one of
// ErrAccountLocked / ErrInvalidCredentials. Every refusal that does not
// evaluate the real hash still spends one dummy bcrypt compare, so a
// locked or throttled account costs what an unknown email costs and the
// lock cannot be used to tell which addresses have accounts.
func checkAndLockoutOnFailFrom(ctx context.Context, db *sql.DB, email, password string, now time.Time, src signinOrigin) (userID, fullName string, err error) {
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
		hashedPwNS     sql.NullString
		failedCount    int
		lockedUntilNS  sql.NullString
		lastFailedAtNS sql.NullString
		// full_name is nullable and a provisioned account starts with no
		// name at all. Scanning it into a bare string made every such login
		// fail with "converting NULL to string", which the caller reports as
		// CredentialsSignin — a permanent lockout indistinguishable from a
		// wrong password, on accounts that had only just been created.
		fullNameNS sql.NullString
	)
	found, err := lookupUserByEmail(ctx, db,
		`SELECT id, full_name, hashed_password, failed_login_count, locked_until, last_failed_login_at FROM users`,
		email, &userID, &fullNameNS, &hashedPwNS, &failedCount, &lockedUntilNS, &lastFailedAtNS)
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
	step := accountDrainStep(threshold, baseDur)
	sources := sourceLockoutsFor(db)
	// Per-source locks are tied to the password they were earned
	// against: once the password changes (web reset, password change, or
	// `crewship admin reset-password` in another process) they lapse.
	cred := credentialTag(hashedPw)

	device := ""
	if src.Device != nil {
		device = src.Device(userID)
	}
	source := lockoutSourceKey(src.IP)
	if device != "" {
		source = "device:" + device
	}

	refuse := func() (string, string, error) {
		_ = bcryptCompareHashAndPassword(dummyBcryptHash(), password)
		return "", "", ErrAccountLocked
	}

	if sources.locked(userID, source, cred, now) {
		return refuse()
	}

	if device == "" {
		if lockedUntilNS.Valid && lockedUntilNS.String != "" {
			lockedUntil, perr := time.Parse(time.RFC3339, lockedUntilNS.String)
			if perr != nil {
				// Malformed timestamp in users.locked_until is row
				// corruption, not a benign zero-time. Failing closed
				// prevents an attacker who can write garbage into that
				// column (or a buggy migration that produces it) from
				// turning the lockout into a bypass.
				return "", "", fmt.Errorf("lockout: parse locked_until %q: %w", lockedUntilNS.String, perr)
			}
			if now.Before(lockedUntil) {
				return refuse()
			}
		}
		if drainedLevel(failedCount, lastFailedAtNS, now, step) >= threshold {
			return refuse()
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

		// Wrong password. Drain and fill the bucket in one statement —
		// a read-modify-write would let concurrent bad-password attempts
		// collapse into one increment, which under the exact parallel
		// attack this code is meant to stop keeps the threshold out of
		// reach. The drain is computed from last_failed_login_at, which
		// the same statement moves to now; any fraction of a step left
		// over is dropped, so the bucket drains no faster than its rate.
		// locked_until records when a full bucket next admits a check
		// (admin views read it); it only ever moves forward.
		nowStr := now.UTC().Format(time.RFC3339)
		var newLevel int
		if scanErr := db.QueryRowContext(ctx, `
			UPDATE users
			   SET failed_login_count = d.level + 1,
			       last_failed_login_at = ?,
			       locked_until = CASE
			           WHEN d.level + 1 >= ? THEN max(COALESCE(users.locked_until, ''), ?)
			           ELSE users.locked_until
			       END
			  FROM (SELECT id,
			               CASE WHEN last_failed_login_at IS NULL THEN 0
			                    ELSE COALESCE(MAX(0, failed_login_count - CAST(
			                         MAX(0.0, (julianday(?) - julianday(last_failed_login_at)) * 86400.0) / ? AS INTEGER)),
			                         failed_login_count)
			               END AS level
			          FROM users WHERE id = ?) AS d
			 WHERE users.id = d.id
			RETURNING users.failed_login_count`,
			nowStr, threshold, now.Add(step).UTC().Format(time.RFC3339),
			nowStr, step.Seconds(), userID,
		).Scan(&newLevel); scanErr != nil {
			return "", "", fmt.Errorf("lockout: bump: %w", scanErr)
		}
		sourceLocked := sources.recordFailure(userID, source, cred, now, threshold, baseDur)
		if sourceLocked || (device == "" && newLevel >= threshold) {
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

// accountDrainStep is how often the account bucket drains by one:
// base/threshold, so a full bucket admits threshold checks per base.
// Whole seconds, because the timestamps it is measured against are.
func accountDrainStep(threshold int, base time.Duration) time.Duration {
	if threshold < 1 {
		threshold = 1
	}
	step := (base / time.Duration(threshold)).Truncate(time.Second)
	if step < time.Second {
		step = time.Second
	}
	return step
}

// drainedLevel is the bucket level count would have drained to by now,
// the same arithmetic the bump statement runs in SQL. A row with no
// last-failure time (cleared by recovery, or never failed) is empty.
func drainedLevel(count int, lastFailedAt sql.NullString, now time.Time, step time.Duration) int {
	if !lastFailedAt.Valid || lastFailedAt.String == "" {
		return 0
	}
	last, err := time.Parse(time.RFC3339, lastFailedAt.String)
	if err != nil {
		return count
	}
	elapsed := now.Sub(last)
	if elapsed <= 0 {
		return count
	}
	level := count - int(elapsed/step)
	if level < 0 {
		return 0
	}
	return level
}

// credentialTag is a short fingerprint of the stored password hash. It
// never leaves the process; it only tells whether the password changed
// since a per-source lock was earned.
func credentialTag(hashedPassword string) string {
	sum := sha256.Sum256([]byte(hashedPassword))
	return hex.EncodeToString(sum[:8])
}

// lookupUserByEmail scans the row for email into dest. Addresses are
// stored lowercased, but accounts created before that was enforced may
// still carry the case they were typed with, so an exact match falls
// back to a case-insensitive one. The fallback only answers when it is
// unambiguous: two legacy rows differing only in case resolve to
// neither, never to whichever sorts first.
//
// The fallback cannot use the binary index on users.email and scans the
// table. It only runs when the exact match missed, and users is small;
// an index on email COLLATE NOCASE would make it an index lookup if that
// ever matters.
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

// Per (account, source) lockout state, where a source is a client address
// or a login device. Kept in memory: it decides who is refused, while the
// account-wide bound lives in the persistent users.failed_login_count, so
// losing this map on restart weakens nothing. An entry records the
// password it was earned against (credentialTag) and lapses when the
// password changes, which is how a reset made by another process — the
// host-side `crewship admin reset-password` — also lifts these locks.
// Keyed by database handle so independent databases (tests) never share
// state.
const (
	sourceLockoutMaxDuration = 24 * time.Hour
	sourceLockoutForgetAfter = 24 * time.Hour
	sourceLockoutMaxEntries  = 100_000
	sourceLockoutPruneEvery  = time.Minute
)

type sourceLockoutEntry struct {
	cred        string
	fails       int
	locks       int
	lockedUntil time.Time
	lastFail    time.Time
}

type sourceLockouts struct {
	mu        sync.Mutex
	entries   map[string]*sourceLockoutEntry
	lastPrune time.Time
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
// an admin unlock and a web password reset, both of which end the
// lockout in this process.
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

// locked reports whether source is locked out of userID now. An entry
// earned against another password is dropped.
func (s *sourceLockouts) locked(userID, source, cred string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sourceLockoutKey(userID, source)
	e := s.entries[key]
	if e == nil {
		return false
	}
	if e.cred != cred {
		delete(s.entries, key)
		return false
	}
	return now.Before(e.lockedUntil)
}

func (s *sourceLockouts) forget(userID, source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, sourceLockoutKey(userID, source))
}

// recordFailure counts one failed password check from source against
// userID and reports whether it locked the source. Each lock doubles the
// previous one, up to sourceLockoutMaxDuration; a source idle for
// sourceLockoutForgetAfter, or one whose count was earned against an
// older password, starts over.
func (s *sourceLockouts) recordFailure(userID, source, cred string, now time.Time, threshold int, base time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sourceLockoutKey(userID, source)
	e := s.entries[key]
	if e != nil && (e.cred != cred || (!now.Before(e.lockedUntil) && now.Sub(e.lastFail) > sourceLockoutForgetAfter)) {
		e = nil
	}
	if e == nil {
		if len(s.entries) >= sourceLockoutMaxEntries {
			// Sweep at most once a minute: when the map is full of live
			// entries, sweeping on every insert would make each one O(n).
			if now.Sub(s.lastPrune) >= sourceLockoutPruneEvery {
				s.lastPrune = now
				s.pruneIdle(now)
			}
			if len(s.entries) >= sourceLockoutMaxEntries {
				// Full of live entries: stop tracking new sources rather
				// than grow without bound. The account-wide bucket still
				// bounds guessing.
				return false
			}
		}
		e = &sourceLockoutEntry{cred: cred}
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

// pruneIdle drops entries that are neither locked nor recent. Caller
// holds s.mu.
func (s *sourceLockouts) pruneIdle(now time.Time) {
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
