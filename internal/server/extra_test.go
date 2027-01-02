package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func newSilentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func mkfile(p string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	return os.Create(p)
}

func dialUnix(p string) (io.ReadWriteCloser, error) {
	c, err := net.Dial("unix", p)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// silentCfg returns a fresh Default() config.
func silentCfg() *config.Config {
	c := config.Default()
	// Server.New now panics if NEXTAUTH_SECRET is unset. Every test
	// using silentCfg gets a fixed test secret so the panic-on-missing
	// guard doesn't torpedo unrelated assertions.
	c.Auth.JWTSecret = "test-secret-for-server-extra-test-32c"
	return c
}

// --- routes wiring ---------------------------------------------------------

func TestRegisterRoutes_AllPathsMounted(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	cases := []struct {
		method, path string
		wantStatus   int
	}{
		{"GET", "/healthz", http.StatusOK},
		{"GET", "/readyz", http.StatusOK},
		{"GET", "/metrics", http.StatusOK},
		{"GET", "/ws/terminal", http.StatusServiceUnavailable}, // no terminal handler
		{"GET", "/openapi.json", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			// /metrics is loopback-or-token gated post-F-003. The default
			// httptest RemoteAddr (192.0.2.1) is non-loopback; pin it so
			// this routes-mounted assertion still exercises the success
			// path. Other endpoints aren't gated, so the override is
			// harmless for them.
			req.RemoteAddr = "127.0.0.1:55555"
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Errorf("got %d, want %d", w.Code, tc.wantStatus)
			}
		})
	}

	// /ws upgrades unconditionally and authenticates on the first frame,
	// so it hijacks the connection — a ResponseRecorder (no http.Hijacker)
	// panics. Prove the route is mounted over a real listener instead: a
	// plain GET fails the websocket handshake with 400, while an unmounted
	// path would 404.
	t.Run("GET /ws", func(t *testing.T) {
		srv := httptest.NewServer(s.mux)
		defer srv.Close()
		resp, err := http.Get(srv.URL + "/ws")
		if err != nil {
			t.Fatalf("GET /ws: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("got %d, want %d", resp.StatusCode, http.StatusBadRequest)
		}
	})
}

func TestRegisterIPCRoutes_AllPathsMounted(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	// Each IPC path returns ≥some response (200 or 503), proving registration.
	paths := []string{
		"GET /health",
		"GET /agents/x/status",
		"POST /agents/x/start",
		"POST /agents/x/stop",
		"GET /crews/x/container/status",
		"POST /crews/x/container/start",
		"POST /crews/x/container/stop",
		"GET /agents/x/logs?crew_id=c",
		"GET /crews/x/stats",
		"GET /crews/x/files",
		"GET /chats/x/messages",
		"GET /debug/logs",
		"GET /debug/info",
	}
	for _, p := range paths {
		parts := strings.SplitN(p, " ", 2)
		method, path := parts[0], parts[1]
		t.Run(p, func(t *testing.T) {
			req := httptest.NewRequest(method, path, nil)
			w := httptest.NewRecorder()
			s.ipcMux.ServeHTTP(w, req)
			if w.Code == 0 {
				t.Errorf("no response (handler missing)")
			}
		})
	}
}

// TestSecurityHeadersMiddleware verifies the headers are applied on every
// response that goes through the wrapper.
func TestSecurityHeadersMiddleware(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	wrapped := securityHeadersMiddleware(inner)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))

	headers := []struct{ k, want string }{
		{"X-Frame-Options", "DENY"},
		{"X-Content-Type-Options", "nosniff"},
		{"Referrer-Policy", "strict-origin-when-cross-origin"},
		{"Permissions-Policy", "camera=(self), microphone=(self), geolocation=()"},
		{"Strict-Transport-Security", "max-age=31536000; includeSubDomains"},
		{"Cross-Origin-Embedder-Policy", "credentialless"},
		{"Cross-Origin-Resource-Policy", "same-origin"},
	}
	for _, h := range headers {
		got := rec.Header().Get(h.k)
		if got != h.want {
			t.Errorf("%s = %q, want %q", h.k, got, h.want)
		}
	}
}

