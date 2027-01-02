package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// cookieJar is what a browser keeps: the answer that arrives last wins,
// whatever was sent first.
type cookieJar struct {
	https   bool
	cookies map[string]string
}

func (j *cookieJar) take(rr *httptest.ResponseRecorder) {
	for _, c := range rr.Result().Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(j.cookies, c.Name)
		} else {
			j.cookies[c.Name] = c.Value
		}
	}
}

func (j *cookieJar) request(method, path, body string) *http.Request {
	scheme := "http"
	if j.https {
		scheme = "https"
	}
	r := httptest.NewRequest(method, scheme+"://example.test"+path, strings.NewReader(body))
	r.Header.Set("Origin", scheme+"://example.test")
	r.Header.Set("Accept", "application/json")
	if body != "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for name, value := range j.cookies {
		if strings.HasSuffix(name, "refresh-token") && !strings.HasPrefix(path, refreshCookiePath) {
			continue
		}
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	return r
}

func (j *cookieJar) drop(suffix string) {
	for name := range j.cookies {
		if strings.HasSuffix(name, suffix) {
			delete(j.cookies, name)
		}
	}
}

func (j *cookieJar) copy() *cookieJar {
	c := &cookieJar{https: j.https, cookies: map[string]string{}}
	for k, v := range j.cookies {
		c.cookies[k] = v
	}
	return c
}

type lateCookies struct {
	t       *testing.T
	h       *NextAuthHandler
	guarded http.Handler
	served  []string // who the guarded handler ran for
}

func newLateCookies(t *testing.T) *lateCookies {
	h, v, store := covNANewHandler(t)
	covNASeedUserWithPassword(t, h, "alice", "alice@example.test", "password-a")
	covNASeedUserWithPassword(t, h, "bob", "bob@example.test", "password-b")
	l := &lateCookies{t: t, h: h}
	l.guarded = NewAuthMiddleware(v, store, h.db, h.logger).RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.served = append(l.served, UserFromContext(r.Context()).ID)
		w.WriteHeader(http.StatusNoContent)
	}))
	return l
}

// signIn sends the form and returns the answer without putting it in the jar.
func (l *lateCookies) signIn(j *cookieJar, who, password string) *httptest.ResponseRecorder {
	l.t.Helper()
	r := j.request(http.MethodPost, "/api/auth/callback/credentials", url.Values{
		"email": {who + "@example.test"}, "password": {password}, "csrfToken": {"c"}, "redirect": {"false"},
	}.Encode())
	r.Header.Del("Origin") // A client that is not a browser: it has no slot.
	r.AddCookie(&http.Cookie{Name: l.h.csrfCookieName(r), Value: "c"})
	return serve(http.HandlerFunc(l.h.CallbackCredentials), r)
}

func (l *lateCookies) signedIn(j *cookieJar, who, password string) {
	l.t.Helper()
	rr := l.signIn(j, who, password)
	j.take(rr)
	if got := l.who(j.copy()); got != who {
		l.t.Fatalf("signed in as %q, want %q: %d %s", got, who, rr.Code, rr.Body.String())
	}
}

func (l *lateCookies) refresh(j *cookieJar) *httptest.ResponseRecorder {
	return serve(http.HandlerFunc(l.h.RefreshToken), j.request(http.MethodPost, "/api/auth/token/refresh", ""))
}

// who is the person a page without any memory opens as: it reads the session,
// refreshes when that names nobody, reads again, and writes something.
func (l *lateCookies) who(j *cookieJar) string {
	l.t.Helper()
	l.served = nil
	read := func() {
		rr := serve(http.HandlerFunc(l.h.Session), j.request(http.MethodGet, "/api/auth/session", ""))
		j.take(rr)
		for _, id := range []string{"alice", "bob"} {
			if strings.Contains(rr.Body.String(), `"id":"`+id+`"`) {
				l.served = append(l.served, id)
			}
		}
	}
	// The write goes first, with exactly the cookies that arrived last.
	serve(l.guarded, j.request(http.MethodPost, "/api/v1/x", ""))
	read()
	j.take(l.refresh(j))
	read()
	serve(l.guarded, j.request(http.MethodPost, "/api/v1/x", ""))
	who := ""
	for _, id := range l.served {
		if who != "" && who != id {
			l.t.Fatalf("one page was served as two people: %v", l.served)
		}
		who = id
	}
	return who
}

