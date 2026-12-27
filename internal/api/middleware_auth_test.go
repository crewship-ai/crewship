package api

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestExtractToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		header string
		cookie *http.Cookie
		want   string
	}{
		{"bearer", "Bearer abc.def.ghi", nil, "abc.def.ghi"},
		{"empty", "", nil, ""},
		{"non-bearer scheme", "Basic foo", nil, ""},
		{"cookie session", "", &http.Cookie{Name: "authjs.session-token", Value: "cookie-jwe"}, "cookie-jwe"},
		{"cookie secure session", "", &http.Cookie{Name: "__Secure-authjs.session-token", Value: "secure-jwe"}, "secure-jwe"},
		{"unrelated cookie", "", &http.Cookie{Name: "other", Value: "val"}, ""},
		{"bearer wins over cookie", "Bearer header-tok", &http.Cookie{Name: "authjs.session-token", Value: "cookie-tok"}, "header-tok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			if tt.cookie != nil {
				req.AddCookie(tt.cookie)
			}
			got := extractToken(req)
			if got != tt.want {
				t.Errorf("extractToken = %q, want %q", got, tt.want)
			}
		})
	}
}

// Over HTTPS the server only issues __Secure-authjs.session-token, so an
// unprefixed session cookie there was set by someone else (a sibling
// subdomain, or an injected plain-HTTP response) and must never pick the
// session, neither ahead of the real cookie nor on its own.
func TestExtractToken_HTTPSIgnoresUnprefixedCookie(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest("GET", "https://studio.example/api/v1/me", nil)
	req.TLS = &tls.ConnectionState{}
	req.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: "tossed"})
	req.AddCookie(&http.Cookie{Name: "__Secure-authjs.session-token", Value: "real"})
	if got := extractToken(req); got != "real" {
		t.Fatalf("extractToken = %q, want the __Secure- cookie", got)
	}

	only := httptest.NewRequest("GET", "https://studio.example/api/v1/me", nil)
	only.TLS = &tls.ConnectionState{}
	only.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: "tossed"})
	if got := extractToken(only); got != "" {
		t.Fatalf("unprefixed cookie must not authenticate over HTTPS, got %q", got)
	}

	// A TLS-terminating proxy that says https counts as HTTPS too.
	proxied := httptest.NewRequest("GET", "http://studio.example/api/v1/me", nil)
	proxied.Header.Set("X-Forwarded-Proto", "https")
	proxied.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: "tossed"})
	if got := extractToken(proxied); got != "" {
		t.Fatalf("unprefixed cookie must not authenticate behind an HTTPS proxy, got %q", got)
	}
}

func TestRequireAuth_NoToken(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	called := false
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))

	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rr.Code)
	}
	if called {
		t.Error("next handler should not have been called")
	}
}

func TestRequireAuth_BadJWT(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer not.a.valid.jwt")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rr.Code)
	}
}

func TestRequireAuth_ValidJWT(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	store := sessions.NewDBStore(db)

	// Mint a real session row so the middleware's revoke-check passes.
	sess, err := store.Create(t.Context(), userID, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	tok, err := v.IssueAccessToken(userID, sess.ID, "Test", "test@example.com")
	if err != nil {
		t.Fatalf("create token: %v", err)
	}

	mw := NewAuthMiddleware(v, store, db, logger)
	var gotUser *AuthUser
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser = UserFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if gotUser == nil || gotUser.ID != userID {
		t.Errorf("user = %+v, want ID=%s", gotUser, userID)
	}
}

func TestRequireAuth_CLIToken(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	// Insert a CLI token whose hash matches a known plaintext
	plaintext := "crewship_cli_aabbccdd11223344556677889900"
	hash := sha256Hex(plaintext)
	if _, err := db.Exec(`INSERT INTO cli_tokens (id, user_id, name, token_hash, created_at) VALUES (?, ?, ?, ?, datetime('now'))`,
		"clt1", userID, "test-cli", hash); err != nil {
		t.Fatalf("seed cli token: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	var gotUser *AuthUser
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUser = UserFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body: %s", rr.Code, rr.Body.String())
	}
	if gotUser == nil || gotUser.ID != userID {
		t.Errorf("got user = %+v, want ID=%s", gotUser, userID)
	}
}

func TestRequireAuth_BadCLIToken(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer crewship_cli_does-not-exist-in-db")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rr.Code)
	}
}

// TestRequireAuth_CLITokenLookupError_Returns500 pins the second half
// of #2259: a query/scan/driver error out of the CLI-token lookup is
// NOT the same thing as an invalid token, and must not be reported as
// session_invalid. Before this fix, RequireAuth collapsed every
// lookupCLIToken error into a generic 401 — that's what let the
// NULL-full_name bug masquerade as "your session is invalid" instead
// of the "something is broken in the lookup" it actually was.
//
// A real token+row is seeded (so the token itself is valid), then the
// users table is dropped out from under the JOIN mid-test to force a
// driver error distinct from both sql.ErrNoRows and "invalid CLI
// token". The middleware must answer 500, not 401.
func TestRequireAuth_CLITokenLookupError_Returns500(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	plaintext := "crewship_cli_dbfail00112233445566778899"
	hash := sha256Hex(plaintext)
	if _, err := db.ExecContext(context.Background(), `INSERT INTO cli_tokens (id, user_id, name, token_hash, created_at) VALUES (?, ?, ?, ?, datetime('now'))`,
		"clt-dbfail", userID, "will-fail", hash); err != nil {
		t.Fatalf("seed cli token: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)

	// Force the lookup query to fail with a driver error rather than
	// sql.ErrNoRows or a NULL-scan mismatch — closing the DB out from
	// under the middleware is deliberately a different failure shape
	// than #2259's own bug (already fixed and covered by
	// cli_token_test.go) to prove this change is general, not a
	// one-off patch for that specific case. Dropping the `users`
	// table instead was tried and rejected: SQLite refuses it with a
	// FOREIGN KEY constraint failure once seed rows reference it.
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	handler := mw.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 for a lookup driver error, body: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), reasonSessionInvalid) {
		t.Errorf("body should not report %q for a driver error, got: %s", reasonSessionInvalid, rr.Body.String())
	}
}

func TestRequireWorkspace_NoUser(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))
	req := httptest.NewRequest("GET", "/?workspace_id=ws", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rr.Code)
	}
}

