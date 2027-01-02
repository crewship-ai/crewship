package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// tokenEndpoint is a fake OAuth token endpoint answering every refresh with
// status and body, and counting the calls.
func tokenEndpoint(t *testing.T, status int, body string) (*providerlogin.OpenAIRefresher, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	tr := providerlogin.NewOpenAIRefresher(srv.Client())
	tr.TokenURL = srv.URL
	return tr, &calls
}

func seedLoginAgent(t *testing.T, r *plRig, credID string) {
	t.Helper()
	execOrFatal(t, r.db, `INSERT INTO agents (id, workspace_id, name, slug, cli_adapter) VALUES ('ag-x', ?, 'A', 'a', 'CODEX_CLI')`, r.wsID)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('ac-x', 'ag-x', ?, 'OPENAI_API_KEY')`, credID)
}

// A login imported with an expired access token whose refresh token the
// provider refuses (401) is left out of the run instead of failing the
// whole resolution, is reported as needing a new login, and is not sent to
// the token endpoint again on the next run.
func TestProviderLogin_ExpiredUnrenewableLoginIsLeftOutOfTheRun(t *testing.T) {
	r := newPLRig(t)
	tr, calls := tokenEndpoint(t, http.StatusUnauthorized, `{"error":"invalid_grant","error_description":"refresh token rt.secret is revoked"}`)
	r.rf.SetTokenRefresher("OPENAI", tr)
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	seedLoginAgent(t, r, credID)

	delivered, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil {
		t.Fatalf("an expired login failed the whole resolution: %v", err)
	}
	for _, d := range delivered {
		if d.ID == credID {
			t.Fatal("the expired login was delivered to the run")
		}
	}
	if len(expired) != 1 || expired[0].CredentialID != credID || expired[0].Name != "codex-login" || expired[0].Provider != "OPENAI" || !expired[0].NeedsRelogin {
		t.Fatalf("expired = %+v", expired)
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", calls.Load())
	}
	if status, _, _ := r.refreshState(t, credID); status != providerlogin.StatusNeedsRelogin {
		t.Fatalf("refresh status after a refused refresh = %q, want needs_relogin", status)
	}
	if expiredNow, err := providerLoginBlocksRun(context.Background(), r.db, credID, time.Now()); err != nil || !expiredNow {
		t.Fatalf("readiness does not report the expired login: %v %v", expiredNow, err)
	}

	// The next run neither calls the provider again nor fails.
	_, _, expired, err = loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil || len(expired) != 1 || !expired[0].NeedsRelogin {
		t.Fatalf("second run: %+v %v", expired, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("a login that needs a new login was refreshed again (%d calls)", calls.Load())
	}
}

// The token endpoint being unavailable is not the person's to fix: the login
// is still left out of a run it cannot serve, but not marked as needing a
// new login.
func TestProviderLogin_ExpiredLoginDuringTokenOutageIsNotARelogin(t *testing.T) {
	r := newPLRig(t)
	tr, _ := tokenEndpoint(t, http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`)
	r.rf.SetTokenRefresher("OPENAI", tr)
	credID := r.seedCodexLogin(t, "codex-login", -time.Hour)
	seedLoginAgent(t, r, credID)

	_, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil {
		t.Fatalf("resolution failed: %v", err)
	}
	if len(expired) != 1 || expired[0].NeedsRelogin {
		t.Fatalf("expired = %+v, want one login that a later refresh may renew", expired)
	}
	// The preflight says what the run does: during the failure backoff the
	// expired login cannot pay, so the run is blocked there too.
	if blocked, _ := providerLoginBlocksRun(context.Background(), r.db, credID, time.Now()); !blocked {
		t.Fatal("the preflight reports a login the run leaves out as usable")
	}
	if status, _, _ := r.refreshState(t, credID); status == providerlogin.StatusNeedsRelogin {
		t.Fatal("an outage was recorded as needing a new login")
	}
}

// A login whose access token is still valid runs on it, even when its
// refresh is refused.
func TestProviderLogin_ValidLoginStillRunsWhenRefreshIsRefused(t *testing.T) {
	r := newPLRig(t)
	tr, _ := tokenEndpoint(t, http.StatusUnauthorized, `{"error":"invalid_grant"}`)
	r.rf.SetTokenRefresher("OPENAI", tr)
	credID := r.seedCodexLogin(t, "codex-login", 2*time.Hour)
	seedLoginAgent(t, r, credID)

	delivered, _, expired, err := loadDeliveredCredentialsForRun(context.Background(), r.db, "ag-x", r.rf)
	if err != nil || len(expired) != 0 {
		t.Fatalf("expired = %+v err = %v", expired, err)
	}
	found := false
	for _, d := range delivered {
		found = found || d.ID == credID
	}
	if !found {
		t.Fatal("a still-valid login was not delivered")
	}
}
