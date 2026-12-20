package server

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

const relayMaster = "relay-master-fixture"

// relayLog is safe for the relay's goroutines and the test to share.
type relayLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *relayLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *relayLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type relayDial = func(context.Context, string, string, bool) (net.Conn, error)

func newTestRelay(t *testing.T, dial relayDial) (*egressRelay, *relayLog) {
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
		private: func(_ context.Context, crew string) (bool, error) { return false, nil },
		dial:    dial,
		logger:  slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		limits:  defaultEgressRelayLimits,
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
	relay, logs := newTestRelay(t, func(context.Context, string, string, bool) (net.Conn, error) {
		dialed++
		return nil, errors.New("must not dial")
	})
	relay.limits.refusalEvery = 0 // every refusal logged; rate limiting has its own test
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
		{"no port", "api.anthropic.com", good, http.StatusForbidden},
		{"port out of range", "api.anthropic.com:70000", good, http.StatusForbidden},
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

// The production dialer, for a crew whose sidecar may not reach private
// addresses, refuses every private, loopback and metadata address.
func TestEgressRelayRefusesPrivateDestinations(t *testing.T) {
	relay, _ := newTestRelay(t, relayDialer(time.Second, func() []*net.IPNet { return nil }))
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	good := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	for _, target := range []string{"127.0.0.1:443", "localhost:80", "169.254.169.254:80", "172.30.245.2:443", "10.0.0.1:443", "[::1]:443", "[fd00:ec2::254]:80"} {
		if code, _, _ := connect(t, srv, target, good); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", target, code)
		}
	}
}

// With private endpoints allowed the relay is no stricter than the sidecar:
// LAN addresses pass. It never reaches the server's own networks, loopback,
// link-local or metadata, whatever the crew's policy.
func TestRelayBlockedFollowsSidecarPolicy(t *testing.T) {
	own := []*net.IPNet{{IP: net.ParseIP("172.18.0.0").To4(), Mask: net.CIDRMask(16, 32)}, {IP: net.ParseIP("172.19.0.0").To4(), Mask: net.CIDRMask(16, 32)}}
	for _, tc := range []struct {
		ip           string
		strict, open bool // blocked without / with private endpoints
	}{
		{"93.184.216.34", false, false},
		{"192.168.1.50", true, false},
		{"10.20.0.7", true, false},
		{"fd12:3456::1", true, false},
		{"172.18.0.3", true, true}, // the socket proxy's network
		{"172.19.0.2", true, true}, // the crew bridge
		{"127.0.0.1", true, true},
		{"::1", true, true},
		{"169.254.169.254", true, true},
		{"fd00:ec2::254", true, true},
		{"0.0.0.0", true, true},
	} {
		ip := net.ParseIP(tc.ip)
		if got := relayBlocked(ip, false, own); got != tc.strict {
			t.Errorf("%s strict: blocked=%v, want %v", tc.ip, got, tc.strict)
		}
		if got := relayBlocked(ip, true, own); got != tc.open {
			t.Errorf("%s private allowed: blocked=%v, want %v", tc.ip, got, tc.open)
		}
	}
	if len(ownSubnets()) == 0 {
		t.Fatal("no own subnets read from this host's interfaces")
	}
}

// The relay asks the crew's policy, per tunnel, whether private addresses are
// allowed, and passes the answer to the dialer; an unreadable policy refuses.
func TestEgressRelayAsksCrewPrivatePolicy(t *testing.T) {
	var gotPrivate []bool
	relay, _ := newTestRelay(t, func(context.Context, string, string, bool) (net.Conn, error) {
		return nil, errors.New("stop")
	})
	relay.dial = func(_ context.Context, _, _ string, allowPrivate bool) (net.Conn, error) {
		gotPrivate = append(gotPrivate, allowPrivate)
		return nil, errors.New("stop")
	}
	answer, fail := true, false
	relay.private = func(context.Context, string) (bool, error) {
		if fail {
			return false, errors.New("db gone")
		}
		return answer, nil
	}
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	good := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	connect(t, srv, "lan.example:8443", good)
	answer = false
	connect(t, srv, "lan.example:8443", good)
	if len(gotPrivate) != 2 || !gotPrivate[0] || gotPrivate[1] {
		t.Fatalf("dialer saw %v, want [true false]", gotPrivate)
	}
	fail = true
	if code, _, _ := connect(t, srv, "lan.example:8443", good); code != http.StatusForbidden || len(gotPrivate) != 2 {
		t.Fatalf("unreadable policy: status %d, dials %d", code, len(gotPrivate))
	}
}

