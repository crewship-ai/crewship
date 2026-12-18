package hooks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// The hook transport must not honour HTTP(S)_PROXY: the dial guard would then
// check the proxy's address and the proxy would reach the real target. And
// every range httpsafe refuses must be refused here too, not just the ones
// net.IP's helpers name.
func TestHookTransport_NoAmbientProxyAndFullBlocklist(t *testing.T) {
	t.Setenv(allowPrivateEnvVar, "")
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")

	tr, ok := defaultHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("hook transport is %T, want *http.Transport", defaultHTTPClient.Transport)
	}
	t.Setenv(hookProxyEnvVar, "")
	if tr.Proxy != nil {
		if p, err := tr.Proxy(httptest.NewRequest(http.MethodPost, "http://hooks.example/notify", nil)); p != nil || err != nil {
			t.Fatalf("hook transport honours an ambient proxy: %v, %v", p, err)
		}
	}
	for _, lit := range []string{
		"100.64.0.1", "100.100.100.200", "198.18.0.1", "240.0.0.1", "0.1.2.3",
		"192.0.0.170", "64:ff9b::a9fe:a9fe", "fd00:ec2::254", "fc00::1",
		"127.0.0.1", "10.0.0.1", "169.254.169.254",
	} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // IP literals skip DNS: the guard decides before any dial
		_, err := tr.DialContext(ctx, "tcp", net.JoinHostPort(lit, "80"))
		if !errors.Is(err, ErrSSRFBlocked) || !errors.Is(err, httpsafe.ErrBlocked) {
			t.Errorf("%s: err = %v, want ErrSSRFBlocked wrapping httpsafe.ErrBlocked", lit, err)
		}
		if reason := blockedAddrReason(net.ParseIP(lit)); reason == "" {
			t.Errorf("%s: blockedAddrReason allows it", lit)
		}
	}
}

// The opt-in opens the private tier only; metadata stays refused.
func TestHookTransport_AllowPrivateKeepsHardTier(t *testing.T) {
	t.Setenv(allowPrivateEnvVar, "true")
	for _, lit := range []string{"169.254.169.254", "fd00:ec2::254", "64:ff9b::a9fe:a9fe", "240.0.0.1"} {
		if blockedAddrReason(net.ParseIP(lit)) == "" {
			t.Errorf("%s allowed under %s", lit, allowPrivateEnvVar)
		}
	}
	for _, lit := range []string{"10.0.0.1", "100.64.0.1", "127.0.0.1", "fc00::1"} {
		if reason := blockedAddrReason(net.ParseIP(lit)); reason != "" {
			t.Errorf("%s refused under %s: %s", lit, allowPrivateEnvVar, reason)
		}
	}
}

func TestValidateHookURL_RefusesCGNATAndIPv6Metadata(t *testing.T) {
	t.Setenv(allowPrivateEnvVar, "")
	for _, raw := range []string{"http://100.100.100.200/latest", "http://[fd00:ec2::254]/latest", "http://[fe80::1%25eth0]/x"} {
		if err := validateHookURL(raw); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("validateHookURL(%s) = %v, want ErrSSRFBlocked", raw, err)
		}
	}
}

// The hook's response body is not recorded: the journal would otherwise
// hand its readers whatever the target answered.
func TestHTTPHandler_DoesNotRecordResponseBody(t *testing.T) {
	t.Setenv(allowPrivateEnvVar, "true") // httptest listens on loopback
	const secret = "internal-response-must-not-be-journalled"
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(secret))
		}))
		h := Hook{HandlerKind: HandlerKindHTTP, HandlerConfig: map[string]any{"url": ts.URL}}
		res, err := httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"})
		ts.Close()
		if err != nil {
			t.Fatalf("status %d: http: %v", status, err)
		}
		payload, _ := res.Payload.(map[string]any)
		if payload["status"] != status {
			t.Errorf("status %d: payload status = %v", status, payload["status"])
		}
		if _, ok := payload["body"]; ok {
			t.Errorf("status %d: payload records the response body: %+v", status, payload)
		}
		if strings.Contains(res.Message, secret) {
			t.Errorf("status %d: message carries the response body: %q", status, res.Message)
		}
	}
}

// An operator who must route hooks through a proxy names it explicitly. The
// hook then reaches the proxy (here on loopback, without the private opt-in)
// and the proxy sees the hook's own host.
func TestHTTPHandler_ExplicitHookProxy(t *testing.T) {
	t.Setenv(allowPrivateEnvVar, "")
	var gotHost string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.URL.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	t.Setenv(hookProxyEnvVar, proxy.URL)

	h := Hook{HandlerKind: HandlerKindHTTP, HandlerConfig: map[string]any{"url": "http://hooks.example/notify"}}
	res, err := httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"})
	if err != nil || res.Outcome != OutcomePass {
		t.Fatalf("hook through proxy: outcome=%s msg=%q err=%v", res.Outcome, res.Message, err)
	}
	if gotHost != "hooks.example" {
		t.Fatalf("proxy saw host %q, want hooks.example", gotHost)
	}

	// The literal-address check still applies to the hook URL itself.
	h.HandlerConfig["url"] = "http://169.254.169.254/latest"
	if res, _ := httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"}); res.Outcome != OutcomeBlock {
		t.Fatalf("metadata literal through the proxy: outcome=%s, want Block", res.Outcome)
	}

	// A malformed proxy setting fails the request instead of going direct.
	t.Setenv(hookProxyEnvVar, "not a url")
	h.HandlerConfig["url"] = "http://hooks.example/notify"
	if res, err := httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"}); err == nil || res.Outcome == OutcomePass {
		t.Fatalf("bad proxy setting: outcome=%s err=%v, want a failure", res.Outcome, err)
	}
}

// Transport and guard errors reach the journal as fixed text: no resolved
// address, no "connection refused" versus "timeout".
func TestHTTPHandler_ErrorsAreFixedText(t *testing.T) {
	t.Setenv(hookProxyEnvVar, "")

	t.Setenv(allowPrivateEnvVar, "true")
	h := Hook{HandlerKind: HandlerKindHTTP, HandlerConfig: map[string]any{"url": "http://127.0.0.1:1/notify"}}
	res, err := httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"})
	if res.Outcome != OutcomeError || !errors.Is(err, errHookRequestFailed) {
		t.Fatalf("closed port: outcome=%s err=%v", res.Outcome, err)
	}
	for _, text := range []string{res.Message, err.Error()} {
		if strings.Contains(text, "127.0.0.1") || strings.Contains(text, "refused") {
			t.Errorf("transport detail leaked: %q", text)
		}
	}

	// A host name whose address the dial guard refuses: "localhost" resolves
	// through the hosts file, so no DNS traffic is needed.
	t.Setenv(allowPrivateEnvVar, "")
	h.HandlerConfig["url"] = "http://localhost:1/notify"
	res, err = httpHandler(context.Background(), nil, h, EventContext{WorkspaceID: "ws_test"})
	if res.Outcome != OutcomeBlock || !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("blocked host: outcome=%s err=%v", res.Outcome, err)
	}
	for _, text := range []string{res.Message, err.Error()} {
		if strings.Contains(text, "127.0.0.1") || strings.Contains(text, "::1") {
			t.Errorf("resolved address leaked: %q", text)
		}
	}
}
