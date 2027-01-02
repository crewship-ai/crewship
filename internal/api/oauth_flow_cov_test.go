package api

// Coverage for oauth_flow.go — Initiate, Callback, Exchange, Loopback and
// runLoopbackServer.
//
// The token exchange helper (exchangeOAuthCode) builds its own
// SSRF-guarded HTTP client, so the success branch cannot be driven
// against a loopback httptest server. We use a syntactically invalid
// token URL ("://bad") so http.NewRequestWithContext fails immediately —
// the exchange error paths are exercised deterministically with zero
// network traffic and zero timeout waits.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/encryption"
)

func covOAuthRig(t *testing.T) (h *OAuthHandler, db *sql.DB, userID, wsID string) {
	t.Helper()
	setTestEncryptionKeyParallelSafe(t)
	db = setupTestDB(t)
	userID = seedTestUser(t, db)
	wsID = seedTestWorkspace(t, db, userID)
	h = NewOAuthHandler(db, newTestLogger())
	return
}

// covSeedChatOnlyMember seeds a genuinely capability-less MEMBER for the
// forbidden cases. Since #1034 the flow handlers run the layered
// role-OR-capability gate, which resolves capabilities from the caller's
// workspace_members row — the rig's owner user would pass via the OWNER
// fallback bundle no matter what role string the request context fakes.
func covSeedChatOnlyMember(t *testing.T, db *sql.DB, wsID, userID string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO users (id, email, full_name) VALUES (?, ?, 'M')`,
		userID, userID+"@x"); err != nil {
		t.Fatalf("seed member user: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role, capabilities) VALUES (?, ?, ?, 'MEMBER', '["chat"]')`,
		"m-"+userID, wsID, userID); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	InvalidateCapabilityCache(wsID, userID)
}

