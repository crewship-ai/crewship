package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// The refresh reuse grace (sessions.RefreshReuseGrace): two tabs of one
// browser share the refresh cookie and refresh at the same moment. The
// second request carries the token the first just rotated away. Before the
// grace that was answered as theft and every tab was signed out. These tests
// pin both halves: the race keeps the session, and every other reuse still
// revokes it.

const graceUA = "Mozilla/5.0 (grace-test)"

// graceRefresh posts a refresh carrying token from the given user agent. The
// address is httptest's fixed RemoteAddr, so two calls with the same ua are
// the same client.
func graceRefresh(rig *refreshTestRig, token, ua string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "http://"+rig.hostName+"/api/auth/token/refresh", nil)
	req.Host = rig.hostName
	req.Header.Set("Origin", "http://"+rig.hostName)
	req.Header.Set("User-Agent", ua)
	req.AddCookie(&http.Cookie{Name: "authjs.refresh-token", Value: token})
	rr := httptest.NewRecorder()
	rig.h.RefreshToken(rr, req)
	return rr
}

// issuedRefresh returns the refresh token a 200 response set and its jti.
func issuedRefresh(t *testing.T, rig *refreshTestRig, rr *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("refresh status = %d (body: %s), want 200", rr.Code, rr.Body.String())
	}
	cookies := parseSetCookies(rr.Result().Cookies())
	token := cookies["authjs.refresh-token"]
	if token == "" {
		t.Fatal("no refresh cookie on a 200 refresh")
	}
	if cookies["authjs.session-token"] == "" {
		t.Fatal("no access cookie on a 200 refresh")
	}
	claims, err := rig.v.ValidateRefresh(token)
	if err != nil {
		t.Fatalf("issued refresh does not validate: %v", err)
	}
	if claims.Sid != rig.sessID || claims.ID != rig.userID {
		t.Fatalf("issued refresh for sid=%q user=%q, want sid=%q user=%q", claims.Sid, claims.ID, rig.sessID, rig.userID)
	}
	return token, claims.Jti
}

func requireRevokedResponse(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d (body: %s), want 401", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "session_revoked") {
		t.Fatalf("body = %q, want session_revoked", rr.Body.String())
	}
	if got := parseSetCookies(rr.Result().Cookies())["authjs.refresh-token"]; got != "" {
		t.Fatal("a rejected refresh must not hand out a refresh token")
	}
}

func requireSessionRevoked(t *testing.T, rig *refreshTestRig) *sessions.Session {
	t.Helper()
	sess, err := rig.store.Get(context.Background(), rig.sessID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.RevokedAt == nil {
		t.Fatal("session should be revoked")
	}
	return sess
}

func graceUses(t *testing.T, rig *refreshTestRig) int {
	t.Helper()
	var n int
	if err := rig.h.db.QueryRow(`SELECT refresh_grace_uses FROM user_sessions WHERE id = ?`, rig.sessID).Scan(&n); err != nil {
		t.Fatalf("read refresh_grace_uses: %v", err)
	}
	return n
}

// Three tabs refresh with the same cookie at once: exactly one rotates, the
// others are answered from the grace with the same current jti, and the
// session stays alive and keeps rotating afterwards.
func TestRefreshGrace_ConcurrentRefreshSharesOneToken(t *testing.T) {
	rig := newRefreshRig(t)
	const tabs = 3
	results := make([]*httptest.ResponseRecorder, tabs)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i] = graceRefresh(rig, rig.refresh, graceUA)
		}()
	}
	close(start)
	wg.Wait()

	var tokens []string
	var jti string
	for i, rr := range results {
		token, got := issuedRefresh(t, rig, rr)
		if i == 0 {
			jti = got
		} else if got != jti {
			t.Fatalf("tab %d got jti %q, tab 0 got %q: the tabs must converge on one token", i, got, jti)
		}
		tokens = append(tokens, token)
	}

	sess, err := rig.store.Get(context.Background(), rig.sessID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.RevokedAt != nil {
		t.Fatalf("session revoked (%s) by a same-client race", sess.RevokedReason)
	}
	if sess.CurrentRefreshJti != jti {
		t.Fatalf("current_refresh_jti = %q, want the jti every tab received (%q)", sess.CurrentRefreshJti, jti)
	}
	if got := graceUses(t, rig); got != tabs-1 {
		t.Fatalf("refresh_grace_uses = %d, want %d (one rotation, the rest from the grace)", got, tabs-1)
	}

	// The shared token is a normal member of the chain: it rotates on.
	_, next := issuedRefresh(t, rig, graceRefresh(rig, tokens[tabs-1], graceUA))
	if next == jti {
		t.Fatal("the next refresh must rotate to a new jti")
	}
}