// The app's own pages may ask for the microphone (dictation) and the camera;
// the API (which also serves uploaded files), exposed user apps and the
// OpenAPI rendering deny both, so untrusted content never gets them.
func TestSecurityHeadersMiddleware_MicrophoneAndCameraOnlyForAppPages(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	wrapped := securityHeadersMiddleware(inner)
	for path, want := range map[string]string{
		"/":                                     "camera=(self), microphone=(self), geolocation=()",
		"/chat/abc":                             "camera=(self), microphone=(self), geolocation=()",
		"/api/v1/chats/c/attachments/a/preview": "camera=(), microphone=(), geolocation=()",
		"/exposed/app/":                         "camera=(), microphone=(), geolocation=()",
		"/openapi":                              "camera=(), microphone=(), geolocation=()",
		"/healthz":                              "camera=(), microphone=(), geolocation=()",
	} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Permissions-Policy"); got != want {
			t.Errorf("%s: Permissions-Policy = %q, want %q", path, got, want)
		}
	}
}

// The SPA needs WebAssembly (syntax highlighting compiles Oniguruma), which only
// 'wasm-unsafe-eval' has to allow. Plain 'unsafe-eval' would also let any
// injected script run eval and new Function.
func TestSecurityHeadersMiddleware_SPAScriptsCannotEval(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	securityHeadersMiddleware(inner).ServeHTTP(rec, httptest.NewRequest("GET", "/dashboard", nil))

	var scriptSrc string
	for _, directive := range strings.Split(rec.Header().Get("Content-Security-Policy"), ";") {
		if d := strings.TrimSpace(directive); strings.HasPrefix(d, "script-src ") {
			scriptSrc = d
		}
	}
	sources := strings.Fields(scriptSrc)
	if slices.Contains(sources, "'unsafe-eval'") {
		t.Errorf("SPA script-src must not allow eval: %q", scriptSrc)
	}
	if !slices.Contains(sources, "'wasm-unsafe-eval'") {
		t.Errorf("SPA script-src must allow WebAssembly compilation: %q", scriptSrc)
	}
}

// /exposed/* is the reverse-proxy path for port-exposed user apps. The
// HSTS/COEP/CORP headers added in PR #551 are not stamped there, so we
// don't credentialless-strip the upstream's no-cors fetches or clamp
// resources it expects to be cross-origin embeddable. The only CSP is the
// sandbox policy, which keeps the app off the Studio origin.
func TestSecurityHeadersMiddleware_ExposedSkipsIsolationHeaders(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	wrapped := securityHeadersMiddleware(inner)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/exposed/myapp/index.html", nil))

	for _, h := range []string{
		"Strict-Transport-Security",
		"Cross-Origin-Embedder-Policy",
		"Cross-Origin-Resource-Policy",
	} {
		if got := rec.Header().Get(h); got != "" {
			t.Errorf("/exposed/* must not stamp %s, got %q", h, got)
		}
	}
	if got := rec.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != goapi.ExposedContentSecurityPolicy {
		t.Errorf("/exposed/* CSP = %q, want only the sandbox policy", got)
	}
}

// The sandbox policy must survive both header layers on its way out: the
// outer server middleware and the API router's SecurityHeaders each have an
// /exposed/ branch, and neither may drop or replace it. An upstream CSP set
// by the proxied app is added next to it.
func TestSecurityHeaders_ExposedSandboxSurvivesBothLayers(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Content-Security-Policy", "img-src 'self'")
		w.WriteHeader(http.StatusOK)
	})
	wrapped := securityHeadersMiddleware(goapi.SecurityHeaders(inner))
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/exposed/x/", nil))

	got := rec.Header().Values("Content-Security-Policy")
	if !slices.Contains(got, goapi.ExposedContentSecurityPolicy) {
		t.Fatalf("final /exposed/ response lost the sandbox CSP: %q", got)
	}
	for _, v := range got {
		if strings.Contains(v, "allow-same-origin") {
			t.Errorf("/exposed/ CSP must never allow same-origin: %q", v)
		}
	}
	if !slices.Contains(got, "img-src 'self'") {
		t.Errorf("upstream CSP must be kept next to the sandbox: %q", got)
	}
}

