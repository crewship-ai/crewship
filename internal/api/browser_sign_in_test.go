package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"golang.org/x/crypto/bcrypt"
)

func testSlot(fill byte) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(string(rune(fill)), 32)))
}

// slotSignIn is a sign-in of the page: JSON with the slot and its number.
func (l *lateCookies) slotSignIn(j *cookieJar, who, password, slot string, n int64) *httptest.ResponseRecorder {
	l.t.Helper()
	return l.slotAttempt(j, who, password, slot, n, testSlot('z'))
}

func (l *lateCookies) slotAttempt(j *cookieJar, who, password, slot string, n int64, attempt string) *httptest.ResponseRecorder {
	l.t.Helper()
	body, err := json.Marshal(map[string]any{
		"email": who + "@example.test", "password": password, "csrfToken": "c", "redirect": "false",
		"sign_in": map[string]any{"slot": slot, "n": n, "attempt": attempt},
	})
	if err != nil {
		l.t.Fatal(err)
	}
	r := j.request(http.MethodPost, "/api/auth/callback/credentials", string(body))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: l.h.csrfCookieName(r), Value: "c"})
	return serve(http.HandlerFunc(l.h.CallbackCredentials), r)
}

func (l *lateCookies) slotRow(slot string) (n int64, sid string) {
	l.t.Helper()
	b := browserSignIn{Slot: slot}
	if err := l.h.db.QueryRow(`SELECT COALESCE(MAX(n),0), COALESCE(MAX(session_id),'') FROM browser_sign_ins WHERE slot_hash=?`, b.hash()).Scan(&n, &sid); err != nil {
		l.t.Fatal(err)
	}
	return n, sid
}

func (l *lateCookies) live(user string) (n int) {
	l.t.Helper()
	if err := l.h.db.QueryRow(`SELECT count(*) FROM user_sessions WHERE user_id=? AND revoked_at IS NULL`, user).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func (l *lateCookies) failures(user string) (n int) {
	l.t.Helper()
	if err := l.h.db.QueryRow(`SELECT failed_login_count FROM users WHERE id=?`, user).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func wantOpened(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusOK || len(rr.Result().Cookies()) == 0 || strings.Contains(rr.Body.String(), "error") {
		t.Fatalf("sign-in did not open a session: %d %s", rr.Code, rr.Body.String())
	}
}

func wantSuperseded(t *testing.T, rr *httptest.ResponseRecorder, n int64) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusConflict || got["code"] != reasonSignInSuperseded || got["n"] != float64(n) || len(got) != 3 {
		t.Fatalf("want superseded with n=%d and nothing else: %d %s", n, rr.Code, rr.Body.String())
	}
	if c := rr.Result().Cookies(); len(c) != 0 {
		t.Fatalf("a refused sign-in set cookies: %v", c)
	}
	if strings.Contains(rr.Body.String(), "example.test") {
		t.Fatalf("a refused sign-in named an account: %s", rr.Body.String())
	}
}

// Two tabs of a signed-out browser sign in at once. Whichever answer arrives
// last, the browser is the one person the server let in.
func TestSignInAtTheSameTimeOpensOneSession(t *testing.T) {
	for round := 0; round < 8; round++ {
		l := newLateCookies(t)
		slot := testSlot('a')
		people := []string{"alice", "bob"}
		answers := make([]*httptest.ResponseRecorder, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, who := range people {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				answers[i] = l.slotSignIn(&cookieJar{cookies: map[string]string{}}, who, "password-"+who[:1], slot, 0)
			}()
		}
		close(start)
		wg.Wait()
		winner := 0
		if answers[0].Code != http.StatusOK {
			winner = 1
		}
		wantOpened(t, answers[winner])
		wantSuperseded(t, answers[1-winner], 1)
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			j := &cookieJar{cookies: map[string]string{}}
			j.take(answers[order[0]])
			j.take(answers[order[1]])
			if got := l.who(j); got != people[winner] {
				t.Fatalf("order %v: the browser is %q, want %q", order, got, people[winner])
			}
		}
		if l.live("alice")+l.live("bob") != 1 {
			t.Fatal("more than one session is live")
		}
	}
}

