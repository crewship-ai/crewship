package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/mailer"
)

// --- Sign-in lockout: per address, per device, and a draining bucket ---

func ipSource(ip string) signinOrigin { return signinOrigin{IP: ip} }

func deviceSource(ip, device string) signinOrigin {
	return signinOrigin{IP: ip, Device: func(string, string) string { return device }}
}

// fillAccountBucket fails threshold times from distinct addresses at now,
// so only the account-wide bucket is full.
func fillAccountBucket(t *testing.T, db *sql.DB, email string, now time.Time) {
	t.Helper()
	threshold, _ := lockoutSettings()
	for i := 0; i < threshold; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, email, "wrong", now,
			ipSource("203.0.113."+strconv.Itoa(i%250)))
	}
}

func TestLockout_AttackerSourceCannotLockOutVictimElsewhere(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "owner@example.com", "correct horse battery")
	threshold, base := lockoutSettings()
	now := time.Now()

	for i := 0; i < threshold+5; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db,
			"owner@example.com", "wrong", now, ipSource("198.51.100.7"))
	}

	later := now.Add(base / 2)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
		"owner@example.com", "correct horse battery", later, ipSource("192.0.2.10")); err != nil {
		t.Fatalf("owner signing in from another address was refused after one address failed: %v", err)
	}
	// The address that did the guessing stays locked, even with the
	// right password.
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
		"owner@example.com", "correct horse battery", later, ipSource("198.51.100.7")); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("guessing address after its lock: err=%v, want ErrAccountLocked", err)
	}
}

// An attacker who keeps the account bucket full (one guess each time it
// drains) cannot keep the owner out of a browser that signed in before.
func TestLockout_DeviceCookieBypassesAFullBucket(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "dev@example.com", "right")
	threshold, base := lockoutSettings()
	step := accountDrainStep(threshold, base)
	now := time.Now()
	fillAccountBucket(t, db, "dev@example.com", now)

	for i := 1; i <= 20; i++ {
		at := now.Add(time.Duration(i) * step)
		// The attacker takes the check that just drained...
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, "dev@example.com", "wrong", at,
			ipSource("198.51.100."+strconv.Itoa(i)))
		// ...so an owner without a device cookie is refused right after...
		if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "dev@example.com", "right", at,
			ipSource("192.0.2.10")); !errors.Is(err, ErrAccountLocked) {
			t.Fatalf("round %d: unknown browser with a full bucket: err=%v, want ErrAccountLocked", i, err)
		}
	}
	// ...but the owner's known browser signs in.
	at := now.Add(20 * step)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "dev@example.com", "right", at,
		deviceSource("192.0.2.10", "owner-laptop")); err != nil {
		t.Fatalf("owner with a device cookie refused while the attacker holds the bucket: %v", err)
	}
}

func TestLockout_DeviceHasItsOwnFailureLimit(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "devlimit@example.com", "right")
	threshold, _ := lockoutSettings()
	now := time.Now()
	for i := 0; i < threshold; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, "devlimit@example.com", "wrong", now,
			deviceSource("192.0.2.30", "stolen-laptop"))
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "devlimit@example.com", "right", now,
		deviceSource("192.0.2.30", "stolen-laptop")); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("device past its failure limit: err=%v, want ErrAccountLocked", err)
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "devlimit@example.com", "right", now,
		deviceSource("192.0.2.31", "other-device")); err != nil {
		t.Fatalf("another device of the owner refused: %v", err)
	}
}

// Without a device cookie the owner waits at most one drain step once the
// guessing stops, and the bucket is empty again after LockoutDuration.
func TestLockout_BucketDrainsForUnknownBrowsers(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "drain@example.com", "right")
	threshold, base := lockoutSettings()
	step := accountDrainStep(threshold, base)
	now := time.Now()
	fillAccountBucket(t, db, "drain@example.com", now)

	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "drain@example.com", "right", now,
		ipSource("192.0.2.10")); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("full bucket admitted a check: %v", err)
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "drain@example.com", "right", now.Add(step),
		ipSource("192.0.2.10")); err != nil {
		t.Fatalf("owner refused one drain step after the guessing stopped: %v", err)
	}

	// Refill, then check the bucket is empty after a full drain.
	fillAccountBucket(t, db, "drain@example.com", now.Add(2*step))
	var count int
	var last sql.NullString
	if err := db.QueryRow(`SELECT failed_login_count, last_failed_login_at FROM users WHERE email = ?`, "drain@example.com").Scan(&count, &last); err != nil {
		t.Fatal(err)
	}
	if count != threshold {
		t.Fatalf("bucket level after %d failures = %d", threshold, count)
	}
	if got := drainedLevel(count, last, now.Add(2*step+base), step); got != 0 {
		t.Fatalf("bucket level after a full drain = %d, want 0", got)
	}
}

