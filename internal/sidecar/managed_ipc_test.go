package sidecar

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

func TestManagedIPCClients(t *testing.T) {
	id, err := managedipc.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var trustedHTTP, foreignHTTP, redirected atomic.Int32
	// Hold the last redirect body across the peer change. Body.Close can
	// return before net/http finishes draining it and pools the connection.
	release := make(chan struct{})
	releaseBody := sync.OnceFunc(func() { close(release) })
	defer releaseBody()
	mock := func(identity *managedipc.Identity) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if identity == id {
				trustedHTTP.Add(1)
			} else {
				foreignHTTP.Add(1)
			}
			if r.URL.Path == "/redirected" {
				redirected.Add(1)
			}
			if r.URL.Path == "/held" {
				w.Header().Set("Location", "/redirected")
				w.Header().Set("Content-Length", "1")
				w.WriteHeader(http.StatusTemporaryRedirect)
				w.(http.Flusher).Flush()
				select {
				case <-release:
					_, _ = io.WriteString(w, "x")
				case <-r.Context().Done():
				}
				return
			}
			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				return
			}
			w.WriteHeader(200)
		}))
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.TLS = identity.ServerTLS()
		// StartTLS otherwise injects its own localhost certificate.
		cert, err := srv.TLS.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		srv.TLS.Certificates = append(srv.TLS.Certificates, *cert)
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	trusted := mock(id)
	other, err := managedipc.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	foreign := mock(other)
	t.Setenv(runAuthorityEnv, "1")
	// The production origin is identical in both phases. Each transport
	// needs its own pool and immutable dial target, even for an in-flight dial.
	clientsFor := func(peer *httptest.Server) (*IPCConfig, *hostRunAuthority, []*http.Client) {
		t.Helper()
		target := peer.Listener.Addr().String()
		cfg := &IPCConfig{BaseURL: managedipc.Origin, InstallationRoot: id.Trust(), Token: "synthetic"}
		if err := cfg.configureTrust(); err != nil {
			t.Fatal(err)
		}
		if cfg.transport.Proxy != nil {
			t.Fatal("configured ambient proxy")
		}
		t.Cleanup(cfg.transport.CloseIdleConnections)
		cfg.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if peer == foreign {
				releaseBody()
			}
			if addr != managedipc.Address {
				t.Errorf("unexpected dial destination %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}
		authority := newHostRunAuthority(cfg, nil).(*hostRunAuthority)
		gateway := NewMCPGateway(nil, cfg, nil)
		clients := []*http.Client{cfg.client(ipcClient), cfg.client(queryClient), cfg.client(escalateWaitClient), cfg.client(chatAttachmentStreamClient), cfg.client(bedrockAuthorityClient), authority.client, gateway.auditHTTP}
		return cfg, authority, clients
	}
	cfg, _, clients := clientsFor(trusted)
	if cfg.fingerprint(t.Context()) != managedipc.Fingerprint(id.Trust()) {
		t.Fatal("trusted peer not verified")
	}
	for i, timeout := range []time.Duration{30 * time.Second, 130 * time.Second, 600 * time.Second, 0, 5 * time.Second, runAuthorityTimeout, 5 * time.Second} {
		c := clients[i]
		if c.Timeout != timeout {
			t.Fatalf("timeout %d = %s", i, c.Timeout)
		}
		if c.Transport != (ipcTransport{cfg.transport, managedipc.Address}) {
			t.Fatalf("client %d lost trust", i)
		}
		path := "/redirect"
		if i == len(clients)-1 {
			path = "/held"
		}
		resp, err := c.Get(managedipc.Origin + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 307 {
			t.Fatal("followed redirect")
		}
	}
	before := trustedHTTP.Load()
	foreignCfg, authority, foreignClients := clientsFor(foreign)
	if cfg.transport == foreignCfg.transport {
		t.Fatal("peer fixtures share a connection pool")
	}
	for i, c := range foreignClients {
		for _, tc := range []struct{ kind, origin string }{
			{"foreign TLS", managedipc.Origin},
			{"plaintext", "http://" + managedipc.Address},
			{"other host", "https://other.invalid"},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.origin+"/healthz", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Internal-Token", "synthetic")
			resp, err := c.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if !errors.Is(err, errIPCPeer) {
				t.Errorf("client %d %s: expected peer denial, trusted HTTP=%d foreign HTTP=%d", i, tc.kind, trustedHTTP.Load()-before, foreignHTTP.Load())
				continue
			}
			if tc.origin != managedipc.Origin {
				if errors.Unwrap(err) != errIPCPeer {
					t.Errorf("client %d %s: expected rejection before transport", i, tc.kind)
				}
			} else {
				var failure *tls.CertificateVerificationError
				var unknown x509.UnknownAuthorityError
				if !errors.As(err, &failure) || !errors.As(err, &unknown) || len(failure.UnverifiedCertificates) == 0 || !failure.UnverifiedCertificates[0].Equal(foreign.Certificate()) {
					t.Errorf("client %d: missing rejection of foreign TLS certificate", i)
				}
			}
		}
	}
	if foreignCfg.fingerprint(t.Context()) != "unavailable" {
		t.Fatal("foreign peer reported ready")
	}
	r := newRunRegistry()
	r.authority = authority
	if r.current(t.Context(), "new-run") {
		t.Fatal("identity failure used outage grace")
	}
	if trustedHTTP.Load() != before || foreignHTTP.Load() != 0 || redirected.Load() != 0 {
		t.Fatalf("unexpected HTTP requests: trusted after switch=%d foreign=%d redirected=%d", trustedHTTP.Load()-before, foreignHTTP.Load(), redirected.Load())
	}
}

func TestManagedIPCRefusesFallback(t *testing.T) {
	for _, c := range []*IPCConfig{{BaseURL: managedipc.Origin}, {BaseURL: managedipc.Origin, InstallationRoot: []byte("broken")}, {BaseURL: "http://" + managedipc.Address, InstallationRoot: []byte("broken")}} {
		if c.PrepareManagedIPC(t.Context()) == nil {
			t.Fatal("invalid boot accepted")
		}
	}
	legacy := &IPCConfig{BaseURL: "http://host.docker.internal:8080"}
	if legacy.PrepareManagedIPC(t.Context()) != nil || legacy.client(ipcClient) != ipcClient || legacy.fingerprint(t.Context()) != "" {
		t.Fatal("legacy transport changed")
	}
}

func TestManagedIPCSlowHealth(t *testing.T) {
	id, err := managedipc.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ipc := &IPCConfig{BaseURL: managedipc.Origin, InstallationRoot: id.Trust()}
	if err := ipc.configureTrust(); err != nil {
		t.Fatal(err)
	}
	// The server accepts TCP but never answers the TLS handshake.
	ipc.transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		local, peer := net.Pipe()
		go func() { defer peer.Close(); io.Copy(io.Discard, peer) }()
		return local, nil
	}
	for _, budget := range []time.Duration{2 * time.Second, 100 * time.Millisecond} {
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		start := time.Now()
		got := ipc.fingerprint(ctx)
		elapsed := time.Since(start)
		cancel()
		if got != "unavailable" || elapsed > min(time.Second, budget)+500*time.Millisecond {
			t.Fatalf("health=%s elapsed=%v budget=%v", got, elapsed, budget)
		}
	}
}
