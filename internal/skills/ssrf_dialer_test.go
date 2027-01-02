package skills

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsBlockedIP_TableDriven(t *testing.T) {
	cases := []struct {
		ip      string
		blocked bool
		why     string
	}{
		// loopback
		{"127.0.0.1", true, "v4 loopback"},
		{"127.255.255.255", true, "v4 loopback /8 edge"},
		{"::1", true, "v6 loopback"},
		// private networks
		{"10.0.0.1", true, "RFC1918 10/8"},
		{"172.16.0.1", true, "RFC1918 172.16/12"},
		{"172.31.255.255", true, "RFC1918 172.16/12 edge"},
		{"192.168.1.1", true, "RFC1918 192.168/16"},
		// link-local incl. cloud metadata
		{"169.254.0.1", true, "link-local"},
		{"169.254.169.254", true, "AWS/GCP IMDS"},
		// CGNAT
		{"100.64.0.1", true, "CGNAT 100.64/10"},
		// IPv4-mapped IPv6 of private addresses (DNS rebinding via IPv6 alias)
		{"::ffff:127.0.0.1", true, "v4-mapped v6 loopback"},
		{"::ffff:192.168.1.1", true, "v4-mapped v6 RFC1918"},
		{"::ffff:169.254.169.254", true, "v4-mapped v6 IMDS"},
		// IPv6 ULAs and link-local
		{"fc00::1", true, "v6 ULA"},
		{"fe80::1", true, "v6 link-local"},
		// Public — must NOT be blocked
		{"8.8.8.8", false, "Google DNS"},
		{"1.1.1.1", false, "Cloudflare DNS"},
		{"140.82.114.3", false, "github.com (current)"},
		{"2606:4700:4700::1111", false, "v6 Cloudflare"},
	}
	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			require.NotNil(t, ip, "test data must parse")
			assert.Equal(t, tc.blocked, isBlockedIP(ip), "%s: %s", tc.ip, tc.why)
		})
	}
}

// TestSafeDialContext_RefusesLoopback fires up an httptest server on
// loopback and asks the safeDialContext to connect to it. The connection
// must fail with ErrSSRFBlocked — proving the dial-time guard catches
// targets that survive the URL-string validator (the validator can't
// reject a hostname like "127.0.0.1.nip.io" because the literal IP isn't
// in the URL, but the resolved IP is in the blocked range).
func TestSafeDialContext_RefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// srv.URL is something like http://127.0.0.1:PORT
	addr := strings.TrimPrefix(srv.URL, "http://")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := safeDialContext()(ctx, "tcp", addr)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
	// errors.Is unwraps net.OpError automatically.
	assert.ErrorIs(t, err, ErrSSRFBlocked, "loopback dial must surface ErrSSRFBlocked")
}

// Exercise the exact post-resolution hook without opening a socket. A
// network failure before Control ran used to pass this test or skip it.
func TestSafeDialContext_AllowsPublicIP(t *testing.T) {
	control := safeDialer().Control
	require.NotNil(t, control)
	require.NoError(t, control("tcp4", "1.1.1.1:443", nil))
	require.NoError(t, control("tcp6", "[2606:4700:4700::1111]:443", nil))
	require.ErrorIs(t, control("tcp4", "127.0.0.1:443", nil), ErrSSRFBlocked)
}

func TestClassifyFetchError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"ssrf", ErrSSRFBlocked, "blocked"},
		{"dns", &net.OpError{Err: &net.DNSError{Err: "no such host", Name: "x"}}, "dns_failed"},
		{"refused", &net.OpError{Err: &netStub{msg: "connection refused"}}, "unreachable"},
		{"timeout", &net.OpError{Err: &netStub{msg: "context deadline exceeded"}}, "timeout"},
		{"tls", &net.OpError{Err: &netStub{msg: "tls: handshake failure"}}, "tls_failed"},
		// http_error:N — importer wraps non-200 as "fetch url %q: status %d"
		{"http_404", &netStub{msg: `fetch url "https://example.com/x": status 404`}, "http_error:404"},
		{"http_503", &netStub{msg: `fetch url "https://example.com/x": status 503`}, "http_error:503"},
		{"http_invalid_high", &netStub{msg: `fetch url: status 999`}, "fetch_failed"},
		{"unparseable_status", &netStub{msg: "something else: status banana"}, "fetch_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ClassifyFetchError(tc.err))
		})
	}
}

// netStub lets the test produce a net.OpError with a controlled message.
type netStub struct{ msg string }

func (n *netStub) Error() string { return n.msg }