// The just-consumed token after the window is theft again.
func TestRefreshGrace_ReuseAfterWindowRevokes(t *testing.T) {
	rig := newRefreshRig(t)
	rotated, _ := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))

	rig.store.SetClock(func() time.Time { return time.Now().Add(sessions.RefreshReuseGrace + time.Second) })
	requireRevokedResponse(t, graceRefresh(rig, rig.refresh, graceUA))
	requireSessionRevoked(t, rig)

	// The rightful holder of the rotated token is signed out too: the
	// session is gone, exactly as before the grace existed.
	requireRevokedResponse(t, graceRefresh(rig, rotated, graceUA))
}

// After sign-out, neither the consumed nor the current token refreshes, even
// inside the window, and the sign-out stays the recorded reason.
func TestRefreshGrace_ReuseAfterLogoutStaysRevoked(t *testing.T) {
	rig := newRefreshRig(t)
	rotated, _ := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	if err := rig.store.Revoke(context.Background(), rig.sessID, sessions.ReasonLogout); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	requireRevokedResponse(t, graceRefresh(rig, rig.refresh, graceUA))
	requireRevokedResponse(t, graceRefresh(rig, rotated, graceUA))
	if sess := requireSessionRevoked(t, rig); sess.RevokedReason != sessions.ReasonLogout {
		t.Fatalf("revoked_reason = %q, want %q", sess.RevokedReason, sessions.ReasonLogout)
	}
}

// Only the token the LAST rotation consumed is in grace. One rotated past
// twice is theft even inside the window.
func TestRefreshGrace_OlderTokenRevokes(t *testing.T) {
	rig := newRefreshRig(t)
	first, _ := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	issuedRefresh(t, rig, graceRefresh(rig, first, graceUA))

	requireRevokedResponse(t, graceRefresh(rig, rig.refresh, graceUA))
	requireSessionRevoked(t, rig)
}

// The grace answers the client that rotated. Another client presenting the
// consumed token inside the window is theft.
func TestRefreshGrace_OtherClientRevokes(t *testing.T) {
	rig := newRefreshRig(t)
	issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))

	requireRevokedResponse(t, graceRefresh(rig, rig.refresh, "curl/8.0 (other client)"))
	requireSessionRevoked(t, rig)
}

// A direct connection and the same browser arriving through the configured
// proxy chain must resolve to the same address for both grace and logging.
func TestRefreshGrace_TrustedClientAddress(t *testing.T) {
	rig := newRefreshRig(t)
	withTrustedProxyCIDRs(t, parseTrustedProxies("10.0.0.5"))
	now := time.Now()
	rig.store.SetClock(func() time.Time { return now })
	var logs strings.Builder
	rig.h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	refresh := func(remote, forwarded string) *httptest.ResponseRecorder {
		req, rr := rig.post(t)
		req.RemoteAddr = remote
		req.Header.Set("User-Agent", graceUA)
		req.Header.Set("X-Forwarded-For", forwarded)
		rig.h.RefreshToken(rr, req)
		return rr
	}

	_, current := issuedRefresh(t, rig, refresh("192.0.2.1:1234", "198.51.100.1"))
	_, again := issuedRefresh(t, rig, refresh("127.0.0.1:4321", "198.51.100.2, 192.0.2.1, 10.0.0.5"))
	if current != again || graceUses(t, rig) != 1 {
		t.Fatal("the same client should receive the current refresh token")
	}
	if !strings.Contains(logs.String(), "event=refresh_reuse_grace") || !strings.Contains(logs.String(), "ip=192.0.2.1") {
		t.Fatalf("unexpected grace event: %s", logs.String())
	}

	logs.Reset()
	requireRevokedResponse(t, refresh("192.0.2.2:5678", "192.0.2.1"))
	requireSessionRevoked(t, rig)
	if !strings.Contains(logs.String(), "event=refresh_replay_revoke") || !strings.Contains(logs.String(), "ip=192.0.2.2") {
		t.Fatalf("unexpected revocation event: %s", logs.String())
	}
}