func TestLateCookiesNeverBringThePreviousAccountBack(t *testing.T) {
	for _, https := range []bool{false, true} {
		for _, accessRanOut := range []bool{false, true} {
			name := map[bool]string{false: "http", true: "https"}[https] + map[bool]string{false: "", true: ", access cookie ran out"}[accessRanOut]
			t.Run(name, func(t *testing.T) {
				l := newLateCookies(t)
				jar := &cookieJar{https: https, cookies: map[string]string{}}
				l.signedIn(jar, "alice", "password-a")
				if accessRanOut {
					jar.drop("session-token")
				}
				before := jar.copy() // the cookies Alice's requests left with
				late := l.refresh(jar)
				if late.Code != http.StatusOK {
					t.Fatalf("Alice's refresh: %d %s", late.Code, late.Body.String())
				}
				l.signedIn(jar, "bob", "password-b")
				bob := jar.copy()

				// Alice's answer arrives only now, after Bob was confirmed.
				jar.take(late)
				if got := l.who(jar); got != "" {
					t.Fatalf("after Alice's late refresh the browser is %q, want nobody", got)
				}
				// A refresh that left before and is served after Bob's sign-in.
				if rr := l.refresh(before); rr.Code != http.StatusUnauthorized {
					t.Fatalf("Alice's old cookies still refresh: %d", rr.Code)
				}
				// Alice's late answers cost Bob at most the cookies.
				if got := l.who(bob); got != "bob" {
					t.Fatalf("Bob's own session is %q", got)
				}
			})
		}
	}
}

func TestLateSignOutOfThePreviousAccountOnlySignsOut(t *testing.T) {
	l := newLateCookies(t)
	jar := &cookieJar{cookies: map[string]string{}}
	l.signedIn(jar, "alice", "password-a")
	late := serve(http.HandlerFunc(l.h.SignOut), jar.request(http.MethodPost, "/api/auth/signout", ""))
	l.signedIn(jar, "bob", "password-b")
	bob := jar.copy()
	jar.take(late)
	if got := l.who(jar); got != "" {
		t.Fatalf("after a late sign-out the browser is %q, want nobody", got)
	}
	if got := l.who(bob); got != "bob" {
		t.Fatalf("a late sign-out ended Bob's session: %q", got)
	}
}

func TestSignInEndsOnlyThisBrowsersPreviousSession(t *testing.T) {
	l := newLateCookies(t)
	jar, elsewhere := &cookieJar{cookies: map[string]string{}}, &cookieJar{cookies: map[string]string{}}
	l.signedIn(jar, "alice", "password-a")
	l.signedIn(elsewhere, "alice", "password-a")

	if rr := l.signIn(jar, "bob", "wrong"); rr.Header().Get("Set-Cookie") != "" {
		t.Fatalf("a failed sign-in set cookies: %v", rr.Header())
	}
	if got := l.who(jar); got != "alice" {
		t.Fatalf("a failed sign-in left the browser as %q", got)
	}
	first := jar.copy()
	l.signedIn(jar, "alice", "password-a") // the same person again
	if got := l.who(first); got != "" {
		t.Fatalf("the session before the second sign-in is still %q", got)
	}
	if got := l.who(jar); got != "alice" {
		t.Fatalf("the new session is %q", got)
	}
	if got := l.who(elsewhere); got != "alice" {
		t.Fatalf("a sign-in here ended the session elsewhere: %q", got)
	}
}

// An access cookie the server cannot read must not take the refresh cookie with
// it: the next sign-in would no longer see the session it has to end.
func TestUnreadableAccessCookieKeepsTheRefreshCookie(t *testing.T) {
	l := newLateCookies(t)
	jar := &cookieJar{cookies: map[string]string{}}
	l.signedIn(jar, "alice", "password-a")
	jar.cookies["authjs.session-token"] = "unreadable"
	jar.take(serve(http.HandlerFunc(l.h.Session), jar.request(http.MethodGet, "/api/auth/session", "")))
	if jar.cookies["authjs.session-token"] != "" || jar.cookies["authjs.refresh-token"] == "" {
		t.Fatalf("cookies left: %v", jar.cookies)
	}
}

// The old session's refresh and the new sign-in are served at the same time, so
// their transactions commit in either order. The refresh's cookies arrive last.
func TestRefreshRacingASignInNeverBringsThePreviousAccountBack(t *testing.T) {
	l := newLateCookies(t)
	jar := &cookieJar{cookies: map[string]string{}}
	rotated := 0
	for i := 0; i < 20; i++ {
		l.signedIn(jar, "alice", "password-a")
		sent := jar.copy()
		if i%2 == 1 {
			sent.drop("session-token")
		}
		var late, bob *httptest.ResponseRecorder
		var both sync.WaitGroup
		both.Add(2)
		go func() { defer both.Done(); late = l.refresh(sent) }()
		go func() { defer both.Done(); bob = l.signIn(sent, "bob", "password-b") }()
		both.Wait()
		if late.Code == http.StatusOK {
			rotated++
		} else if late.Code != http.StatusUnauthorized {
			t.Fatalf("refresh answered %d %s", late.Code, late.Body.String())
		}
		jar.take(bob)
		own := jar.copy()
		if got := l.who(own); got != "bob" {
			t.Fatalf("round %d: Bob's own cookies open as %q: %d %s", i, got, bob.Code, bob.Body.String())
		}
		jar.take(late)
		if got := l.who(jar); got == "alice" {
			t.Fatalf("round %d: the late refresh brought Alice back", i)
		}
	}
	t.Logf("the refresh committed first in %d of 20 rounds", rotated)
}

