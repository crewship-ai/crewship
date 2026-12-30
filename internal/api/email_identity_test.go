package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"

	"github.com/crewship-ai/crewship/internal/backup"
)

// Every address lookup follows one rule: the exact stored spelling first,
// otherwise the one account that matches without regard to ASCII case,
// otherwise nobody. These tests run on an install that upgraded with two
// accounts colliding by case, so the index is missing and the rule alone
// decides.

func legacyCollisionDB(t *testing.T) *sql.DB {
	t.Helper()
	db := setupTestDB(t)
	mustExec(t, db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	return db
}

// The owner named with one account's exact spelling is that account; a
// spelling neither account has names nobody.
func TestInstanceOwner_ExactSpellingWinsOverACaseVariant(t *testing.T) {
	db := legacyCollisionDB(t)
	seedInstanceUser(t, db, "boss", "boss@ex.com", "", "")
	seedInstanceUser(t, db, "twin", "Boss@Ex.com", "", "")
	for env, want := range map[string]string{
		"boss@ex.com":   "boss",
		" Boss@Ex.com ": "twin",
		"BOSS@EX.COM":   "",
	} {
		t.Setenv(backup.InstanceOwnerEmailEnv, env)
		if got, err := instanceOwnerID(t.Context(), db); err != nil || got != want {
			t.Errorf("owner for %q = %q (err %v), want %q", env, got, err, want)
		}
	}
}

// Sign-in finds an older account stored in mixed case, signs in the exact
// spelling of a colliding pair, and refuses a spelling that matches both.
func TestSignIn_FollowsTheSharedAddressRule(t *testing.T) {
	db := legacyCollisionDB(t)
	hashed, err := bcrypt.GenerateFromPassword([]byte("longenough1"), 4)
	if err != nil {
		t.Fatal(err)
	}
	hash := string(hashed)
	mustExec(t, db, `INSERT INTO users (id, email, full_name, hashed_password) VALUES
		('legacy', 'Legacy@Ex.com', 'Legacy', ?),
		('pair-a', 'pair@ex.com', 'A', ?),
		('pair-b', 'Pair@Ex.com', 'B', ?)`, hash, hash, hash)
	now := time.Now()
	for email, want := range map[string]string{
		"legacy@ex.com": "legacy",
		"pair@ex.com":   "pair-a",
		"Pair@Ex.com":   "pair-b",
	} {
		if id, _, err := checkAndLockoutOnFail(context.Background(), db, email, "longenough1", now); err != nil || id != want {
			t.Errorf("sign-in %q = %q (err %v), want %q", email, id, err, want)
		}
	}
	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "PAIR@EX.COM", "longenough1", now); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("sign-in with a spelling two accounts share = %v, want invalid credentials", err)
	}
}

// /forgot finds the account by the shared rule and binds the token to the
// stored address; redeeming a token stays an exact match on that address.
func TestForgot_BindsTheTokenToTheStoredAddress(t *testing.T) {
	db := setupTestDB(t)
	mustExec(t, db, `INSERT INTO users (id, email, full_name) VALUES ('legacy', 'Legacy@Ex.com', 'Legacy')`)
	mail := &stubMailer{configured: true}
	h := newRecoveryHandler(t, db, mail, nil)
	req := httptest.NewRequest("POST", "/api/v1/auth/forgot", bytes.NewBufferString(`{"email":"legacy@ex.com"}`))
	req.Header.Set("Content-Type", "application/json")
	h.Forgot(httptest.NewRecorder(), req)
	h.WaitForPendingMail()
	if len(mail.sent) != 1 || mail.sent[0].To != "Legacy@Ex.com" {
		t.Fatalf("mail = %+v, want one message to the stored address", mail.sent)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM verification_tokens WHERE identifier = 'Legacy@Ex.com' AND purpose = 'password_reset'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("tokens for the stored address = %d (err %v), want 1", n, err)
	}

	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	mustExec(t, db, `INSERT INTO verification_tokens (identifier, token, expires, purpose) VALUES
		('Legacy@Ex.com', 'h-exact', ?, 'password_reset'),
		('legacy@ex.com', 'h-variant', ?, 'password_reset')`, expires, expires)
	if id, err := resetTokenUser(t.Context(), db, "h-exact"); err != nil || id != "legacy" {
		t.Errorf("token for the stored address = %q (err %v), want legacy", id, err)
	}
	if _, err := resetTokenUser(t.Context(), db, "h-variant"); !errors.Is(err, errResetTokenInvalid) {
		t.Errorf("token issued for another spelling = %v, want invalid", err)
	}
}

