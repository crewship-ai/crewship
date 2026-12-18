package api

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

func TestSigninConsistencyDrainStepRoundsUp(t *testing.T) {
	for _, tc := range []struct {
		threshold  int
		base, want time.Duration
	}{
		{50, 5 * time.Minute, 6 * time.Second},
		{50, 301 * time.Second, 7 * time.Second},
		{50, 5*time.Minute + time.Nanosecond, 7 * time.Second},
		{17, time.Minute, 4 * time.Second},
		{100, time.Second, time.Second},
	} {
		step := accountDrainStep(tc.threshold, tc.base)
		if step != tc.want {
			t.Fatalf("drain step for %s / %d = %s, want %s", tc.base, tc.threshold, step, tc.want)
		}
		at := time.Now().UTC().Truncate(time.Second)
		last := sql.NullString{String: at.Format(time.RFC3339), Valid: true}
		if drainedLevel(1, last, at.Add(step-time.Second), step) != 1 || drainedLevel(1, last, at.Add(step), step) != 0 {
			t.Fatal("account did not admit its first slot on the rounded boundary")
		}
	}
}

func consistencySignin(h *NextAuthHandler) *httptest.ResponseRecorder {
	body := url.Values{
		"email": {"person@example.com"}, "password": {"initial-password"},
		"csrfToken": {"csrf-test"}, "json": {"true"},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/callback/credentials", strings.NewReader(body.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: h.csrfCookieName(req), Value: "csrf-test"})
	rr := httptest.NewRecorder()
	h.CallbackCredentials(rr, req)
	return rr
}

func assertNoSignin(t *testing.T, h *NextAuthHandler, rr *httptest.ResponseRecorder) {
	t.Helper()
	if len(rr.Result().Cookies()) != 0 {
		t.Fatal("uncommitted sign-in issued cookies")
	}
	var count int
	if err := h.db.QueryRow(`SELECT count(*) FROM user_sessions`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected session rows: %d, %v", count, err)
	}
}

func TestSigninConsistencyPasswordChangeDuringCheck(t *testing.T) {
	// Each hook inserts a password reset at a specific boundary. No sleeps
	// or scheduling assumptions are needed to reproduce the interleavings.
	for _, tc := range []string{"before reservation", "successful compare", "known device mismatch", "comparison error"} {
		t.Run(tc, func(t *testing.T) {
			h, _, _ := covNANewHandler(t)
			const email = "person@example.com"
			id := seedLockoutUser(t, h.db, email, "initial-password")
			now := time.Now().UTC().Truncate(time.Second)
			const address = "192.0.2.1"
			var newTag string
			rotate := func() {
				t.Helper()
				setPasswordForTest(t, h.db, email, "replacement-password")
				// The new password has already accumulated its own failures.
				execOrFatal(t, h.db, `UPDATE users SET failed_login_count = 3, last_failed_login_at = ? WHERE id = ?`,
					now.Format(time.RFC3339), id)
				if err := h.db.QueryRow(`SELECT substr(hashed_password, 8, 22) FROM users WHERE id = ?`, id).Scan(&newTag); err != nil {
					t.Fatal(err)
				}
				sourceLockoutsFor(h.db).recordFailure(id, address, newTag, now, 1, time.Minute)
			}
			original := bcryptCompareHashAndPassword
			t.Cleanup(func() { bcryptCompareHashAndPassword = original })
			bcryptCompareHashAndPassword = func(hash, password string) error {
				err := original(hash, password)
				if hash == dummyBcryptHash() {
					return err
				}
				if tc == "before reservation" {
					t.Fatal("verified a replaced credential after reading a different account version")
				}
				rotate()
				if tc == "comparison error" {
					return bcrypt.ErrHashTooShort
				}
				return err
			}
			switch tc {
			case "successful compare":
				rr := consistencySignin(h)
				if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "CredentialsSignin") {
					t.Fatal("expected the generic sign-in refusal")
				}
				assertNoSignin(t, h, rr)
			default:
				src := ipSource(address)
				switch tc {
				case "before reservation":
					src.Device = func(string, string) string { rotate(); return "" }
				case "known device mismatch":
					src = deviceSource(address, "known")
				}
				_, _, err := checkAndLockoutOnFailFrom(t.Context(), h.db, email, "wrong", now, src)
				if err == nil {
					t.Fatal("unexpected success")
				}
			}
			if newTag == "" || bucketLevel(t, h.db, email) != 3 || !sourceLockoutsFor(h.db).locked(id, address, newTag, now) {
				t.Fatal("late check changed the replacement password's account or source counters")
			}
		})
	}
}