// covSeedOAuthCred inserts an OAUTH2 credential with full OAuth config.
// tokenURL "://bad" makes any exchange attempt fail fast and offline.
func covSeedOAuthCred(t *testing.T, db *sql.DB, wsID, userID, credID, authURL, tokenURL string) {
	t.Helper()
	secEnc, err := encryption.Encrypt("client-secret")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status,
			oauth_client_id, oauth_client_secret_enc, oauth_auth_url, oauth_token_url, oauth_scopes,
			created_by, created_at, updated_at)
		VALUES (?, ?, ?, 'OAUTH2', '', 'PENDING', 'client-id-1', ?, ?, ?, 'read write', ?, datetime('now'), datetime('now'))`,
		credID, wsID, "oauth-"+credID, secEnc, authURL, tokenURL, userID); err != nil {
		t.Fatalf("seed oauth credential: %v", err)
	}
}

// ---- Initiate ----

func TestOAuthInitiate_Matrix(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-init", "https://provider.example/authorize?audience=api", "https://provider.example/token")
	// A credential missing client/auth config.
	if _, err := db.Exec(`
		INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status, oauth_client_id, oauth_auth_url, oauth_token_url, created_by, created_at, updated_at)
		VALUES ('cred-noconf', ?, 'nc', 'OAUTH2', '', 'PENDING', '', '', '', ?, datetime('now'), datetime('now'))`,
		wsID, userID); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A credential that was never set up for OAuth: its OAuth columns are
	// NULL, not empty (#4906).
	if _, err := db.Exec(`
		INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status, created_by, created_at, updated_at)
		VALUES ('cred-apikey', ?, 'ak', 'API_KEY', '', 'ACTIVE', ?, datetime('now'), datetime('now'))`,
		wsID, userID); err != nil {
		t.Fatalf("seed: %v", err)
	}

	run := func(role, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/oauth/initiate", strings.NewReader(body))
		req.Host = "crewship.local:8080"
		req = withWorkspaceUser(req, userID, wsID, role)
		rr := httptest.NewRecorder()
		h.Initiate(rr, req)
		return rr
	}

	t.Run("member forbidden", func(t *testing.T) {
		covSeedChatOnlyMember(t, db, wsID, "cov-init-member")
		req := httptest.NewRequest("POST", "/api/v1/oauth/initiate", strings.NewReader(`{"credential_id":"cred-init"}`))
		req.Host = "crewship.local:8080"
		req = withWorkspaceUser(req, "cov-init-member", wsID, "MEMBER")
		rr := httptest.NewRecorder()
		h.Initiate(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rr.Code)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		if rr := run("OWNER", `{nope`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("missing credential_id", func(t *testing.T) {
		if rr := run("OWNER", `{}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("unknown credential 404", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"ghost"}`); rr.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rr.Code)
		}
	})
	t.Run("missing oauth config 400", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"cred-noconf"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("credential without oauth config (NULL columns) 400, not 500", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"cred-apikey"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("happy path returns auth_url + stores state", func(t *testing.T) {
		rr := run("OWNER", `{"credential_id":"cred-init"}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]string
		if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out["state"] == "" {
			t.Fatal("state missing")
		}
		au := out["auth_url"]
		for _, want := range []string{
			"client_id=client-id-1",
			"code_challenge_method=S256",
			"audience=api", // pre-existing query params preserved
			"redirect_uri=http%3A%2F%2Fcrewship.local%3A8080%2Fapi%2Fv1%2Foauth%2Fcallback",
		} {
			if !strings.Contains(au, want) {
				t.Errorf("auth_url %q missing %q", au, want)
			}
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM oauth_states WHERE state = ?`, out["state"]).Scan(&n); err != nil || n != 1 {
			t.Errorf("oauth_states rows = %d (err=%v), want 1", n, err)
		}
	})
}

// ---- Callback ----

func TestOAuthCallback_Matrix(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-cb", "https://p.example/auth", "://bad")

	seedState := func(state, credID, createdAt string) {
		verifierEnc, err := encryption.Encrypt("verifier-123")
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		if _, err := db.Exec(`
			INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier, created_at)
			VALUES (?, ?, ?, 'http://localhost/cb', ?, ?)`,
			state, credID, wsID, verifierEnc, createdAt); err != nil {
			t.Fatalf("seed state: %v", err)
		}
	}

	run := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v1/oauth/callback"+query, nil)
		rr := httptest.NewRecorder()
		h.Callback(rr, req)
		return rr
	}

	t.Run("provider error param", func(t *testing.T) {
		rr := run("?error=access_denied")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "access_denied") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("missing code/state", func(t *testing.T) {
		if rr := run("?code=abc"); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("unknown state", func(t *testing.T) {
		rr := run("?code=abc&state=ghost")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Invalid or expired state") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("expired state", func(t *testing.T) {
		seedState("state-old", "cred-cb", time.Now().Add(-20*time.Minute).UTC().Format(time.RFC3339))
		rr := run("?code=abc&state=state-old")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "expired") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("exchange failure 502", func(t *testing.T) {
		seedState("state-fresh", "cred-cb", time.Now().UTC().Format(time.RFC3339))
		rr := run("?code=abc&state=state-fresh")
		if rr.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body=%q", rr.Code, rr.Body.String())
		}
		// State must be consumed even on failure (single-use).
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM oauth_states WHERE state = 'state-fresh'`).Scan(&n)
		if n != 0 {
			t.Errorf("state not consumed (rows=%d)", n)
		}
	})
	t.Run("state pointing at deleted credential 404", func(t *testing.T) {
		seedState("state-orphan", "ghost-cred", time.Now().UTC().Format(time.RFC3339))
		rr := run("?code=abc&state=state-orphan")
		if rr.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rr.Code)
		}
	})
}

// ---- Exchange ----

