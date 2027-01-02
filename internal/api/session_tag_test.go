package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

type taggedSession struct{ id, access, refresh, tag string }

// tagFixture has two live sessions of one account: a tag names the session, so
// the account alone must not be enough.
func tagFixture(t *testing.T) (*NextAuthHandler, sessions.Store, http.Handler, *int, taggedSession, taggedSession) {
	t.Helper()
	h, v, store, userID := newIdentityHandler(t)
	open := func() taggedSession {
		s, err := store.Create(t.Context(), userID, "test", "127.0.0.1", auth.RefreshTokenTTL)
		if err != nil {
			t.Fatal(err)
		}
		access, err := v.IssueAccessToken(userID, s.ID, "n", "e@example.test")
		if err != nil {
			t.Fatal(err)
		}
		refresh, err := v.IssueRefreshToken(userID, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		return taggedSession{s.ID, access, refresh, v.SessionTag(s.ID)}
	}
	ran := 0
	guarded := NewAuthMiddleware(v, store, h.db, h.logger).RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ran++
		w.WriteHeader(http.StatusNoContent)
	}))
	return h, store, guarded, &ran, open(), open()
}

func tagRequest(method, path string, s taggedSession, tags ...string) *http.Request {
	r := httptest.NewRequest(method, "http://example.test"+path, nil)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Accept", "application/json")
	r.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: s.access})
	r.AddCookie(&http.Cookie{Name: "authjs.refresh-token", Value: s.refresh})
	for _, tag := range tags {
		r.Header.Add(sessionTagHeader, tag)
	}
	return r
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	return rr
}

func wantSessionChanged(t *testing.T, what string, rr *httptest.ResponseRecorder) {
	t.Helper()
	var body map[string]string
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != http.StatusConflict || body["code"] != "session_changed" || body["error"] != "session_changed" {
		t.Fatalf("%s: got %d %s, want 409 session_changed", what, rr.Code, rr.Body.String())
	}
	if rr.Header().Get(sessionTagHeader) != "changed" {
		t.Fatalf("%s: the page cannot tell this from an ordinary conflict", what)
	}
	if got := rr.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("%s: a refused request changed cookies: %v", what, got)
	}
	if rr.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("%s: the refusal looks like an ended session", what)
	}
}

func TestSessionTagStopsARequestOfAnotherSessionBeforeItRuns(t *testing.T) {
	_, store, guarded, ran, a, b := tagFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		wantSessionChanged(t, method, serve(guarded, tagRequest(method, "/api/v1/x", b, a.tag)))
	}
	wantSessionChanged(t, "empty tag", serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", b, "")))
	wantSessionChanged(t, "two tags", serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", b, b.tag, a.tag)))
	if err := store.Revoke(t.Context(), b.id, sessions.ReasonLogout); err != nil {
		t.Fatal(err)
	}
	wantSessionChanged(t, "ended other session", serve(guarded, tagRequest(http.MethodGet, "/api/v1/x", b, a.tag)))
	if *ran != 0 {
		t.Fatalf("the handler ran %d times for a refused request", *ran)
	}
	if rr := serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", a, a.tag)); rr.Code != http.StatusNoContent {
		t.Fatalf("own session: %d %s", rr.Code, rr.Body.String())
	}
	if rr := serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", a)); rr.Code != http.StatusNoContent {
		t.Fatalf("a page from before the tag: %d", rr.Code)
	}
	bearer := httptest.NewRequest(http.MethodPost, "/api/v1/x", nil)
	bearer.Header.Set("Authorization", "Bearer "+a.access)
	bearer.Header.Set(sessionTagHeader, b.tag)
	if rr := serve(guarded, bearer); rr.Code != http.StatusNoContent || *ran != 3 {
		t.Fatalf("a token chosen for the request: %d, ran %d", rr.Code, *ran)
	}
}