// The bucket admits no more guesses than the old hard lock did: threshold
// at once, then threshold per LockoutDuration.
func TestLockout_BucketBoundsADistributedGuesser(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "botnet@example.com", "right")
	threshold, base := lockoutSettings()

	orig := bcryptCompareHashAndPassword
	t.Cleanup(func() { bcryptCompareHashAndPassword = orig })
	realChecks := 0
	bcryptCompareHashAndPassword = func(h, p string) error {
		if h != dummyBcryptHash() {
			realChecks++
		}
		return orig(h, p)
	}

	start := time.Now()
	window := 2 * base
	for at, i := start, 0; at.Before(start.Add(window)); at, i = at.Add(time.Second), i+1 {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, "botnet@example.com", "wrong", at,
			ipSource("2001:db8:"+strconv.FormatInt(int64(i), 16)+"::1"))
	}
	limit := threshold + int(window/base)*threshold + 1
	if realChecks > limit {
		t.Fatalf("one guess per second from fresh addresses for %v got %d password checks, want at most %d", window, realChecks, limit)
	}
	if realChecks <= threshold {
		t.Fatalf("bucket never drained: %d checks", realChecks)
	}
}

// A refusal never checked the password, so it is not a failed guess and
// must not lock the address that sent it.
func TestLockout_RefusalsDoNotCountAgainstTheAddress(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "retry@example.com", "right")
	threshold, base := lockoutSettings()
	step := accountDrainStep(threshold, base)
	now := time.Now()
	fillAccountBucket(t, db, "retry@example.com", now)

	for i := 0; i < 3*threshold; i++ {
		if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "retry@example.com", "right", now,
			ipSource("192.0.2.40")); !errors.Is(err, ErrAccountLocked) {
			t.Fatalf("retry %d inside a full bucket: %v", i, err)
		}
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "retry@example.com", "right", now.Add(step),
		ipSource("192.0.2.40")); err != nil {
		t.Fatalf("owner's address locked by its own refused retries: %v", err)
	}
}

// `crewship admin reset-password` runs in another process and cannot
// reach this one's memory. Its new password hash is what lifts the
// per-address locks.
func TestLockout_PasswordResetInAnotherProcessLiftsAddressLocks(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "cli@example.com", "old-pass")
	threshold, _ := lockoutSettings()
	now := time.Now()
	for i := 0; i < threshold; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, "cli@example.com", "wrong", now, ipSource("192.0.2.50"))
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "cli@example.com", "old-pass", now,
		ipSource("192.0.2.50")); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("setup: address not locked: %v", err)
	}
	// What cmd_admin's reset writes.
	setPasswordForTest(t, db, "cli@example.com", "new-pass")
	if _, err := db.Exec(`UPDATE users SET failed_login_count = 0, locked_until = NULL, last_failed_login_at = NULL WHERE email = 'cli@example.com'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "cli@example.com", "new-pass", now,
		ipSource("192.0.2.50")); err != nil {
		t.Fatalf("address still locked after a host-side password reset: %v", err)
	}
}

// parallelWrongGuesses fires n wrong passwords at email at once, each
// from origin(i), with a slow bcrypt so they all overlap, and returns how
// many real (non-dummy) compares ran.
func parallelWrongGuesses(t *testing.T, db *sql.DB, email string, n int, origin func(i int) signinOrigin) int {
	t.Helper()
	orig := bcryptCompareHashAndPassword
	t.Cleanup(func() { bcryptCompareHashAndPassword = orig })
	var checks atomic.Int64
	bcryptCompareHashAndPassword = func(h, p string) error {
		if h != dummyBcryptHash() {
			checks.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
		return orig(h, p)
	}
	now := time.Now()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, _, err := checkAndLockoutOnFailFrom(context.Background(), db, email, "wrong", now, origin(i))
			if err != nil && !errors.Is(err, ErrAccountLocked) && !errors.Is(err, ErrInvalidCredentials) &&
				!strings.Contains(err.Error(), "database is locked") {
				t.Errorf("attempt %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	return int(checks.Load())
}

func bucketLevel(t *testing.T, db *sql.DB, email string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT failed_login_count FROM users WHERE email = ?`, email).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A burst of parallel guesses must not all get a real check because none
// of them has been counted yet: the bucket slot is taken before bcrypt.
func TestLockout_ParallelGuessesCannotOvershootTheBucket(t *testing.T) {
	db := concurrentTestDB(t)
	seedLockoutUser(t, db, "burst@example.com", "right")
	threshold, _ := lockoutSettings()
	checks := parallelWrongGuesses(t, db, "burst@example.com", 3*threshold, func(i int) signinOrigin {
		return ipSource("2001:db8:" + strconv.FormatInt(int64(i+1), 16) + "::1")
	})
	if checks > threshold {
		t.Fatalf("%d parallel guesses from fresh addresses got %d password checks, want at most %d", 3*threshold, checks, threshold)
	}
	if lvl := bucketLevel(t, db, "burst@example.com"); lvl > threshold {
		t.Fatalf("bucket level %d after a burst, want at most %d", lvl, threshold)
	}
}