func TestOAuthExchange_Matrix(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-ex", "https://p.example/auth", "://bad")

	run := func(role, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/oauth/exchange", strings.NewReader(body))
		req = withWorkspaceUser(req, userID, wsID, role)
		rr := httptest.NewRecorder()
		h.Exchange(rr, req)
		return rr
	}

	t.Run("member forbidden", func(t *testing.T) {
		covSeedChatOnlyMember(t, db, wsID, "cov-ex-member")
		req := httptest.NewRequest("POST", "/api/v1/oauth/exchange", strings.NewReader(`{"credential_id":"cred-ex","code":"c"}`))
		req = withWorkspaceUser(req, "cov-ex-member", wsID, "MEMBER")
		rr := httptest.NewRecorder()
		h.Exchange(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rr.Code)
		}
	})
	t.Run("missing fields", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"cred-ex"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("invalid state for verifier recovery", func(t *testing.T) {
		rr := run("OWNER", `{"credential_id":"cred-ex","code":"c","state":"ghost"}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Invalid or expired OAuth state") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("state bound to other credential rejected", func(t *testing.T) {
		verifierEnc, _ := encryption.Encrypt("v")
		if _, err := db.Exec(`
			INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier)
			VALUES ('state-othercred', 'some-other-cred', ?, 'http://l/cb', ?)`, wsID, verifierEnc); err != nil {
			t.Fatalf("seed state: %v", err)
		}
		rr := run("OWNER", `{"credential_id":"cred-ex","code":"c","state":"state-othercred"}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "does not match credential") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("credential without oauth config 400, not 500 or 502", func(t *testing.T) {
		if _, err := db.Exec(`
			INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status, created_by, created_at, updated_at)
			VALUES ('cred-ex-apikey', ?, 'ak', 'API_KEY', '', 'ACTIVE', ?, datetime('now'), datetime('now'))`,
			wsID, userID); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if rr := run("OWNER", `{"credential_id":"cred-ex-apikey","code":"c","code_verifier":"v"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
	t.Run("unknown credential 404", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"ghost","code":"c","code_verifier":"v"}`); rr.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rr.Code)
		}
	})
	t.Run("state recovery then exchange failure 502", func(t *testing.T) {
		verifierEnc, _ := encryption.Encrypt("verifier-xyz")
		if _, err := db.Exec(`
			INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier)
			VALUES ('state-ex-ok', 'cred-ex', ?, 'http://l/cb', ?)`, wsID, verifierEnc); err != nil {
			t.Fatalf("seed state: %v", err)
		}
		rr := run("OWNER", `{"credential_id":"cred-ex","code":"c","state":"state-ex-ok"}`)
		if rr.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body=%q", rr.Code, rr.Body.String())
		}
	})
	t.Run("neither state nor code_verifier 400", func(t *testing.T) {
		rr := run("OWNER", `{"credential_id":"cred-ex","code":"c","redirect_uri":"http://l/cb"}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "state or code_verifier is required") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
	})

	// The rest of the matrix reaches a token endpoint that answers, and
	// records the code_verifier each exchange sent.
	covSeedOAuthCred(t, db, wsID, userID, "cred-ex-tok", "https://p.example/auth", "https://token.test/token")
	var mu sync.Mutex
	var seen []string
	verifiersSeen := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
	resetVerifiers := func() { mu.Lock(); seen = nil; mu.Unlock() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		seen = append(seen, r.PostForm.Get("code_verifier"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"tok","token_type":"Bearer","expires_in":3600}`)
	}))
	defer srv.Close()
	withTestOAuthTokenClient(t, srv)
	seedState := func(state, verifier, createdAt string) {
		t.Helper()
		enc, err := encryption.Encrypt(verifier)
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		if _, err := db.Exec(`
			INSERT INTO oauth_states (state, credential_id, workspace_id, redirect_uri, code_verifier, created_at)
			VALUES (?, 'cred-ex-tok', ?, 'http://l/cb', ?, ?)`, state, wsID, enc, createdAt); err != nil {
			t.Fatalf("seed state: %v", err)
		}
	}
	now := func() string { return time.Now().UTC().Format(time.RFC3339) }

	t.Run("manual exchange with state uses the stored verifier, once", func(t *testing.T) {
		resetVerifiers()
		seedState("state-manual", "stored-verifier-1", now())
		body := `{"credential_id":"cred-ex-tok","code":"c","state":"state-manual"}`
		if rr := run("OWNER", body); rr.Code != http.StatusOK {
			t.Fatalf("first use: status=%d body=%q", rr.Code, rr.Body.String())
		}
		if len(verifiersSeen()) != 1 || verifiersSeen()[0] != "stored-verifier-1" {
			t.Fatalf("token endpoint saw verifiersSeen() %q, want [stored-verifier-1]", verifiersSeen())
		}
		rr := run("OWNER", body)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "Invalid or expired OAuth state") {
			t.Errorf("second use: status=%d body=%q", rr.Code, rr.Body.String())
		}
		if len(verifiersSeen()) != 1 {
			t.Errorf("second use reached the token endpoint")
		}
	})
	t.Run("expired state refused before the token endpoint", func(t *testing.T) {
		resetVerifiers()
		seedState("state-manual-old", "stored-verifier-2", time.Now().Add(-20*time.Minute).UTC().Format(time.RFC3339))
		rr := run("OWNER", `{"credential_id":"cred-ex-tok","code":"c","state":"state-manual-old"}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "expired") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
		if len(verifiersSeen()) != 0 {
			t.Errorf("expired state reached the token endpoint")
		}
	})
	t.Run("state with the matching code_verifier accepted", func(t *testing.T) {
		resetVerifiers()
		seedState("state-manual-same", "stored-verifier-3", now())
		rr := run("OWNER", `{"credential_id":"cred-ex-tok","code":"c","state":"state-manual-same","code_verifier":"stored-verifier-3"}`)
		if rr.Code != http.StatusOK || len(verifiersSeen()) != 1 || verifiersSeen()[0] != "stored-verifier-3" {
			t.Errorf("status=%d verifiersSeen()=%q body=%q", rr.Code, verifiersSeen(), rr.Body.String())
		}
	})
	t.Run("state with a different code_verifier refused and spent", func(t *testing.T) {
		resetVerifiers()
		seedState("state-manual-diff", "stored-verifier-4", now())
		rr := run("OWNER", `{"credential_id":"cred-ex-tok","code":"c","state":"state-manual-diff","code_verifier":"other"}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "code_verifier does not match") {
			t.Errorf("status=%d body=%q", rr.Code, rr.Body.String())
		}
		if len(verifiersSeen()) != 0 {
			t.Errorf("mismatched verifier reached the token endpoint")
		}
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM oauth_states WHERE state = 'state-manual-diff'`).Scan(&n)
		if n != 0 {
			t.Errorf("state not consumed (rows=%d)", n)
		}
	})
	t.Run("code_verifier without state used as sent", func(t *testing.T) {
		resetVerifiers()
		rr := run("OWNER", `{"credential_id":"cred-ex-tok","code":"c","code_verifier":"client-verifier","redirect_uri":"http://l/cb"}`)
		if rr.Code != http.StatusOK || len(verifiersSeen()) != 1 || verifiersSeen()[0] != "client-verifier" {
			t.Errorf("status=%d verifiersSeen()=%q body=%q", rr.Code, verifiersSeen(), rr.Body.String())
		}
	})
	t.Run("loopback state finishes through manual exchange with the loopback verifier", func(t *testing.T) {
		resetVerifiers()
		port, state := covStartLoopback(t, h, userID, wsID, "cred-ex-tok")
		rr := run("OWNER", `{"credential_id":"cred-ex-tok","code":"c","state":"`+state+`"}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%q", rr.Code, rr.Body.String())
		}
		if len(verifiersSeen()) != 1 || verifiersSeen()[0] == "" {
			t.Fatalf("token endpoint saw verifiersSeen() %q, want the loopback verifier", verifiersSeen())
		}
		// The loopback listener must not run the same flow a second time.
		body := covGetLoopback(t, port, "?code=c&state="+state)
		if !strings.Contains(body, "already used or expired") {
			t.Errorf("loopback after manual exchange: body = %q", body)
		}
		if len(verifiersSeen()) != 1 {
			t.Errorf("loopback reached the token endpoint after the manual exchange")
		}
	})
}

