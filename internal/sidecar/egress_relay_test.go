package sidecar

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

// fakeRelay is a TLS server that answers CONNECT like crewshipd's relay: it
// records what the sidecar sent and, for the expected token, echoes the
// tunnel. greeting is written straight after the 200 head, as a server whose
// first bytes arrive with the response would.
func fakeRelay(t *testing.T, token, greeting string) (*httptest.Server, *tls.Config, *http.Request) {
	t.Helper()
	seen := &http.Request{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = *r.Clone(r.Context())
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n" + greeting))
		_, _ = io.Copy(c, buf)
	}))
	srv.EnableHTTP2 = false
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	return srv, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}, seen
}

func TestDialRelayTunnelsWithCrewToken(t *testing.T) {
	const token = "crwv1.ws1.crew1.mac"
	srv, cfg, seen := fakeRelay(t, token, "hi")
	conn, err := dialRelay(t.Context(), "tcp", "api.anthropic.com:443", srv.Listener.Addr().String(), cfg, token)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if seen.Host != "api.anthropic.com:443" {
		t.Fatalf("relay saw CONNECT for %q, want the unresolved host", seen.Host)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil || string(greeting) != "hi" {
		t.Fatalf("bytes sent with the response head were lost: %q, %v", greeting, err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(conn, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("tunnel echoed %q, %v", echo, err)
	}
}

func TestDialRelayRefusals(t *testing.T) {
	srv, cfg, _ := fakeRelay(t, "right", "")
	if _, err := dialRelay(t.Context(), "tcp", "api.anthropic.com:443", srv.Listener.Addr().String(), cfg, "wrong"); err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("refused tunnel returned %v", err)
	}
	if _, err := dialRelay(t.Context(), "udp", "api.anthropic.com:443", srv.Listener.Addr().String(), cfg, "right"); err == nil {
		t.Fatal("relay accepted a non-tcp dial")
	}
	// A relay whose certificate does not chain to the installation root is
	// not the server: no CONNECT and no token go to it.
	other, _, seen := fakeRelay(t, "right", "")
	untrusted := cfg.Clone()
	untrusted.RootCAs = x509.NewCertPool()
	if _, err := dialRelay(t.Context(), "tcp", "api.anthropic.com:443", other.Listener.Addr().String(), untrusted, "right"); !errors.Is(err, errIPCPeer) {
		t.Fatalf("untrusted relay: %v", err)
	}
	if seen.Method != "" {
		t.Fatal("token was sent to an untrusted relay")
	}
}

func TestRelayDialOnlyWhenConfigured(t *testing.T) {
	trusted := &http.Transport{TLSClientConfig: &tls.Config{ServerName: "172.30.245.2"}}
	for _, tc := range []struct {
		name string
		ipc  *IPCConfig
		want bool
	}{
		{"no IPC", nil, false},
		{"not requested", &IPCConfig{Token: "t", transport: trusted}, false},
		{"requested without managed trust", &IPCConfig{EgressRelay: true, Token: "t"}, false},
		{"requested without token", &IPCConfig{EgressRelay: true, transport: trusted}, false},
		{"managed relay", &IPCConfig{EgressRelay: true, Token: "t", transport: trusted}, true},
	} {
		if got := tc.ipc.relayDial() != nil; got != tc.want {
			t.Errorf("%s: relay configured = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// With a relay the proxy never resolves or dials the target itself; without
// one it keeps the direct resolve-then-pin dial.
func TestProxyDialUsesRelayWhenConfigured(t *testing.T) {
	var relayed string
	p := NewProxy(ProxyConfig{UpstreamDial: func(_ context.Context, _, addr string) (net.Conn, error) {
		relayed = addr
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}})
	p.dnsResolve = func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("proxy resolved a host locally while a relay is configured")
		return nil, nil
	}
	conn, err := p.dialSSRF(t.Context(), "tcp", "api.anthropic.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if relayed != "api.anthropic.com:443" {
		t.Fatalf("relay got %q", relayed)
	}

	direct := NewProxy(ProxyConfig{})
	resolved := false
	direct.dnsResolve = func(context.Context, string) ([]net.IPAddr, error) {
		resolved = true
		return nil, errors.New("offline")
	}
	if _, err := direct.dialSSRF(t.Context(), "tcp", "api.anthropic.com:443"); err == nil || !resolved {
		t.Fatalf("direct dial did not resolve locally: %v", err)
	}
}

// A sidecar trusts the managed endpoint crewshipd names in BaseURL, not only
// the default address, and refuses an origin that is not a private IPv4
// address on the managed port.
func TestManagedEndpointFromBaseURL(t *testing.T) {
	id, err := managedipc.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://10.99.0.2:9443"
	ipc := &IPCConfig{BaseURL: origin, InstallationRoot: id.Trust(), Token: "t", EgressRelay: true}
	if err := ipc.configureTrust(); err != nil {
		t.Fatal(err)
	}
	if ipc.transport.TLSClientConfig.ServerName != "10.99.0.2" || ipc.managedAddress() != "10.99.0.2:9443" {
		t.Fatalf("trust names %q / %q", ipc.transport.TLSClientConfig.ServerName, ipc.managedAddress())
	}
	if ipc.trustID != managedipc.FingerprintFor(origin, id.Trust()) {
		t.Fatal("fingerprint not bound to the configured origin")
	}
	if ipc.relayDial() == nil {
		t.Fatal("relay not configured on a non-default endpoint")
	}
	// Nothing listens on the origin: health reports it unverified, but still
	// names the origin the sidecar was booted for, so crewshipd can replace it
	// after the server's address changed.
	if got := ipc.fingerprint(t.Context()); got != "unavailable" {
		t.Fatalf("unreachable origin reported %q", got)
	}
	if ipc.bootFingerprint() != ipc.trustID || (&IPCConfig{}).bootFingerprint() != "" {
		t.Fatal("boot fingerprint does not name the configured origin")
	}
	for _, bad := range []string{"https://host.docker.internal:9443", "http://10.99.0.2:9443", "https://8.8.8.8:9443"} {
		cfg := &IPCConfig{BaseURL: bad, InstallationRoot: id.Trust()}
		if err := cfg.PrepareManagedIPC(t.Context()); !errors.Is(err, errIPCPeer) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