// The same for one address, and for one device, whose failures skip the
// bucket: their own count is reserved before bcrypt too, and a device
// cannot push the account level past a full bucket.
func TestLockout_ParallelGuessesCannotOvershootTheSourceLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin signinOrigin
	}{
		{"address", ipSource("198.51.100.30")},
		{"device", deviceSource("198.51.100.31", "stolen-laptop")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := concurrentTestDB(t)
			seedLockoutUser(t, db, "one@example.com", "right")
			threshold, _ := lockoutSettings()
			checks := parallelWrongGuesses(t, db, "one@example.com", 3*threshold, func(int) signinOrigin { return tc.origin })
			if checks > threshold {
				t.Fatalf("%d parallel guesses from one %s got %d password checks, want at most %d", 3*threshold, tc.name, checks, threshold)
			}
			if lvl := bucketLevel(t, db, "one@example.com"); lvl > threshold {
				t.Fatalf("bucket level %d, want at most %d", lvl, threshold)
			}
		})
	}
}

// A check that reaches no verdict (a corrupt stored hash) gives its slots
// back instead of counting as a guess.
func TestLockout_CompareErrorGivesTheSlotsBack(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "corrupt@example.com", "right")
	orig := bcryptCompareHashAndPassword
	t.Cleanup(func() { bcryptCompareHashAndPassword = orig })
	bcryptCompareHashAndPassword = func(h, p string) error {
		if h != dummyBcryptHash() {
			return bcrypt.ErrHashTooShort
		}
		return orig(h, p)
	}
	threshold, _ := lockoutSettings()
	now := time.Now()
	for i := 0; i < 2*threshold; i++ {
		if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "corrupt@example.com", "x", now, ipSource("192.0.2.80")); errors.Is(err, ErrAccountLocked) {
			t.Fatalf("attempt %d locked out by checks that never compared", i)
		}
	}
	if lvl := bucketLevel(t, db, "corrupt@example.com"); lvl != 0 {
		t.Fatalf("bucket level %d after compare errors only, want 0", lvl)
	}
}

func TestLockout_RefusalsSpendOneDummyCompare(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, db *sql.DB, now time.Time)
	}{
		{"account bucket full", func(t *testing.T, db *sql.DB, now time.Time) {
			fillAccountBucket(t, db, "x@example.com", now)
		}},
		{"account locked_until", func(t *testing.T, db *sql.DB, now time.Time) {
			threshold, _ := lockoutSettings()
			if _, err := db.Exec(`UPDATE users SET failed_login_count = ?, locked_until = ? WHERE email = 'x@example.com'`,
				threshold, now.Add(time.Hour).UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
		}},
		{"source locked", func(t *testing.T, db *sql.DB, now time.Time) {
			threshold, _ := lockoutSettings()
			for i := 0; i < threshold; i++ {
				_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db, "x@example.com", "wrong", now, ipSource("192.0.2.77"))
			}
			if _, err := db.Exec(`UPDATE users SET failed_login_count = 0, locked_until = NULL WHERE email = 'x@example.com'`); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			seedLockoutUser(t, db, "x@example.com", "right")
			now := time.Now()
			tc.setup(t, db, now)

			orig := bcryptCompareHashAndPassword
			t.Cleanup(func() { bcryptCompareHashAndPassword = orig })
			var calls int
			var gotHash string
			bcryptCompareHashAndPassword = func(h, p string) error {
				calls++
				gotHash = h
				return orig(h, p)
			}
			_, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "x@example.com", "guess", now, ipSource("192.0.2.77"))
			if !errors.Is(err, ErrAccountLocked) {
				t.Fatalf("err=%v, want ErrAccountLocked", err)
			}
			if calls != 1 || gotHash != dummyBcryptHash() {
				t.Fatalf("refusal ran %d compares (dummy=%v), want exactly one dummy compare like an unknown email",
					calls, gotHash == dummyBcryptHash())
			}
		})
	}
}

func TestCredentialTag_ChangesWithEveryNewPassword(t *testing.T) {
	a, _ := bcrypt.GenerateFromPassword([]byte("same"), bcrypt.MinCost)
	b, _ := bcrypt.GenerateFromPassword([]byte("same"), bcrypt.MinCost)
	if credentialTag(string(a)) == credentialTag(string(b)) {
		t.Fatal("setting the same password again kept the tag")
	}
	if got := credentialTag(string(a)); len(got) != 22 || strings.Contains(string(a)[29:], got) {
		t.Fatalf("tag %q is not the 22-character salt", got)
	}
}