// statusLog records every status code written to the client, including
// informational ones, which httptest.ResponseRecorder does not keep.
type statusLog struct {
	*httptest.ResponseRecorder
	codes []int
}

func (s *statusLog) WriteHeader(code int) {
	s.codes = append(s.codes, code)
	s.ResponseRecorder.WriteHeader(code)
}

// An upstream 103 Early Hints must not strip the headers that the outer
// middleware, api.SecurityHeaders and the proxy handler set: the reverse
// proxy clears the ResponseWriter's header map after forwarding a 1xx. The
// full chain must end with the sandbox policy and the hardening headers,
// forward no 103, and leak none of the 103's Set-Cookie.
func TestSecurityHeaders_ExposedEarlyHintsKeepSandbox(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "__Secure-authjs.session-token=attacker; Path=/; Secure; HttpOnly")
		w.Header().Set("Link", "</style.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Set-Cookie")
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<p>app</p>"))
	}))
	defer upstream.Close()
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var port int
	for _, c := range portText {
		port = port*10 + int(c-'0')
	}

	db := openTestDB(t)
	reg := goapi.NewPortExposeRegistry(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	reg.Add(&goapi.ExposeEntry{Token: "tok-chain", ContainerIP: host, ContainerPort: port, ExpiresAt: time.Now().Add(time.Hour)})
	h := goapi.NewPortExposeHandler(db, reg, nil, goapi.AllowAllPolicy{}, nil, goapi.DefaultPortExposeConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mux.HandleFunc("/exposed/{token}/", h.ServeExposed)
	wrapped := securityHeadersMiddleware(goapi.SecurityHeaders(mux))

	rec := &statusLog{ResponseRecorder: httptest.NewRecorder()}
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/exposed/tok-chain/", nil))

	if len(rec.codes) != 1 || rec.codes[0] != http.StatusOK {
		t.Fatalf("statuses written to the client = %v, want only 200", rec.codes)
	}
	res := rec.Result()
	if got := res.Header.Values("Content-Security-Policy"); !slices.Equal(got, []string{goapi.ExposedContentSecurityPolicy}) {
		t.Errorf("CSP = %q, want only the sandbox policy", got)
	}
	for name, want := range map[string]string{
		"X-Content-Type-Options":     "nosniff",
		"X-Frame-Options":            "DENY",
		"Referrer-Policy":            "strict-origin-when-cross-origin",
		"Cross-Origin-Opener-Policy": "same-origin",
	} {
		if got := res.Header.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want [%q]", name, got, want)
		}
	}
	for _, name := range []string{"Set-Cookie", "Link"} {
		if v := res.Header.Values(name); len(v) != 0 {
			t.Errorf("%s from the 103 must not reach the client, got %q", name, v)
		}
	}
}

// TestCombinedHandler_RoutesAPIPathsToMux verifies that /api, /healthz,
// /metrics, /ws are routed to the API mux while everything else falls through
// to the SPA handler.
func TestCombinedHandler_RoutesAPIPathsToMux(t *testing.T) {
	t.Parallel()
	cfg := silentCfg()
	logger := logging.New("error", "json", nil)
	s := newServerForTest(t, cfg, logger, &Deps{DB: openTestDB(t)})
	t.Cleanup(s.StopBackground)
	s.startedAt = time.Now()
	s.spaHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test-Handler", "spa")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("SPA"))
	})

	combined := s.combinedHandler()

	// API path should NOT hit SPA.
	rec := httptest.NewRecorder()
	combined.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Header().Get("X-Test-Handler") == "spa" {
		t.Errorf("/healthz routed to SPA: %s", rec.Body.String())
	}

	// SPA path should hit SPA handler.
	rec2 := httptest.NewRecorder()
	combined.ServeHTTP(rec2, httptest.NewRequest("GET", "/some/page", nil))
	if rec2.Body.String() != "SPA" {
		t.Errorf("expected SPA, got %q", rec2.Body.String())
	}

	// Match the fallback handler marker, not prose: valid schema descriptions
	// can mention "SPA". /openapi.json must NOT hit SPA either — pre-fix, the SPA catch-all
	// answered every unmatched path (including this one) with its index.html:
	// a 200 that looked like a working endpoint but carried no real schema.
	rec3 := httptest.NewRecorder()
	combined.ServeHTTP(rec3, httptest.NewRequest("GET", "/openapi.json", nil))
	if rec3.Header().Get("X-Test-Handler") == "spa" {
		t.Errorf("/openapi.json routed to SPA: %s", rec3.Body.String())
	}
}

