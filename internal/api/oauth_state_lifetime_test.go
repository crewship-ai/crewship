package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// Both spellings oauth_states.created_at has had as its column default.
const (
	stateTimeISO    = "2006-01-02T15:04:05.000Z"
	stateTimeSQLite = "2006-01-02 15:04:05"
)

func seedLifetimeState(t *testing.T, db *sql.DB, state, credID, wsID, createdAt string) {
	t.Helper()
	verifier, err := encryption.Encrypt("verifier")
	if err != nil {
		t.Fatalf("encrypt verifier: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier, created_at)
		VALUES (?, ?, ?, '/', ?, ?)`, state, credID, wsID, verifier, createdAt); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

func lifetimeStateExists(t *testing.T, db *sql.DB, state string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM oauth_states WHERE state = ?`, state).Scan(&n); err != nil {
		t.Fatalf("count state: %v", err)
	}
	return n == 1
}

// Every endpoint that consumes a stored state refuses a stale, unreadable or
// already used one before it contacts the token endpoint.
func TestOAuthState_LifetimeAndSingleUseOnEveryPath(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-life", "https://p.example/auth", "https://token.test/token")
	google := newTestGoogleHandler(t, db)

	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"tok","token_type":"Bearer","expires_in":3600}`)
	}))
	defer srv.Close()
	withTestOAuthTokenClient(t, srv)

	paths := map[string]struct {
		credID, wsID string
		call         func(state string) int
		exchanged    func() int
	}{
		"callback": {"cred-life", wsID, func(state string) int {
			rr := httptest.NewRecorder()
			h.Callback(rr, httptest.NewRequest("GET", "/api/v1/oauth/callback?code=c&state="+state, nil))
			return rr.Code
		}, func() int { return int(exchanges.Load()) }},
		"exchange": {"cred-life", wsID, func(state string) int {
			req := httptest.NewRequest("POST", "/api/v1/oauth/exchange",
				strings.NewReader(`{"credential_id":"cred-life","code":"c","state":"`+state+`"}`))
			rr := httptest.NewRecorder()
			h.Exchange(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
			return rr.Code
		}, func() int { return int(exchanges.Load()) }},
	}
	googleRT := &covGoogleRT{userinfo: `{"sub":"life-sub","email":"life@example.test","email_verified":true,"name":"Life"}`}
	paths["google sign-in"] = struct {
		credID, wsID string
		call         func(state string) int
		exchanged    func() int
	}{"", "", func(state string) int {
		req := httptest.NewRequest("GET", "/api/v1/auth/google/callback?code=c&state="+state, nil)
		req = req.WithContext(context.WithValue(req.Context(), oauth2.HTTPClient, &http.Client{Transport: googleRT}))
		rr := httptest.NewRecorder()
		google.Callback(rr, req)
		return rr.Code
	}, func() int { return googleRT.tokenCalls }}

	now := time.Now().UTC()
	cases := []struct {
		name, createdAt string
		accepted        bool
	}{
		{"fresh iso", now.Add(-14 * time.Minute).Format(stateTimeISO), true},
		{"fresh sqlite", now.Add(-14 * time.Minute).Format(stateTimeSQLite), true},
		{"stale iso", now.Add(-15*time.Minute - time.Second).Format(stateTimeISO), false},
		{"stale sqlite", now.Add(-15*time.Minute - time.Second).Format(stateTimeSQLite), false},
		{"unreadable", "not-a-time", false},
		{"empty", "", false},
	}
	for pathName, p := range paths {
		for i, tc := range cases {
			t.Run(pathName+"/"+tc.name, func(t *testing.T) {
				state := fmt.Sprintf("life-%s-%d", pathName[:4], i)
				seedLifetimeState(t, db, state, p.credID, p.wsID, tc.createdAt)
				before := p.exchanged()
				code := p.call(state)
				got := p.exchanged() - before
				if tc.accepted {
					if code >= 400 || got != 1 {
						t.Fatalf("status = %d, exchanges = %d, want success with one exchange", code, got)
					}
				} else if code != http.StatusBadRequest || got != 0 {
					t.Fatalf("status = %d, exchanges = %d, want 400 without an exchange", code, got)
				}
				if lifetimeStateExists(t, db, state) {
					t.Error("state was not consumed")
				}
				before = p.exchanged()
				if code := p.call(state); code != http.StatusBadRequest || p.exchanged() != before {
					t.Errorf("second use: status = %d, want 400 without an exchange", code)
				}
			})
		}
	}
}

func TestOAuthState_AgeBoundary(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 1, 0, 5, 0, 0, time.UTC)
	for _, layout := range []string{stateTimeISO, stateTimeSQLite, time.RFC3339} {
		if err := checkOAuthStateAge(now.Add(-oauthStateTTL).Format(layout), now); err != nil {
			t.Errorf("%s: exactly 15 minutes old: %v, want accepted", layout, err)
		}
		if err := checkOAuthStateAge(now.Add(-oauthStateTTL-time.Second).Format(layout), now); err == nil {
			t.Errorf("%s: older than 15 minutes accepted", layout)
		}
	}
}

// The sweep must compare instants: the two spellings differ in the date/time
// separator, so a text comparison keeps same-day ISO rows for hours.
func TestOAuthState_SweepRemovesOnlyExpiredInBothFormats(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-sweep", "https://p.example/auth", "https://token.test/token")
	now := time.Now().UTC()
	for state, createdAt := range map[string]string{
		"old-iso":      now.Add(-16 * time.Minute).Format(stateTimeISO),
		"old-sqlite":   now.Add(-16 * time.Minute).Format(stateTimeSQLite),
		"unreadable":   "not-a-time",
		"fresh-iso":    now.Add(-14 * time.Minute).Format(stateTimeISO),
		"fresh-sqlite": now.Add(-14 * time.Minute).Format(stateTimeSQLite),
	} {
		seedLifetimeState(t, db, state, "cred-sweep", wsID, createdAt)
	}

	if err := h.storeStateWithPKCE(context.Background(), "new", "cred-sweep", wsID, "/", "v", oauthBindTarget{}); err != nil {
		t.Fatalf("store state: %v", err)
	}

	for state, want := range map[string]bool{
		"old-iso": false, "old-sqlite": false, "unreadable": false,
		"fresh-iso": true, "fresh-sqlite": true, "new": true,
	} {
		if got := lifetimeStateExists(t, db, state); got != want {
			t.Errorf("state %q present = %v, want %v", state, got, want)
		}
	}
}
