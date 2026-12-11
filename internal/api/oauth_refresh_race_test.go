package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// oauthRaceRig is one expiring OAUTH2 credential (access-1 / refresh-1) and a
// token endpoint the test scripts.
type oauthRaceRig struct {
	db     *sql.DB
	hits   atomic.Int32
	answer func(hit int32, r *http.Request) (status int, body string)

	accessEnc, refreshEnc, expiresAt string
}

const oauthRaceCred = "cred-refresh-race"

func newOAuthRaceRig(t *testing.T) *oauthRaceRig {
	t.Helper()
	setTestEncryptionKey(t)
	rig := &oauthRaceRig{db: setupTestDB(t)}
	userID := seedTestUser(t, rig.db)
	wsID := seedTestWorkspace(t, rig.db, userID)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		status, body := rig.answer(rig.hits.Add(1), r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	withTestOAuthTokenClient(t, srv)
	covOTSeedExpiring(t, rig.db, wsID, userID, oauthRaceCred, "", covEnc(t, "refresh-1"), "https://token.test/token")
	execOrFatal(t, rig.db, `UPDATE credentials SET encrypted_value = ? WHERE id = ?`, covEnc(t, "access-1"), oauthRaceCred)
	if err := rig.db.QueryRow(`SELECT encrypted_value, oauth_refresh_token_enc, oauth_token_expires_at FROM credentials WHERE id = ?`, oauthRaceCred).
		Scan(&rig.accessEnc, &rig.refreshEnc, &rig.expiresAt); err != nil {
		t.Fatalf("read seed: %v", err)
	}
	return rig
}

// exec writes from inside the endpoint handler, bounded so a stalled pool is
// a failure and not a hang.
func (rig *oauthRaceRig) exec(t *testing.T, q string, args ...any) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := rig.db.ExecContext(ctx, q, args...); err != nil {
		t.Errorf("write during the token request: %v", err)
	}
}

func (rig *oauthRaceRig) sweep(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	refreshExpiringTokens(ctx, rig.db, nil, covOTLogger())
}

// preRun refreshes from the row as it was when the rig was built, the way a
// run that read the credential a moment ago does.
func (rig *oauthRaceRig) preRun(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return ensureFreshOAuthToken(ctx, rig.db, covOTLogger(), oauthRaceCred, rig.accessEnc,
		"client-id", "", "https://token.test/token", rig.refreshEnc, rig.expiresAt, "")
}

func decryptOrFatal(t *testing.T, enc string) string {
	t.Helper()
	v, err := encryption.Decrypt(enc)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	return v
}

func (rig *oauthRaceRig) assertStored(t *testing.T, wantStatus, wantAccess, wantRefresh string) {
	t.Helper()
	var status, access, refresh string
	if err := rig.db.QueryRow(`SELECT status, encrypted_value, oauth_refresh_token_enc FROM credentials WHERE id = ?`, oauthRaceCred).
		Scan(&status, &access, &refresh); err != nil {
		t.Fatalf("read credential: %v", err)
	}
	access, refresh = decryptOrFatal(t, access), decryptOrFatal(t, refresh)
	if status != wantStatus || access != wantAccess || refresh != wantRefresh {
		t.Errorf("stored = %s/%s/%s, want %s/%s/%s", status, access, refresh, wantStatus, wantAccess, wantRefresh)
	}
}

const rotatedBody = `{"access_token":"access-2","refresh_token":"refresh-2","expires_in":3600}`

// A run that starts while the sweep is refreshing the same credential takes
// the sweep's result. The endpoint rotates: refresh-1 works once.
func TestOAuthRefresh_SweepAndPreRunRefreshOnce(t *testing.T) {
	rig := newOAuthRaceRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	rig.answer = func(hit int32, _ *http.Request) (int, string) {
		if hit > 1 {
			return http.StatusBadRequest, `{"error":"invalid_grant"}`
		}
		close(entered)
		<-release
		return http.StatusOK, rotatedBody
	}

	swept := make(chan struct{})
	go func() { defer close(swept); rig.sweep(context.Background()) }()
	<-entered
	got := make(chan string, 1)
	go func() { got <- rig.preRun(context.Background()) }()
	// Give the run time to call the endpoint as well, which it must not do.
	for deadline := time.Now().Add(300 * time.Millisecond); rig.hits.Load() == 1 && time.Now().Before(deadline); {
		runtime.Gosched()
	}
	close(release)
	<-swept

	if token := decryptOrFatal(t, <-got); token != "access-2" {
		t.Errorf("run was handed %q, want the refreshed access-2", token)
	}
	if n := rig.hits.Load(); n != 1 {
		t.Errorf("token endpoint called %d times, want 1", n)
	}
	rig.assertStored(t, "ACTIVE", "access-2", "refresh-2")
}

// The person reconnects the account, or revokes it, while a refresh is
// waiting for the endpoint. The late answer must not undo that.
func TestOAuthRefresh_LateAnswerDoesNotOverwriteNewerState(t *testing.T) {
	answers := map[string]struct {
		status int
		body   string
	}{
		"success":  {http.StatusOK, rotatedBody},
		"rejected": {http.StatusBadRequest, `{"error":"invalid_grant"}`},
	}
	for _, path := range []string{"sweep", "pre-run"} {
		for name, a := range answers {
			run := func(rig *oauthRaceRig) string {
				if path == "sweep" {
					rig.sweep(context.Background())
					return ""
				}
				return rig.preRun(context.Background())
			}
			t.Run(path+"/"+name+"/reconnected", func(t *testing.T) {
				rig := newOAuthRaceRig(t)
				newAccess, newRefresh := covEnc(t, "access-new"), covEnc(t, "refresh-new")
				rig.answer = func(int32, *http.Request) (int, string) {
					rig.exec(t, `UPDATE credentials SET encrypted_value = ?, oauth_refresh_token_enc = ? WHERE id = ?`, newAccess, newRefresh, oauthRaceCred)
					return a.status, a.body
				}
				got := run(rig)
				rig.assertStored(t, "ACTIVE", "access-new", "refresh-new")
				if path == "pre-run" && a.status == http.StatusOK && got != newAccess {
					t.Errorf("run was handed %q, want the reconnected token", decryptOrFatal(t, got))
				}
			})
			t.Run(path+"/"+name+"/revoked", func(t *testing.T) {
				rig := newOAuthRaceRig(t)
				rig.answer = func(int32, *http.Request) (int, string) {
					rig.exec(t, `UPDATE credentials SET status = 'REVOKED' WHERE id = ?`, oauthRaceCred)
					return a.status, a.body
				}
				run(rig)
				rig.assertStored(t, "REVOKED", "access-1", "refresh-1")
			})
		}
	}
}