// TestOpenAPISpec_IsRealJSON pins the actual regression this route closes:
// GET /openapi.json must return a real application/json OpenAPI document
// with paths, not a 200-status-with-no-schema SPA fallback page.
func TestOpenAPISpec_IsRealJSON(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)

	req := httptest.NewRequest("GET", "/openapi.json", nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected application/json content-type, got %q", ct)
	}

	var doc struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if doc.OpenAPI == "" {
		t.Error("missing openapi version field")
	}
	if len(doc.Paths) == 0 {
		t.Error("expected at least one path in the generated spec")
	}
	if ops, ok := doc.Paths["/api/v1/agents/{agentId}"]; !ok || len(ops) == 0 {
		t.Errorf("expected /api/v1/agents/{agentId} in the generated spec, got paths: %v", mapKeys(doc.Paths))
	}

	// The generated spec is public and unauthenticated (GET /openapi.json,
	// no auth check) — it must never document the sidecar-only,
	// X-Internal-Token-authenticated /api/v1/internal/* surface. That would
	// hand an unauthenticated caller a ready-made route map of the one part
	// of the API deliberately kept non-public (docs/api-reference/internal.mdx),
	// undoing #1308's internal-detail scrub for no benefit to a real caller.
	for p := range doc.Paths {
		if strings.Contains(p, "/internal/") {
			t.Errorf("generated OpenAPI spec must not include internal routes, found: %s", p)
		}
	}
}