func TestCredentialTag_RequiresRecognizedBcryptRecord(t *testing.T) {
	raw, err := bcrypt.GenerateFromPassword([]byte("fixture"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	record := string(raw)
	for _, invalid := range []string{"", "unsupported", record[:29], record + "x", record[:4] + "00" + record[6:], record[:8] + "?" + record[9:]} {
		if credentialTag(invalid) != "" {
			t.Fatal("unrecognized password record yielded a credential version")
		}
	}
	for _, prefix := range []string{"$2$", "$2a$", "$2b$", "$2y$"} {
		if credentialTag(prefix+record[4:]) != record[7:29] {
			t.Errorf("unexpected salt for prefix %s", prefix)
		}
	}
}

func TestLockoutSourceKey_GroupsIPv6By64(t *testing.T) {
	if a, b := lockoutSourceKey("2001:db8:1:2::1"), lockoutSourceKey("2001:db8:1:2:ffff::9"); a != b {
		t.Errorf("same /64 gave different keys %q %q", a, b)
	}
	if a, b := lockoutSourceKey("2001:db8:1:2::1"), lockoutSourceKey("2001:db8:1:3::1"); a == b {
		t.Errorf("different /64s share key %q", a)
	}
	if got := lockoutSourceKey("192.0.2.1"); got != "192.0.2.1" {
		t.Errorf("IPv4 key = %q", got)
	}
}

func TestLockout_AdminUnlockAndResetClearSourceLocks(t *testing.T) {
	db := setupTestDB(t)
	threshold, base := lockoutSettings()
	now := time.Now()
	for i := 0; i < threshold; i++ {
		sourceLockoutsFor(db).recordFailure("u1", "192.0.2.5", "c", now, threshold, base)
	}
	if !sourceLockoutsFor(db).locked("u1", "192.0.2.5", "c", now) {
		t.Fatal("setup: source not locked")
	}
	clearSourceLockouts(db, "u1")
	if sourceLockoutsFor(db).locked("u1", "192.0.2.5", "c", now) {
		t.Fatal("clearSourceLockouts left the source locked")
	}
}

// End to end: a successful sign-in hands out the device cookie, and that
// cookie gets the owner in while the account bucket is full.
func TestCallbackCredentials_DeviceCookieSurvivesAFullBucket(t *testing.T) {
	h, _, _ := covNANewHandler(t)
	covNASeedUserWithPassword(t, h, "u_dc", "dc@example.com", "rightpassword")

	signIn := func(remote string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		body := url.Values{"email": {"dc@example.com"}, "password": {"rightpassword"}, "csrfToken": {"csrf-x"}, "json": {"true"}}.Encode()
		req := httptest.NewRequest("POST", "/api/auth/callback/credentials", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remote
		req.AddCookie(&http.Cookie{Name: "authjs.csrf-token", Value: "csrf-x"})
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		h.CallbackCredentials(rr, req)
		return rr
	}

	first := signIn("192.0.2.60:1000")
	var device *http.Cookie
	for _, c := range first.Result().Cookies() {
		if c.Name == loginDeviceCookie {
			device = c
		}
	}
	if device == nil || !device.HttpOnly {
		t.Fatalf("sign-in did not set an HttpOnly device cookie: %v", first.Result().Cookies())
	}

	fillAccountBucket(t, h.db, "dc@example.com", time.Now())

	if rr := signIn("192.0.2.61:1000"); strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("unknown browser signed in through a full bucket: %s", rr.Body)
	}
	if rr := signIn("192.0.2.61:1000", device); !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("known browser refused with a full bucket: %d %s", rr.Code, rr.Body)
	}
}

func deviceCookieFrom(rr *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rr.Result().Cookies() {
		if c.Name == loginDeviceCookie || c.Name == loginDeviceCookieSecure {
			return c
		}
	}
	return nil
}

// A device cookie is bound to the password it was issued under: after a
// password change or reset made anywhere, it no longer skips the bucket.
func TestLockout_DeviceCookieRetiredByPasswordChange(t *testing.T) {
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatal(err)
	}
	db := setupTestDB(t)
	userID := seedLockoutUser(t, db, "rot@example.com", "old-pass")
	var hash string
	if err := db.QueryRow(`SELECT hashed_password FROM users WHERE id = ?`, userID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	value, err := v.IssueLoginDevice(userID, credentialTag(hash), now)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/auth/callback/credentials", nil)
	req.RemoteAddr = "192.0.2.90:1000"
	req.AddCookie(&http.Cookie{Name: loginDeviceCookie, Value: value})

	fillAccountBucket(t, db, "rot@example.com", now)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "rot@example.com", "old-pass", now, signinOriginFor(req, v, now)); err != nil {
		t.Fatalf("setup: device cookie did not skip a full bucket: %v", err)
	}

	setPasswordForTest(t, db, "rot@example.com", "new-pass")
	fillAccountBucket(t, db, "rot@example.com", now)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "rot@example.com", "new-pass", now, signinOriginFor(req, v, now)); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("device cookie from before the password change still skips the bucket: %v", err)
	}
}

// The browser that changes the password gets a cookie for the new one.
func TestChangePassword_IssuesAFreshDeviceCookie(t *testing.T) {
	h, store, userID := newProfileRig(t)
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatal(err)
	}
	h.validator = v
	current, err := store.Create(t.Context(), userID, "ua", "1.1.1.1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	h.ChangePassword(rr, selfReq(t, "POST", "/api/v1/users/me/password",
		map[string]string{"current_password": "oldpassword1", "new_password": "brandnew123"}, userID, current.ID))
	if rr.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", rr.Code, rr.Body)
	}
	c := deviceCookieFrom(rr)
	if c == nil {
		t.Fatal("password change set no device cookie")
	}
	var hash string
	if err := h.db.QueryRow(`SELECT hashed_password FROM users WHERE id = ?`, userID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if v.LoginDeviceID(c.Value, userID, credentialTag(hash), time.Now()) == "" {
		t.Fatal("device cookie from a password change is not valid for the new password")
	}
}

