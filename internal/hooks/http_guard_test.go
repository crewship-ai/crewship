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
	if tr.Proxy != nil {
		t.Fatal("hook transport honours an ambient proxy")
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