// The policy read used in production: free mode, or the crew opt-in under the
// instance switch — the same two keys the sidecar gets.
func TestEgressRelayPrivatePolicyQuery(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE crews (id TEXT, workspace_id TEXT, network_mode TEXT, allow_private_endpoints INTEGER, deleted_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range [][]any{{"free", "free", 0}, {"restricted", "restricted", 0}, {"optin", "restricted", 1}} {
		if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, network_mode, allow_private_endpoints) VALUES (?, 'ws1', ?, ?)`, row...); err != nil {
			t.Fatal(err)
		}
	}
	relay := newEgressRelay(db, relayMaster, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	check := func(crew string, want bool) {
		t.Helper()
		got, err := relay.private(t.Context(), crew)
		if err != nil || got != want {
			t.Errorf("%s: private=%v err=%v, want %v", crew, got, err, want)
		}
	}
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "")
	check("free", true)
	check("restricted", false)
	check("optin", false)
	t.Setenv("CREWSHIP_ALLOW_PRIVATE_ENDPOINTS", "1")
	check("optin", true)
	check("restricted", false)
	if _, err := relay.private(t.Context(), "missing"); err == nil {
		t.Error("a missing crew read as a policy")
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
	relay, logs := newTestRelay(t, func(ctx context.Context, network, addr string, _ bool) (net.Conn, error) {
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

// echoDial connects every tunnel to an in-process echo server.
func echoDial(t *testing.T) relayDial {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return func(ctx context.Context, network, _ string, _ bool) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
	}
}

func relayWaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// One crew cannot hold more than its share of tunnels, nor all crews more
// than the global cap; the refusal is a 503, and a closed tunnel frees its slot.
func TestEgressRelayTunnelLimits(t *testing.T) {
	relay, logs := newTestRelay(t, echoDial(t))
	relay.limits.perCrew, relay.limits.global = 2, 3
	relay.crewLive = func(context.Context, string, string) error { return nil }
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	a := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	b := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew2")
	var open []net.Conn
	for i := 0; i < 2; i++ {
		code, c, _ := connect(t, srv, "api.anthropic.com:443", a)
		if code != http.StatusOK {
			t.Fatalf("tunnel %d: %d", i, code)
		}
		open = append(open, c)
	}
	if code, _, _ := connect(t, srv, "api.anthropic.com:443", a); code != http.StatusServiceUnavailable {
		t.Fatalf("crew over its limit: %d", code)
	}
	code, c, _ := connect(t, srv, "api.anthropic.com:443", b)
	if code != http.StatusOK {
		t.Fatalf("another crew under the global cap: %d", code)
	}
	open = append(open, c)
	if code, _, _ := connect(t, srv, "api.anthropic.com:443", b); code != http.StatusServiceUnavailable {
		t.Fatalf("over the global cap: %d", code)
	}
	if !strings.Contains(logs.String(), "outcome=limit_crew") || !strings.Contains(logs.String(), "outcome=limit_global") {
		t.Fatalf("limits not logged: %s", logs.String())
	}
	_ = open[0].Close()
	relayWaitFor(t, func() bool {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return relay.openAll == 2
	})
	code, c, _ = connect(t, srv, "api.anthropic.com:443", a)
	if code != http.StatusOK {
		t.Fatalf("slot not freed: %d", code)
	}
	for _, conn := range append(open[1:], c) {
		_ = conn.Close()
	}
}

// A tunnel with no bytes either way is closed after the idle limit, and any
// tunnel after its lifetime, each logged with why.
func TestEgressRelayIdleAndLifetime(t *testing.T) {
	for _, tc := range []struct {
		name           string
		idle, lifetime time.Duration
		chatter        bool
		want           string
	}{
		{"idle", 80 * time.Millisecond, 0, false, "outcome=idle"},
		{"lifetime", time.Hour, 150 * time.Millisecond, true, "outcome=lifetime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay, logs := newTestRelay(t, echoDial(t))
			relay.limits.idle, relay.limits.lifetime = tc.idle, tc.lifetime
			srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
			defer srv.Close()
			code, conn, br := connect(t, srv, "api.anthropic.com:443", internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1"))
			if code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			defer conn.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = io.Copy(io.Discard, br)
			}()
			if tc.chatter {
				// Keep it busy so only the lifetime can end it.
				go func() {
					for i := 0; i < 100; i++ {
						if _, err := conn.Write([]byte("x")); err != nil {
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("tunnel was not closed")
			}
			relayWaitFor(t, func() bool { return strings.Contains(logs.String(), tc.want) })
		})
	}
}

// Closed tunnels log at Debug and add up into a periodic Info summary per
// crew; repeated refusals collapse into one line per interval with a count.
func TestEgressRelayQuietLogging(t *testing.T) {
	relay, logs := newTestRelay(t, echoDial(t))
	relay.logger = slog.New(slog.NewTextHandler(logs, nil)) // Info and up
	now := time.Unix(1_000_000, 0)
	relay.now = func() time.Time { return now }
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	good := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	for i := 0; i < 3; i++ {
		_, c, _ := connect(t, srv, "api.anthropic.com:443", good)
		_ = c.Close()
	}
	relayWaitFor(t, func() bool {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return relay.crews["crew1"] != nil && relay.crews["crew1"].tunnels == 3
	})
	if strings.Contains(logs.String(), "egress relay summary") || strings.Contains(logs.String(), "outcome=closed") {
		t.Fatalf("closed tunnels logged at Info before the summary interval: %s", logs.String())
	}
	now = now.Add(defaultEgressRelayLimits.summary)
	_, c, _ := connect(t, srv, "api.anthropic.com:443", good)
	_ = c.Close()
	relayWaitFor(t, func() bool { return strings.Contains(logs.String(), "tunnels_closed=4") })

	for i := 0; i < 5; i++ {
		connect(t, srv, "blocked.example:443", good)
	}
	if n := strings.Count(logs.String(), "outcome=policy_refused"); n != 1 {
		t.Fatalf("%d refusal lines within one interval, want 1", n)
	}
	now = now.Add(defaultEgressRelayLimits.refusalEvery)
	connect(t, srv, "blocked.example:443", good)
	if !strings.Contains(logs.String(), "suppressed_since_last=4") {
		t.Fatalf("suppressed count missing: %s", logs.String())
	}
}

// dev2's live Codex run (#5420): the relay must allow exactly what the crew's
// running sidecar allows. A credential's endpoint host (OPENAI_COMPAT, a LAN
// Ollama) is in the sidecar's settled domains but not in the crew's stored
// allowed_domains, and a domain just allowed is in the sidecar's set before
// the stored runtime copy catches up. Both used to be refused.
func TestEgressRelayFollowsSettledSidecarPolicy(t *testing.T) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE crews (id TEXT, workspace_id TEXT, network_mode TEXT, allowed_domains TEXT, network_runtime_domains TEXT, allow_private_endpoints INTEGER, deleted_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	// The stored policy knows neither the credential host nor the new domain.
	if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, network_mode, allowed_domains, network_runtime_domains, allow_private_endpoints) VALUES ('crew1','ws1','restricted','[]','[]',1), ('crew2','ws1','restricted','[]','[]',0)`); err != nil {
		t.Fatal(err)
	}
	settled := map[string]orchestrator.SidecarNetworkPolicy{
		"crew1": {Mode: "restricted", AllowedDomains: []string{"192.168.139.176", "llm.corp.example", "just-allowed.example"}, AllowPrivateEndpoints: true},
	}
	relay := newEgressRelay(db, relayMaster, slog.New(slog.NewTextHandler(io.Discard, nil)), func(crew string) (orchestrator.SidecarNetworkPolicy, bool) {
		p, ok := settled[crew]
		return p, ok
	})
	type dialed struct {
		addr    string
		private bool
	}
	var got []dialed
	relay.dial = func(_ context.Context, _, addr string, allowPrivate bool) (net.Conn, error) {
		got = append(got, dialed{addr, allowPrivate})
		return nil, errors.New("stop")
	}
	srv := httptest.NewServer(managedIPCHandlerWithRelay(http.NotFoundHandler(), relay))
	defer srv.Close()
	crew1 := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew1")
	crew2 := internaltoken.DeriveCrewToken(relayMaster, "ws1", "crew2")

	for _, target := range []string{"192.168.139.176:18555", "llm.corp.example:443", "just-allowed.example:443", "api.openai.com:443"} {
		if code, _, _ := connect(t, srv, target, crew1); code != http.StatusBadGateway {
			t.Errorf("%s: status %d, want the dial attempted (502 from the stub)", target, code)
		}
	}
	if code, _, _ := connect(t, srv, "not-allowed.example:443", crew1); code != http.StatusForbidden {
		t.Errorf("host outside the sidecar's allowlist: %d", code)
	}
	if len(got) != 4 || got[0] != (dialed{"192.168.139.176:18555", true}) {
		t.Fatalf("dials %v", got)
	}
	// The LAN address itself passes the address gate with private allowed.
	if relayBlocked(net.ParseIP("192.168.139.176"), true, []*net.IPNet{{IP: net.ParseIP("172.18.0.0").To4(), Mask: net.CIDRMask(16, 32)}}) {
		t.Fatal("LAN model address refused with private endpoints allowed")
	}
	// A crew this server has not settled falls back to its stored policy.
	if code, _, _ := connect(t, srv, "llm.corp.example:443", crew2); code != http.StatusForbidden {
		t.Errorf("unsettled crew used another crew's policy: %d", code)
	}
	if code, _, _ := connect(t, srv, "api.anthropic.com:443", crew2); code != http.StatusBadGateway {
		t.Errorf("unsettled crew lost the provider defaults: %d", code)
	}
	if last := got[len(got)-1]; last.private {
		t.Error("unsettled crew without the opt-in may reach private addresses")
	}
}

func TestSidecarPolicyAllows(t *testing.T) {
	if sidecarPolicyAllows(orchestrator.SidecarNetworkPolicy{Mode: "free"}, "anything.example") != nil {
		t.Error("free refused a host")
	}
	r := orchestrator.SidecarNetworkPolicy{Mode: "restricted", AllowedDomains: []string{"*.corp.example"}}
	if sidecarPolicyAllows(r, "llm.corp.example") != nil || sidecarPolicyAllows(r, "api.anthropic.com") != nil {
		t.Error("restricted refused an allowed or default host")
	}
	if sidecarPolicyAllows(r, "evil.example") == nil || sidecarPolicyAllows(orchestrator.SidecarNetworkPolicy{Mode: "weird"}, "api.anthropic.com") == nil {
		t.Error("restricted or unknown mode allowed an unlisted host")
	}
}