func TestSigninConsistencyWriterFailuresReleaseReservation(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
	}{
		{"reset failed", `BEFORE UPDATE OF failed_login_count ON users WHEN NEW.failed_login_count = 0
			BEGIN SELECT RAISE(FAIL, 'reset failed'); END`},
		{"session ignored", `BEFORE INSERT ON user_sessions BEGIN SELECT RAISE(IGNORE); END`},
		{"password changed during insert", `AFTER INSERT ON user_sessions
			BEGIN UPDATE users SET hashed_password = NULL WHERE id = NEW.user_id; END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, store := covNANewHandler(t)
			n := &recordingNotifier{}
			h.sessions = newNotifyingSessionStore(store, n)
			seedLockoutUser(t, h.db, "person@example.com", "initial-password")
			execOrFatal(t, h.db, "CREATE TRIGGER interrupt_signin "+tc.trigger)
			rr := consistencySignin(h)
			assertNoSignin(t, h, rr)
			if len(n.sessions)+len(n.users) != 0 {
				t.Fatal("rollback emitted revocation notifications")
			}
			s := sourceLockoutsFor(h.db)
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, e := range s.entries {
				if e.pending != 0 {
					t.Fatalf("failed writer left %d checks pending", e.pending)
				}
			}
		})
	}
}

func TestSigninConsistencyUntrackedDeviceUsesAccountLimit(t *testing.T) {
	db := setupTestDB(t)
	defer sourceLockoutsByDB.Delete(db)
	const email = "person@example.com"
	id := seedLockoutUser(t, db, email, "initial-password")
	threshold, _ := lockoutSettings()
	now := time.Now().UTC().Truncate(time.Second)
	s := sourceLockoutsFor(db)
	s.lastPrune = now
	live := &sourceLockoutEntry{pending: 1, lastFail: now}
	for i := 0; i < sourceLockoutMaxEntries; i++ {
		s.entries[strconv.Itoa(i)] = live
	}
	execOrFatal(t, db, `UPDATE users SET failed_login_count = ?, last_failed_login_at = ? WHERE id = ?`,
		threshold, now.Format(time.RFC3339), id)
	src := deviceSource("192.0.2.45", "known")
	if _, _, err := checkAndLockoutOnFailFrom(t.Context(), db, email, "initial-password", now, src); !errors.Is(err, ErrAccountLocked) {
		t.Fatalf("full account admitted an untracked device: %v", err)
	}
	execOrFatal(t, db, `UPDATE users SET failed_login_count = 0 WHERE id = ?`, id)
	if _, _, err := checkAndLockoutOnFailFrom(t.Context(), db, email, "initial-password", now, src); err != nil {
		t.Fatalf("available account slot refused: %v", err)
	}
}

func TestSigninConsistencyCommittedIdentityAndNotifications(t *testing.T) {
	h, v, store := covNANewHandler(t)
	notify := &recordingNotifier{}
	h.sessions = newNotifyingSessionStore(store, notify)
	const email = "Person@example.com"
	id := seedLockoutUser(t, h.db, email, "initial-password")
	rr := consistencySignin(h)
	var sid, device string
	for _, c := range rr.Result().Cookies() {
		switch c.Name {
		case "authjs.session-token", "__Secure-authjs.session-token":
			claims, err := v.ValidateAccess(c.Value)
			if err != nil || claims.ID != id || claims.Email != email {
				t.Fatal("token lost the resolved account identity")
			}
			sid = claims.Sid
		case loginDeviceCookie, loginDeviceCookieSecure:
			device = c.Value
		}
	}
	var tag string
	if err := h.db.QueryRow(`SELECT substr(hashed_password, 8, 22) FROM users WHERE id = ?`, id).Scan(&tag); err != nil {
		t.Fatal(err)
	}
	if sid == "" || v.LoginDeviceID(device, id, tag, time.Now()) == "" || len(notify.sessions)+len(notify.users) != 0 {
		t.Fatal("committed sign-in lost its device binding or sent a revocation")
	}
	if err := h.sessions.Revoke(t.Context(), sid, sessions.ReasonLogout); err != nil {
		t.Fatal(err)
	}
	if len(notify.sessions) != 1 || notify.sessions[0] != sid || len(notify.users) != 0 {
		t.Fatal("session revocation notification changed")
	}
}
