package sidecar

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #5420: on the Compose file the sidecar has no route out of its internal
// bridge, so MCP upstreams must go through the server's egress relay too.
func TestRelayTransportCarriesHTTPThroughTheRelay(t *testing.T) {
	const token = "crwv1.ws1.crew1.mac"
	var connected, path string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		connected = r.Host
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		// The tunnelled MCP server answers the request it reads.
		req, err := http.ReadRequest(buf.Reader)
		if err != nil {
			return
		}
		path = req.URL.Path
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
	}))
	srv.EnableHTTP2 = false
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	cfg := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	rt := newRelayTransport(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialRelay(ctx, network, addr, srv.Listener.Addr().String(), cfg, token)
	})
	rt.DisableKeepAlives = true
	resp, err := (&http.Client{Transport: rt}).Get("http://mcp.example.com:8080/mcp")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	if connected != "mcp.example.com:8080" || path != "/mcp" {
		t.Fatalf("relay saw CONNECT for %q and request %q", connected, path)
	}
}

func TestMCPGatewaysUseRelayWhenConfigured(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	relayed := &IPCConfig{EgressRelay: true, Token: "t", transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: "172.30.245.2"}}}

	v1 := newMCPGatewayV1(relayed, nil, false, false, logger)
	defer v1.Close()
	if tr, ok := v1.baseTransport.(*http.Transport); !ok || tr.DialContext == nil || v1.baseTransport == mcpClientTransport {
		t.Fatalf("v1 gateway upstream transport %T does not use the relay", v1.baseTransport)
	}
	direct := newMCPGatewayV1(&IPCConfig{Token: "t"}, nil, false, false, logger)
	defer direct.Close()
	if direct.baseTransport != mcpClientTransport {
		t.Fatal("v1 gateway without a relay changed its direct transport")
	}

	legacy := NewMCPGateway(nil, relayed, logger)
	defer legacy.Close()
	if legacy.upstreamRoundTripper() == mcpClientTransport || legacy.upstreamTransport == nil {
		t.Fatal("legacy gateway does not use the relay")
	}
	plain := NewMCPGateway(nil, nil, logger)
	defer plain.Close()
	if plain.upstreamRoundTripper() != mcpClientTransport {
		t.Fatal("legacy gateway without a relay changed its direct transport")
	}
}