func TestRequireWorkspace_MissingID(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestRequireWorkspace_NotMember(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	// Insert workspace WITHOUT membership
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws-orphan', 'Other', 'other')`); err != nil {
		t.Fatalf("seed ws: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach handler")
	}))
	req := httptest.NewRequest("GET", "/?workspace_id=ws-orphan", nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rr.Code)
	}
	// The web app checks its membership on this code, not on the sentence.
	if body := rr.Body.String(); !strings.Contains(body, `"code":"not_workspace_member"`) {
		t.Errorf("body = %s, want code not_workspace_member", body)
	}
}

func TestRequireWorkspace_OK(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	var gotRole, gotWS string
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRole = RoleFromContext(r.Context())
		gotWS = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/?workspace_id="+wsID, nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rr.Code, rr.Body.String())
	}
	if gotRole != "OWNER" || gotWS != wsID {
		t.Errorf("got role=%s ws=%s, want OWNER ws=%s", gotRole, gotWS, wsID)
	}
}

// TestRequireWorkspace_BySlug pins the inbox-403 fix: a member who passes the
// workspace SLUG (not the CUID) as workspace_id must resolve to the canonical
// id + role, not 403. The CLI's inbox commands set workspace_id explicitly to
// the configured value (often a slug), bypassing the client's slug→id rewrite;
// the old id-only membership lookup never matched a slug and rejected a
// legitimate OWNER. Downstream handlers must see the resolved CUID in context.
func TestRequireWorkspace_BySlug(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID) // id=test-workspace-id, slug=test
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	var gotRole, gotWS string
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRole = RoleFromContext(r.Context())
		gotWS = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// Pass the SLUG, not the id.
	req := httptest.NewRequest("GET", "/?workspace_id=test", nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (slug must resolve, not 403); body=%s", rr.Code, rr.Body.String())
	}
	if gotRole != "OWNER" {
		t.Errorf("role = %q, want OWNER", gotRole)
	}
	// Context must carry the canonical CUID, never the slug — handlers filter
	// inbox_items by this value.
	if gotWS != wsID {
		t.Errorf("context workspace = %q, want canonical id %q (not the slug)", gotWS, wsID)
	}
}

// TestRequireWorkspace_ByHeader pins the Memory-tab fix: several frontend
// surfaces (the agent Memory tab, crew policy controls, privacy section) pass
// the workspace via the `X-Workspace-ID` header rather than a `workspace_id`
// query param. The middleware only read query/path, so every one of those
// panels 400'd with "workspace_id is required" — the entire Memory tab
// (AGENT.md / CREW.md / PERSONA / Peers) rendered "list versions failed: 400".
// The header is validated against membership exactly like the query param, so
// honouring it is a source of input, not of trust.
func TestRequireWorkspace_ByHeader(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID) // id=test-workspace-id, slug=test
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	var gotRole, gotWS string
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRole = RoleFromContext(r.Context())
		gotWS = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// No workspace_id query param, no path value — only the header (slug form,
	// matching what the memory-tab passes).
	req := httptest.NewRequest("GET", "/api/v1/memory/versions?path=agent:x/AGENT.md", nil)
	req.Header.Set("X-Workspace-ID", "test")
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (X-Workspace-ID header must resolve, not 400); body=%s", rr.Code, rr.Body.String())
	}
	if gotRole != "OWNER" {
		t.Errorf("role = %q, want OWNER", gotRole)
	}
	// Context must carry the canonical CUID, resolved from the header's slug.
	if gotWS != wsID {
		t.Errorf("context workspace = %q, want canonical id %q", gotWS, wsID)
	}
}

