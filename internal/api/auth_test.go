package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/database"
)

// armBootstrapForTest reads the same private file a local operator uses.
func armBootstrapForTest(t *testing.T, h *AuthHandler) string {
	t.Helper()
	root := t.TempDir()
	if err := h.ArmDeployRaceWindow(t.Context(), root, time.Hour); err != nil {
		t.Fatalf("arm first-admin setup: %v", err)
	}
	return readBootstrapCodeForTest(t, root)
}

func readBootstrapCodeForTest(t *testing.T, root string) string {
	t.Helper()
	code, err := os.ReadFile(filepath.Join(root, "bootstrap-token"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(code))
}

func newTestJWTValidator(t *testing.T) *auth.JWTValidator {
	t.Helper()
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("create validator: %v", err)
	}
	return v
}

// ---- Signup ----

func TestAuthSignup_DisabledByDefault(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	body := bytes.NewBufferString(`{"full_name":"User","email":"u@e.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/auth/signup", body)
	rr := httptest.NewRecorder()
	h.Signup(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rr.Code)
	}
}

func TestAuthSignup_Validation(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), true)

	tests := []struct {
		name string
		body string
		want int
	}{
		{"invalid json", `not-json`, http.StatusBadRequest},
		{"name too short", `{"full_name":"X","email":"a@b.com","password":"longenough"}`, http.StatusBadRequest},
		{"bad email", `{"full_name":"Alice","email":"not-email","password":"longenough"}`, http.StatusBadRequest},
		{"short password", `{"full_name":"Alice","email":"a@b.com","password":"short"}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/api/v1/auth/signup", strings.NewReader(tt.body))
			rr := httptest.NewRecorder()
			h.Signup(rr, req)
			if rr.Code != tt.want {
				t.Errorf("status = %d, want %d, body: %s", rr.Code, tt.want, rr.Body.String())
			}
		})
	}
}

func TestAuthSignup_Success(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), true)

	body := bytes.NewBufferString(`{"full_name":"Alice Doe","email":"alice@example.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/auth/signup", body)
	rr := httptest.NewRecorder()
	h.Signup(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202, body: %s", rr.Code, rr.Body.String())
	}

	// Verify user was created with workspace + membership
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM users WHERE email = ?", "alice@example.com").Scan(&count); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 1 {
		t.Errorf("users = %d, want 1", count)
	}

	if err := db.QueryRow("SELECT COUNT(*) FROM workspaces").Scan(&count); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	if count != 1 {
		t.Errorf("workspaces = %d, want 1", count)
	}

	// No session cookie: signup stopped authenticating the caller when
	// the endpoint was de-enumerated — a Set-Cookie that only appears
	// for genuinely new addresses answers the question the generic
	// body refuses to. The user signs in at /login afterwards.
	for _, c := range rr.Result().Cookies() {
		if strings.Contains(c.Name, "session-token") && c.Value != "" {
			t.Errorf("signup set session cookie %q; it must not authenticate the caller", c.Name)
		}
	}
}

// ---- Bootstrap ----

func TestAuthBootstrap_Success(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	// Arm the deploy-race window so Bootstrap accepts the request. In
	// production this happens at server startup against an empty users
	// table; here we drive it explicitly with a generous window so
	// the test never races the deadline.
	code := armBootstrapForTest(t, h)

	body := bytes.NewBufferString(`{"setup_token":"` + code + `","full_name":"Admin User","email":"admin@example.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/bootstrap", body)
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201, body: %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cliTok, _ := resp["cli_token"].(string)
	if !strings.HasPrefix(cliTok, "crewship_cli_") {
		t.Errorf("cli_token = %q, want crewship_cli_*", cliTok)
	}

	// Bootstrap sets session cookies inline (since 2026-05-13) so a
	// fresh-install admin lands on /onboarding authenticated. Verify
	// both the access and refresh cookies came back — without them
	// the frontend would have to chain /api/auth/callback/credentials
	// (which used to race the auth-tier rate limiter and 403).
	cookies := rr.Result().Cookies()
	var hasAccess, hasRefresh bool
	for _, c := range cookies {
		// Accept either prefix — under HTTPS / behind a TLS-terminating
		// proxy the cookie names get the `__Secure-` prefix, so a test
		// that only checked the plain names would silently miss the
		// secure-path behaviour.
		if c.Name == "authjs.session-token" || c.Name == "__Secure-authjs.session-token" {
			hasAccess = true
		}
		if c.Name == "authjs.refresh-token" || c.Name == "__Secure-authjs.refresh-token" {
			hasRefresh = true
		}
	}
	if !hasAccess {
		t.Errorf("missing access cookie 'authjs.session-token' (or __Secure- variant) after bootstrap")
	}
	if !hasRefresh {
		t.Errorf("missing refresh cookie 'authjs.refresh-token' (or __Secure- variant) after bootstrap")
	}
}

