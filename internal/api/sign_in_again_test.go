package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

// oneBrowser signs people in the way the sign-in page does, in one browser.
type oneBrowser struct {
	t       *testing.T
	h       *NextAuthHandler
	refresh string
}

func (b *oneBrowser) signIn(user string) (sid string) {
	b.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/callback/credentials", nil)
	if b.refresh != "" {
		r.AddCookie(&http.Cookie{Name: "authjs.refresh-token", Value: b.refresh})
	}
	tx, err := b.h.db.BeginTx(b.t.Context(), nil)
	if err != nil {
		b.t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after the commit
	_, refresh, announce, err := b.h.openBrowserSessionTx(r, tx, signinIdentity{userID: user, email: user + "@example.test"}, nil, time.Now())
	if err != nil {
		b.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.t.Fatal(err)
	}
	announce()
	claims, err := b.h.validator.ValidateRefresh(refresh)
	if err != nil {
		b.t.Fatal(err)
	}
	b.refresh = refresh
	return claims.Sid
}

// Signing in again in the same browser keeps the agents the person started
// before it. Signing out of the new session ends them like any of its own.
func TestSignInAgainKeepsEarlierWork(t *testing.T) {
	const revoke = `UPDATE user_sessions SET revoked_at='2027-01-02T00:00:00Z',revoked_reason='logout' WHERE id=?`
	for name, tc := range map[string]struct {
		then func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, first string)
		ends bool
	}{
		"signs in again": {func(_ *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) { b.signIn(f.a.HumanUserID) }, false},
		"after the old session ran out": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, first string) {
			// Time passes without a write, so nothing here may move the counter.
			mustExec(t, f.rig.db, `DROP TRIGGER mooring_epoch_user_sessions_update_old`)
			mustExec(t, f.rig.db, `UPDATE user_sessions SET expires_at='2020-01-01T00:00:00Z' WHERE id=?`, first)
			b.signIn(f.a.HumanUserID)
		}, false},
		"signs in three times": {func(_ *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			b.signIn(f.a.HumanUserID)
			b.signIn(f.a.HumanUserID)
			b.signIn(f.a.HumanUserID)
		}, false},
		"then signs out": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			b.signIn(f.a.HumanUserID)
			mustExec(t, f.rig.db, revoke, b.signIn(f.a.HumanUserID))
		}, true},
		"signs out, then in again": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, first string) {
			mustExec(t, f.rig.db, revoke, first)
			b.signIn(f.a.HumanUserID)
		}, true},
		"signs in, out and in again": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			mustExec(t, f.rig.db, revoke, b.signIn(f.a.HumanUserID))
			b.signIn(f.a.HumanUserID)
		}, true},
		"someone else signs in": {func(_ *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) { b.signIn(f.rig.adminID) }, true},
		"someone else in between": {func(_ *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			b.signIn(f.rig.adminID)
			b.signIn(f.a.HumanUserID)
		}, true},
		"the new session is removed": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			mustExec(t, f.rig.db, `DELETE FROM user_sessions WHERE id=?`, b.signIn(f.a.HumanUserID))
		}, true},
		"the person is suspended": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			b.signIn(f.a.HumanUserID)
			mustExec(t, f.rig.db, `UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`, f.a.HumanUserID)
		}, true},
		"all sessions are revoked": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			b.signIn(f.a.HumanUserID)
			if _, err := sessions.NewDBStore(f.rig.db).RevokeAllForUser(t.Context(), f.a.HumanUserID, sessions.ReasonPasswordChange); err != nil {
				t.Fatal(err)
			}
		}, true},
		"a chain too long": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, _ string) {
			for range 66 {
				b.signIn(f.a.HumanUserID)
			}
		}, true},
		"a chain in a circle": {func(t *testing.T, f *artifactPrincipalFixture, b *oneBrowser, first string) {
			second := b.signIn(f.a.HumanUserID)
			mustExec(t, f.rig.db, `UPDATE user_sessions SET revoked_at='2027-01-02T00:00:00Z',revoked_reason='new_sign_in',replaced_by=? WHERE id=?`, first, second)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArtifactPrincipalFixture(t)
			db, user := f.rig.db, f.a.HumanUserID
			v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
			if err != nil {
				t.Fatal(err)
			}
			b := &oneBrowser{t: t, h: NewNextAuthHandler(db, newTestLogger(), v, sessions.NewDBStore(db))}
			first := b.signIn(user)
			source, err := captureOriginalHumanCredential(t.Context(), db, &AuthUser{ID: user, SessionID: first, CredentialExpiresAt: time.Now().Add(time.Hour)}, AuthKindSession, "")
			if err != nil {
				t.Fatal(err)
			}
			internal := NewInternalHandler(db, "synthetic-master", newTestLogger())
			f.receipt, err = internal.originalHumanChatReceipt(t.Context(), f.a.ChatID, user, nil, source)
			if err != nil || f.receipt == nil {
				t.Fatal(f.receipt, err)
			}
			f.admit(t)
			tc.then(t, f, b, first)
			if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); (err != nil) != tc.ends {
				t.Errorf("the run: %v", err)
			}
			if _, err := f.pages.validateArtifactPrincipalOriginalCredential(withArtifactRunSignIn(t.Context(), &f.a), &f.a, "pages:write"); (err != nil) != tc.ends {
				t.Errorf("the run's sign-in: %v", err)
			}
			if got, err := chataudience.CaptureTrusted(t.Context(), db, f.a.ChatID, user, f.receipt); err != nil || (got == nil) != tc.ends {
				t.Errorf("the message: %v %v", got, err)
			}
			// The old session itself is over in every case.
			if _, err := validateOriginalHumanCredential(t.Context(), db, *source, scopeSelf); err == nil {
				t.Error("the old session still signs the person in")
			}
			other := f.a
			other.RunID = "not-started-by-it"
			if _, err := validateOriginalHumanCredential(withArtifactRunSignIn(t.Context(), &other), db, *source, scopeSelf); err == nil {
				t.Error("the old session serves a run it did not start")
			}
		})
	}
}

// A message that waits for a busy agent still starts after a new sign-in.
func TestWaitingMessageStartsAfterSignInAgain(t *testing.T) {
	for _, out := range []bool{false, true} {
		t.Run(fmt.Sprintf("signed out %t", out), func(t *testing.T) {
			f := newArtifactPrincipalFixture(t)
			db, user := f.rig.db, f.a.HumanUserID
			v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
			if err != nil {
				t.Fatal(err)
			}
			b := &oneBrowser{t: t, h: NewNextAuthHandler(db, newTestLogger(), v, sessions.NewDBStore(db))}
			source, err := captureOriginalHumanCredential(t.Context(), db, &AuthUser{ID: user, SessionID: b.signIn(user), CredentialExpiresAt: time.Now().Add(time.Hour)}, AuthKindSession, "")
			if err != nil {
				t.Fatal(err)
			}
			f.receipt, err = NewInternalHandler(db, "synthetic-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, user, nil, source)
			if err != nil || f.receipt == nil {
				t.Fatal(f.receipt, err)
			}
			if second := b.signIn(user); out {
				mustExec(t, db, `UPDATE user_sessions SET revoked_at='2027-01-02T00:00:00Z',revoked_reason='logout' WHERE id=?`, second)
			}
			if err := f.capture(httptest.NewRequest("POST", "/", nil), f.a.MessageID, f.receipt); (err != nil) != out {
				t.Errorf("start: %v", err)
			}
		})
	}
}