func TestSignInEndsTheSessionTheSlotNames(t *testing.T) {
	l := newLateCookies(t)
	slot := testSlot('b')
	first := l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", slot, 0)
	wantOpened(t, first)
	wantSuperseded(t, l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "bob", "password-b", slot, 0), 1)
	if l.live("alice") != 1 || l.live("bob") != 0 {
		t.Fatal("a refused sign-in changed the sessions")
	}
	// The answer with alice's cookies was lost: the browser sends none.
	second := l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "bob", "password-b", slot, 1)
	wantOpened(t, second)
	if l.live("alice") != 0 || l.live("bob") != 1 {
		t.Fatal("the session the slot named goes on")
	}
	late := &cookieJar{cookies: map[string]string{}}
	late.take(second)
	late.take(first)
	if got := l.who(late); got != "" {
		t.Fatalf("cookies that came late signed in %q", got)
	}
}

func TestAnotherBrowserKeepsItsSession(t *testing.T) {
	l := newLateCookies(t)
	wantOpened(t, l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", testSlot('c'), 0))
	wantOpened(t, l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", testSlot('d'), 0))
	if l.live("alice") != 2 {
		t.Fatal("a sign-in in one browser ended the session of another")
	}
}

// The database was put back, or replaced: its number is lower, or missing.
func TestSignInAfterTheDatabaseWentBack(t *testing.T) {
	l := newLateCookies(t)
	slot := testSlot('e')
	jar := &cookieJar{cookies: map[string]string{}}
	for n := int64(0); n < 3; n++ {
		wantOpened(t, l.slotSignIn(jar, "alice", "password-a", slot, n))
	}
	wantSuperseded(t, l.slotSignIn(jar, "alice", "password-a", slot, 7), 3)
	wantOpened(t, l.slotSignIn(jar, "alice", "password-a", slot, 3))
	if _, err := l.h.db.Exec(`DELETE FROM browser_sign_ins`); err != nil {
		t.Fatal(err)
	}
	wantOpened(t, l.slotSignIn(jar, "alice", "password-a", slot, 7))
	if n, _ := l.slotRow(slot); n != 8 {
		t.Fatalf("the browser goes on from %d, want 8", n)
	}
}

func TestSupersededSignInIsNoFailedPassword(t *testing.T) {
	l := newLateCookies(t)
	slot := testSlot('f')
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0))
	n, sid := l.slotRow(slot)
	for i := 0; i < 3; i++ {
		if rr := l.slotSignIn(jar(), "alice", "wrong", slot, 1); rr.Code == http.StatusConflict || !strings.Contains(rr.Body.String(), "CredentialsSignin") {
			t.Fatalf("a wrong password: %d %s", rr.Code, rr.Body.String())
		}
	}
	if rr := l.slotSignIn(jar(), "alice", "wrong", slot, 0); rr.Code == http.StatusConflict {
		t.Fatal("a wrong password learned about the slot")
	}
	if got := l.failures("alice"); got != 4 {
		t.Fatalf("%d failures counted, want 4", got)
	}
	if n2, sid2 := l.slotRow(slot); n2 != n || sid2 != sid {
		t.Fatal("a wrong password moved the slot")
	}
	for i := 0; i < LockoutThreshold+5; i++ {
		wantSuperseded(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0), 1)
	}
	if got := l.failures("alice"); got != 4 {
		t.Fatalf("%d failures counted after the right passwords, want 4", got)
	}
	var locked bool
	if err := l.h.db.QueryRow(`SELECT locked_until IS NOT NULL FROM users WHERE id='alice'`).Scan(&locked); err != nil || locked {
		t.Fatalf("right passwords locked the account: %v %v", locked, err)
	}
	wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 1))
}

// The refused sign-in takes the last place in the bucket and gives it back.
func TestSupersededSignInAtTheLimitLeavesNoWait(t *testing.T) {
	l := newLateCookies(t)
	slot := testSlot('g')
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0))
	if _, err := l.h.db.Exec(`UPDATE users SET failed_login_count=?, last_failed_login_at=? WHERE id='alice'`,
		LockoutThreshold-1, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	wantSuperseded(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0), 1)
	wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 1))
}

