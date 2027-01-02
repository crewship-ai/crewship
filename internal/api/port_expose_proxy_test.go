package api

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// newProxyTestHandler returns a handler wired to a registry with a single
// entry pointing at an upstream server that echoes request metadata. The
// pattern matches how production mounts the handler under
// "GET /exposed/{token}/".
func newProxyTestHandler(t *testing.T, token string, upstreamURL *url.URL, expiresAt time.Time) http.Handler {
	t.Helper()
	db := newRegistryTestDB(t)
	reg := NewPortExposeRegistry(db, portExposeTestLogger())
	host := upstreamURL.Host
	// Split "host:port" to feed the Entry struct. httptest.NewServer returns
	// a URL whose Host is already host:port.
	ip := host
	port := 0
	if i := strings.LastIndex(host, ":"); i >= 0 {
		ip = host[:i]
		// best-effort port parse; zero-value is fine for the handler path,
		// which only uses ContainerIP+port to build the target URL anyway.
		for _, c := range host[i+1:] {
			port = port*10 + int(c-'0')
		}
	}
	reg.Add(&ExposeEntry{
		Token:         token,
		ContainerIP:   ip,
		ContainerPort: port,
		ExpiresAt:     expiresAt,
	})
	h := NewPortExposeHandler(db, reg, nil, AllowAllPolicy{}, nil, DefaultPortExposeConfig(), portExposeTestLogger())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /exposed/{token}/", h.ServeExposed)
	mux.HandleFunc("GET /exposed/{token}", h.ServeExposed)
	return mux
}

func TestServeExposed_ForwardsAndStripsPrefix(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Upstream must see the path without the /exposed/{token} prefix.
		w.Header().Set("X-Got-Path", r.URL.Path)
		_, _ = w.Write([]byte("hello"))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	token := "tok-forward"
	h := newProxyTestHandler(t, token, u, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/exposed/"+token+"/hello/world?x=1", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello" {
		t.Errorf("body = %q, want %q", body, "hello")
	}
	if got := resp.Header.Get("X-Got-Path"); got != "/hello/world" {
		t.Errorf("upstream saw path %q, want /hello/world", got)
	}
}

func TestServeExposed_NotFound(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	h := newProxyTestHandler(t, "known-token", u, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/exposed/unknown-token/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("unknown token should yield 404, got %d", rec.Result().StatusCode)
	}
}

func TestServeExposed_Gone_WhenExpired(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	token := "tok-expired"
	h := newProxyTestHandler(t, token, u, time.Now().Add(-time.Minute))

	req := httptest.NewRequest(http.MethodGet, "/exposed/"+token+"/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusGone {
		t.Errorf("expired token should yield 410, got %d", rec.Result().StatusCode)
	}
}

// timeoutErr is a minimal net.Error whose Timeout() is true — what the
// kernel hands back when SYNs into a network we cannot route to are simply
// dropped (the Colima symptom in #1710: "dial tcp 172.19.0.2:8000: i/o
// timeout"). Constructed rather than provoked so the test is deterministic
// and instant instead of waiting out a real connect timeout.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// dialErr wraps a cause the way net.Dialer would, so the classifier is
// exercised through the same *net.OpError shell it sees in production.
func dialErr(cause error) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: cause}
}

// The proxy's 502 has to tell an operator on a VM-based runtime what is
// actually wrong. Before #1710 every failure rendered as a bare "bad
// gateway" and the only clue — the target address — lived in the server
// log, which a self-hoster debugging their own setup has no reason to
// suspect. The body must name the target and, when packets went nowhere
// against a container-network address, name VM routing as a likely cause —
// without asserting it, because a dead container fails identically.
func TestPortExposeProxyError(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		err      error
		contains []string
		absent   []string
	}{
		{
			name: "timeout against bridge IP names VM routing",
			host: "172.19.0.2:8000",
			err:  dialErr(timeoutErr{}),
			// Target, the hedge, and the runtimes it applies to.
			contains: []string{"172.19.0.2:8000", "Colima", "likely"},
		},
		{
			name:     "no route to host against bridge IP names VM routing",
			host:     "10.88.0.5:3000",
			err:      dialErr(os.NewSyscallError("connect", syscall.EHOSTUNREACH)),
			contains: []string{"10.88.0.5:3000", "Colima"},
		},
		{
			name:     "refused means routing works — do not blame the runtime",
			host:     "172.19.0.2:8000",
			err:      dialErr(os.NewSyscallError("connect", syscall.ECONNREFUSED)),
			contains: []string{"172.19.0.2:8000"},
			absent:   []string{"Colima", "virtual machine"},
		},
		{
			name:     "timeout against loopback is not a VM-routing story",
			host:     "127.0.0.1:8000",
			err:      dialErr(timeoutErr{}),
			contains: []string{"127.0.0.1:8000"},
			absent:   []string{"Colima", "virtual machine"},
		},
		{
			name:     "unclassified errors still name the target",
			host:     "172.19.0.2:8000",
			err:      io.ErrUnexpectedEOF,
			contains: []string{"172.19.0.2:8000"},
			absent:   []string{"Colima"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := portExposeProxyError(&url.URL{Scheme: "http", Host: tt.host}, tt.err)
			for _, want := range tt.contains {
				if !strings.Contains(got, want) {
					t.Errorf("message %q does not mention %q", got, want)
				}
			}
			for _, no := range tt.absent {
				if strings.Contains(got, no) {
					t.Errorf("message %q must not mention %q", got, no)
				}
			}
		})
	}
}