// ---- Loopback + runLoopbackServer ----

func TestOAuthLoopback_ValidationMatrix(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	if _, err := db.Exec(`
		INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status, oauth_client_id, oauth_auth_url, oauth_token_url, created_by, created_at, updated_at)
		VALUES ('cred-lb-noconf', ?, 'nc', 'OAUTH2', '', 'PENDING', 'cid', 'https://p/auth', '', ?, datetime('now'), datetime('now'))`,
		wsID, userID); err != nil {
		t.Fatalf("seed: %v", err)
	}

	run := func(role, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/oauth/loopback", strings.NewReader(body))
		req = withWorkspaceUser(req, userID, wsID, role)
		rr := httptest.NewRecorder()
		h.Loopback(rr, req)
		return rr
	}

	t.Run("member forbidden", func(t *testing.T) {
		covSeedChatOnlyMember(t, db, wsID, "cov-lb-member")
		req := httptest.NewRequest("POST", "/api/v1/oauth/loopback", strings.NewReader(`{"credential_id":"x"}`))
		req = withWorkspaceUser(req, "cov-lb-member", wsID, "MEMBER")
		rr := httptest.NewRecorder()
		h.Loopback(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rr.Code)
		}
	})
	t.Run("missing credential_id", func(t *testing.T) {
		if rr := run("OWNER", `{}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("unknown credential 404", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"ghost"}`); rr.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rr.Code)
		}
	})
	t.Run("incomplete oauth config 400", func(t *testing.T) {
		if rr := run("OWNER", `{"credential_id":"cred-lb-noconf"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rr.Code)
		}
	})
	t.Run("credential without oauth config (NULL columns) 400, not 404", func(t *testing.T) {
		if _, err := db.Exec(`
			INSERT INTO credentials (id, workspace_id, name, type, encrypted_value, status, created_by, created_at, updated_at)
			VALUES ('cred-lb-apikey', ?, 'ak', 'API_KEY', '', 'ACTIVE', ?, datetime('now'), datetime('now'))`,
			wsID, userID); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if rr := run("OWNER", `{"credential_id":"cred-lb-apikey"}`); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
		}
	})
}

// covStartLoopback drives Loopback to a 200 and returns the loopback
// port + state from the response.
func covStartLoopback(t *testing.T, h *OAuthHandler, userID, wsID, credID string) (port int, state string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/oauth/loopback",
		strings.NewReader(`{"credential_id":"`+credID+`"}`))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Loopback(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("Loopback status = %d; body=%s", rr.Code, rr.Body.String())
	}
	var out struct {
		AuthURL      string `json:"auth_url"`
		LoopbackPort int    `json:"loopback_port"`
		State        string `json:"state"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.LoopbackPort == 0 || out.State == "" || !strings.Contains(out.AuthURL, "client_id=client-id-1") {
		t.Fatalf("unexpected loopback response: %+v", out)
	}
	return out.LoopbackPort, out.State
}

// covGetLoopback GETs the loopback /callback and returns the HTML body.
func covGetLoopback(t *testing.T, port int, query string) string {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%d/callback%s", port, query)
	var resp *http.Response
	var err error
	// The listener is live before Loopback returns, but the goroutine's
	// Serve may lag a beat — retry briefly.
	for i := 0; i < 20; i++ {
		resp, err = http.Get(url)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if rerr != nil {
			break
		}
	}
	return sb.String()
}

func TestOAuthLoopback_CallbackErrorParam(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-lb1", "https://p.example/auth", "://bad")
	port, _ := covStartLoopback(t, h, userID, wsID, "cred-lb1")
	body := covGetLoopback(t, port, "?error=access_denied")
	if !strings.Contains(body, "Authorization failed") || !strings.Contains(body, "access_denied") {
		t.Errorf("body = %q", body)
	}
}

func TestOAuthLoopback_CallbackInvalidState(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-lb2", "https://p.example/auth", "://bad")
	port, _ := covStartLoopback(t, h, userID, wsID, "cred-lb2")
	body := covGetLoopback(t, port, "?code=abc&state=wrong-state")
	if !strings.Contains(body, "Invalid callback") {
		t.Errorf("body = %q", body)
	}
}

func TestOAuthLoopback_CallbackExchangeFailure(t *testing.T) {
	h, db, userID, wsID := covOAuthRig(t)
	covSeedOAuthCred(t, db, wsID, userID, "cred-lb3", "https://p.example/auth", "://bad")
	port, state := covStartLoopback(t, h, userID, wsID, "cred-lb3")
	body := covGetLoopback(t, port, "?code=abc&state="+state)
	if !strings.Contains(body, "Token exchange failed") {
		t.Errorf("body = %q", body)
	}
}
