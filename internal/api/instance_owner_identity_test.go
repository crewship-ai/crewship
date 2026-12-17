package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

// The instance owner is an account, found once from CREWSHIP_OWNER_EMAIL and
// compared by id. An address that only resembles the owner's — another
// letter case, a session claim — never makes anyone the owner.

func TestInstanceOwner_IsTheAccountNotTheAddress(t *testing.T) {
	t.Setenv(backup.InstanceOwnerEmailEnv, " Boss@Ex.com ")
	db := setupTestDB(t)
	seedInstanceUser(t, db, "boss", "boss@ex.com", "", "")
	seedInstanceUser(t, db, "mallory", "mallory@ex.com", "", "")

	ok, source, err := instanceAdminStatus(t.Context(), db, "boss")
	if err != nil || !ok || source != instanceAdminSourceEnv {
		t.Fatalf("owner account: ok=%v source=%q err=%v, want the env owner", ok, source, err)
	}
	// A caller whose session claims the owner's address in other letters is
	// still the account they are.
	req := httptest.NewRequest("GET", "/", nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: "mallory", Email: "BOSS@EX.COM"}))
	if isInstanceAdmin(req, db) {
		t.Fatal("an account was treated as the instance owner because of the email on its session")
	}
}

func TestInstanceOwner_AnAddressHeldByTwoAccountsNamesNobody(t *testing.T) {
	// Neither account is stored with exactly this spelling.
	t.Setenv(backup.InstanceOwnerEmailEnv, "BOSS@EX.COM")
	db := setupTestDB(t)
	// An install upgraded with a collision the index could not cover.
	mustExec(t, db, `DROP INDEX IF EXISTS idx_users_email_nocase`)
	seedInstanceUser(t, db, "boss", "boss@ex.com", "", "")
	seedInstanceUser(t, db, "twin", "Boss@Ex.com", "", "")

	for _, id := range []string{"boss", "twin"} {
		if ok, _, err := instanceAdminStatus(t.Context(), db, id); err != nil || ok {
			t.Errorf("%s: instance admin = %v (err %v) while the owner address is ambiguous, want false", id, ok, err)
		}
	}
	if owner, err := instanceOwnerID(t.Context(), db); err != nil || owner != "" {
		t.Errorf("instanceOwnerID = %q (err %v), want nobody", owner, err)
	}
}

// Signup stores the canonical address, and a case variant of a taken
// address creates no second account.
func TestSignup_AddressIsOneAccountWhateverItsCase(t *testing.T) {
	h, db, _ := covAuthHandler(t, true)
	mustExec(t, db, `INSERT INTO users (id, email, full_name) VALUES ('alice', 'alice@example.com', 'Alice')`)

	for _, body := range []string{
		`{"full_name":"Not Alice","email":"ALICE@Example.com","password":"longenough1"}`,
		`{"full_name":"Not Alice","email":" Alice@example.COM ","password":"longenough1"}`,
	} {
		rec := httptest.NewRecorder()
		h.Signup(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/signup", strings.NewReader(body)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("signup = %d, want the generic 202: %s", rec.Code, rec.Body.String())
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users WHERE lower(email) = 'alice@example.com'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accounts for the address = %d (err %v), want 1", n, err)
	}

	rec := httptest.NewRecorder()
	h.Signup(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/signup",
		strings.NewReader(`{"full_name":"New Person","email":" New.Person@Example.COM","password":"longenough1"}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signup = %d: %s", rec.Code, rec.Body.String())
	}
	var stored string
	if err := db.QueryRow(`SELECT email FROM users WHERE full_name = 'New Person'`).Scan(&stored); err != nil || stored != "new.person@example.com" {
		t.Fatalf("stored address = %q (err %v), want the canonical form", stored, err)
	}
	// Signing in is not case-sensitive either.
	if _, _, err := checkAndLockoutOnFail(context.Background(), db, "New.Person@Example.com", "longenough1", time.Now()); err != nil {
		t.Fatalf("sign-in with the address as typed at signup: %v", err)
	}
}

// An instance admin creating a person whose address an older account holds
// in other letters gets the conflict, not a second account.
func TestInstanceCreatePerson_RefusesACaseVariantOfAnExistingAccount(t *testing.T) {
	f := newInstanceFixture(t)
	// Stored before addresses were canonical.
	mustExec(t, f.db, `INSERT INTO users (id, email, full_name) VALUES ('legacy', 'Legacy@Ex.com', 'Legacy')`)
	wantCode(t, f.do(f.boss, "POST", "/api/v1/admin/instance/people", `{"email":"legacy@ex.com"}`), http.StatusConflict, "case variant of an existing account")
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE lower(email) = 'legacy@ex.com'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accounts for the address = %d (err %v), want 1", n, err)
	}
}