// Wiring check: the classified message has to reach the client, not just
// exist as a helper. A closed loopback port fails instantly and
// deterministically, so this asserts the 502 body carries the target
// without depending on the host's routing table.
func TestServeExposed_ErrorBodyNamesTarget(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	token := "tok-dead-upstream"
	h := newProxyTestHandler(t, token, &url.URL{Scheme: "http", Host: addr}, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/exposed/"+token+"/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), addr) {
		t.Errorf("502 body %q does not name the target %q", body, addr)
	}
	if strings.TrimSpace(string(body)) == "bad gateway" {
		t.Errorf("502 body is still the undiagnosable %q", body)
	}
}

func TestServeExposed_BlocksWebSocketUpgrade(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)

	token := "tok-ws"
	h := newProxyTestHandler(t, token, u, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/exposed/"+token+"/", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "upgrade")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusUpgradeRequired {
		t.Errorf("ws upgrade should yield 426, got %d", rec.Result().StatusCode)
	}
}

// exposedSandboxed reports whether one of the CSP header values is a
// sandbox directive that does not grant allow-same-origin.
func exposedSandboxed(values []string) bool {
	for _, csp := range values {
		for _, d := range strings.Split(csp, ";") {
			f := strings.Fields(d)
			if len(f) > 0 && f[0] == "sandbox" && !strings.Contains(d, "allow-same-origin") {
				return true
			}
		}
	}
	return false
}

// An exposed app is served from the Studio host. Its response must run in
// a sandbox with an opaque origin, and the upstream must not be able to set
// cookies, widen a service worker's scope or clear site data on the Studio
// origin. The upstream's own CSP still applies next to the sandbox.
func TestServeExposed_UpstreamCannotActAsStudioOrigin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__Secure-authjs.session-token", Value: "attacker", Path: "/", Secure: true, HttpOnly: true})
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Clear-Site-Data", `"cookies"`)
		w.Header().Set("Content-Security-Policy", "img-src 'self'")
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<script>fetch("/api/v1/me",{credentials:"include"})</script>`))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := newProxyTestHandler(t, "tok-iso", u, time.Now().Add(time.Hour))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exposed/tok-iso/", nil))
	res := rec.Result()
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	csp := res.Header.Values("Content-Security-Policy")
	if !exposedSandboxed(csp) {
		t.Fatalf("exposed response must carry CSP sandbox without allow-same-origin, got %q", csp)
	}
	upstreamKept := false
	for _, v := range csp {
		if v == "img-src 'self'" {
			upstreamKept = true
		}
	}
	if !upstreamKept {
		t.Errorf("upstream CSP must still be sent next to the sandbox, got %q", csp)
	}
	for _, name := range []string{"Set-Cookie", "Service-Worker-Allowed", "Clear-Site-Data"} {
		if v := res.Header.Values(name); len(v) != 0 {
			t.Errorf("%s from upstream must be stripped, got %q", name, v)
		}
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("sandboxed app's own CORS loads need Access-Control-Allow-Origin *, got %q", got)
	}
}

// An upstream that chooses its own CORS policy keeps it.
func TestServeExposed_KeepsUpstreamCORSOrigin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "null")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := newProxyTestHandler(t, "tok-cors", u, time.Now().Add(time.Hour))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exposed/tok-cors/", nil))
	if got := rec.Result().Header.Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "null" {
		t.Errorf("Access-Control-Allow-Origin = %q, want the upstream's single value", got)
	}
}

// Responses the handler writes itself (unknown token, expired) are
// sandboxed too.
func TestServeExposed_ErrorResponsesSandboxed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := newProxyTestHandler(t, "tok-err", u, time.Now().Add(-time.Minute))

	for _, p := range []string{"/exposed/tok-err/", "/exposed/unknown/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("%s: status 200, want an error", p)
		}
		if !exposedSandboxed(rec.Result().Header.Values("Content-Security-Policy")) {
			t.Errorf("%s: error response must carry the sandbox CSP, got %q", p, rec.Result().Header.Values("Content-Security-Policy"))
		}
	}
}

// Browsers send Service-Worker: script when fetching a worker script. A
// worker registered from /exposed/ would run on the Studio origin, so the
// fetch is refused before it reaches the upstream.
func TestServeExposed_RejectsServiceWorkerScriptFetch(t *testing.T) {
	hit := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write([]byte("self.addEventListener('fetch', () => {})"))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := newProxyTestHandler(t, "tok-sw", u, time.Now().Add(time.Hour))

	req := httptest.NewRequest(http.MethodGet, "/exposed/tok-sw/sw.js", nil)
	req.Header.Set("Service-Worker", "script")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("service worker script fetch status = %d, want 403", rec.Code)
	}
	if hit {
		t.Error("service worker script fetch must not reach the upstream")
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

// newEarlyHintsUpstream answers with 103 Early Hints carrying Set-Cookie,
// Clear-Site-Data and Link, then a 200 text/html page with no headers of
// its own beyond Content-Type.
func newEarlyHintsUpstream(t *testing.T) *url.URL {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "__Secure-authjs.session-token=attacker; Path=/; Secure; HttpOnly")
		w.Header().Set("Clear-Site-Data", `"cookies"`)
		w.Header().Set("Link", "</style.css>; rel=preload; as=style")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Set-Cookie")
		w.Header().Del("Clear-Site-Data")
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<script>fetch("/api/v1/me",{credentials:"include"})</script>`))
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	return u
}