// TestRequireWorkspace_QueryBeatsHeader pins precedence: when BOTH a
// workspace_id query param and an X-Workspace-ID header are present, the query
// param wins. This keeps the 152 existing query-param callers' behaviour
// byte-for-byte unchanged; the header is a pure fallback for the handful of
// header-only callers.
func TestRequireWorkspace_QueryBeatsHeader(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID) // slug=test
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}

	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	var gotWS string
	handler := mw.RequireWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotWS = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// Query param is the real (slug) workspace; header points at a bogus one.
	// The query param must win → 200 + resolved id. If the header won we'd get
	// a 403 (not a member of "bogus-ws").
	req := httptest.NewRequest("GET", "/?workspace_id=test", nil)
	req.Header.Set("X-Workspace-ID", "bogus-ws")
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (query param must take precedence over header); body=%s", rr.Code, rr.Body.String())
	}
	if gotWS != wsID {
		t.Errorf("context workspace = %q, want canonical id %q from query param", gotWS, wsID)
	}
}

// TestInbox_OwnerViaSlug_EndToEnd runs the real RequireWorkspace middleware in
// front of the inbox List + BulkPatchState handlers and drives them with the
// workspace SLUG as workspace_id — the exact shape `crewship inbox list` /
// `inbox bulk` send. Before the slug-tolerant lookup this 403'd a workspace
// OWNER on the inbox surface while crews/routines worked; this pins that an
// OWNER can both read and mutate their inbox via the slug.
func TestInbox_OwnerViaSlug_EndToEnd(t *testing.T) {
	t.Parallel()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID) // id=test-workspace-id, slug=test
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	mw := NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
	h := NewInboxHandler(db, logger, nil)

	// One non-blocking message the OWNER can list + bulk-resolve.
	if _, err := db.Exec(`
		INSERT INTO inbox_items (id, workspace_id, kind, source_id, title, body_md,
			sender_type, state, priority, blocking, payload_json, created_at, updated_at)
		VALUES ('e2e-msg', ?, 'message', 'src-e2e', 'hi', '', 'system', 'unread', 'medium', 0, '{}',
			?, ?)`, wsID, time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed inbox item: %v", err)
	}

	withUserReq := func(r *http.Request) *http.Request {
		return r.WithContext(withUser(r.Context(), &AuthUser{ID: userID}))
	}

	// GET /inbox?workspace_id=<slug>
	listReq := withUserReq(httptest.NewRequest("GET", "/api/v1/inbox?workspace_id=test&state=unread", nil))
	listRR := httptest.NewRecorder()
	mw.RequireWorkspace(http.HandlerFunc(h.List)).ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK {
		t.Fatalf("inbox list via slug: status = %d, want 200; body=%s", listRR.Code, listRR.Body.String())
	}

	// POST /inbox/bulk?workspace_id=<slug>
	bulkReq := withUserReq(httptest.NewRequest("POST", "/api/v1/inbox/bulk?workspace_id=test",
		strings.NewReader(`{"ids":["e2e-msg"],"state":"resolved","resolved_action":"dismissed"}`)))
	bulkRR := httptest.NewRecorder()
	mw.RequireWorkspace(http.HandlerFunc(h.BulkPatchState)).ServeHTTP(bulkRR, bulkReq)
	if bulkRR.Code != http.StatusOK {
		t.Fatalf("inbox bulk via slug: status = %d, want 200; body=%s", bulkRR.Code, bulkRR.Body.String())
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM inbox_items WHERE id='e2e-msg'`).Scan(&state); err != nil {
		t.Fatalf("readback: %v", err)
	}
	if state != "resolved" {
		t.Errorf("after bulk: state = %q, want resolved", state)
	}
}

func TestInternalWsCtx(t *testing.T) {
	t.Parallel()
	called := false
	var gotWS string
	wrapped := internalWsCtx(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		gotWS = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// Missing workspace_id => 400
	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	wrapped.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
	if called {
		t.Error("next must not be called")
	}

	// Provided workspace_id => OK
	req = httptest.NewRequest("GET", "/?workspace_id=ws-x", nil)
	rr = httptest.NewRecorder()
	wrapped.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rr.Code)
	}
	if gotWS != "ws-x" {
		t.Errorf("workspace_id = %q, want ws-x", gotWS)
	}
}

func TestUserFromContext_Empty(t *testing.T) {
	t.Parallel()
	if u := UserFromContext(httptest.NewRequest("GET", "/", nil).Context()); u != nil {
		t.Errorf("want nil, got %+v", u)
	}
	if got := WorkspaceIDFromContext(httptest.NewRequest("GET", "/", nil).Context()); got != "" {
		t.Errorf("want empty, got %q", got)
	}
	if got := RoleFromContext(httptest.NewRequest("GET", "/", nil).Context()); got != "" {
		t.Errorf("want empty, got %q", got)
	}
}
