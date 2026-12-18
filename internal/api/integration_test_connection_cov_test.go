package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// integration_test_connection_cov_test.go covers the locally reachable
// branches of the MCP connection tester: transport dispatch, the
// invalid-URL guard, and the SSRF dialer's address validation. The
// post-connection response parsing branches are NOT testable here —
// outboundEndpointTransport blocks loopback/private IPs at dial time, so an
// httptest server can never answer (documented as skipped in the
// coverage task).

func TestCovITC_TestMCPConnection_HTTPTransportEmptyEndpoint(t *testing.T) {
	resp := testMCPConnection(context.Background(), "sse", "", "", "", newTestLogger())
	if resp.Status != "error" {
		t.Fatalf("status = %q, want error", resp.Status)
	}
	if !strings.Contains(resp.Message, "No endpoint configured") {
		t.Errorf("message = %q, want 'No endpoint configured...'", resp.Message)
	}
}

func TestCovITC_TestStreamableHTTP_InvalidURL(t *testing.T) {
	// Unclosed IPv6 bracket fails url.Parse before any network access.
	resp := testStreamableHTTPConnection(context.Background(), "http://[::1")
	if resp.Status != "error" {
		t.Fatalf("status = %q, want error", resp.Status)
	}
	if !strings.Contains(resp.Message, "Invalid endpoint URL") {
		t.Errorf("message = %q, want 'Invalid endpoint URL...'", resp.Message)
	}
}

func TestCovITC_TestStreamableHTTP_LoopbackLiteralRefused(t *testing.T) {
	// A loopback literal is refused before any dial — no listener needed,
	// no real network I/O — and the message names no transport detail.
	resp := testStreamableHTTPConnection(context.Background(), "http://127.0.0.1:9/")
	if resp.Status != "error" {
		t.Fatalf("status = %q, want error", resp.Status)
	}
	if !strings.Contains(resp.Message, "not allowed") {
		t.Errorf("message = %q, want the generic not-allowed message", resp.Message)
	}
}

func TestCovITC_OutboundEndpointTransport_DialContextValidation(t *testing.T) {
	tr := outboundEndpointTransport()

	// Address without a port → SplitHostPort error.
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1"); err == nil {
		t.Fatalf("dial without port succeeded, want invalid-address error")
	} else if !strings.Contains(err.Error(), "invalid address") {
		t.Errorf("err = %v, want invalid address", err)
	}

	// Private/loopback and link-local literals → blocked without DNS or network.
	for _, addr := range []string{"127.0.0.1:80", "169.254.1.2:80"} {
		if _, err := tr.DialContext(context.Background(), "tcp", addr); !errors.Is(err, httpsafe.ErrBlocked) {
			t.Errorf("dial %s: err = %v, want httpsafe.ErrBlocked", addr, err)
		}
	}
}