// Re-encryption under a new key rewrites the stored values during the call. The
// provider has already retired refresh-1, so the answer must still be stored.
func TestOAuthRefresh_ReencryptedMeanwhileStillStoresTheAnswer(t *testing.T) {
	rig := newOAuthRaceRig(t)
	rig.answer = func(int32, *http.Request) (int, string) {
		rig.exec(t, `UPDATE credentials SET encrypted_value = ?, oauth_refresh_token_enc = ? WHERE id = ?`,
			covEnc(t, "access-1"), covEnc(t, "refresh-1"), oauthRaceCred)
		return http.StatusOK, rotatedBody
	}
	rig.sweep(context.Background())
	rig.assertStored(t, "ACTIVE", "access-2", "refresh-2")
}

// A newer access token stored during the call stays, and the rotated refresh
// token is not lost with the rest of the answer.
func TestOAuthRefresh_NewerAccessTokenStays(t *testing.T) {
	rig := newOAuthRaceRig(t)
	rig.answer = func(int32, *http.Request) (int, string) {
		rig.exec(t, `UPDATE credentials SET encrypted_value = ? WHERE id = ?`, covEnc(t, "access-new"), oauthRaceCred)
		return http.StatusOK, rotatedBody
	}
	if got := decryptOrFatal(t, rig.preRun(context.Background())); got != "access-new" {
		t.Errorf("run was handed %q, want access-new", got)
	}
	rig.assertStored(t, "ACTIVE", "access-new", "refresh-2")
}

func TestOAuthRefresh_OnlyDefinitiveRejectionExpires(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"server error", 500, ``, "ACTIVE"},
		{"unavailable", 503, `{"error":"invalid_grant"}`, "ACTIVE"},
		{"rate limited", 429, `{"error":"slow_down"}`, "ACTIVE"},
		{"temporary code on a 400", 400, `{"error":"temporarily_unavailable"}`, "ACTIVE"},
		{"blocked by a proxy", 403, `<html>blocked</html>`, "ACTIVE"},
		{"unreadable success", 200, `<html>login</html>`, "ACTIVE"},
		{"endpoint missing", 404, ``, "ACTIVE"},
		{"endpoint gone", 410, ``, "EXPIRED"},
		{"provider's own code sent as 200", 200, `{"error":"incorrect_client_credentials"}`, "EXPIRED"},
		{"dead grant", 400, `{"error":"invalid_grant"}`, "EXPIRED"},
		{"refused client", 401, `{"error":"invalid_client"}`, "EXPIRED"},
		{"dead grant on a 403", 403, `{"error":"invalid_grant"}`, "EXPIRED"},
		{"rejection sent as 200", 200, `{"error":"bad_refresh_token"}`, "EXPIRED"},
		{"wrong client sent as 200", 200, `{"error":"incorrect_client_credentials"}`, "EXPIRED"},
		{"outage sent as 200", 200, `{"ok":false,"error":"internal_error"}`, "ACTIVE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newOAuthRaceRig(t)
			rig.answer = func(int32, *http.Request) (int, string) { return tc.status, tc.body }
			rig.sweep(context.Background())
			if n := rig.hits.Load(); n != 1 {
				t.Fatalf("token endpoint called %d times, want 1", n)
			}
			rig.assertStored(t, tc.want, "access-1", "refresh-1")
		})
	}
}

// Once the endpoint has rotated the token, the caller going away must not
// lose it: refresh-1 is already dead.
func TestOAuthRefresh_CancelledCallerKeepsRotatedToken(t *testing.T) {
	for _, path := range []string{"sweep", "pre-run"} {
		t.Run(path, func(t *testing.T) {
			rig := newOAuthRaceRig(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rig.answer = func(int32, *http.Request) (int, string) {
				cancel()
				return http.StatusOK, rotatedBody
			}
			if path == "sweep" {
				rig.sweep(ctx)
			} else {
				rig.preRun(ctx)
			}
			rig.assertStored(t, "ACTIVE", "access-2", "refresh-2")
		})
	}
}

// Neither path keeps a connection while it waits for the endpoint.
func TestOAuthRefresh_HoldsNoConnectionDuringTheCall(t *testing.T) {
	for _, path := range []string{"sweep", "pre-run"} {
		t.Run(path, func(t *testing.T) {
			rig := newOAuthRaceRig(t)
			rig.answer = func(int32, *http.Request) (int, string) {
				if n := rig.db.Stats().InUse; n != 0 {
					t.Errorf("connections in use during the token request = %d, want 0", n)
				}
				return http.StatusOK, rotatedBody
			}
			if path == "sweep" {
				rig.sweep(context.Background())
			} else {
				rig.preRun(context.Background())
			}
			rig.assertStored(t, "ACTIVE", "access-2", "refresh-2")
		})
	}
}
