package server

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// egressRelay is the server-side half of a crew's route out when the crew
// network is internal (#5420): the sidecar, which holds the crew token the
// agent user cannot read, opens CONNECT tunnels here on the managed IPC
// endpoint, and the server, which has the only outbound network, dials the
// target. The sidecar's own allowlist still applies first; this re-checks the
// crew's policy as defence in depth, refuses private, loopback, link-local and
// metadata addresses (the server, the socket proxy and every bridge among
// them), and logs every tunnel.
//
// It is served only on the managed IPC listener, which binds the server's
// fixed address on the internal crew bridge, so nothing outside that bridge
// can reach it.
type egressRelay struct {
	master   string
	crewLive func(ctx context.Context, workspaceID, crewID string) error
	check    func(ctx context.Context, crewID, host string) error
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	logger   *slog.Logger
}

// egressRelayPorts are the only destination ports a tunnel may use: HTTPS,
// and plain HTTP for the sidecar's absolute-URL proxy path.
var egressRelayPorts = map[string]bool{"443": true, "80": true}

const egressRelayDialTimeout = 10 * time.Second

func newEgressRelay(db *sql.DB, master string, logger *slog.Logger) *egressRelay {
	if db == nil || master == "" {
		return nil
	}
	return &egressRelay{
		master: master,
		crewLive: func(ctx context.Context, workspaceID, crewID string) error {
			var one int
			err := db.QueryRowContext(ctx,
				`SELECT 1 FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
				crewID, workspaceID).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("crew not found")
			}
			return err
		},
		check: func(ctx context.Context, crewID, host string) error {
			return egresspolicy.Check(ctx, db, crewID, host)
		},
		dial:   httpsafe.SafeDialContext(egressRelayDialTimeout),
		logger: logger,
	}
}

// proxyBearer reads `Proxy-Authorization: Bearer <token>`.
func proxyBearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Proxy-Authorization")), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (rl *egressRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	audit := func(crewID, target, outcome string, up, down int64) {
		rl.logger.Info("egress relay",
			"crew_id", crewID, "target", target, "outcome", outcome,
			"bytes_up", up, "bytes_down", down, "duration_ms", time.Since(start).Milliseconds())
	}
	target := r.Host
	if r.Method != http.MethodConnect {
		http.NotFound(w, r)
		return
	}
	workspaceID, crewID, ok := internaltoken.ValidateCrewToken(rl.master, proxyBearer(r))
	if !ok {
		audit("", target, "unauthenticated", 0, 0)
		w.Header().Set("Proxy-Authenticate", `Bearer realm="crewship-egress"`)
		http.Error(w, "egress relay: crew token required", http.StatusProxyAuthRequired)
		return
	}
	if err := rl.crewLive(r.Context(), workspaceID, crewID); err != nil {
		audit(crewID, target, "crew_unknown", 0, 0)
		w.Header().Set("Proxy-Authenticate", `Bearer realm="crewship-egress"`)
		http.Error(w, "egress relay: crew token required", http.StatusProxyAuthRequired)
		return
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" || !egressRelayPorts[port] {
		audit(crewID, target, "port_refused", 0, 0)
		http.Error(w, "egress relay: destination port not allowed", http.StatusForbidden)
		return
	}
	if err := rl.check(r.Context(), crewID, host); err != nil {
		audit(crewID, target, "policy_refused", 0, 0)
		http.Error(w, "egress relay: blocked by crew network policy", http.StatusForbidden)
		return
	}
	upstream, err := rl.dial(r.Context(), "tcp", target)
	if err != nil {
		if errors.Is(err, httpsafe.ErrBlocked) {
			audit(crewID, target, "address_refused", 0, 0)
			http.Error(w, "egress relay: destination address not allowed", http.StatusForbidden)
			return
		}
		audit(crewID, target, "dial_failed", 0, 0)
		http.Error(w, "egress relay: destination unreachable", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		audit(crewID, target, "no_hijack", 0, 0)
		http.Error(w, "egress relay: tunnel unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		audit(crewID, target, "no_hijack", 0, 0)
		return
	}
	// The listener's read timeout armed a deadline for the request; a tunnel
	// lives as long as its stream.
	_ = client.SetDeadline(time.Time{})
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		audit(crewID, target, "client_gone", 0, 0)
		return
	}
	up, down := spliceTunnel(client, buf.Reader, upstream)
	audit(crewID, target, "closed", up, down)
}

// spliceTunnel copies both directions until either side ends, including any
// bytes the client sent after the CONNECT head that the server already
// buffered, and returns the byte counts client→upstream and upstream→client.
func spliceTunnel(client net.Conn, buffered *bufio.Reader, upstream net.Conn) (up, down int64) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		down, _ = io.Copy(client, upstream)
		_ = client.Close()
	}()
	var src io.Reader = client
	if buffered != nil && buffered.Buffered() > 0 {
		src = io.MultiReader(io.LimitReader(buffered, int64(buffered.Buffered())), client)
	}
	up, _ = io.Copy(upstream, src)
	_ = upstream.Close()
	wg.Wait()
	return up, down
}
