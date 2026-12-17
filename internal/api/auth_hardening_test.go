package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/mailer"
)

// --- Sign-in lockout: per source, and a throttle instead of a hard lock ---

func TestLockout_AttackerSourceCannotLockOutVictimElsewhere(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "owner@example.com", "correct horse battery")
	threshold, base := lockoutSettings()
	now := time.Now()

	for i := 0; i < threshold+5; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db,
			"owner@example.com", "wrong", now, "198.51.100.7")
	}

	later := now.Add(base / 2)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
		"owner@example.com", "correct horse battery", later, "192.0.2.10"); err != nil {
		t.Fatalf("owner signing in from another address was refused after one address failed: %v", err)
	}
	// The address that did the guessing stays locked, even with the
	// right password.
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
		"owner@example.com", "correct horse battery", later, "198.51.100.7"); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("guessing address after its lock: err=%v, want ErrAccountLocked", err)
	}
}

func TestLockout_SourceThatKeepsHammeringLocksOnlyItself(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "slot@example.com", "right")
	threshold, _ := lockoutSettings()
	now := time.Now()

	// Rotating addresses push the account into its throttle.
	for i := 0; i < threshold; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db,
			"slot@example.com", "wrong", now, "203.0.113."+strconv.Itoa(i%250))
	}
	// One address now hammers the throttled account. Its refusals count
	// against it, so it cannot keep the evaluation slot to itself.
	for i := 0; i < threshold+1; i++ {
		_, _, _ = checkAndLockoutOnFailFrom(context.Background(), db,
			"slot@example.com", "wrong", now, "198.51.100.9")
	}
	if !sourceLockoutsFor(db).locked("u_slot@example.com", "198.51.100.9", now) {
		t.Fatal("an address refused by the throttle threshold times is not locked")
	}
	_, base := lockoutSettings()
	gap := accountThrottleInterval(threshold+1, threshold, base)
	if _, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
		"slot@example.com", "right", now.Add(gap+2*time.Second), "192.0.2.20"); err != nil {
		t.Fatalf("owner refused after the throttle interval: %v", err)
	}
}

func TestLockout_AccountThrottleEscalatesAndSurvivesExpiry(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "spray@example.com", "right")
	threshold, base := lockoutSettings()

	// Distinct addresses each time, so only the account-wide counter acts.
	// Each attempt waits out the current interval, i.e. a patient botnet.
	at := time.Now()
	for i := 0; i < 2*threshold; i++ {
		_, _, err := checkAndLockoutOnFailFrom(context.Background(), db,
			"spray@example.com", "wrong", at, "2001:db8:"+strconv.Itoa(i)+"::1")
		if errors.Is(err, ErrAccountLocked) && i < threshold-1 {
			t.Fatalf("attempt %d refused before the threshold", i)
		}
		at = at.Add(accountThrottleInterval(i+1, threshold, base) + 2*time.Second)
	}
	var count int
	var until string
	if err := db.QueryRow(`SELECT failed_login_count, locked_until FROM users WHERE email = ?`, "spray@example.com").Scan(&count, &until); err != nil {
		t.Fatal(err)
	}
	if count != 2*threshold {
		t.Fatalf("failed_login_count=%d, want %d: the counter must not reset when a throttle interval ends", count, 2*threshold)
	}
	first := accountThrottleInterval(threshold, threshold, base)
	second := accountThrottleInterval(2*threshold, threshold, base)
	if second <= first {
		t.Fatalf("interval does not escalate: first %v, second %v", first, second)
	}
	// The first stage admits no more guesses per base window than the
	// old hard lock (threshold per base).
	if first*time.Duration(threshold) < base {
		t.Fatalf("first stage admits more than %d guesses per %v (gap %v)", threshold, base, first)
	}
	if got := accountThrottleInterval(1000*threshold, threshold, base); got != accountThrottleMaxInterval {
		t.Fatalf("interval cap = %v, want %v", got, accountThrottleMaxInterval)
	}
	if until == "" {
		t.Fatal("throttled account has no locked_until")
	}
}