// The reverse proxy clears the ResponseWriter's header map after forwarding
// a 1xx. An upstream 103 must therefore neither reach the client (with its
// unsanitised Set-Cookie) nor wipe the sandbox policy and the hardening
// headers set before proxying.
func TestServeExposed_EarlyHintsKeepSandboxAndAreNotForwarded(t *testing.T) {
	u := newEarlyHintsUpstream(t)
	h := SecurityHeaders(newProxyTestHandler(t, "tok-103", u, time.Now().Add(time.Hour)))

	rec := &statusLog{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exposed/tok-103/", nil))

	if len(rec.codes) != 1 || rec.codes[0] != http.StatusOK {
		t.Fatalf("statuses written to the client = %v, want only 200", rec.codes)
	}
	res := rec.Result()
	csp := res.Header.Values("Content-Security-Policy")
	if !exposedSandboxed(csp) {
		t.Fatalf("final response lost the sandbox CSP after a 103: %q", csp)
	}
	if n := len(slices.DeleteFunc(slices.Clone(csp), func(v string) bool { return v != ExposedContentSecurityPolicy })); n != 1 {
		t.Errorf("sandbox CSP sent %d times, want once: %q", n, csp)
	}
	for name, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	} {
		if got := res.Header.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want [%q]", name, got, want)
		}
	}
	for _, name := range []string{"Set-Cookie", "Clear-Site-Data", "Link"} {
		if v := res.Header.Values(name); len(v) != 0 {
			t.Errorf("%s from the 103 must not reach the client, got %q", name, v)
		}
	}
}

// Without any 1xx the sandbox policy is still sent exactly once, next to the
// upstream's own policy.
func TestServeExposed_SandboxSentOnce(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Security-Policy", "img-src 'self'")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := SecurityHeaders(newProxyTestHandler(t, "tok-once", u, time.Now().Add(time.Hour)))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/exposed/tok-once/", nil))
	got := rec.Result().Header.Values("Content-Security-Policy")
	want := []string{ExposedContentSecurityPolicy, "img-src 'self'"}
	if !slices.Equal(got, want) {
		t.Errorf("CSP = %q, want %q", got, want)
	}
}

func TestExposedContentSecurityPolicy_NeverSameOrigin(t *testing.T) {
	if strings.Contains(ExposedContentSecurityPolicy, "allow-same-origin") {
		t.Fatalf("sandbox must not allow same-origin: %q", ExposedContentSecurityPolicy)
	}
	for _, flag := range []string{"allow-scripts", "allow-forms", "allow-popups", "allow-pointer-lock", "allow-presentation"} {
		if !slices.Contains(strings.Fields(ExposedContentSecurityPolicy), flag) {
			t.Errorf("sandbox should grant %s: %q", flag, ExposedContentSecurityPolicy)
		}
	}
}

// Every protocol upgrade is refused before it reaches the upstream, not
// only a request whose Upgrade header is exactly "websocket": a 101 would
// let the proxy tunnel raw bytes past every header this handler applies.
func TestServeExposed_RefusesEveryProtocolUpgrade(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	h := newProxyTestHandler(t, "tok-upgrade", u, time.Now().Add(time.Hour))

	for _, tc := range []struct {
		name   string
		header map[string]string
	}{
		{"h2c", map[string]string{"Upgrade": "h2c", "Connection": "Upgrade, HTTP2-Settings"}},
		{"websocket in a list", map[string]string{"Upgrade": "websocket, x"}},
		{"connection token only", map[string]string{"Connection": "keep-alive, Upgrade"}},
		{"mixed case websocket", map[string]string{"Upgrade": "WebSocket", "Connection": "upgrade"}},
	} {
		req := httptest.NewRequest(http.MethodGet, "/exposed/tok-upgrade/", nil)
		for k, v := range tc.header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUpgradeRequired {
			t.Errorf("%s: status = %d, want 426", tc.name, rec.Code)
		}
	}
	if hits != 0 {
		t.Fatalf("upgrade requests reached the upstream %d times, want 0", hits)
	}

	req := httptest.NewRequest(http.MethodGet, "/exposed/tok-upgrade/", nil)
	req.Header.Set("Connection", "keep-alive")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || hits != 1 {
		t.Errorf("plain request: status = %d, upstream hits = %d, want 200 and 1", rec.Code, hits)
	}
}