// Creating an account for an address two older accounts share in different
// case is refused, never a third account.
func TestCreateAndProvision_RefuseAnAmbiguousAddress(t *testing.T) {
	f := newInstanceFixture(t)
	mustExec(t, f.db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	mustExec(t, f.db, `INSERT INTO users (id, email) VALUES ('dup-a', 'dup@ex.com'), ('dup-b', 'Dup@Ex.com')`)
	wantCode(t, f.do(f.boss, "POST", "/api/v1/admin/instance/people", `{"email":"DUP@EX.COM"}`), http.StatusConflict, "create person for an ambiguous address")
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE lower(email) = 'dup@ex.com'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("accounts for the address = %d (err %v), want the 2 older ones", n, err)
	}
}

// Provisioning an address an older account holds in other letters reaches
// that account, binds its setup link to the stored address, and refuses an
// address two older accounts share.
func TestProvision_FollowsTheSharedAddressRule(t *testing.T) {
	h, userID, wsID := provisionRig(t)
	mustExec(t, h.db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	mustExec(t, h.db, `INSERT INTO users (id, email) VALUES ('legacy', 'Legacy@Ex.com'), ('dup-a', 'dup@ex.com'), ('dup-b', 'Dup@Ex.com')`)

	rr := provisionReq(t, h, userID, wsID, "OWNER", `{"email":"legacy@ex.com","role":"MEMBER"}`)
	if rr.Code != http.StatusOK && rr.Code != http.StatusCreated {
		t.Fatalf("provision legacy = %d: %s", rr.Code, rr.Body.String())
	}
	if out := decodeProvision(t, rr); out.CreatedUser || out.UserID != "legacy" {
		t.Fatalf("provision legacy = %+v, want the existing account", out)
	}
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM verification_tokens WHERE identifier = 'Legacy@Ex.com' AND purpose = 'account_setup'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("setup tokens for the stored address = %d (err %v), want 1", n, err)
	}

	wantCode(t, provisionReq(t, h, userID, wsID, "OWNER", `{"email":"DUP@EX.COM","role":"MEMBER"}`), http.StatusConflict, "provision an ambiguous address")
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM users WHERE lower(email) = 'dup@ex.com'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("accounts for the ambiguous address = %d (err %v), want 2", n, err)
	}
}

// Google sign-in for an address several older accounts share in other
// letters neither picks one nor creates another: it is a named refusal the
// callback turns into the ordinary "ask your administrator" login error.
func TestGoogleSignIn_RefusesAnAmbiguousAddress(t *testing.T) {
	h := newGoogleHandlerExtra(t, "fake-id", "fake-secret")
	mustExec(t, h.db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	mustExec(t, h.db, `INSERT INTO users (id, email) VALUES ('g-a', 'gee@ex.com'), ('g-b', 'Gee@Ex.com')`)
	req := httptest.NewRequest("GET", "/api/v1/auth/google/callback", nil)
	_, err := h.findOrCreateUser(req, googleUserInfo{Sub: "sub-gee", Email: "GEE@EX.COM", EmailVerified: true, Name: "Gee"}, &oauth2.Token{AccessToken: "at", Expiry: time.Now().Add(time.Hour)})
	if !errors.Is(err, errGoogleEmailAmbiguous) {
		t.Fatalf("findOrCreateUser = %v, want the ambiguous-address refusal", err)
	}
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM users WHERE lower(email) = 'gee@ex.com'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("accounts for the address = %d (err %v), want the 2 older ones", n, err)
	}
	// A legacy mixed-case account alone is that person.
	mustExec(t, h.db, `INSERT INTO users (id, email) VALUES ('g-legacy', 'Legacy.G@Ex.com')`)
	if id, err := h.findOrCreateUser(req, googleUserInfo{Sub: "sub-legacy", Email: "legacy.g@ex.com", EmailVerified: true}, &oauth2.Token{AccessToken: "at", Expiry: time.Now().Add(time.Hour)}); err != nil || id != "g-legacy" {
		t.Fatalf("legacy account = %q (err %v), want g-legacy", id, err)
	}
}