// One rotation answers at most RefreshReuseGraceMaxUses reuses; a stream of
// replays beyond that is not a tab race.
func TestRefreshGrace_UsesAreCapped(t *testing.T) {
	rig := newRefreshRig(t)
	issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	for range sessions.RefreshReuseGraceMaxUses {
		issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	}
	requireRevokedResponse(t, graceRefresh(rig, rig.refresh, graceUA))
	requireSessionRevoked(t, rig)
}

// The grace never revives a session past its absolute expiry.
func TestRefreshGrace_ExpiredSessionNotExtended(t *testing.T) {
	rig := newRefreshRig(t)
	issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if _, err := rig.h.db.Exec(`UPDATE user_sessions SET expires_at = ? WHERE id = ?`, past, rig.sessID); err != nil {
		t.Fatalf("expire session: %v", err)
	}

	rr := graceRefresh(rig, rig.refresh, graceUA)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
	if got := parseSetCookies(rr.Result().Cookies())["authjs.refresh-token"]; got != "" {
		t.Fatal("an expired session must not get a refresh token from the grace")
	}
	sess, err := rig.store.Get(context.Background(), rig.sessID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.ExpiresAt.After(time.Now()) {
		t.Fatalf("expires_at moved to %s", sess.ExpiresAt)
	}
}

// The session is active at the handler's initial check but expires by the
// time the transaction acquires the write lock. Neither the current nor
// the just-consumed token should issue cookies or trigger a replay event.
func TestRefreshGrace_StoreRefusesExpiredSession(t *testing.T) {
	rig := newRefreshRig(t)
	sess, err := rig.store.Get(t.Context(), rig.sessID)
	if err != nil {
		t.Fatal(err)
	}
	rig.store.SetClock(func() time.Time { return sess.ExpiresAt.Add(-time.Millisecond) })
	rotated, current := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	rig.store.SetClock(func() time.Time { return sess.ExpiresAt })
	for _, token := range []string{rotated, rig.refresh} {
		rr := graceRefresh(rig, token, graceUA)
		if rr.Code != http.StatusUnauthorized || !strings.Contains(rr.Body.String(), "session_expired") {
			t.Fatalf("status = %d (%s), want 401 session_expired", rr.Code, rr.Body.String())
		}
		cookies := parseSetCookies(rr.Result().Cookies())
		if cookies["authjs.refresh-token"] != "" || cookies["authjs.session-token"] != "" {
			t.Fatal("issued cookies after expiry")
		}
	}
	after, err := rig.store.Get(t.Context(), rig.sessID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CurrentRefreshJti != current || after.RevokedAt != nil || graceUses(t, rig) != 0 {
		t.Fatal("expiry changed the session's rotation or revocation state")
	}
}

// Production wraps the store in notifyingSessionStore (router.go). The grace
// must survive that decoration, or every deployment with live sockets would
// silently fall back to the strict rotation.
func TestRefreshGrace_ThroughNotifyingStore(t *testing.T) {
	rig := newRefreshRig(t)
	notifier := &recordingNotifier{}
	rig.h.sessions = newNotifyingSessionStore(rig.store, notifier)
	if _, ok := rig.h.sessions.(sessions.RefreshGraceRotator); !ok {
		t.Fatal("notifyingSessionStore must forward the refresh reuse grace")
	}

	_, jti := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	_, again := issuedRefresh(t, rig, graceRefresh(rig, rig.refresh, graceUA))
	if again != jti {
		t.Fatalf("grace through the decorator gave jti %q, want %q", again, jti)
	}
	if len(notifier.sessions) != 0 {
		t.Fatalf("a grace reuse must not revoke: notified %v", notifier.sessions)
	}
}