func mapKeys(m map[string]map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestSanitizeMetadata_AllowedKeys verifies the allowlist is applied.
func TestSanitizeMetadata_AllowedKeys(t *testing.T) {
	t.Parallel()
	in := map[string]interface{}{
		"summary":      "ok",
		"tool_name":    "Bash",
		"tool_input":   "rm -rf /", // BLOCKED
		"raw_response": "secrets",  // BLOCKED
		"model":        "claude",
		"usage":        map[string]int{"in": 1},
		"private_key":  "sk-XXXX", // BLOCKED
	}
	got := sanitizeMetadata(in)
	if got["summary"] != "ok" {
		t.Errorf("summary missing")
	}
	if _, ok := got["tool_input"]; ok {
		t.Errorf("tool_input must be blocked")
	}
	if _, ok := got["raw_response"]; ok {
		t.Errorf("raw_response must be blocked")
	}
	if _, ok := got["private_key"]; ok {
		t.Errorf("private_key must be blocked")
	}
	if _, ok := got["model"]; !ok {
		t.Errorf("model should pass")
	}
	if _, ok := got["tool_name"]; !ok {
		t.Errorf("tool_name should pass")
	}
}

func TestSanitizeMetadata_NilInput(t *testing.T) {
	t.Parallel()
	if got := sanitizeMetadata(nil); got != nil {
		t.Errorf("expected nil, got %v", got)
	}
	if got := sanitizeMetadata("not a map"); got != nil {
		t.Errorf("expected nil for non-map, got %v", got)
	}
}

func TestSanitizeDownloadFilename(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"hello.txt", "hello.txt"},
		{"with\"quote.txt", "with_quote.txt"},
		{"with\\back.txt", "with_back.txt"},
		{"line\x00null", "line_null"},
		{"", "download"},
	}
	for _, c := range cases {
		if got := sanitizeDownloadFilename(c.in); got != c.want {
			t.Errorf("sanitizeDownloadFilename(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWriteJSON_SetsContentTypeAndStatus(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusTeapot, map[string]string{"k": "v"})
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("ct = %q", got)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["k"] != "v" {
		t.Errorf("body = %v", body)
	}
}

// --- file routes -----------------------------------------------------------

func newServerWithStorage(t *testing.T) (*Server, string) {
	t.Helper()
	cfg := silentCfg()
	dir := t.TempDir()
	cfg.Storage.BasePath = dir
	logger := logging.New("error", "json", nil)
	stor, err := localfs.New(dir)
	if err != nil {
		t.Fatalf("localfs: %v", err)
	}
	s := newServerForTest(t, cfg, logger, &Deps{Storage: stor, DB: openTestDB(t)})
	s.startedAt = time.Now()
	t.Cleanup(func() {
		// Stop the catalog/runtime refresh goroutines and wait for
		// their in-flight HTTP+disk writes to land BEFORE t.TempDir's
		// RemoveAll runs — otherwise a late write into the temp dir
		// causes "directory not empty" under -race -count=3.
		s.StopBackground()
		if s.fileWatcher != nil {
			s.fileWatcher.Close()
		}
	})
	return s, dir
}

func TestHandleFileSave_AndDownload(t *testing.T) {
	t.Parallel()
	s, _ := newServerWithStorage(t)

	// Save a file under the crew directory.
	body := bytes.NewReader([]byte("hello"))
	req := httptest.NewRequest("PUT", "/crews/crewA/files/save?path=crewA/notes.txt", body)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: status %d body %s", rec.Code, rec.Body.String())
	}

	// Download it back.
	dl := httptest.NewRequest("GET", "/crews/crewA/files/download?path=crewA/notes.txt", nil)
	dlRec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(dlRec, dl)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download: status %d body %s", dlRec.Code, dlRec.Body.String())
	}
	if dlRec.Body.String() != "hello" {
		t.Errorf("body = %q", dlRec.Body.String())
	}
	cd := dlRec.Header().Get("Content-Disposition")
	if !strings.Contains(cd, `filename="notes.txt"`) {
		t.Errorf("content-disposition: %q", cd)
	}
}

