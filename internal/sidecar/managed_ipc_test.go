package sidecar

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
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
	var leaked atomic.Int32
	mock := func(identity *managedipc.Identity) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if identity != id || r.URL.Path == "/redirected" {
				leaked.Add(1)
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
	cfg := &IPCConfig{BaseURL: managedipc.Origin, InstallationRoot: id.Trust(), Token: "synthetic"}
	if err := cfg.configureTrust(); err != nil {
		t.Fatal(err)
	}
	target := trusted.Listener.Addr().String()
	cfg.transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != managedipc.Address {
			t.Errorf("ambient proxy contacted: %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	if cfg.transport.Proxy != nil || cfg.fingerprint(t.Context()) != managedipc.Fingerprint(id.Trust()) {
		t.Fatal("unverified peer or ambient proxy")
	}
	t.Setenv(runAuthorityEnv, "1")
	authority := newHostRunAuthority(cfg, nil).(*hostRunAuthority)
	gateway := NewMCPGateway(nil, cfg, nil)
	clients := []*http.Client{cfg.client(ipcClient), cfg.client(queryClient), cfg.client(escalateWaitClient), cfg.client(chatAttachmentStreamClient), cfg.client(bedrockAuthorityClient), authority.client, gateway.auditHTTP}
	for i, timeout := range []time.Duration{30 * time.Second, 130 * time.Second, 600 * time.Second, 0, 5 * time.Second, runAuthorityTimeout, 5 * time.Second} {
		c := clients[i]
		if c.Timeout != timeout {
			t.Fatalf("timeout %d = %s", i, c.Timeout)
		}
		if c.Transport != (ipcTransport{cfg.transport}) {
			t.Fatalf("client %d lost trust", i)
		}
		resp, err := c.Get(managedipc.Origin + "/redirect")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 307 {
			t.Fatal("followed redirect")
		}
	}
	cfg.transport.CloseIdleConnections()
	target = foreign.Listener.Addr().String()
	for _, c := range clients {
		for _, origin := range []string{managedipc.Origin, "http://" + managedipc.Address, "https://other.invalid"} {
			req, _ := http.NewRequest(http.MethodGet, origin+"/healthz", nil)
			req.Header.Set("X-Internal-Token", "synthetic")
			if resp, err := c.Do(req); err == nil {
				resp.Body.Close()
				t.Fatal("accepted untrusted IPC")
			}
		}
	}
	if cfg.fingerprint(t.Context()) == managedipc.Fingerprint(id.Trust()) {
		t.Fatal("foreign peer reported ready")
	}
	r := newRunRegistry()
	r.authority = authority
	if r.current(t.Context(), "new-run") {
		t.Fatal("identity failure used outage grace")
	}
	if leaked.Load() != 0 {
		t.Fatal("request reached wrong recipient")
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
