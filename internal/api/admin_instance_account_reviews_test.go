package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/database"
)

const reviewsPath = "/api/v1/admin/instance/account-reviews"

func accountReviewFixture(t *testing.T) *instanceFixture {
	f := newInstanceFixture(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("known-to-somebody"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE users SET hashed_password=? WHERE id IN ('carol','wsadmin','boss')`, string(hash))
	mustExec(t, f.db, `UPDATE users SET suspended_at='2026-12-27T00:00:00Z', suspended_reason=? WHERE id='carol'`, database.AccountReviewReason)
	mustExec(t, f.db, `INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES
		('carol','suspended','workspace_link','2026-12-27T00:00:00Z'),('wsadmin','listed','unrecorded','2026-12-27T00:00:00Z'),('boss','listed','unrecorded','2026-12-27T00:00:00Z')`)
	mustExec(t, f.db, `INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('oa','carol','oauth','google','g')`)
	return f
}

func TestAccountReviews_OnlyInstanceAdministrators(t *testing.T) {
	f := accountReviewFixture(t)
	wantCode(t, f.do(f.wsAdmin, "GET", reviewsPath, ""), http.StatusForbidden, "list")
	wantCode(t, f.do(f.wsAdmin, "POST", reviewsPath+"/carol", `{"email":"carol@ex.com","decision":"renew"}`), http.StatusForbidden, "renew")
	rr := f.do(f.boss, "GET", reviewsPath, "")
	wantCode(t, rr, http.StatusOK, "list")
	var list []accountReview
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 3 || list[0].UserID != "carol" || list[0].Result != "suspended" || len(list[0].Workspaces) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
}

// Lifting the suspension alone would let whoever knows the password back in.
func TestAccountReviews_RenewingReplacesTheSignIn(t *testing.T) {
	f := accountReviewFixture(t)
	wantCode(t, f.do(f.boss, "POST", "/api/v1/admin/instance/people/carol/reactivate", ""), http.StatusConflict, "reactivate")
	wantCode(t, f.do(f.boss, "POST", reviewsPath+"/carol", `{"email":"carol@ex.com","decision":"keep"}`), http.StatusConflict, "keep a suspended one")
	wantCode(t, f.do(f.boss, "POST", reviewsPath+"/carol", `{"email":"other@ex.com","decision":"renew"}`), http.StatusConflict, "another address than shown")
	if !accountSuspended(t.Context(), f.db, "carol") {
		t.Fatal("a refused answer lifted the suspension")
	}
	rr := f.do(f.boss, "POST", reviewsPath+"/carol", `{"email":"carol@ex.com","decision":"renew"}`)
	wantCode(t, rr, http.StatusOK, "renew")
	var out settleAccountReviewResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || !strings.Contains(out.SetupURL, "token=") {
		t.Fatalf("renew = %+v %v", out, err)
	}
	if _, _, err := checkAndLockoutOnFail(t.Context(), f.db, "carol@ex.com", "known-to-somebody", time.Now()); err == nil {
		t.Fatal("the old password still signs in")
	}
	if n := invitationCount(t, f.db, `SELECT count(*) FROM accounts`); n != 0 {
		t.Fatal("the linked sign-in stayed")
	}
	if f.role("ws-new", "carol") != "OWNER" || accountSuspended(t.Context(), f.db, "carol") || !f.audited("instance.account_access_renewed") {
		t.Fatal("the account is not back as it was")
	}
	wantCode(t, f.do(f.boss, "POST", reviewsPath+"/carol", `{"email":"carol@ex.com","decision":"renew"}`), http.StatusConflict, "renew twice")
}

// Checking who the person is does not overrule an administrator who suspended
// the account for a reason of their own, before the upgrade or after it.
func TestAccountReviews_KeepASuspensionSomebodyDecided(t *testing.T) {
	const people = "/api/v1/admin/instance/people/carol/"
	for name, suspend := range map[string]func(*instanceFixture){
		"before the upgrade": func(f *instanceFixture) {
			mustExec(t, f.db, `UPDATE users SET suspended_reason='left the company' WHERE id='carol'`)
		},
		"no reason given": func(f *instanceFixture) {
			mustExec(t, f.db, `UPDATE users SET suspended_reason=NULL WHERE id='carol'`)
		},
		"after the upgrade": func(f *instanceFixture) {
			wantCode(t, f.do(f.boss, "POST", people+"suspend", `{"reason":"left the company"}`), http.StatusOK, "suspend")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := accountReviewFixture(t)
			suspend(f)
			var list []accountReview
			if err := json.Unmarshal(f.do(f.boss, "GET", reviewsPath, "").Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			for _, a := range list {
				want := ""
				if a.UserID == "carol" && name != "no reason given" {
					want = "left the company"
				}
				if a.OtherwiseSuspended != (a.UserID == "carol") || a.SuspendedReason != want {
					t.Errorf("list shows %+v", a)
				}
			}
			rr := f.do(f.boss, "POST", reviewsPath+"/carol", `{"email":"carol@ex.com","decision":"renew"}`)
			wantCode(t, rr, http.StatusOK, "renew")
			var out settleAccountReviewResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || !out.Suspended || out.SetupURL != "" {
				t.Fatalf("renew = %+v %v", out, err)
			}
			if !accountSuspended(t.Context(), f.db, "carol") {
				t.Fatal("settling the review lifted the suspension")
			}
			if n := invitationCount(t, f.db, `SELECT count(*) FROM users WHERE id='carol' AND hashed_password IS NOT NULL`); n != 0 {
				t.Error("the old password stayed")
			}
			wantCode(t, f.do(f.boss, "POST", people+"reactivate", ""), http.StatusNoContent, "reactivate")
			if accountSuspended(t.Context(), f.db, "carol") {
				t.Error("reactivating did not lift it")
			}
			wantCode(t, f.do(f.boss, "POST", people+"setup-link", ""), http.StatusOK, "setup link")
		})
	}
}

func TestAccountReviews_KeepingAndOwnAccount(t *testing.T) {
	f := accountReviewFixture(t)
	wantCode(t, f.do(f.boss, "POST", reviewsPath+"/boss", `{"email":"boss@ex.com","decision":"renew"}`), http.StatusConflict, "renew yourself")
	wantCode(t, f.do(f.boss, "POST", reviewsPath+"/wsadmin", `{"email":"wsadmin@ex.com","decision":"keep"}`), http.StatusOK, "keep")
	if n := invitationCount(t, f.db, `SELECT count(*) FROM users WHERE id='wsadmin' AND hashed_password IS NOT NULL`); n != 1 {
		t.Fatal("keeping changed the sign-in")
	}
	if n := invitationCount(t, f.db, `SELECT count(*) FROM account_access_reviews WHERE user_id='wsadmin' AND resolution='kept' AND resolved_by='boss'`); n != 1 {
		t.Fatal("the decision was not recorded")
	}
}

// Only somebody with the right password learns that the account is suspended.
func TestSignIn_TellsASuspendedPersonOnlyWithTheRightPassword(t *testing.T) {
	h, _ := newNextAuthHandler(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("right"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, h.db, `INSERT INTO users(id,email,hashed_password,suspended_at) VALUES('s','s@ex.com',?,'2026-12-27T00:00:00Z')`, string(hash))
	for _, tc := range []struct{ email, password, want string }{
		{"s@ex.com", "right", "AccountSuspended"},
		{"s@ex.com", "wrong", "CredentialsSignin"},
		{"nobody@ex.com", "right", "CredentialsSignin"},
	} {
		body, _ := json.Marshal(map[string]string{"csrfToken": "csrf-x", "email": tc.email, "password": tc.password})
		req := httptest.NewRequest("POST", "/api/auth/callback/credentials", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "authjs.csrf-token", Value: "csrf-x"})
		rr := httptest.NewRecorder()
		h.CallbackCredentials(rr, req)
		if !strings.Contains(rr.Body.String(), `"`+tc.want+`"`) || len(rr.Result().Cookies()) != 0 {
			t.Errorf("%s with %q: %d %s", tc.email, tc.password, rr.Code, rr.Body.String())
		}
	}
}

// Otherwise settling a review would lift what an administrator decided.
func TestSuspendRefusesTheReasonOfTheUpgrade(t *testing.T) {
	f := newInstanceFixture(t)
	body, err := json.Marshal(map[string]string{"reason": " " + database.AccountReviewReason + " "})
	if err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.do(f.boss, "POST", "/api/v1/admin/instance/people/carol/suspend", string(body)), http.StatusBadRequest, "reserved reason")
	var suspended int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM users WHERE id='carol' AND suspended_at IS NOT NULL`).Scan(&suspended); err != nil || suspended != 0 {
		t.Fatalf("suspended = %d, %v", suspended, err)
	}
}