// TestAuthBootstrap_LeavesOnboardingPending guards the 2026-05-13
// behaviour change: the bootstrap handler used to set
// onboarding_completed=1 because bootstrap WAS the entire onboarding.
// With the split-screen wizard now responsible for picking a crew
// template + adapter, the flag must stay 0 — otherwise the dashboard
// gate sees "done" and skips the wizard the user just sent themselves
// into. Caught a regression that landed an admin straight on the
// dashboard with zero crews provisioned.
func TestAuthBootstrap_LeavesOnboardingPending(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	code := armBootstrapForTest(t, h)
	body := bytes.NewBufferString(`{"setup_token":"` + code + `","full_name":"Admin User","email":"admin@example.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/bootstrap", body)
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("bootstrap status = %d, body=%s", rr.Code, rr.Body.String())
	}

	// onboarding_completed must be 0 — onboarding wizard runs next.
	var completed int
	if err := db.QueryRow(`SELECT onboarding_completed FROM users WHERE email='admin@example.com'`).Scan(&completed); err != nil {
		t.Fatalf("query: %v", err)
	}
	if completed != 0 {
		t.Fatalf("onboarding_completed = %d after bootstrap, want 0 (wizard must still run)", completed)
	}
}

func TestAuthBootstrap_AlreadyInitialized(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	seedTestUser(t, db) // user exists already
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	// Bootstrap on a non-empty DB: handler short-circuits with 410
	// "Already initialized — log in instead" before the window or
	// the in-tx COUNT ever come into play. Same 410 from the
	// caller's POV regardless of arm state, because the pre-tx
	// existing-user probe runs first.
	body := bytes.NewBufferString(`{"full_name":"Admin","email":"admin@example.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/bootstrap", body)
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)
	if rr.Code != http.StatusGone {
		t.Errorf("status = %d, want 410 (already initialized)", rr.Code)
	}
}