func TestSessionTagStopsARefreshOfAnotherSessionBeforeItRotates(t *testing.T) {
	h, store, _, _, a, b := tagFixture(t)
	refresh := http.HandlerFunc(h.RefreshToken)
	before, err := store.Get(t.Context(), b.id)
	if err != nil {
		t.Fatal(err)
	}
	wantSessionChanged(t, "refresh", serve(refresh, tagRequest(http.MethodPost, "/api/auth/token/refresh", b, a.tag)))
	after, err := store.Get(t.Context(), b.id)
	if err != nil {
		t.Fatal(err)
	}
	if before.CurrentRefreshJti != after.CurrentRefreshJti || !after.LastUsedAt.Equal(before.LastUsedAt) || after.RevokedAt != nil {
		t.Fatalf("the refused refresh changed the session: %+v -> %+v", before, after)
	}

	rr := serve(refresh, tagRequest(http.MethodPost, "/api/auth/token/refresh", b, b.tag))
	if rr.Code != http.StatusOK {
		t.Fatalf("own refresh: %d %s", rr.Code, rr.Body.String())
	}
	// The renewed session is still the one the page knows.
	next := tagRequest(http.MethodGet, "/api/auth/session", taggedSession{})
	next.Header.Del("Cookie")
	for _, c := range rr.Result().Cookies() {
		next.AddCookie(c)
	}
	if got := sessionTagOf(t, h, next); got != b.tag {
		t.Fatalf("tag after a refresh = %q, want %q", got, b.tag)
	}

	// An ended session of another tab: its cookies are not this page's to clear.
	if err := store.Revoke(t.Context(), b.id, sessions.ReasonLogout); err != nil {
		t.Fatal(err)
	}
	wantSessionChanged(t, "refresh of an ended session", serve(refresh, tagRequest(http.MethodPost, "/api/auth/token/refresh", b, a.tag)))
}

func TestSessionTagStopsASignOutOfAnotherSession(t *testing.T) {
	h, store, _, _, a, b := tagFixture(t)
	out := http.HandlerFunc(h.SignOut)
	active := func() bool {
		s, err := store.Get(t.Context(), b.id)
		return err == nil && s.RevokedAt == nil
	}
	wantSessionChanged(t, "sign-out", serve(out, tagRequest(http.MethodPost, "/api/auth/signout", b, a.tag)))
	onlyRefresh := tagRequest(http.MethodPost, "/api/auth/signout", taggedSession{access: "x", refresh: b.refresh}, a.tag)
	wantSessionChanged(t, "sign-out after the access cookie ran out", serve(out, onlyRefresh))
	if !active() {
		t.Fatal("a refused sign-out ended the other session")
	}
	nobody := tagRequest(http.MethodPost, "/api/auth/signout", b, a.tag)
	nobody.Header.Del("Cookie")
	if rr := serve(out, nobody); rr.Code != http.StatusOK {
		t.Fatalf("sign-out without a session: %d", rr.Code)
	}
	if rr := serve(out, tagRequest(http.MethodPost, "/api/auth/signout", b, b.tag)); rr.Code != http.StatusOK || active() {
		t.Fatalf("own sign-out: %d, still active %v", rr.Code, active())
	}
}

