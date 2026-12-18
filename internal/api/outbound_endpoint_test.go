package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// strictOnlyLiterals are addresses the old OAuth/MCP guard let through and the
// shared httpsafe tiers refuse: CGNAT (Tailscale, Alibaba metadata), IPv6 ULA
// (AWS metadata over IPv6), NAT64, benchmark, reserved and the rest of 0/8.
var strictOnlyLiterals = []string{
	"100.64.0.1", "100.100.100.200", "fd00:ec2::254", "fc00::1",
	"64:ff9b::a9fe:a9fe", "198.18.0.1", "240.0.0.1", "0.1.2.3", "192.0.0.170",
}

// outboundGuardTransports names every package client the guard backs.
func outboundGuardTransports(t *testing.T) map[string]*http.Transport {
	t.Helper()
	out := map[string]*http.Transport{"outboundEndpointTransport": outboundEndpointTransport()}
	for name, c := range map[string]*http.Client{"discoveryClient": discoveryClient, "oauthTokenClient": oauthTokenClient} {
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s.Transport is %T, want *http.Transport", name, c.Transport)
		}
		out[name] = tr
	}
	return out
}

// guardDialErr dials with an already-cancelled context: IP literals skip DNS, so
// the guard decides before any packet could be sent.
func guardDialErr(tr *http.Transport, lit string) error {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := tr.DialContext(ctx, "tcp", net.JoinHostPort(lit, "80"))
	return err
}

func TestOutboundEndpointGuard_RefusesEveryHttpsafeRange(t *testing.T) {
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "")
	for name, tr := range outboundGuardTransports(t) {
		if tr.Proxy != nil {
			t.Errorf("%s honours an ambient proxy; the dial guard would check the proxy, not the target", name)
		}
		for _, lit := range append([]string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1"}, strictOnlyLiterals...) {
			if err := guardDialErr(tr, lit); !errors.Is(err, httpsafe.ErrBlocked) {
				t.Errorf("%s: dial %s: err = %v, want httpsafe.ErrBlocked", name, lit, err)
			}
		}
	}
}

// CREWSHIP_ALLOW_PRIVATE_ENDPOINTS is a ceiling for model endpoints. It must
// not open the OAuth flows or the MCP connection test: those would then map
// the daemon host's own services for any MANAGER, and the MCP runtime gateway
// stays strict regardless.
func TestOutboundEndpointGuard_PrivateEndpointsCapDoesNotApply(t *testing.T) {
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "1")
	private := []string{"127.0.0.1", "::1", "10.0.0.1", "192.168.1.10", "100.64.0.1", "fc00::1"}
	for name, tr := range outboundGuardTransports(t) {
		for _, lit := range append(private, "169.254.169.254", "fd00:ec2::254") {
			if err := guardDialErr(tr, lit); !errors.Is(err, httpsafe.ErrBlocked) {
				t.Errorf("%s: dial %s with the cap on: err = %v, want httpsafe.ErrBlocked", name, lit, err)
			}
		}
	}
	for _, raw := range []string{"http://localhost:8080/mcp", "http://127.0.0.1:8080/mcp", "http://[::1]:8080/mcp", "http://10.0.0.1/mcp"} {
		if _, err := fetchJSON[map[string]any](context.Background(), raw); !errors.Is(err, httpsafe.ErrInvalidURL) {
			t.Errorf("fetchJSON(%s) with the cap on: err = %v, want httpsafe.ErrInvalidURL", raw, err)
		}
		res := testStreamableHTTPConnection(context.Background(), raw)
		if res.Status != "error" || !strings.Contains(res.Message, "not allowed") {
			t.Errorf("MCP test %s with the cap on: %+v, want a not-allowed error", raw, res)
		}
		u, _ := url.Parse(raw)
		if err := discoveryClient.CheckRedirect(&http.Request{Method: http.MethodGet, URL: u}, []*http.Request{{}}); err == nil {
			t.Errorf("redirect to %s allowed with the cap on", raw)
		}
	}
}

func TestDiscoveryClient_RevalidatesEveryRedirectHop(t *testing.T) {
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "")
	if discoveryClient.CheckRedirect == nil {
		t.Fatal("discoveryClient follows redirects with no per-hop validation")
	}
	via := []*http.Request{httptest.NewRequest(http.MethodGet, "https://mcp.example.com/.well-known/oauth-protected-resource", nil)}
	for _, target := range []string{
		"http://100.100.100.200/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/admin",
		"http://localhost/admin",
		"file:///etc/passwd",
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatalf("parse %s: %v", target, err)
		}
		hop := &http.Request{Method: http.MethodGet, URL: u}
		if err := discoveryClient.CheckRedirect(hop, via); err == nil {
			t.Errorf("redirect to %s was allowed", target)
		}
	}
	hop := httptest.NewRequest(http.MethodGet, "https://auth.example.com/.well-known/oauth-authorization-server", nil)
	if err := discoveryClient.CheckRedirect(hop, via); err != nil {
		t.Errorf("redirect to a public https host refused: %v", err)
	}
}

func TestFetchJSON_RefusesStrictOnlyLiteralBeforeRequest(t *testing.T) {
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "")
	for _, lit := range strictOnlyLiterals {
		host := lit
		if strings.Contains(lit, ":") {
			host = "[" + lit + "]"
		}
		if _, err := fetchJSON[map[string]any](context.Background(), "http://"+host+"/.well-known/oauth-authorization-server"); !errors.Is(err, httpsafe.ErrInvalidURL) {
			t.Errorf("fetchJSON(%s): err = %v, want httpsafe.ErrInvalidURL", lit, err)
		}
	}
}

func TestOAuthTokenClient_DoesNotFollowRedirects(t *testing.T) {
	if oauthTokenClient.CheckRedirect == nil {
		t.Fatal("oauthTokenClient follows redirects")
	}
	if err := oauthTokenClient.CheckRedirect(httptest.NewRequest(http.MethodPost, "https://auth.example.com/token", nil), nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}

func TestOAuthDiscover_RequiresWorkspaceRole(t *testing.T) {
	r, err := NewRouter(setupTestDB(t), "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	for _, route := range r.mutationRoutes {
		if route.Method == "POST" && route.Pattern == "/api/v1/oauth/discover" {
			if route.Role != roleCreate {
				t.Fatalf("POST /api/v1/oauth/discover declares %s, want roleCreate (MANAGER+ in the workspace)", routeRoleName(route.Role))
			}
			return
		}
	}
	t.Fatal("POST /api/v1/oauth/discover is not registered as a workspace mutation")
}

func TestStreamableHTTPConnection_StrictOnlyLiteralRefused(t *testing.T) {
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "")
	for _, lit := range strictOnlyLiterals {
		host := lit
		if strings.Contains(lit, ":") {
			host = "[" + lit + "]"
		}
		res := testStreamableHTTPConnection(context.Background(), "http://"+host+"/mcp")
		if res.Status != "error" || !strings.Contains(res.Message, "not allowed") {
			t.Errorf("%s: status=%q message=%q, want a not-allowed error", lit, res.Status, res.Message)
		}
	}
}

func TestStreamableHTTPConnection_TransportErrorIsGeneric(t *testing.T) {
	// A cancelled context fails the request before any dial; the answer must
	// not carry the transport's own error text.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := testStreamableHTTPConnection(ctx, "https://mcp.example.com/mcp")
	if res.Status != "error" {
		t.Fatalf("status = %q, want error", res.Status)
	}
	if res.Message != "Connection failed: could not reach the server" {
		t.Fatalf("message = %q, want the fixed connection-failed message", res.Message)
	}
}