// So does the browser that completes a reset.
func TestReset_IssuesAFreshDeviceCookie(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('u_dee', 'dee@corp.test', 'Dee')`); err != nil {
		t.Fatal(err)
	}
	insertRecoveryToken(t, db, "dee@corp.test", "dee-reset", "password_reset")
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatal(err)
	}
	h.validator = v
	rr := postReset(h, "dee-reset", "dees-new-pass")
	if rr.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", rr.Code, rr.Body)
	}
	c := deviceCookieFrom(rr)
	if c == nil {
		t.Fatal("reset set no device cookie")
	}
	var hash string
	if err := db.QueryRow(`SELECT hashed_password FROM users WHERE id = 'u_dee'`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if v.LoginDeviceID(c.Value, "u_dee", credentialTag(hash), time.Now()) == "" {
		t.Fatal("device cookie from a reset is not valid for the new password")
	}
}

// --- Setup and reset links ---

func insertRecoveryToken(t *testing.T, db *sql.DB, email, raw, purpose string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO verification_tokens (identifier, token, expires, purpose) VALUES (?, ?, ?, ?)`,
		email, hashResetToken(raw), time.Now().Add(time.Hour).UTC().Format(time.RFC3339), purpose); err != nil {
		t.Fatalf("insert %s token: %v", purpose, err)
	}
}

func postReset(h *RecoveryHandler, token, password string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.Reset(rr, httptest.NewRequest("POST", "/api/v1/auth/reset",
		strings.NewReader(`{"token":"`+token+`","new_password":"`+password+`"}`)))
	return rr
}

func TestReset_SetupLinkDiesWhenTheAccountIsClaimedThroughAReset(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('u_bob', 'bob@corp.test', 'Bob')`); err != nil {
		t.Fatal(err)
	}
	insertRecoveryToken(t, db, "bob@corp.test", "leaked-setup-link", "account_setup")
	insertRecoveryToken(t, db, "bob@corp.test", "bobs-reset-link", "password_reset")
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))

	if rr := postReset(h, "bobs-reset-link", "bobs-own-pass"); rr.Code != http.StatusOK {
		t.Fatalf("claim through reset: %d %s", rr.Code, rr.Body)
	}
	if rr := postReset(h, "leaked-setup-link", "attacker-pass"); rr.Code == http.StatusOK {
		t.Fatal("an older setup link reset a claimed account")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM verification_tokens WHERE identifier = 'bob@corp.test'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d recovery tokens survive a successful reset, want 0", n)
	}
}

func TestReset_ClaimThroughSetupLinkKillsPendingResetLink(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('u_cid', 'cid@corp.test', 'Cid')`); err != nil {
		t.Fatal(err)
	}
	insertRecoveryToken(t, db, "cid@corp.test", "setup-link", "account_setup")
	insertRecoveryToken(t, db, "cid@corp.test", "pending-reset", "password_reset")
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))

	if rr := postReset(h, "setup-link", "cids-own-pass"); rr.Code != http.StatusOK {
		t.Fatalf("claim through setup link: %d %s", rr.Code, rr.Body)
	}
	if rr := postReset(h, "pending-reset", "someone-else"); rr.Code == http.StatusOK {
		t.Fatal("a reset link issued before the claim still works after it")
	}
}

func TestReset_SetupLinkRefusedForAnAccountClaimedElsewhere(t *testing.T) {
	db := setupTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES ('u_dee', 'dee@corp.test', 'Dee')`); err != nil {
		t.Fatal(err)
	}
	insertRecoveryToken(t, db, "dee@corp.test", "setup-link", "account_setup")
	// Claimed outside the recovery flow (here: a password set directly,
	// as host-side tooling of an older build would leave it).
	setPasswordForTest(t, db, "dee@corp.test", "dees-own-pass")
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))

	if rr := postReset(h, "setup-link", "attacker-pass"); rr.Code != http.StatusBadRequest {
		t.Fatalf("setup link on a claimed account: %d %s, want 400", rr.Code, rr.Body)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM verification_tokens WHERE token = ?`, hashResetToken("setup-link")).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("refused setup link was not deleted")
	}
	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "dee@corp.test", "dees-own-pass", time.Now()); err != nil {
		t.Fatalf("owner's password changed by the refused link: %v", err)
	}
}