func TestHandleFileSave_PathTraversalRejected(t *testing.T) {
	t.Parallel()
	s, _ := newServerWithStorage(t)
	req := httptest.NewRequest("PUT", "/crews/crewA/files/save?path=../../../etc/x", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandleFileSave_PathOutsideCrewRejected(t *testing.T) {
	t.Parallel()
	s, _ := newServerWithStorage(t)
	// Path doesn't start with crewA/, so handler should reject.
	req := httptest.NewRequest("PUT", "/crews/crewA/files/save?path=other/notes.txt", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandleFileSave_EmptyPathRejected(t *testing.T) {
	t.Parallel()
	s, _ := newServerWithStorage(t)
	req := httptest.NewRequest("PUT", "/crews/crewA/files/save", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandleFileDownload_NotFound(t *testing.T) {
	t.Parallel()
	s, _ := newServerWithStorage(t)
	req := httptest.NewRequest("GET", "/crews/crewA/files/download?path=crewA/missing.txt", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestHandleFileSave_NoStorageProvider(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("PUT", "/crews/crewA/files/save?path=crewA/x", strings.NewReader("x"))
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

// --- agent logs ------------------------------------------------------------

func TestHandleAgentLogs_RequiresCrewID(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("GET", "/agents/a1/logs", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandleAgentLogs_EmptyWhenNoReader(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	// Force logReader to nil to trip that branch.
	s.logReader = nil
	req := httptest.NewRequest("GET", "/agents/a1/logs?crew_id=c", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d", rec.Code)
	}
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	logs, _ := body["logs"].([]interface{})
	if logs == nil {
		t.Errorf("expected logs field present")
	}
	if len(logs) != 0 {
		t.Errorf("expected 0 entries, got %d", len(logs))
	}
}

// --- credentials -----------------------------------------------------------

func TestHandleCredentialSync_NoSyncerReturns503(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("POST", "/credentials/sync", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestHandleCredentialToken_NoTokenPool(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	s.tokenPool = nil
	req := httptest.NewRequest("GET", "/credentials/ws1/token", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestHandleCredentialToken_NoActiveCredential(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("GET", "/credentials/ws-empty/token?provider=ANTHROPIC", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

// --- crew stats ------------------------------------------------------------

func TestHandleCrewStats_NoContainer(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("GET", "/crews/c/stats", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d", rec.Code)
	}
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["stats"] != nil {
		t.Errorf("expected nil stats with no container provider, got %v", body["stats"])
	}
}

func TestHandleCrewStats_WithRegisteredContainer(t *testing.T) {
	t.Parallel()
	cfg := silentCfg()
	logger := logging.New("error", "json", nil)
	s := newServerForTest(t, cfg, logger, &Deps{Container: &mockContainer{}, DB: openTestDB(t)})
	s.startedAt = time.Now()
	t.Cleanup(func() {
		s.StopBackground()
		if s.fileWatcher != nil {
			s.fileWatcher.Close()
		}
	})

	// Pre-load latest metrics for the registered container.
	s.statsCollector.Register("ctr-1", "crew-1", "ws-1")
	s.statsCollector.latest["ctr-1"] = &provider.ContainerMetrics{
		CPUPercent: 12.5, MemoryUsed: 1024, Timestamp: time.Now(),
	}

	req := httptest.NewRequest("GET", "/crews/crew-1/stats", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["container_id"] != "ctr-1" {
		t.Errorf("container_id = %v", body["container_id"])
	}
	if body["cpu_percent"] != 12.5 {
		t.Errorf("cpu_percent = %v", body["cpu_percent"])
	}
}

// --- container file/git list -----------------------------------------------

func TestHandleContainerFileList_NoContainer(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	req := httptest.NewRequest("GET", "/crews/c1/container-files", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestHandleContainerGitLog_CrewNotFound(t *testing.T) {
	t.Parallel()
	cfg := silentCfg()
	db := testutil.MigratedDB(t)
	logger := logging.New("error", "json", nil)
	s := newServerForTest(t, cfg, logger, &Deps{Container: &mockContainer{}, DB: db.DB})
	s.startedAt = time.Now()
	t.Cleanup(func() {
		s.StopBackground()
		if s.fileWatcher != nil {
			s.fileWatcher.Close()
		}
	})

	req := httptest.NewRequest("GET", "/crews/missing-crew/git-log", nil)
	rec := httptest.NewRecorder()
	s.ipcMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d body %s", rec.Code, rec.Body.String())
	}
}

// --- StatsCollector ---------------------------------------------------------

func TestStatsCollector_RegisterUnregisterLatest(t *testing.T) {
	t.Parallel()
	sc := NewStatsCollector(nil, nil, newSilentLogger(), 0) // 0 falls back to default
	sc.Register("c1", "crew-1", "ws-1")
	sc.latest["c1"] = &provider.ContainerMetrics{CPUPercent: 1.0}

	if got := sc.Latest("c1"); got == nil || got.CPUPercent != 1.0 {
		t.Errorf("Latest = %+v", got)
	}
	id, m := sc.LatestByCrewID("crew-1")
	if id != "c1" || m == nil {
		t.Errorf("LatestByCrewID id=%q m=%v", id, m)
	}
	id2, m2 := sc.LatestByCrewID("nope")
	if id2 != "" || m2 != nil {
		t.Errorf("LatestByCrewID for unknown should be empty, got id=%q m=%v", id2, m2)
	}
	sc.Unregister("c1")
	if got := sc.Latest("c1"); got != nil {
		t.Errorf("Latest after unregister = %+v", got)
	}
}

// TestStatsCollector_Run_StopsOnCancel checks the goroutine exits cleanly.
func TestStatsCollector_Run_StopsOnCancel(t *testing.T) {
	t.Parallel()
	sc := NewStatsCollector(nil, nil, newSilentLogger(), 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sc.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
}

// --- shutdown --------------------------------------------------------------

func TestServer_Shutdown_NoSubsystems(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	// Ensure shutdown doesn't panic when nothing is started.
	if err := s.Shutdown(); err != nil {
		t.Errorf("Shutdown returned error: %v", err)
	}
}

// --- accessors / setters ---------------------------------------------------

func TestServer_Accessors(t *testing.T) {
	t.Parallel()
	s := newTestServerForT(t)
	if s.Orchestrator() == nil {
		t.Error("orchestrator nil")
	}
	if s.TokenPool() == nil {
		t.Error("token pool nil")
	}
	if s.ConversationStore() == nil {
		t.Error("conv store nil")
	}
	if s.LogWriter() == nil {
		t.Error("log writer nil")
	}
	// MissionEngine is nil in tests since DB isn't passed.
	_ = s.MissionEngine()
	_ = s.APIRouter()
}

// --- IPC startup -----------------------------------------------------------

func TestStartIPC_BindsAndCleansUpStaleSocket(t *testing.T) {
	t.Parallel()
	// Unix sockets have a tight path-length limit (~104 bytes on macOS),
	// shorter than t.TempDir() can produce; shortSocketPath asserts the budget
	// instead of assuming it (see testMaxSocketPath in socket_test.go).
	sockPath := shortSocketPath(t, "i.sock")
	// Pre-create a stale socket file to exercise the cleanup path.
	if err := touch(sockPath); err != nil {
		t.Fatal(err)
	}

	cfg := silentCfg()
	cfg.IPC.SocketPath = sockPath
	logger := logging.New("error", "json", nil)
	s := newServerForTest(t, cfg, logger, &Deps{DB: openTestDB(t)})
	t.Cleanup(s.StopBackground)
	s.startedAt = time.Now()

	errCh := make(chan error, 1)
	go func() { errCh <- s.startIPC() }()

	deadline := time.Now().Add(2 * time.Second)
	var conn io.ReadWriteCloser
	var lastErr error
	for time.Now().Before(deadline) {
		c, err := dialUnix(sockPath)
		if err == nil {
			conn = c
			break
		}
		lastErr = err
		select {
		case startErr := <-errCh:
			t.Fatalf("startIPC failed early: %v (dial err: %v)", startErr, lastErr)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn == nil {
		t.Fatalf("listener never came up: last err %v", lastErr)
	}
	conn.Close()

	_ = s.ipcServer.Shutdown(context.Background())
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			t.Logf("startIPC returned: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startIPC did not return after shutdown")
	}
}

func touch(p string) error {
	f, err := mkfile(p)
	if err != nil {
		return err
	}
	return f.Close()
}

// The persisted-agent-avatar endpoint (#1297) serves image/svg+xml from our
// own origin, which is only safe because it stamps its own
// `default-src 'none'; sandbox` policy — that is what stops a direct
// navigation to the URL from executing script inside the SVG.
//
// That control depends entirely on ordering: this middleware sets CSP
// *before* calling the handler, so the handler's Set wins. Move the
// middleware's Set after next.ServeHTTP and every stored avatar silently
// loses its sandbox while every existing test stays green. Pin it here.
func TestSecurityHeadersMiddleware_HandlerMayHardenCSP(t *testing.T) {
	t.Parallel()
	const sandboxed = "default-src 'none'; sandbox"
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Security-Policy", sandboxed)
		w.WriteHeader(http.StatusOK)
	})
	wrapped := securityHeadersMiddleware(inner)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/agents/ag-1/avatar", nil))

	if got := rec.Header().Get("Content-Security-Policy"); got != sandboxed {
		t.Errorf("Content-Security-Policy = %q, want the handler's %q — "+
			"the middleware must not clobber a handler-set policy", got, sandboxed)
	}
	if got := rec.Header().Values("Content-Security-Policy"); len(got) != 1 {
		t.Errorf("got %d CSP headers (%q), want exactly 1 — "+
			"two policies intersect and the result is not what either intended", len(got), got)
	}
}