func TestPageWithoutASlotHasToReload(t *testing.T) {
	l := newLateCookies(t)
	send := func(password string, headers map[string]string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"email":"alice@example.test","password":%q,"csrfToken":"c","redirect":"false"}`, password)
		r := httptest.NewRequest(http.MethodPost, "/api/auth/callback/credentials", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		r.AddCookie(&http.Cookie{Name: l.h.csrfCookieName(r), Value: "c"})
		return serve(http.HandlerFunc(l.h.CallbackCredentials), r)
	}
	for _, headers := range []map[string]string{
		{"Origin": "http://example.test"}, {"Sec-Fetch-Site": "same-origin"}, {"Sec-Fetch-Mode": "cors"}, {"Referer": "http://example.test/login"},
	} {
		right, wrong := send("password-a", headers), send("wrong", headers)
		if right.Code != http.StatusConflict || !strings.Contains(right.Body.String(), reasonSignInPageOutdated) || len(right.Result().Cookies()) != 0 {
			t.Fatalf("%v: %d %s", headers, right.Code, right.Body.String())
		}
		if wrong.Code != right.Code || wrong.Body.String() != right.Body.String() {
			t.Fatalf("%v: the answer tells whether the password was right", headers)
		}
	}
	if l.live("alice") != 0 || l.failures("alice") != 0 {
		t.Fatal("a refused page left a trace")
	}
	wantOpened(t, send("password-a", nil))
}

func TestSignInRefusesAnInvalidSlot(t *testing.T) {
	l := newLateCookies(t)
	for _, bad := range []struct {
		slot string
		n    int64
	}{{"", 0}, {"short", 0}, {testSlot('h') + "AAAA", 0}, {testSlot('h'), -1}, {testSlot('h'), browserSignInMaxN}} {
		if rr := l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", bad.slot, bad.n); rr.Code != http.StatusBadRequest {
			t.Fatalf("%+v: %d %s", bad, rr.Code, rr.Body.String())
		}
	}
	if rr := l.slotAttempt(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", testSlot('h'), 0, "short"); rr.Code != http.StatusBadRequest {
		t.Fatalf("an invalid attempt: %d %s", rr.Code, rr.Body.String())
	}
	if l.live("alice") != 0 {
		t.Fatal("an invalid slot opened a session")
	}
}

// The highest number a slot reaches can still be withdrawn; it cannot be moved on.
func TestSignInAtTheHighestNumber(t *testing.T) {
	l := newLateCookies(t)
	slot, jar := testSlot('h'), &cookieJar{cookies: map[string]string{}}
	wantOpened(t, l.slotSignIn(jar, "alice", "password-a", slot, browserSignInMaxN-1))
	if rr := l.slotSignIn(jar, "alice", "password-a", slot, browserSignInMaxN); rr.Code != http.StatusBadRequest {
		t.Fatalf("beyond the highest number: %d %s", rr.Code, rr.Body.String())
	}
	if rr := l.withdraw(jar, slot, browserSignInMaxN, testSlot('z')); rr.Code != http.StatusOK || l.live("alice") != 0 {
		t.Fatalf("withdraw: %d %s, %d live", rr.Code, rr.Body.String(), l.live("alice"))
	}
}

func (l *lateCookies) withdraw(j *cookieJar, slot string, n int64, attempt string) *httptest.ResponseRecorder {
	r := j.request(http.MethodPost, "/api/auth/signin/withdraw", fmt.Sprintf(`{"slot":%q,"n":%d,"attempt":%q}`, slot, n, attempt))
	r.Header.Set("Content-Type", "application/json")
	return serve(http.HandlerFunc(l.h.WithdrawSignIn), r)
}

// The number came back with an earlier database and belongs to another sign-in now.
func TestWithdrawLeavesALaterSignInWithTheSameNumber(t *testing.T) {
	l := newLateCookies(t)
	slot, first, second := testSlot('q'), testSlot('1'), testSlot('2')
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	wantOpened(t, l.slotAttempt(jar(), "alice", "password-a", slot, 0, first))
	if _, err := l.h.db.Exec(`DELETE FROM browser_sign_ins`); err != nil {
		t.Fatal(err)
	}
	wantOpened(t, l.slotAttempt(jar(), "bob", "password-b", slot, 0, second))
	if rr := l.withdraw(jar(), slot, 1, first); rr.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", rr.Code, rr.Body.String())
	}
	if l.live("bob") != 1 {
		t.Fatal("withdrawing an earlier attempt ended a later session")
	}
	for range 2 { // The page asks again when the first answer was lost.
		if rr := l.withdraw(jar(), slot, 1, second); rr.Code != http.StatusOK || l.live("bob") != 0 {
			t.Fatalf("withdraw: %d %s, %d live", rr.Code, rr.Body.String(), l.live("bob"))
		}
	}
}

// A right password that comes too late gives back its own place in the bucket and
// nothing else, whatever happened to the bucket while the password was checked.
func TestSupersededSignInHandsBackOnlyItsOwnPlace(t *testing.T) {
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	slot := testSlot('r')
	wrong := func(l *lateCookies) { l.slotSignIn(jar(), "alice", "wrong", testSlot('s'), 0) }
	right := func(l *lateCookies) { wantOpened(l.t, l.slotSignIn(jar(), "alice", "password-a", testSlot('t'), 0)) }
	for _, tc := range []struct {
		name    string
		before  int
		between func(l *lateCookies, device *cookieJar)
		want    int
		locked  bool
	}{
		{"nothing", 3, nil, 3, false},
		{"another failure", 3, func(l *lateCookies, _ *cookieJar) { wrong(l) }, 4, false},
		{"a reset", 3, func(l *lateCookies, _ *cookieJar) { right(l) }, 0, false},
		{"a reset, then a failure", 3, func(l *lateCookies, _ *cookieJar) { right(l); wrong(l) }, 1, false},
		{"an administrator's unlock, then a failure", 3, func(l *lateCookies, _ *cookieJar) { l.unlock("alice"); wrong(l) }, 1, false},
		{"it filled the bucket", LockoutThreshold - 1, nil, LockoutThreshold - 1, false},
		{"another failure filled the bucket", LockoutThreshold - 2, func(l *lateCookies, _ *cookieJar) { wrong(l) }, LockoutThreshold - 1, true},
		{"it filled the bucket, then a known device failed", LockoutThreshold - 1, func(l *lateCookies, device *cookieJar) { l.slotSignIn(device, "alice", "wrong", testSlot('u'), 1) }, LockoutThreshold, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLateCookies(t)
			device := jar()
			device.take(l.slotSignIn(device, "alice", "password-a", testSlot('u'), 0))
			wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0))
			if _, err := l.h.db.Exec(`UPDATE users SET failed_login_count=?, last_failed_login_at=? WHERE id='alice'`, tc.before, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			original := bcryptCompareHashAndPassword
			t.Cleanup(func() { bcryptCompareHashAndPassword = original })
			bcryptCompareHashAndPassword = func(hash, password string) error {
				bcryptCompareHashAndPassword = original
				if got := l.failures("alice"); got != tc.before+1 {
					t.Errorf("%d while the password is checked, want %d", got, tc.before+1)
				}
				if tc.between != nil {
					tc.between(l, device)
				}
				return original(hash, password)
			}
			wantSuperseded(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0), 1)
			var locked bool
			if err := l.h.db.QueryRow(`SELECT locked_until IS NOT NULL FROM users WHERE id='alice'`).Scan(&locked); err != nil {
				t.Fatal(err)
			}
			if got := l.failures("alice"); got != tc.want || locked != tc.locked {
				t.Fatalf("%d failures, locked %v; want %d, %v", got, locked, tc.want, tc.locked)
			}
		})
	}
}

// unlock is the administrator's action, asked for by bob.
func (l *lateCookies) unlock(user string) {
	l.t.Helper()
	l.t.Setenv(backup.InstanceOwnerEmailEnv, "")
	if _, err := l.h.db.Exec(`UPDATE users SET instance_role='ADMIN' WHERE id='bob'`); err != nil {
		l.t.Fatal(err)
	}
	req := peopleReq(http.MethodPost, "/api/v1/admin/users/"+user+"/unlock", "bob", "bob@example.test", "", "")
	req = req.WithContext(context.WithValue(req.Context(), ctxInstanceAdmin, true))
	req.SetPathValue("userId", user)
	rr := serve(http.HandlerFunc(NewAdminUsersHandler(l.h.db, newTestLogger(), l.h.sessions).Unlock), req)
	if rr.Code != http.StatusNoContent || l.failures(user) != 0 {
		l.t.Fatalf("unlock: %d %s, %d failures", rr.Code, rr.Body.String(), l.failures(user))
	}
}

// "crewship admin reset-password" writes from another process while the password
// is checked. The password that was right is not any more: the sign-in is refused
// for that, and nothing is taken from the count that starts anew.
func TestSignInWhileThePasswordIsResetFromTheCommandLine(t *testing.T) {
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	for name, used := range map[string]bool{"a current slot": false, "a superseded slot": true} {
		t.Run(name, func(t *testing.T) {
			l := newLateCookies(t)
			slot := testSlot('r')
			if used {
				wantOpened(t, l.slotSignIn(jar(), "bob", "password-b", slot, 0))
			}
			fresh, err := bcrypt.GenerateFromPassword([]byte("password-new"), bcrypt.MinCost)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.h.db.Exec(`UPDATE users SET failed_login_count=3, last_failed_login_at=? WHERE id='alice'`, time.Now().UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			original := bcryptCompareHashAndPassword
			t.Cleanup(func() { bcryptCompareHashAndPassword = original })
			bcryptCompareHashAndPassword = func(hash, password string) error {
				bcryptCompareHashAndPassword = original
				// The statement of cmd/crewship/cmd_admin.go.
				if _, err := l.h.db.Exec(`
		UPDATE users
		SET hashed_password = ?, failed_login_count = 0, locked_until = NULL, last_failed_login_at = NULL, updated_at = ?
		WHERE id = ?`, string(fresh), time.Now().UTC().Format(time.RFC3339), "alice"); err != nil {
					t.Error(err)
				}
				l.slotSignIn(jar(), "alice", "wrong", testSlot('s'), 0)
				return original(hash, password)
			}
			rr := l.slotSignIn(jar(), "alice", "password-a", slot, 0)
			if !strings.Contains(rr.Body.String(), "CredentialsSignin") || len(rr.Result().Cookies()) != 0 || l.live("alice") != 0 {
				t.Fatalf("the earlier password: %d %s, %d live", rr.Code, rr.Body.String(), l.live("alice"))
			}
			if got := l.failures("alice"); got != 1 {
				t.Fatalf("%d failures, want the one after the reset", got)
			}
			wantOpened(t, l.slotSignIn(jar(), "alice", "password-new", testSlot('t'), 0))
		})
	}
}

// When the place cannot be handed back, nothing is said about the slot.
func TestSupersededSignInThatCannotHandBackIsAnOutage(t *testing.T) {
	l := newLateCookies(t)
	slot, jar := testSlot('v'), &cookieJar{cookies: map[string]string{}}
	wantOpened(t, l.slotSignIn(jar, "alice", "password-a", slot, 0))
	for _, stmt := range []string{
		`UPDATE users SET failed_login_count=3, last_failed_login_at='2099-01-01T00:00:00Z' WHERE id='alice'`,
		`CREATE TRIGGER fail_back BEFORE UPDATE OF failed_login_count ON users WHEN NEW.failed_login_count=3 AND OLD.failed_login_count=4 BEGIN SELECT RAISE(ABORT,'disk'); END`,
	} {
		if _, err := l.h.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	rr := l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", slot, 0)
	if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), "superseded") || len(rr.Result().Cookies()) != 0 {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if l.live("alice") != 1 {
		t.Fatal("the outage changed the sessions")
	}
}

func TestWithdrawEndsOnlyThatSignIn(t *testing.T) {
	l := newLateCookies(t)
	slot := testSlot('i')
	alice, bob := &cookieJar{cookies: map[string]string{}}, &cookieJar{cookies: map[string]string{}}
	alice.take(l.slotSignIn(alice, "alice", "password-a", slot, 0))
	bob.take(l.slotSignIn(bob, "bob", "password-b", testSlot('j'), 0))
	withdraw := func(j *cookieJar, slot string, n int64) {
		t.Helper()
		rr := l.withdraw(j, slot, n, testSlot('z'))
		if rr.Code != http.StatusOK || len(rr.Result().Cookies()) != 0 {
			t.Fatalf("withdraw: %d %s %v", rr.Code, rr.Body.String(), rr.Result().Cookies())
		}
	}
	withdraw(alice, slot, 2)          // Another number.
	withdraw(alice, testSlot('k'), 1) // Another browser.
	if l.live("alice") != 1 || l.live("bob") != 1 {
		t.Fatal("a sign-in that was not named ended")
	}
	// By now the cookies are bob's. Only alice's sign-in ends.
	withdraw(bob, slot, 1)
	if l.live("alice") != 0 || l.live("bob") != 1 {
		t.Fatal("the withdrawal ended the wrong session")
	}
	if got := l.who(alice); got != "" {
		t.Fatalf("a withdrawn sign-in goes on as %q", got)
	}
	// The number stays taken.
	wantSuperseded(t, l.slotSignIn(&cookieJar{cookies: map[string]string{}}, "alice", "password-a", slot, 0), 1)
}

func TestOldBrowserSignInsAreRemovedOnlyWithoutALiveSession(t *testing.T) {
	l := newLateCookies(t)
	jar := func() *cookieJar { return &cookieJar{cookies: map[string]string{}} }
	ended, going, recent := testSlot('l'), testSlot('m'), testSlot('n')
	for _, slot := range []string{ended, going, recent} {
		wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", slot, 0))
	}
	for _, slot := range []string{ended, recent} {
		_, sid := l.slotRow(slot)
		if _, err := l.h.db.Exec(`UPDATE user_sessions SET revoked_at='2026-01-01T00:00:00Z' WHERE id=?`, sid); err != nil {
			t.Fatal(err)
		}
	}
	for _, slot := range []string{ended, going} {
		b := browserSignIn{Slot: slot}
		if _, err := l.h.db.Exec(`UPDATE browser_sign_ins SET updated_at='2026-01-01T00:00:00Z' WHERE slot_hash=?`, b.hash()); err != nil {
			t.Fatal(err)
		}
	}
	wantOpened(t, l.slotSignIn(jar(), "bob", "password-b", testSlot('o'), 0))
	for slot, want := range map[string]int64{ended: 0, going: 1, recent: 1} {
		if n, _ := l.slotRow(slot); n != want {
			t.Fatalf("row is %d, want %d", n, want)
		}
	}
	// A page that slept through it goes on from its own number.
	wantOpened(t, l.slotSignIn(jar(), "alice", "password-a", ended, 1))
}

func TestBootstrapUsesTheBrowsersSlot(t *testing.T) {
	for _, tc := range []struct {
		name          string
		signIn        string
		taken         bool
		code, users   int
		cookies, wait bool
	}{
		{"with a slot", fmt.Sprintf(`{"slot":%q,"n":0,"attempt":%q}`, testSlot('p'), testSlot('z')), false, http.StatusCreated, 1, true, false},
		{"slot already moved", fmt.Sprintf(`{"slot":%q,"n":0,"attempt":%q}`, testSlot('p'), testSlot('z')), true, http.StatusOK, 1, false, true},
		{"page without a slot", `null`, false, http.StatusConflict, 0, false, false},
		{"invalid slot", `{"slot":"x","n":0}`, false, http.StatusBadRequest, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, db, _ := covAuthHandler(t, true)
			root := t.TempDir()
			if err := h.ArmDeployRaceWindow(t.Context(), root, 0); err != nil {
				t.Fatal(err)
			}
			b := browserSignIn{Slot: testSlot('p')}
			if tc.taken {
				if _, err := db.Exec(`INSERT INTO browser_sign_ins(slot_hash,n,attempt_hash,session_id,updated_at) VALUES(?,4,'a','gone','2026-12-27T00:00:00Z')`, b.hash()); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/bootstrap", strings.NewReader(fmt.Sprintf(
				`{"full_name":"First Owner","email":"owner@example.test","password":"synthetic-password","setup_token":%q,"sign_in":%s}`,
				readBootstrapCodeForTest(t, root), tc.signIn)))
			r.Header.Set("Origin", "http://example.com")
			rr := httptest.NewRecorder()
			h.Bootstrap(rr, r)
			var users int
			if err := db.QueryRow(`SELECT count(*) FROM users`).Scan(&users); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tc.code || users != tc.users || (len(rr.Result().Cookies()) > 0) != tc.cookies || strings.Contains(rr.Body.String(), `"session_pending":true`) != tc.wait {
				t.Fatalf("%d, %d users, %d cookies: %s", rr.Code, users, len(rr.Result().Cookies()), rr.Body.String())
			}
			if tc.cookies {
				var n int
				if err := db.QueryRow(`SELECT n FROM browser_sign_ins b JOIN user_sessions s ON s.id=b.session_id WHERE slot_hash=?`, b.hash()).Scan(&n); err != nil || n != 1 {
					t.Fatalf("the slot does not name the new session: %d %v", n, err)
				}
			}
		})
	}
}