func sessionTagOf(t *testing.T, h *NextAuthHandler, r *http.Request) string {
	t.Helper()
	rr := serve(http.HandlerFunc(h.Session), r)
	var body struct {
		Tag string `json:"session_tag"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("session answer %d: %v", rr.Code, err)
	}
	return body.Tag
}

func TestSessionAnswerTellsThePageItsTag(t *testing.T) {
	h, _, _, _, a, b := tagFixture(t)
	if got := sessionTagOf(t, h, tagRequest(http.MethodGet, "/api/auth/session", a)); got == "" || got != a.tag {
		t.Fatalf("tag = %q, want %q", got, a.tag)
	}
	if a.tag == b.tag {
		t.Fatal("two sign-ins of one account have the same tag")
	}
}

// The cookies can be of two sessions: an answer to the one before arrived late.
func TestMixedCookiesKeepTheOtherLiveSession(t *testing.T) {
	names := func(rr *httptest.ResponseRecorder) (cleared []string) {
		for _, c := range rr.Result().Cookies() {
			if c.MaxAge < 0 && !strings.HasPrefix(c.Name, "__Secure-") {
				cleared = append(cleared, c.Name)
			}
		}
		return cleared
	}
	for _, gone := range []string{"revoked", "deleted"} {
		t.Run(gone, func(t *testing.T) {
			h, store, _, _, a, b := tagFixture(t)
			end := func(id string) {
				t.Helper()
				if gone == "revoked" {
					if err := store.Revoke(t.Context(), id, sessions.ReasonLogout); err != nil {
						t.Fatal(err)
					}
				} else if _, err := h.db.Exec(`DELETE FROM user_sessions WHERE id=?`, id); err != nil {
					t.Fatal(err)
				}
			}
			end(a.id)
			deadAccess := taggedSession{access: a.access, refresh: b.refresh}
			rr := serve(http.HandlerFunc(h.Session), tagRequest(http.MethodGet, "/api/auth/session", deadAccess))
			if got := names(rr); !slices.Equal(got, []string{"authjs.session-token"}) {
				t.Fatalf("an ended access session cleared %v", got)
			}
			deadRefresh := taggedSession{access: b.access, refresh: a.refresh}
			rr = serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", deadRefresh))
			if got := names(rr); rr.Code != http.StatusUnauthorized || !slices.Equal(got, []string{"authjs.refresh-token"}) {
				t.Fatalf("an ended refresh session: %d cleared %v", rr.Code, got)
			}
			for _, mixed := range []taggedSession{deadAccess, deadRefresh} {
				for _, tag := range []string{a.tag, b.tag} {
					wantSessionChanged(t, "sign-out", serve(http.HandlerFunc(h.SignOut), tagRequest(http.MethodPost, "/api/auth/signout", mixed, tag)))
					wantSessionChanged(t, "refresh", serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", mixed, tag)))
				}
			}
			// Renewing the live one makes the pair whole again.
			if rr := serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", deadAccess)); rr.Code != http.StatusOK {
				t.Fatalf("the live session no longer refreshes: %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestTwoLiveSessionsInTheCookiesAreBothLeftAlone(t *testing.T) {
	h, store, _, _, a, b := tagFixture(t)
	for _, mixed := range []taggedSession{{access: a.access, refresh: b.refresh}, {access: b.access, refresh: a.refresh}} {
		for _, tag := range []string{a.tag, b.tag} {
			wantSessionChanged(t, "sign-out", serve(http.HandlerFunc(h.SignOut), tagRequest(http.MethodPost, "/api/auth/signout", mixed, tag)))
			wantSessionChanged(t, "refresh", serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", mixed, tag)))
		}
	}
	for _, s := range []taggedSession{a, b} {
		if row, err := store.Get(t.Context(), s.id); err != nil || row.RevokedAt != nil || row.CurrentRefreshJti != "" {
			t.Fatalf("a refused request changed a session: %+v %v", row, err)
		}
	}
}

// Which of the two is meant is unknown, so asking who is signed in must end with
// nobody, never with one of them chosen by the order of the cookies.
func TestTwoLiveSessionsInOneBrowserEndWithNobody(t *testing.T) {
	for _, accessIsA := range []bool{true, false} {
		h, store, guarded, ran, a, b := tagFixture(t)
		mixed := taggedSession{access: a.access, refresh: b.refresh}
		if !accessIsA {
			mixed = taggedSession{access: b.access, refresh: a.refresh}
		}
		rr := serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", mixed))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("access is A %v: refresh chose a person: %d %s", accessIsA, rr.Code, rr.Body.String())
		}
		for _, c := range rr.Result().Cookies() {
			if c.MaxAge >= 0 || c.Value != "" {
				t.Fatalf("a cookie was kept: %s", c.Name)
			}
		}
		for _, s := range []taggedSession{a, b} {
			if row, err := store.Get(t.Context(), s.id); err != nil || row.RevokedAt == nil {
				t.Fatalf("a session goes on: %+v %v", row, err)
			}
			// Also when one of the old answers still arrives.
			if tag := sessionTagOf(t, h, tagRequest(http.MethodGet, "/api/auth/session", s)); tag != "" {
				t.Fatal("an ended session still names a person")
			}
			if rr := serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", s)); rr.Code != http.StatusUnauthorized {
				t.Fatalf("a write went through: %d", rr.Code)
			}
		}
		if *ran != 0 {
			t.Fatalf("%d writes ran", *ran)
		}
	}
}

type noteRevoked struct{ ids []string }

func (n *noteRevoked) NotifySessionRevoked(id string) { n.ids = append(n.ids, id) }
func (n *noteRevoked) NotifyUserRevoked(string)       {}

// A failure between the two must not leave one session as the only choice.
func TestTwoLiveSessionsEndTogetherOrNotAtAll(t *testing.T) {
	for _, failing := range []int{0, 1} {
		h, store, _, _, a, b := tagFixture(t)
		told := &noteRevoked{}
		h.sessions = newNotifyingSessionStore(store, told)
		pair := []taggedSession{a, b}
		if _, err := h.db.Exec(`CREATE TRIGGER fail_end BEFORE UPDATE OF revoked_at ON user_sessions WHEN NEW.id='` + pair[failing].id + `' BEGIN SELECT RAISE(ABORT,'disk'); END`); err != nil {
			t.Fatal(err)
		}
		refresh := func() *httptest.ResponseRecorder {
			return serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", taggedSession{access: a.access, refresh: b.refresh}))
		}
		rr := refresh()
		if rr.Code != http.StatusInternalServerError || len(rr.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("failed end: %d %v", rr.Code, rr.Header().Values("Set-Cookie"))
		}
		for _, s := range pair {
			if row, err := store.Get(t.Context(), s.id); err != nil || row.RevokedAt != nil {
				t.Fatalf("only one of the two ended: %+v %v", row, err)
			}
		}
		if len(told.ids) != 0 {
			t.Fatalf("announced before the commit: %v", told.ids)
		}
		if _, err := h.db.Exec(`DROP TRIGGER fail_end`); err != nil {
			t.Fatal(err)
		}
		if rr := refresh(); rr.Code != http.StatusUnauthorized {
			t.Fatalf("repeat: %d %s", rr.Code, rr.Body.String())
		}
		for _, s := range pair {
			if row, err := store.Get(t.Context(), s.id); err != nil || row.RevokedAt == nil {
				t.Fatalf("a session goes on: %+v %v", row, err)
			}
		}
		if len(told.ids) != 2 {
			t.Fatalf("announced %v", told.ids)
		}
	}
}

func TestUnreadableRefreshCookieKeepsTheAccessCookie(t *testing.T) {
	h, _, guarded, _, a, _ := tagFixture(t)
	rr := serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", taggedSession{access: a.access, refresh: "unreadable"}))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rr.Code)
	}
	cleared := 0
	for _, c := range rr.Result().Cookies() {
		if !strings.HasSuffix(c.Name, "authjs.refresh-token") {
			t.Fatalf("cleared %s", c.Name)
		}
		cleared++
	}
	if cleared == 0 {
		t.Fatal("the unreadable cookie stays")
	}
	if rr := serve(guarded, tagRequest(http.MethodPost, "/api/v1/x", a)); rr.Code != http.StatusNoContent {
		t.Fatalf("the live session: %d", rr.Code)
	}
}

// An older page signs out: every session that loses its cookie ends.
func TestUntaggedSignOutEndsBothSessionsItClears(t *testing.T) {
	h, store, _, _, a, b := tagFixture(t)
	if rr := serve(http.HandlerFunc(h.SignOut), tagRequest(http.MethodPost, "/api/auth/signout", taggedSession{access: a.access, refresh: b.refresh})); rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	for _, s := range []taggedSession{a, b} {
		if row, err := store.Get(t.Context(), s.id); err != nil || row.RevokedAt == nil {
			t.Fatalf("a session without cookies goes on: %+v %v", row, err)
		}
	}
}

// A store failure says nothing about the session: nobody is signed out by it,
// and nobody is told they were.
func TestStoreFailureKeepsCookiesOnRefreshAndSignOut(t *testing.T) {
	for _, c := range []struct {
		name, path, column string
		ok                 int
	}{
		{"refresh", "/api/auth/token/refresh", "current_refresh_jti", http.StatusOK},
		{"sign-out", "/api/auth/signout", "revoked_at", http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, store, _, _, a, _ := tagFixture(t)
			serveIt := func() *httptest.ResponseRecorder {
				handler := h.RefreshToken
				if c.name == "sign-out" {
					handler = h.SignOut
				}
				return serve(http.HandlerFunc(handler), tagRequest(http.MethodPost, c.path, a))
			}
			if _, err := h.db.Exec(`CREATE TRIGGER fail_store BEFORE UPDATE OF ` + c.column + ` ON user_sessions BEGIN SELECT RAISE(ABORT,'disk'); END`); err != nil {
				t.Fatal(err)
			}
			rr := serveIt()
			if rr.Code != http.StatusServiceUnavailable || len(rr.Header().Values("Set-Cookie")) != 0 {
				t.Fatalf("store failure: %d %v", rr.Code, rr.Header().Values("Set-Cookie"))
			}
			if row, err := store.Get(t.Context(), a.id); err != nil || row.RevokedAt != nil {
				t.Fatalf("session: %+v %v", row, err)
			}
			if _, err := h.db.Exec(`DROP TRIGGER fail_store`); err != nil {
				t.Fatal(err)
			}
			if rr := serveIt(); rr.Code != c.ok {
				t.Fatalf("repeat: %d %s", rr.Code, rr.Body.String())
			}
			row, err := store.Get(t.Context(), a.id)
			if err != nil || (row.RevokedAt != nil) != (c.name == "sign-out") {
				t.Fatalf("after the repeat: %+v %v", row, err)
			}
		})
	}
}

// Only a missing or suspended account ends the session. Not being able to read
// it, or to end the session, changes nothing.
func TestRefreshTellsAMissingAccountFromAStoreFailure(t *testing.T) {
	const noEnd = `CREATE TRIGGER fail_end BEFORE UPDATE OF revoked_at ON user_sessions BEGIN SELECT RAISE(ABORT,'disk'); END`
	for _, c := range []struct {
		name          string
		before, after string
		repeat        int
	}{
		{"account cannot be read", `ALTER TABLE users RENAME COLUMN suspended_at TO suspended_away`, `ALTER TABLE users RENAME COLUMN suspended_away TO suspended_at`, http.StatusOK},
		{"suspended, session cannot be ended", `UPDATE users SET suspended_at='2026-01-01T00:00:00Z'; ` + noEnd, `DROP TRIGGER fail_end`, http.StatusUnauthorized},
		{"token used before, session cannot be ended", `UPDATE user_sessions SET current_refresh_jti='later-'||id; ` + noEnd, `DROP TRIGGER fail_end`, http.StatusUnauthorized},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, store, _, _, a, _ := tagFixture(t)
			refresh := func() *httptest.ResponseRecorder {
				return serve(http.HandlerFunc(h.RefreshToken), tagRequest(http.MethodPost, "/api/auth/token/refresh", a))
			}
			if _, err := h.db.Exec(c.before); err != nil {
				t.Fatal(err)
			}
			rr := refresh()
			if rr.Code != http.StatusServiceUnavailable || len(rr.Header().Values("Set-Cookie")) != 0 {
				t.Fatalf("store failure: %d %v", rr.Code, rr.Header().Values("Set-Cookie"))
			}
			if row, err := store.Get(t.Context(), a.id); err != nil || row.RevokedAt != nil {
				t.Fatalf("session: %+v %v", row, err)
			}
			if _, err := h.db.Exec(c.after); err != nil {
				t.Fatal(err)
			}
			if rr := refresh(); rr.Code != c.repeat {
				t.Fatalf("repeat: %d %s", rr.Code, rr.Body.String())
			}
			if row, err := store.Get(t.Context(), a.id); err != nil || (row.RevokedAt != nil) != (c.repeat != http.StatusOK) {
				t.Fatalf("after the repeat: %+v %v", row, err)
			}
		})
	}
}
