package sidecar

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

var errIPCPeer = errors.New("managed IPC peer could not be authenticated")

// The production bootstrap calls this before constructing any workers.
// Neither the process-wide roots nor proxy environment participate.
func (ipc *IPCConfig) PrepareManagedIPC(ctx context.Context) error {
	if ipc == nil || (ipc.BaseURL != managedipc.Origin && len(ipc.InstallationRoot) == 0) {
		return nil
	}
	// crewshipd names the managed endpoint in BaseURL; only a private IPv4
	// origin on the managed port is accepted (managedipc.OriginEndpoint).
	if _, err := managedipc.OriginEndpoint(ipc.BaseURL); err != nil {
		return errIPCPeer
	}
	if err := ipc.configureTrust(); err != nil {
		return err
	}
	if !ipc.ready(ctx) {
		return errIPCPeer
	}
	return nil
}

func (ipc *IPCConfig) configureTrust() error {
	endpoint, err := managedipc.OriginEndpoint(ipc.BaseURL)
	if err != nil {
		return errIPCPeer
	}
	ipc.endpoint = endpoint
	root, err := managedipc.ParseRoot(ipc.InstallationRoot, time.Now())
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	ipc.transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: ipc.endpoint.IP(), MinVersion: tls.VersionTLS13}, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second}
	ipc.trustID = managedipc.FingerprintFor(ipc.endpoint.Origin(), root.Raw)
	return nil
}

func (ipc *IPCConfig) ready(ctx context.Context) bool {
	if ipc == nil || ipc.transport == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ipc.endpoint.Origin()+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := ipc.client(ipcClient).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type ipcTransport struct {
	inner   *http.Transport
	address string
}

func (t ipcTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.inner == nil || t.address == "" || r.URL.Scheme != "https" || r.URL.Host != t.address || r.Host != t.address || r.URL.User != nil {
		return nil, errIPCPeer
	}
	resp, err := t.inner.RoundTrip(r)
	if err != nil {
		// Unverified runs never use the unreachable-host grace window when
		// the managed transport cannot establish an authenticated connection.
		return nil, errors.Join(errIPCPeer, err)
	}
	return resp, nil
}

func (ipc *IPCConfig) client(base *http.Client) *http.Client {
	if ipc == nil || (ipc.BaseURL != managedipc.Origin && len(ipc.InstallationRoot) == 0 && ipc.transport == nil) {
		return base
	}
	return &http.Client{Timeout: base.Timeout, Transport: ipcTransport{ipc.transport, ipc.managedAddress()}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// bootFingerprint is the managed origin and root this sidecar trusts, whether
// or not it can reach them now.
func (ipc *IPCConfig) bootFingerprint() string {
	if ipc == nil || ipc.transport == nil {
		return ""
	}
	return ipc.trustID
}

func (ipc *IPCConfig) fingerprint(ctx context.Context) string {
	if ipc == nil || ipc.transport == nil {
		return ""
	}
	// The outer --health-json client gives the whole request two seconds.
	// Report a live but unverified sidecar before that client times out.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if !ipc.ready(ctx) {
		return "unavailable"
	}
	return ipc.trustID
}

// relayDial returns the dialer that sends this sidecar's outbound connections
// through the server's egress relay (#5420), or nil when the relay is not
// configured: crewshipd asked for it on the boot channel and managed IPC trust
// is in place. Nil keeps the direct dial, the path on native and Podman hosts.
//
// Each dial is a TLS connection to the managed endpoint, verified against the
// installation root, carrying CONNECT host:port with the crew token. The host
// is sent unresolved: the crew bridge is internal and has no resolver for
// public names, and the server resolves, checks and pins the address itself.
func (ipc *IPCConfig) relayDial() func(ctx context.Context, network, addr string) (net.Conn, error) {
	if ipc == nil || !ipc.EgressRelay || ipc.transport == nil || ipc.transport.TLSClientConfig == nil || ipc.Token == "" {
		return nil
	}
	tlsCfg := ipc.transport.TLSClientConfig.Clone()
	tlsCfg.NextProtos = []string{"http/1.1"}
	token := ipc.Token
	relayAddr := ipc.managedAddress()
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialRelay(ctx, network, addr, relayAddr, tlsCfg, token)
	}
}

// relayTransport is an HTTP transport whose every connection goes through the
// egress relay, for the sidecar's own HTTP clients that do not use the proxy's
// dial (the MCP gateways). nil when the relay is not configured.
func (ipc *IPCConfig) relayTransport() http.RoundTripper {
	dial := ipc.relayDial()
	if dial == nil {
		return nil
	}
	return newRelayTransport(dial)
}

func newRelayTransport(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		DialContext:           dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// managedAddress is the managed endpoint's IP:port, empty before trust is
// configured.
func (ipc *IPCConfig) managedAddress() string {
	if ipc == nil || ipc.transport == nil {
		return ""
	}
	return ipc.endpoint.Address()
}

// relayDialTimeout bounds the TLS handshake and the CONNECT exchange; the
// relay itself bounds its own upstream dial.
const relayDialTimeout = 15 * time.Second

func dialRelay(ctx context.Context, network, addr, relayAddr string, tlsCfg *tls.Config, token string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("sidecar: egress relay carries tcp only, not %s", network)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, fmt.Errorf("sidecar: invalid dial address %q: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	conn, err := (&tls.Dialer{Config: tlsCfg}).DialContext(ctx, "tcp", relayAddr)
	if err != nil {
		return nil, errors.Join(errIPCPeer, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: http.Header{"Proxy-Authorization": {"Bearer " + token}},
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("sidecar: egress relay request: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("sidecar: egress relay response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("sidecar: egress relay refused %s: %s", addr, resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufferedConn serves bytes the relay sent right after its response head
// before reading from the connection again.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