func TestSignInTellsAnOutageFromAWrongPassword(t *testing.T) {
	jar := &cookieJar{cookies: map[string]string{}}
	unavailable := func(t *testing.T, rr *httptest.ResponseRecorder) {
		t.Helper()
		if rr.Code != http.StatusServiceUnavailable || len(rr.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("%d %s %v", rr.Code, rr.Body.String(), rr.Header().Values("Set-Cookie"))
		}
	}
	run := func(t *testing.T, l *lateCookies, stmt string) {
		t.Helper()
		if _, err := l.h.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("the account cannot be read", func(t *testing.T) {
		l := newLateCookies(t)
		run(t, l, `ALTER TABLE users RENAME COLUMN locked_until TO locked_until_away`)
		unavailable(t, l.signIn(jar, "alice", "password-a"))
		unavailable(t, l.signIn(jar, "nobody", "password-a"))
		run(t, l, `ALTER TABLE users RENAME COLUMN locked_until_away TO locked_until`)
		l.signedIn(jar.copy(), "alice", "password-a")
	})
	t.Run("the correct password cannot be recorded", func(t *testing.T) {
		l := newLateCookies(t)
		run(t, l, `CREATE TRIGGER fail_reset BEFORE UPDATE OF failed_login_count ON users WHEN NEW.failed_login_count=0 BEGIN SELECT RAISE(ABORT,'disk'); END`)
		unavailable(t, l.signIn(jar, "alice", "password-a"))
	})
	t.Run("a failure only an existing address meets is not told", func(t *testing.T) {
		l := newLateCookies(t)
		run(t, l, `CREATE TRIGGER fail_count BEFORE UPDATE OF failed_login_count ON users BEGIN SELECT RAISE(ABORT,'disk'); END`)
		known, unknown := l.signIn(jar, "alice", "wrong"), l.signIn(jar, "nobody", "wrong")
		if known.Code != unknown.Code || known.Body.String() != unknown.Body.String() {
			t.Fatalf("%d %s, but %d %s", known.Code, known.Body.String(), unknown.Code, unknown.Body.String())
		}
	})
}

// A failure that depends on the stored account must answer and work exactly as
// an address nobody has. Only an outage every address meets may say so.
func TestSignInFailuresDoNotTellWhichAddressesHaveAccounts(t *testing.T) {
	compares, onDummy := 0, 0
	original := bcryptCompareHashAndPassword
	t.Cleanup(func() { bcryptCompareHashAndPassword = original })
	bcryptCompareHashAndPassword = func(hash, password string) error {
		compares++
		if hash == dummyBcryptHash() {
			onDummy++
		}
		return original(hash, password)
	}
	for name, c := range map[string]struct {
		stmts []string
		// The stored hash is offered first and refused without any work.
		compares int
	}{
		"the attempt cannot be reserved": {[]string{`CREATE TRIGGER fail_count BEFORE UPDATE OF failed_login_count ON users BEGIN SELECT RAISE(ABORT,'disk'); END`}, 1},
		"the lock time cannot be read":   {[]string{`UPDATE users SET locked_until='garbage' WHERE id='alice'`}, 1},
		"the stored hash is damaged":     {[]string{`UPDATE users SET hashed_password='$2a$' WHERE id='alice'`}, 2},
		"the account row cannot be read": {[]string{`PRAGMA foreign_keys=OFF`, `UPDATE users SET id=NULL WHERE id='alice'`}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLateCookies(t)
			l.h.db.SetMaxOpenConns(1)
			for _, stmt := range c.stmts {
				if _, err := l.h.db.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			for _, redirect := range []string{"false", "true"} {
				send := func(who string) *httptest.ResponseRecorder {
					compares, onDummy = 0, 0
					r := (&cookieJar{cookies: map[string]string{}}).request(http.MethodPost, "/api/auth/callback/credentials", url.Values{
						"email": {who + "@example.test"}, "password": {"password-a"}, "csrfToken": {"c"}, "redirect": {redirect},
					}.Encode())
					r.Header.Del("Origin") // Without a slot a browser is refused before any account is looked up.
					r.AddCookie(&http.Cookie{Name: l.h.csrfCookieName(r), Value: "c"})
					return serve(http.HandlerFunc(l.h.CallbackCredentials), r)
				}
				unknown := send("nobody")
				if compares != 1 || onDummy != 1 {
					t.Fatalf("an unknown address costs %d compares, %d on the dummy", compares, onDummy)
				}
				known := send("alice")
				if compares != c.compares || onDummy != 1 {
					t.Errorf("redirect=%s: %d compares, %d on the dummy", redirect, compares, onDummy)
				}
				if known.Code != unknown.Code || known.Body.String() != unknown.Body.String() || known.Header().Get("Location") != unknown.Header().Get("Location") || len(known.Header().Values("Set-Cookie")) != 0 {
					t.Errorf("redirect=%s: %d %q %s, but unknown %d %q %s", redirect, known.Code, known.Header().Get("Location"), known.Body.String(), unknown.Code, unknown.Header().Get("Location"), unknown.Body.String())
				}
			}
		})
	}
}