// invalidateRecoveryTokensTx runs in Reset, ChangePassword and host-side
// recovery. It must take every reset and setup link of the account and
// nothing else. A token belongs to the account whose stored address is
// exactly its identifier (the rule redemption uses), so one filed under
// a different casing is not this account's and stays.
func TestInvalidateRecoveryTokensTx_TakesResetAndSetupLinksOnly(t *testing.T) {
	db := setupTestDB(t)
	userID := seedLockoutUser(t, db, "eve@corp.test", "old-password")
	seedLockoutUser(t, db, "other@corp.test", "other-password")
	insertRecoveryToken(t, db, "eve@corp.test", "pending-reset", "password_reset")
	insertRecoveryToken(t, db, "Eve@Corp.test", "pending-setup", "account_setup")
	insertRecoveryToken(t, db, "eve@corp.test", "verify", "email_verify")
	insertRecoveryToken(t, db, "other@corp.test", "others-reset", "password_reset")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := invalidateRecoveryTokensTx(context.Background(), tx, userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT identifier, purpose FROM verification_tokens ORDER BY identifier`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var id, purpose string
		if err := rows.Scan(&id, &purpose); err != nil {
			t.Fatal(err)
		}
		left = append(left, id+"/"+purpose)
	}
	if strings.Join(left, ",") != "Eve@Corp.test/account_setup,eve@corp.test/email_verify,other@corp.test/password_reset" {
		t.Fatalf("tokens left: %v", left)
	}
}

// --- /forgot answers before the mail goes out ---

type blockingMailer struct{ release chan struct{} }

func (b *blockingMailer) Configured() bool { return true }
func (b *blockingMailer) Send(ctx context.Context, _ mailer.Message) error {
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}

func TestForgot_ExistingAccountDoesNotWaitForMailer(t *testing.T) {
	db := setupTestDB(t)
	seedTestUserWithPassword(t, db, "dana@example.com", "originalpw")
	m := &blockingMailer{release: make(chan struct{})}
	h := newRecoveryHandler(t, db, m, sessions.NewDBStore(db))
	t.Cleanup(h.WaitForPendingMail)
	t.Cleanup(func() { close(m.release) })

	done := make(chan int, 1)
	go func() {
		rr := httptest.NewRecorder()
		h.Forgot(rr, httptest.NewRequest("POST", "/api/v1/auth/forgot",
			strings.NewReader(`{"email":"dana@example.com"}`)))
		done <- rr.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("code=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("/forgot waited for the mail transport before answering")
	}
}

func TestForgot_LimitsMailsPerAccount(t *testing.T) {
	db := setupTestDB(t)
	seedTestUserWithPassword(t, db, "flood@example.com", "originalpw")
	mail := &stubMailer{configured: true}
	h := newRecoveryHandler(t, db, mail, sessions.NewDBStore(db))
	for i := 0; i < 10; i++ {
		rr := httptest.NewRecorder()
		h.Forgot(rr, httptest.NewRequest("POST", "/api/v1/auth/forgot",
			strings.NewReader(`{"email":"flood@example.com"}`)))
		h.WaitForPendingMail()
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, rr.Code)
		}
	}
	if len(mail.sent) != 1 {
		t.Fatalf("ten /forgot requests in a row sent %d mails, want 1", len(mail.sent))
	}
	// The limit is per minute and per hour, not forever.
	now := time.Now()
	if !h.allowResetMail("someone", now) || h.allowResetMail("someone", now.Add(30*time.Second)) {
		t.Fatal("gap between mails not enforced")
	}
	for i := 1; i < forgotMailsPerHour; i++ {
		if !h.allowResetMail("someone", now.Add(time.Duration(i)*2*time.Minute)) {
			t.Fatalf("mail %d within the hourly allowance refused", i+1)
		}
	}
	if h.allowResetMail("someone", now.Add(20*time.Minute)) {
		t.Fatal("hourly allowance not enforced")
	}
	if !h.allowResetMail("someone", now.Add(2*time.Hour)) {
		t.Fatal("allowance did not come back after an hour")
	}
}

func TestForgot_BackgroundPanicIsContained(t *testing.T) {
	db := setupTestDB(t)
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))
	h.runInBackground(context.Background(), func(context.Context) { panic("boom") })
	if !waitWithin(5*time.Second, h.WaitForPendingMail) {
		t.Fatal("background work did not finish after a panic")
	}
}

// Once shutdown has started waiting on the mail group, new work runs on
// the request instead of being added to the group.
func TestForgot_WorkRunsInlineOnceShutdownStarted(t *testing.T) {
	db := setupTestDB(t)
	h := newRecoveryHandler(t, db, &stubMailer{configured: true}, sessions.NewDBStore(db))
	h.StopBackground()
	ran := false
	h.runInBackground(context.Background(), func(context.Context) { ran = true })
	if !ran {
		t.Fatal("work after StopBackground did not run before runInBackground returned")
	}
	h.runInBackground(context.Background(), func(context.Context) { panic("boom") })
}

// --- Sign-in and /forgot lookup of legacy mixed-case accounts ---

func TestForgotAndLogin_LegacyMixedCaseAccount(t *testing.T) {
	db := setupTestDB(t)
	// Stored as typed by a build that did not normalise.
	seedLockoutUser(t, db, "Legacy@Example.com", "legacy-pass")

	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "legacy@example.com", "legacy-pass", time.Now()); err != nil {
		t.Fatalf("login with a different case: %v", err)
	}

	mail := &stubMailer{configured: true}
	h := newRecoveryHandler(t, db, mail, sessions.NewDBStore(db))
	rr := httptest.NewRecorder()
	h.Forgot(rr, httptest.NewRequest("POST", "/api/v1/auth/forgot",
		strings.NewReader(`{"email":"Legacy@Example.com"}`)))
	h.WaitForPendingMail()
	if len(mail.sent) != 1 {
		t.Fatalf("forgot sent %d mails, want 1", len(mail.sent))
	}
	if mail.sent[0].To != "Legacy@Example.com" {
		t.Errorf("mail to %q, want the stored address", mail.sent[0].To)
	}
	link := mail.sent[0].HTML
	i := strings.Index(link, "?token=")
	if i < 0 {
		t.Fatal("no token in mail")
	}
	rest := link[i+len("?token="):]
	raw := rest[:strings.IndexAny(rest, `"<`)]
	if rr := postReset(h, raw, "brand-new-pass"); rr.Code != http.StatusOK {
		t.Fatalf("reset for the legacy account: %d %s", rr.Code, rr.Body)
	}
}

func TestForgot_PreservesExactLegacyAddress(t *testing.T) {
	db := setupTestDB(t)
	mustExec(t, db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	seedLockoutUser(t, db, "Twin@Example.com", "first")
	seedLockoutUser(t, db, "twin@example.com", "second")
	mail := &stubMailer{configured: true}
	h := newRecoveryHandler(t, db, mail, sessions.NewDBStore(db))
	for i, body := range []string{
		`{"email":"TWIN@EXAMPLE.COM"}`,
		`{"email":" Twin@Example.com "}`,
	} {
		rr := httptest.NewRecorder()
		h.Forgot(rr, httptest.NewRequest(http.MethodPost, "/api/v1/auth/forgot", strings.NewReader(body)))
		h.WaitForPendingMail()
		if rr.Code != http.StatusOK {
			t.Fatalf("forgot returned %d, want the generic 200", rr.Code)
		}
		if len(mail.sent) != i {
			t.Fatalf("after request %d got %d emails, want %d", i+1, len(mail.sent), i)
		}
	}
	if mail.sent[0].To != "Twin@Example.com" {
		t.Fatal("only the exact stored address should receive a reset email")
	}
}

func TestLogin_AmbiguousLegacyCaseMatchesNobody(t *testing.T) {
	db := setupTestDB(t)
	mustExec(t, db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	seedLockoutUser(t, db, "Twin@Example.com", "one")
	seedLockoutUser(t, db, "TWIN@example.com", "two")
	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "twin@example.com", "one", time.Now()); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("ambiguous case-insensitive match: err=%v, want ErrInvalidCredentials", err)
	}
}

// --- CLI pairing code ---

func TestPairStart_StoresOnlyTheDigest(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	h := NewCliPairHandler(db, newTestLogger())
	code := covCLIStartCode(t, h, userID, "test@example.com")

	var plain, hashed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM cli_pairings WHERE code = ?`, code).Scan(&plain); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM cli_pairings WHERE code = ?`, pairingCodeDigest(code)).Scan(&hashed); err != nil {
		t.Fatal(err)
	}
	if plain != 0 || hashed != 1 {
		t.Fatalf("plaintext rows=%d digest rows=%d, want 0 and 1", plain, hashed)
	}
}

