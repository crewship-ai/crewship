package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/providerlogin"
)

func deliveredIDs(d []deliveredCredential) map[string]bool {
	out := map[string]bool{}
	for _, c := range d {
		out[c.ID] = true
	}
	return out
}

// A login with nothing to renew it with (an Anthropic subscription token has
// no refresh token) is delivered while its token is valid. Once it expired it
// is left out as needing a new login, never as "Crewship tries again", and the
// preflight agrees with the run.
func TestProviderLogin_ExpiredLoginWithoutRefreshTokenNeedsRelogin(t *testing.T) {
	for _, valid := range []bool{true, false} {
		r := newPLRig(t)
		expiresIn := -time.Hour
		if valid {
			expiresIn = time.Hour
		}
		credID := r.seedCodexLogin(t, "seat", expiresIn)
		execOrFatal(t, r.db, `DELETE FROM credential_fields WHERE credential_id = ? AND key = ?`, credID, providerlogin.PartRefreshToken)
		seedLoginAgent(t, r, credID)

		delivered, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
		if err != nil {
			t.Fatalf("valid=%v: %v", valid, err)
		}
		blocked, err := providerLoginBlocksRun(context.Background(), r.db, credID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if valid {
			if !deliveredIDs(delivered)[credID] || len(expired) != 0 || blocked {
				t.Fatalf("a valid login without refresh token was not delivered: expired=%+v blocked=%v", expired, blocked)
			}
			continue
		}
		if deliveredIDs(delivered)[credID] || len(expired) != 1 || !expired[0].NeedsRelogin {
			t.Fatalf("expired login without refresh token: expired=%+v", expired)
		}
		if !blocked {
			t.Fatal("the preflight reports a login the run leaves out as usable")
		}
		if status, _, _ := r.refreshState(t, credID); status != providerlogin.StatusNeedsRelogin {
			t.Fatalf("status = %q, want needs_relogin", status)
		}
		if r.tokens.calls != 0 {
			t.Fatalf("token endpoint called %d times for a login without refresh token", r.tokens.calls)
		}
	}
}

// A refresh host the administrator has not approved cannot renew the login:
// an expired token is a re-login, not a transient failure that waits 7 days.
func TestProviderLogin_ExpiredLoginWithUnapprovedRefreshHostNeedsRelogin(t *testing.T) {
	r := newPLRig(t)
	tr, calls := tokenEndpoint(t, http.StatusOK, `{}`)
	r.rf.SetTokenRefresher("OPENAI", tr)
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	execOrFatal(t, r.db, `UPDATE credentials SET allowed_hosts = '["auth.example.com"]' WHERE id = ?`, credID)

	_, err := r.rf.EnsureFreshForRun(context.Background(), credID)
	var gone *providerLoginExpiredError
	if !errors.As(err, &gone) || !gone.NeedsRelogin {
		t.Fatalf("err = %v, want an expired login that needs a new login", err)
	}
	if calls.Load() != 0 {
		t.Fatal("the refresh token was sent to an unapproved host")
	}
	if blocked, _ := providerLoginBlocksRun(context.Background(), r.db, credID, time.Now()); !blocked {
		t.Fatal("preflight and run disagree")
	}
}

// A run start that finds another refresh of the same expired login in flight
// waits for it and runs on the renewed token instead of reporting it expired.
func TestProviderLogin_RunStartWaitsForRefreshInFlight(t *testing.T) {
	oldLimit, oldStep := refreshWaitLimit, refreshWaitStep
	refreshWaitLimit, refreshWaitStep = 5*time.Second, 20*time.Millisecond
	t.Cleanup(func() { refreshWaitLimit, refreshWaitStep = oldLimit, oldStep })

	r := newPLRig(t)
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	seedLoginAgent(t, r, credID)
	r.tokens.block = make(chan struct{})
	r.tokens.started = make(chan struct{}, 1)
	r.tokens.next = providerlogin.RefreshResult{AccessToken: plFakeJWT(t, "plus", time.Now().Add(240*time.Hour)), RefreshToken: "rt.NEW"}

	first := make(chan error, 1)
	go func() {
		_, err := r.rf.Refresh(context.Background(), credID, true)
		first <- err
	}()
	<-r.tokens.started
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(r.tokens.block)
	}()
	delivered, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if len(expired) != 0 || !deliveredIDs(delivered)[credID] {
		t.Fatalf("the run did not wait for the refresh in flight: expired=%+v", expired)
	}
	if r.tokens.calls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", r.tokens.calls)
	}
}

// A token endpoint that does not answer in time is the provider's day, not
// the person's to fix.
func TestProviderLogin_TokenEndpointTimeoutIsTransient(t *testing.T) {
	r := newPLRig(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 100 * time.Millisecond
	tr := providerlogin.NewOpenAIRefresher(client)
	tr.TokenURL = srv.URL
	r.rf.SetTokenRefresher("OPENAI", tr)
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	seedLoginAgent(t, r, credID)

	_, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0].NeedsRelogin {
		t.Fatalf("expired = %+v, want a transient failure", expired)
	}
	if status, _, _ := r.refreshState(t, credID); status == providerlogin.StatusNeedsRelogin {
		t.Fatal("a timeout was recorded as needing a new login")
	}
}

// After a transient failure the next attempt renews the login: the run gets
// it back and the chat messages waiting for a credential are woken.
func TestProviderLogin_RecoversAfterTransientFailureAndWakesWaits(t *testing.T) {
	r := newPLRig(t)
	var woken atomic.Int32
	r.rf.afterRefresh = func() { woken.Add(1) }
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	seedLoginAgent(t, r, credID)

	r.tokens.err = errors.New("token endpoint returned 503")
	_, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil || len(expired) != 1 || expired[0].NeedsRelogin {
		t.Fatalf("first run: %+v %v", expired, err)
	}

	// The backoff passes and the provider answers again.
	execOrFatal(t, r.db, `UPDATE provider_login_refresh SET next_at = ? WHERE credential_id = ?`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), credID)
	r.tokens.mu.Lock()
	r.tokens.err = nil
	r.tokens.next = providerlogin.RefreshResult{AccessToken: plFakeJWT(t, "plus", time.Now().Add(240*time.Hour)), RefreshToken: "rt.NEW"}
	r.tokens.mu.Unlock()
	if blocked, _ := providerLoginBlocksRun(context.Background(), r.db, credID, time.Now()); blocked {
		t.Fatal("the preflight blocks a login whose backoff has passed; the run would try it")
	}
	delivered, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil || len(expired) != 0 || !deliveredIDs(delivered)[credID] {
		t.Fatalf("second run did not get the renewed login: %+v %v", expired, err)
	}
	if woken.Load() != 1 {
		t.Fatalf("waiting chats woken %d times, want 1", woken.Load())
	}
}
