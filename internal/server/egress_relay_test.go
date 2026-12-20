package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/httpsafe"
)

const relayMaster = "relay-master-fixture"

type relayLog struct{ bytes.Buffer }

func newTestRelay(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) (*egressRelay, *relayLog) {
	t.Helper()
	logs := &relayLog{}
	return &egressRelay{
		master: relayMaster,
		crewLive: func(_ context.Context, ws, crew string) error {
			if ws == "ws1" && crew == "crew1" {
				return nil
			}
			return errors.New("crew not found")
		},
		check: func(_ context.Context, crew, host string) error {
			if host == "blocked.example" {
				return errors.New("not allowed")
			}
			return nil
		},
		dial:   dial,
		logger: slog.New(slog.NewTextHandler(logs, nil)),
	}, logs
}

// connect sends a raw CONNECT through srv and returns the status line and the
// open connection (for a 200) so the caller can use the tunnel.
func connect(t *testing.T, srv *httptest.Server, target, token string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	head := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if token != "" {
		head += "Proxy-Authorization: Bearer " + token + "\r\n"
	}
	if _, err := conn.Write([]byte(head + "\r\n")); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return resp.StatusCode, nil, nil
	}
	return resp.StatusCode, conn, br
}

func TestEgressRelayRefusals(t *testing.T) {
	dialed := 0
	relay, logs := newTestRelay(t, func(context.Context, string, string) (net.Conn, error) {
		dialed++
		return nil, errors.New("must not dial")
	})
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	good := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	for _, tc := range []struct {
		name, target, token string
		want                int
	}{
		{"no token", "api.anthropic.com:443", "", http.StatusProxyAuthRequired},
		{"forged token", "api.anthropic.com:443", internaltoken.DeriveCrewToken("other-master", "ws1", "crew1"), http.StatusProxyAuthRequired},
		{"workspace token", "api.anthropic.com:443", "wsv1.ws1.deadbeef", http.StatusProxyAuthRequired},
		{"deleted crew", "api.anthropic.com:443", internaltoken.DeriveCrewToken(relayMaster, "ws1", "gone"), http.StatusProxyAuthRequired},
		{"ssh port", "api.anthropic.com:22", good, http.StatusForbidden},
		{"docker port", "docker-socket-proxy:2375", good, http.StatusForbidden},
		{"policy", "blocked.example:443", good, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, _, _ := connect(t, srv, tc.target, tc.token); code != tc.want {
				t.Fatalf("status %d, want %d", code, tc.want)
			}
		})
	}
	if dialed != 0 {
		t.Fatalf("relay dialed %d times for refused tunnels", dialed)
	}
	if !strings.Contains(logs.String(), "outcome=unauthenticated") || !strings.Contains(logs.String(), "outcome=policy_refused") {
		t.Fatalf("refusals were not audited: %s", logs.String())
	}
}

// The production dialer refuses private, loopback and metadata addresses:
// the server itself, the socket proxy and the cloud metadata service.
func TestEgressRelayRefusesPrivateDestinations(t *testing.T) {
	relay, _ := newTestRelay(t, httpsafe.SafeDialContext(time.Second))
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	good := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	for _, target := range []string{"127.0.0.1:443", "localhost:80", "169.254.169.254:80", "172.30.245.2:443", "10.0.0.1:443", "[::1]:443"} {
		if code, _, _ := connect(t, srv, target, good); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", target, code)
		}
	}
}

func TestEgressRelayTunnels(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		c, err := echo.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()
	var dialedTarget string
	relay, logs := newTestRelay(t, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialedTarget = addr
		return (&net.Dialer{}).DialContext(ctx, network, echo.Addr().String())
	})
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()

	code, conn, br := connect(t, srv, "api.anthropic.com:443", internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1"))
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if dialedTarget != "api.anthropic.com:443" {
		t.Fatalf("dialed %q", dialedTarget)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "ping" {
		t.Fatalf("tunnel echoed %q, %v", got, err)
	}
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logs.String(), "outcome=closed") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "outcome=closed") || !strings.Contains(logs.String(), "crew_id=crew1") || !strings.Contains(logs.String(), "bytes_up=4") {
		t.Fatalf("tunnel was not audited: %s", logs.String())
	}
}

// Without a relay the managed endpoint keeps refusing CONNECT.
func TestManagedIPCRefusesConnectWithoutRelay(t *testing.T) {
	srv := httptest.NewServer(managedIPCHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })))
	defer srv.Close()
	if code, _, _ := connect(t, srv, "api.anthropic.com:443", internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")); code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", code)
	}
}