func pairRedeemFrom(h *CliPairHandler, code, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/v1/auth/pair/redeem", bytes.NewBufferString(`{"code":"`+code+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	rr := httptest.NewRecorder()
	h.Redeem(rr, req)
	return rr
}

func TestPairRedeem_WrongCodesAreCappedPerClient(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	h := NewCliPairHandler(db, newTestLogger())
	code := covCLIStartCode(t, h, userID, "test@example.com")

	for i := 0; i < pairRedeemMaxFailuresPerIP; i++ {
		if rr := pairRedeemFrom(h, "ZZZZ-ZZZZ", "198.51.100.1:4000"); rr.Code != http.StatusBadRequest {
			t.Fatalf("wrong code %d: status %d", i, rr.Code)
		}
	}
	if rr := pairRedeemFrom(h, code, "198.51.100.1:4000"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("guessing client after the cap: status %d, want 429", rr.Code)
	}
	rr := pairRedeemFrom(h, code, "192.0.2.44:4000")
	if rr.Code != http.StatusOK {
		t.Fatalf("other client with the right code: status %d %s", rr.Code, rr.Body)
	}
	var resp pairRedeemResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.CliToken == "" {
		t.Fatalf("no token in %s", rr.Body)
	}
}

// Wrong codes from many clients must not stop anyone else from pairing:
// there is no instance-wide refusal, only a per-client one.
func TestPairRedeem_ManyGuessingClientsDoNotBlockOthers(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	h := NewCliPairHandler(db, newTestLogger())
	code := covCLIStartCode(t, h, userID, "test@example.com")

	for c := 0; c < pairRedeemFailuresAlarm/pairRedeemMaxFailuresPerIP+5; c++ {
		for i := 0; i < pairRedeemMaxFailuresPerIP; i++ {
			pairRedeemFrom(h, "ZZZZ-ZZZZ", "10.9."+strconv.Itoa(c/250)+"."+strconv.Itoa(c%250)+":4000")
		}
	}
	if rr := pairRedeemFrom(h, code, "192.0.2.44:4000"); rr.Code != http.StatusOK {
		t.Fatalf("legitimate client after a distributed guessing run: %d %s", rr.Code, rr.Body)
	}
}

// One IPv6 host owns its whole /64: rotating addresses inside it does not
// buy more guesses.
func TestPairRedeem_LimitGroupsIPv6By64(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	h := NewCliPairHandler(db, newTestLogger())
	code := covCLIStartCode(t, h, userID, "test@example.com")
	for i := 0; i < pairRedeemMaxFailuresPerIP; i++ {
		pairRedeemFrom(h, "ZZZZ-ZZZZ", "[2001:db8:5:6::"+strconv.FormatInt(int64(i+1), 16)+"]:4000")
	}
	if rr := pairRedeemFrom(h, code, "[2001:db8:5:6::ffff]:4000"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("new address in the same /64 after the cap: %d, want 429", rr.Code)
	}
}

// When the limiter cannot track one more client, an untracked client is
// refused rather than let through uncounted; tracked clients keep their
// own allowance, and the next window starts over.
func TestPairRedeemLimiter_RefusesUntrackedClientsWhenFull(t *testing.T) {
	l := newPairRedeemLimiter()
	now := time.Now()
	for i := 0; i < pairRedeemMaxTrackedClients; i++ {
		client := "client-" + strconv.Itoa(i)
		window, ok := l.reserve(client, now)
		if !ok {
			t.Fatalf("refused client %d before the map filled", i)
		}
		l.finish(client, window, true)
	}
	if _, ok := l.reserve("newcomer", now); ok {
		t.Fatal("untracked client allowed while the limiter is full")
	}
	window, ok := l.reserve("client-0", now)
	if !ok {
		t.Fatal("tracked client under its cap refused")
	}
	l.finish("client-0", window, false)
	if _, ok := l.reserve("newcomer", now.Add(pairRedeemWindow)); !ok {
		t.Fatal("untracked client still refused in the next window")
	}
}

func TestPairRedeemLimiter_ReservesBeforeConcurrentWork(t *testing.T) {
	l := newPairRedeemLimiter()
	now := time.Now()
	const workers = 3 * pairRedeemMaxFailuresPerIP
	start := make(chan struct{})
	results := make(chan bool, workers)
	finish := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			window, ok := l.reserve("client", now)
			results <- ok
			if ok {
				<-finish
				l.finish("client", window, true)
			}
		}()
	}
	close(start)
	admitted := 0
	for range workers {
		if <-results {
			admitted++
		}
	}
	close(finish)
	wg.Wait()
	if admitted != pairRedeemMaxFailuresPerIP || l.total != admitted || l.perClient["client"] != admitted {
		t.Fatalf("admitted %d, counted %d, charged %d", admitted, l.total, l.perClient["client"])
	}
	if _, ok := l.reserve("client", now); ok {
		t.Fatal("completed failures did not keep their reservations")
	}
}

func TestPairRedeemLimiter_ReleaseAndRollover(t *testing.T) {
	l := newPairRedeemLimiter()
	now := time.Now()
	book := func(at time.Time) time.Time {
		t.Helper()
		window, ok := l.reserve("client", at)
		if !ok {
			t.Fatal("unexpected refusal")
		}
		return window
	}
	for range 2 * pairRedeemMaxFailuresPerIP {
		l.finish("client", book(now), false)
	}
	if len(l.perClient) != 0 || l.total != 0 {
		t.Fatal("released attempts retained a slot or counted as failures")
	}
	oldSuccess, oldFailure := book(now), book(now)
	current := book(now.Add(pairRedeemWindow))
	l.finish("client", oldSuccess, false)
	l.finish("client", oldFailure, true)
	if l.total != 0 || l.perClient["client"] != 1 {
		t.Fatal("a late result changed a newer reservation")
	}
	l.finish("client", current, false)
}

func TestPairRedeem_ReleasesReservationOnDatabaseError(t *testing.T) {
	db := setupTestDB(t)
	h := NewCliPairHandler(db, newTestLogger())
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if rr := pairRedeemFrom(h, "TEST-TEST", "192.0.2.44:4000"); rr.Code != http.StatusInternalServerError {
		t.Fatalf("redeem with unavailable database returned %d", rr.Code)
	}
	if len(h.redeemFailures.perClient) != 0 || h.redeemFailures.total != 0 {
		t.Fatal("database error used a client slot")
	}
}

func TestGeneratePairingCode_UsesOnlyAlphabet(t *testing.T) {
	for i := 0; i < 200; i++ {
		c, err := generatePairingCode(8)
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != 9 || c[4] != '-' {
			t.Fatalf("code %q", c)
		}
		for _, r := range strings.ReplaceAll(c, "-", "") {
			if !strings.ContainsRune(pairingCodeAlphabet, r) {
				t.Fatalf("code %q has %q outside the alphabet", c, r)
			}
		}
	}
}