func TestLockout_RefusalsSpendOneDummyCompare(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, db *sql.DB, now time.Time)
	}{
		{"account throttled", func(t *testing.T, db *sql.DB, now time.Time) {
			threshold, _ := lockoutSettings()
			if _, err := db.Exec(`UPDATE users SET failed_login_count = ?, locked_until = ? WHERE email = 'x@example.com'`,
				threshold, now.Add(time.Hour).UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
		}},
		{"source locked", func(t *testing.T, db *sql.DB, now time.Time) {
			threshold, base := lockoutSettings()
			for i := 0; i < threshold; i++ {
				sourceLockoutsFor(db).recordFailure("u_x@example.com", "192.0.2.77", now, threshold, base)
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
			_, _, err := checkAndLockoutOnFailFrom(context.Background(), db, "x@example.com", "guess", now, "192.0.2.77")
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
		sourceLockoutsFor(db).recordFailure("u1", "192.0.2.5", now, threshold, base)
	}
	if !sourceLockoutsFor(db).locked("u1", "192.0.2.5", now) {
		t.Fatal("setup: source not locked")
	}
	clearSourceLockouts(db, "u1")
	if sourceLockoutsFor(db).locked("u1", "192.0.2.5", now) {
		t.Fatal("clearSourceLockouts left the source locked")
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
// recovery. It must take every reset and setup link of the account,
// whatever case its identifier was stored in, and nothing else.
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
	if strings.Join(left, ",") != "eve@corp.test/email_verify,other@corp.test/password_reset" {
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

// --- Email case ---

func TestBootstrap_MixedCaseOwnerCanUseForgot(t *testing.T) {
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ah := NewAuthHandler(db, logger, newTestJWTValidator(t), sessions.NewDBStore(db), false)
	rr := httptest.NewRecorder()
	ah.Bootstrap(rr, httptest.NewRequest("POST", "/api/v1/bootstrap",
		bytes.NewBufferString(`{"full_name":"Pat Owner","email":" Pat.Owner@Example.com ","password":"longenough"}`)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("bootstrap: %d %s", rr.Code, rr.Body)
	}
	var stored string
	if err := db.QueryRow(`SELECT email FROM users`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "pat.owner@example.com" {
		t.Fatalf("stored email %q, want it lowercased and trimmed", stored)
	}

	mail := &stubMailer{configured: true}
	h := newRecoveryHandler(t, db, mail, sessions.NewDBStore(db))
	frr := httptest.NewRecorder()
	h.Forgot(frr, httptest.NewRequest("POST", "/api/v1/auth/forgot",
		strings.NewReader(`{"email":"Pat.Owner@Example.com"}`)))
	h.WaitForPendingMail()
	if len(mail.sent) != 1 {
		t.Fatalf("forgot sent %d mails for the owner, want 1", len(mail.sent))
	}
}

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

func TestLogin_AmbiguousLegacyCaseMatchesNobody(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "Twin@Example.com", "one")
	seedLockoutUser(t, db, "TWIN@example.com", "two")
	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "twin@example.com", "one", time.Now()); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("ambiguous case-insensitive match: err=%v, want ErrInvalidCredentials", err)
	}
}

func TestSignup_DuplicateCheckIgnoresCase(t *testing.T) {
	db := setupTestDB(t)
	seedLockoutUser(t, db, "Alice@Example.com", "alices-pass")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ah := NewAuthHandler(db, logger, newTestJWTValidator(t), sessions.NewDBStore(db), true)
	rr := httptest.NewRecorder()
	ah.Signup(rr, httptest.NewRequest("POST", "/api/v1/auth/signup",
		bytes.NewBufferString(`{"full_name":"Mallory","email":"alice@example.com","password":"longenough"}`)))
	ah.WaitForPendingMail()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE email = 'alice@example.com' COLLATE NOCASE`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d accounts for one address differing only in case, want 1", n)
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

func TestPairRedeemLimiter_InstanceWideCap(t *testing.T) {
	l := newPairRedeemLimiter()
	now := time.Now()
	for i := 0; i < pairRedeemMaxFailuresTotal; i++ {
		l.fail("10.1."+strconv.Itoa(i/250)+"."+strconv.Itoa(i%250), now)
	}
	if l.allowed("192.0.2.99", now) {
		t.Fatal("a fresh client is allowed after the instance-wide failure cap")
	}
	if !l.allowed("192.0.2.99", now.Add(pairRedeemWindow)) {
		t.Fatal("cap did not lift after the window")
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