// TestAuthBootstrap_WindowExpired — once the deploy-race window
// deadline has passed, /api/v1/bootstrap refuses every request until
// the server is restarted (which arms a new window). Operator-facing
// message must say so explicitly.
func TestAuthBootstrap_WindowExpired(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	armBootstrapForTest(t, h)
	h.bootstrapMu.Lock()
	h.bootstrap.deadline = time.Now().Add(-time.Minute)
	h.bootstrapMu.Unlock()

	body := bytes.NewBufferString(`{"full_name":"Admin","email":"a@b.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/bootstrap", body)
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)
	if rr.Code != http.StatusGone {
		t.Errorf("status=%d, want 410 (window expired)", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "window expired") {
		t.Errorf("body=%q, want explanation mentioning 'window expired'", rr.Body.String())
	}
}

// A positive CREWSHIP_BOOTSTRAP_WINDOW overrides the default lifetime.
func TestAuthBootstrap_CustomWindow(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	if err := h.ArmDeployRaceWindow(context.Background(), t.TempDir(), time.Hour); err != nil {
		t.Fatalf("arm: %v", err)
	}
	if !h.bootstrap.active() {
		t.Fatal("finite window should be open right after arming")
	}
	// Rewind past the deadline → closed.
	h.bootstrapMu.Lock()
	h.bootstrap.deadline = time.Now().Add(-time.Minute)
	h.bootstrapMu.Unlock()
	if h.bootstrap.active() {
		t.Error("finite window must close once its deadline passes")
	}
}

// TestAuthBootstrap_OnSecondCallReplayedIs410 — once a bootstrap
// succeeds, the window closes and a re-POST returns 410. Combined
// with the in-tx `WHERE NOT EXISTS` guard, this means a concurrent
// runner-up gets 410 even mid-deadline.
func TestAuthBootstrap_OnSecondCallReplayedIs410(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)

	code := armBootstrapForTest(t, h)

	// First call succeeds.
	body1 := bytes.NewBufferString(`{"setup_token":"` + code + `","full_name":"Admin","email":"a@b.com","password":"longenough"}`)
	req1 := httptest.NewRequest("POST", "/api/v1/bootstrap", body1)
	rr1 := httptest.NewRecorder()
	h.Bootstrap(rr1, req1)
	if rr1.Code != http.StatusCreated {
		t.Fatalf("first call status = %d, body=%s", rr1.Code, rr1.Body.String())
	}

	// Second call with a different email — the pre-tx existing-users
	// probe catches this before the window check, so 410 with the
	// "log in instead" copy.
	body2 := bytes.NewBufferString(`{"setup_token":"` + code + `","full_name":"Admin2","email":"a2@b.com","password":"longenough"}`)
	req2 := httptest.NewRequest("POST", "/api/v1/bootstrap", body2)
	rr2 := httptest.NewRecorder()
	h.Bootstrap(rr2, req2)
	if rr2.Code != http.StatusGone {
		t.Errorf("replay status = %d, want 410", rr2.Code)
	}
}

func TestAuthBootstrap_Validation(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)

	tests := []struct {
		name string
		body string
		want int
	}{
		{"invalid json", `garbage`, http.StatusBadRequest},
		{"name short", `{"full_name":"A","email":"a@b.com","password":"longenough"}`, http.StatusBadRequest},
		{"bad email", `{"full_name":"Admin","email":"x","password":"longenough"}`, http.StatusBadRequest},
		{"short pw", `{"full_name":"Admin","email":"a@b.com","password":"abc"}`, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Each subtest gets its own handler with a fresh deploy-race
			// window — keeps validation cases isolated from each
			// other's bootstrap-window state.
			h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)
			code := armBootstrapForTest(t, h)
			req := httptest.NewRequest("POST", "/api/v1/bootstrap", strings.NewReader(strings.Replace(tt.body, "{", `{"setup_token":"`+code+`",`, 1)))
			rr := httptest.NewRecorder()
			h.Bootstrap(rr, req)
			if rr.Code != tt.want {
				t.Errorf("status = %d, want %d, body=%s", rr.Code, tt.want, rr.Body.String())
			}
		})
	}
}

// ---- WsToken ----

func TestAuthWsToken_Unauthorized(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), true)

	req := httptest.NewRequest("POST", "/api/v1/auth/ws-token", nil)
	rr := httptest.NewRecorder()
	h.WsToken(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rr.Code)
	}
}

func TestAuthWsToken_BrowserSession(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), true)

	req := httptest.NewRequest("POST", "/api/v1/auth/ws-token", nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID, Email: "test@example.com", Name: "Test", SessionID: "browser-session"}))
	rr := httptest.NewRecorder()
	h.WsToken(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]string
	json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp["token"] == "" {
		t.Error("token should be set")
	}
	// Validate generated WS ticket (kind=ws)
	claims, err := v.ValidateWS(resp["token"])
	if err != nil {
		t.Fatalf("validate WS token: %v", err)
	}
	if claims.ID != userID {
		t.Errorf("token sub = %q, want %q", claims.ID, userID)
	}
}

func TestAuthWsToken_CLIToken(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), true)

	req := httptest.NewRequest("POST", "/api/v1/auth/ws-token", nil)
	req.Header.Set("Authorization", "Bearer crewship_cli_someplaintext")
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID, Email: "x@y.com", Name: "n", TokenID: "cli-token-row"}))
	rr := httptest.NewRecorder()
	h.WsToken(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rr.Code, rr.Body.String())
	}
}

// ---- setSessionCookie (via Bootstrap) ----

// Bootstrap is the only handler that still hands out session cookies —
// signup stopped doing so when it was de-enumerated — so the Secure
// cookie contract is pinned here.
func TestAuthBootstrap_SecureCookieOnHTTPS(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v := newTestJWTValidator(t)
	h := NewAuthHandler(db, logger, v, sessions.NewDBStore(db), false)
	code := armBootstrapForTest(t, h)

	body := bytes.NewBufferString(`{"setup_token":"` + code + `","full_name":"Bob","email":"bob@example.com","password":"longenough"}`)
	req := httptest.NewRequest("POST", "/api/v1/bootstrap", body)
	req.Header.Set("X-Forwarded-Proto", "https")
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, body: %s", rr.Code, rr.Body.String())
	}
	gotSecure := false
	for _, c := range rr.Result().Cookies() {
		if c.Name == "__Secure-authjs.session-token" {
			gotSecure = true
			if !c.Secure {
				t.Error("secure cookie should have Secure flag")
			}
		}
	}
	if !gotSecure {
		t.Error("expected __Secure-authjs.session-token under HTTPS")
	}
}

func TestBootstrapDoesNotWarnAboutMissingAdministrator(t *testing.T) {
	t.Setenv("CREWSHIP_OWNER_EMAIL", "")
	path := filepath.Join(t.TempDir(), "fresh.db")
	db, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var warnings strings.Builder
	logger := slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := database.Migrate(t.Context(), db.DB, logger); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(warnings.String(), "NO INSTANCE ADMINISTRATOR") || strings.Contains(warnings.String(), database.RestoreAccountCommand) {
		t.Error("fresh migration advised account recovery")
	}
	check := func(want database.AdministratorSignIn) {
		t.Helper()
		got, err := database.AdministratorLeft(t.Context(), db.DB, nil)
		if err != nil || got != want {
			t.Fatalf("administrator status %q, want %q, error %v", got, want, err)
		}
		lines, err := database.OpenAccountReviews(t.Context(), db.DB)
		if err != nil || len(lines) != 0 {
			t.Errorf("unexpected account reviews %v, error %v", lines, err)
		}
		report := database.CheckUpgrade(t.Context(), db.DB, path)
		if !report.Complete {
			t.Error("incomplete upgrade check")
		}
		for _, f := range report.Findings {
			if f.Code == "no_administrator_left" || f.Code == "administrator_unconfirmed" || f.Code == "suspended_accounts" {
				t.Errorf("unexpected upgrade finding %s", f.Code)
			}
		}
	}
	check(database.NoAccounts)
	h := NewAuthHandler(db.DB, logger, newTestJWTValidator(t), sessions.NewDBStore(db.DB), false)
	code := armBootstrapForTest(t, h)
	body := strings.NewReader(`{"setup_token":"` + code + `","full_name":"First Admin","email":"first@example.test","password":"longenough"}`)
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, httptest.NewRequest("POST", "/api/v1/bootstrap", body))
	if rr.Code != http.StatusCreated {
		t.Fatalf("bootstrap status %d", rr.Code)
	}
	check(database.AdministratorSignsIn)
}
