package server

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/egressallow"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/httpsafe"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// egressRelay is the server-side half of a crew's route out when the crew
// network is internal (#5420): the sidecar, which holds the crew token the
// agent user cannot read, opens CONNECT tunnels here on the managed IPC
// endpoint, and the server, which has the only outbound network, dials the
// target. The sidecar's own allowlist still applies first; this re-checks the
// crew's policy as defence in depth and allows private addresses exactly when
// the sidecar would, never the server's own networks (the socket proxy, the
// crew bridge), loopback or metadata. Tunnels are bounded per crew and in
// total, closed when idle or too old, and summarised in the log.
//
// It is served only on the managed IPC listener, which binds the server's
// address on the internal crew bridge, so nothing outside that bridge can
// reach it.
type egressRelay struct {
	master   string
	crewLive func(ctx context.Context, workspaceID, crewID string) error
	check    func(ctx context.Context, crewID, host string) error
	// private reports whether the crew's sidecar may reach private
	// addresses itself: free mode, or the crew's private-endpoint opt-in
	// under the instance's CREWSHIP_ALLOW_PRIVATE_ENDPOINTS. The relay is
	// never stricter than the sidecar, and never looser.
	private func(ctx context.Context, crewID string) (bool, error)
	dial    func(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error)
	logger  *slog.Logger
	limits  egressRelayLimits
	now     func() time.Time

	mu      sync.Mutex
	open    map[string]int // open tunnels per crew
	openWS  map[string]int // open tunnels per workspace
	openAll int
	crews   map[string]*relayCrewLog
}

// egressRelayLimits bound what one crew, one workspace and all crews
// together can hold open through the server: a misbehaving agent must not
// exhaust the server's file descriptors or keep idle tunnels forever.
//
// Fairness is by plain caps, not a scheduler: a crew holds at most perCrew
// tunnels and a workspace at most perWorkspace, so filling the global limit
// takes global/perWorkspace busy workspaces. The last providerReserve slots
// are kept for model provider hosts (the egressallow defaults), so a run can
// still reach its model when other traffic has filled the rest.
type egressRelayLimits struct {
	perCrew, perWorkspace, global, providerReserve int
	idle, lifetime                                 time.Duration
	// recheck is how often an open tunnel re-checks that its crew still
	// exists and its policy still allows the destination.
	recheck time.Duration
	// summary is how often a crew's closed tunnels are summarised at Info;
	// refusals are logged at most once per refusalEvery per crew.
	summary, refusalEvery time.Duration
}

var defaultEgressRelayLimits = egressRelayLimits{
	perCrew: 64, perWorkspace: 256, global: 4096, providerReserve: 512,
	idle: 10 * time.Minute, lifetime: 12 * time.Hour, recheck: time.Minute,
	summary: 5 * time.Minute, refusalEvery: time.Minute,
}

// relayCrewLog keeps one crew's log quiet: closed tunnels add up into a
// periodic summary, and repeated refusals collapse into one line with a count.
type relayCrewLog struct {
	tunnels, up, down int64
	summaryAt         time.Time
	refusedAt         time.Time
	suppressed        int64
}

const egressRelayDialTimeout = 10 * time.Second

// sidecarPolicy reports the network policy the crew's running sidecar was
// settled with. The relay allows exactly what that sidecar allows; only when
// this server process has not settled the sidecar yet does it fall back to
// the crew's stored policy.
type sidecarPolicy func(crewID string) (orchestrator.SidecarNetworkPolicy, bool)

func newEgressRelay(db *sql.DB, master string, logger *slog.Logger, settled sidecarPolicy) *egressRelay {
	if db == nil || master == "" {
		return nil
	}
	if settled == nil {
		settled = func(string) (orchestrator.SidecarNetworkPolicy, bool) {
			return orchestrator.SidecarNetworkPolicy{}, false
		}
	}
	return &egressRelay{
		master: master,
		crewLive: func(ctx context.Context, workspaceID, crewID string) error {
			var one int
			query, args := `SELECT 1 FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, []any{crewID, workspaceID}
			if isSchedulerStandIn(workspaceID, crewID) {
				// A crewless agent's scheduled run uses this stand-in crew; it
				// has no crews row and lives as long as its workspace.
				query, args = `SELECT 1 FROM workspaces WHERE id = ? AND deleted_at IS NULL`, []any{workspaceID}
			}
			err := db.QueryRowContext(ctx, query, args...).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return errRelayCrewGone
			}
			return err
		},
		check: func(ctx context.Context, crewID, host string) error {
			if p, ok := settled(crewID); ok {
				return sidecarPolicyAllows(p, host)
			}
			if strings.HasPrefix(crewID, schedulerStandInPrefix) {
				// No stored policy exists for a stand-in crew: only the
				// settled one can say what its sidecar allows.
				return fmt.Errorf("%w: no settled sidecar policy for %s", errRelayPolicyUnavailable, crewID)
			}
			err := egresspolicy.Check(ctx, db, crewID, host)
			if err != nil {
				// Tell a lookup failure from a refusal: only a refusal may
				// close an open tunnel.
				var one int
				if qerr := db.QueryRowContext(ctx, `SELECT 1 FROM crews WHERE id = ?`, crewID).Scan(&one); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
					return fmt.Errorf("%w: %v", errRelayPolicyUnavailable, err)
				}
			}
			return err
		},
		private: func(ctx context.Context, crewID string) (bool, error) {
			if p, ok := settled(crewID); ok {
				return p.Mode == "free" || p.AllowPrivateEndpoints, nil
			}
			var mode string
			var optIn bool
			err := db.QueryRowContext(ctx,
				`SELECT COALESCE(network_mode, 'free'), COALESCE(allow_private_endpoints, 0) FROM crews WHERE id = ? AND deleted_at IS NULL`,
				crewID).Scan(&mode, &optIn)
			if err != nil {
				return false, err
			}
			return mode == "free" || (optIn && orchestrator.InstanceAllowsPrivateEndpoints()), nil
		},
		dial:   relayDialer(egressRelayDialTimeout, ownSubnets),
		logger: logger,
		limits: relayLimitsFor(defaultEgressRelayLimits, openFileLimit(), logger),
	}
}

// relayLimitsFor lowers the global tunnel limit to what the process's open
// file limit can carry: each tunnel holds two descriptors, and half of the
// limit stays for the server's own sockets, database and files. fdLimit 0
// means unknown and keeps the default.
func relayLimitsFor(l egressRelayLimits, fdLimit uint64, logger *slog.Logger) egressRelayLimits {
	if fdLimit == 0 {
		return l
	}
	// Compared in uint64: a large limit must not wrap a 32-bit int negative,
	// which would switch the global limit off.
	if l.global > 0 && fdLimit/4 < uint64(l.global) {
		fit := int(fdLimit / 4)
		if fit < 1 {
			fit = 1 // 0 would read as "no limit"
		}
		if logger != nil {
			logger.Warn("egress relay: global tunnel limit lowered to fit the open file limit",
				"open_file_limit", fdLimit, "global", fit, "default", l.global)
		}
		l.global = fit
		if l.providerReserve > fit/8 {
			l.providerReserve = fit / 8
		}
	}
	return l
}

// relayMetadataIPs are cloud metadata services outside the link-local tier:
// AWS's IPv6 endpoint sits in ULA space, which a private opt-in otherwise opens.
var relayMetadataIPs = []net.IP{net.ParseIP("fd00:ec2::254")}

// relayDialer resolves the target once and dials the address it checked, so a
// rebind cannot swap it. Public addresses are always allowed. With
// allowPrivate, private ones are too, except loopback, the subnets this
// server is attached to (the socket proxy, the crew bridge, its own outbound
// network) and metadata; the hard tier (link-local and the like) never.
func relayDialer(timeout time.Duration, own func() []*net.IPNet) func(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	return relayDialVia(net.DefaultResolver.LookupIPAddr, dialer.DialContext, own, egressRelayDialBudget)
}

// egressRelayDialBudget bounds resolving and dialling all of a host's
// addresses together, matching the sidecar's own wait for the tunnel, so
// failing addresses cannot hold a tunnel slot for one timeout each.
const egressRelayDialBudget = 15 * time.Second

// relayDialVia checks every address the host resolves to, then dials them in
// order until one answers. Only the checked addresses are dialled; nothing is
// resolved again, so a rebind cannot swap one in.
func relayDialVia(
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error),
	dial func(ctx context.Context, network, addr string) (net.Conn, error),
	own func() []*net.IPNet,
	budget time.Duration,
) func(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error) {
	return func(ctx context.Context, network, addr string, allowPrivate bool) (net.Conn, error) {
		if budget > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("egress relay: resolve %s: %w", host, err)
		}
		var subnets []*net.IPNet
		if allowPrivate {
			subnets = own()
		}
		for _, ip := range ips {
			if relayBlocked(ip.IP, allowPrivate, subnets) {
				return nil, fmt.Errorf("%w: %s", httpsafe.ErrBlocked, ip.IP)
			}
		}
		var errs []error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.Join(errs...)
	}
}

func relayBlocked(ip net.IP, allowPrivate bool, own []*net.IPNet) bool {
	if !allowPrivate {
		return httpsafe.IsBlockedIP(ip)
	}
	if httpsafe.IsHardBlockedIP(ip) || ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	for _, m := range relayMetadataIPs {
		if m.Equal(ip) {
			return true
		}
	}
	for _, n := range own {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ownSubnets are the networks on this server's interfaces, read at dial time
// so a network Docker attaches later is covered. Unreadable interfaces leave
// nothing private reachable.
func ownSubnets() []*net.IPNet {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return []*net.IPNet{{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, {IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}}
	}
	var out []*net.IPNet
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			out = append(out, &net.IPNet{IP: n.IP.Mask(n.Mask), Mask: n.Mask})
		}
	}
	return out
}

// sidecarPolicyAllows is the sidecar's own host check: free mode allows any
// host, restricted mode the shared sidecar allowlist (provider defaults plus
// the crew's settled domains, including its credentials' endpoint hosts).
func sidecarPolicyAllows(p orchestrator.SidecarNetworkPolicy, host string) error {
	switch p.Mode {
	case "free":
		return nil
	case "restricted":
		if egressallow.SidecarAllowlist(p.AllowedDomains).IsAllowed(host) {
			return nil
		}
		return fmt.Errorf("host %q is not in the crew sidecar's allowlist", host)
	}
	return fmt.Errorf("unknown sidecar network mode %q", p.Mode)
}

func (rl *egressRelay) clock() time.Time {
	if rl.now != nil {
		return rl.now()
	}
	return time.Now()
}

func (rl *egressRelay) crewLog(crewID string) *relayCrewLog {
	if rl.crews == nil {
		rl.crews = map[string]*relayCrewLog{}
	}
	c := rl.crews[crewID]
	if c == nil {
		c = &relayCrewLog{summaryAt: rl.clock()}
		rl.crews[crewID] = c
	}
	return c
}

// relayProviderHosts are the model provider hosts the reserve is kept for.
var relayProviderHosts = egressallow.NewDomainAllowlist(egressallow.DefaultAllowedDomains)

// acquire reserves a tunnel slot for crewID in workspaceID; "" when one is
// free, otherwise the limit that refused it.
func (rl *egressRelay) acquire(workspaceID, crewID, host string) string {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	l := rl.limits
	if l.global > 0 {
		ceiling := l.global
		if !relayProviderHosts.IsAllowed(host) {
			ceiling -= l.providerReserve
		}
		if rl.openAll >= ceiling {
			return "limit_global"
		}
	}
	if l.perWorkspace > 0 && rl.openWS[workspaceID] >= l.perWorkspace {
		return "limit_workspace"
	}
	if l.perCrew > 0 && rl.open[crewID] >= l.perCrew {
		return "limit_crew"
	}
	if rl.open == nil {
		rl.open = map[string]int{}
	}
	if rl.openWS == nil {
		rl.openWS = map[string]int{}
	}
	rl.open[crewID]++
	rl.openWS[workspaceID]++
	rl.openAll++
	return ""
}

func (rl *egressRelay) release(workspaceID, crewID string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	decrement(rl.open, crewID)
	decrement(rl.openWS, workspaceID)
	rl.openAll--
}

func decrement(m map[string]int, k string) {
	if m[k] <= 1 {
		delete(m, k)
	} else {
		m[k]--
	}
}

// refused logs a refusal at most once per refusalEvery per crew, carrying the
// number suppressed since the last line.
func (rl *egressRelay) refused(crewID, target, outcome string) {
	rl.mu.Lock()
	c := rl.crewLog(crewID)
	now := rl.clock()
	if !c.refusedAt.IsZero() && now.Sub(c.refusedAt) < rl.limits.refusalEvery {
		c.suppressed++
		rl.mu.Unlock()
		return
	}
	suppressed := c.suppressed
	c.refusedAt, c.suppressed = now, 0
	rl.mu.Unlock()
	rl.logger.Warn("egress relay refused", "crew_id", crewID, "target", target, "outcome", outcome, "suppressed_since_last", suppressed)
}

// closed records a finished tunnel: Debug per tunnel, and an Info summary per
// crew at most every summary interval.
func (rl *egressRelay) closed(crewID, target, outcome string, up, down int64, took time.Duration) {
	rl.logger.Debug("egress relay", "crew_id", crewID, "target", target, "outcome", outcome,
		"bytes_up", up, "bytes_down", down, "duration_ms", took.Milliseconds())
	rl.mu.Lock()
	c := rl.crewLog(crewID)
	c.tunnels, c.up, c.down = c.tunnels+1, c.up+up, c.down+down
	now := rl.clock()
	if now.Sub(c.summaryAt) < rl.limits.summary {
		rl.mu.Unlock()
		return
	}
	tunnels, sumUp, sumDown := c.tunnels, c.up, c.down
	c.tunnels, c.up, c.down, c.summaryAt = 0, 0, 0, now
	open := rl.open[crewID]
	rl.mu.Unlock()
	rl.logger.Info("egress relay summary", "crew_id", crewID, "tunnels_closed", tunnels,
		"bytes_up", sumUp, "bytes_down", sumDown, "open", open)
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
	start := rl.clock()
	target := r.Host
	if r.Method != http.MethodConnect {
		http.NotFound(w, r)
		return
	}
	workspaceID, crewID, ok := internaltoken.ValidateCrewToken(rl.master, proxyBearer(r))
	if !ok {
		rl.refused("", target, "unauthenticated")
		w.Header().Set("Proxy-Authenticate", `Bearer realm="crewship-egress"`)
		http.Error(w, "egress relay: crew token required", http.StatusProxyAuthRequired)
		return
	}
	if err := rl.crewLive(r.Context(), workspaceID, crewID); err != nil {
		rl.refused(crewID, target, "crew_unknown")
		w.Header().Set("Proxy-Authenticate", `Bearer realm="crewship-egress"`)
		http.Error(w, "egress relay: crew token required", http.StatusProxyAuthRequired)
		return
	}
	host, port, err := net.SplitHostPort(target)
	if p, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || p < 1 || p > 65535 {
		rl.refused(crewID, target, "port_refused")
		http.Error(w, "egress relay: destination port not allowed", http.StatusForbidden)
		return
	}
	if err := rl.check(r.Context(), crewID, host); err != nil {
		rl.refused(crewID, target, "policy_refused")
		http.Error(w, "egress relay: blocked by crew network policy", http.StatusForbidden)
		return
	}
	if limit := rl.acquire(workspaceID, crewID, host); limit != "" {
		rl.refused(crewID, target, limit)
		http.Error(w, "egress relay: too many open connections", http.StatusServiceUnavailable)
		return
	}
	defer rl.release(workspaceID, crewID)
	allowPrivate, err := rl.private(r.Context(), crewID)
	if err != nil {
		rl.refused(crewID, target, "policy_unavailable")
		http.Error(w, "egress relay: crew network policy unavailable", http.StatusForbidden)
		return
	}
	upstream, err := rl.dial(r.Context(), "tcp", target, allowPrivate)
	if err != nil {
		if errors.Is(err, httpsafe.ErrBlocked) {
			rl.refused(crewID, target, "address_refused")
			http.Error(w, "egress relay: destination address not allowed", http.StatusForbidden)
			return
		}
		rl.refused(crewID, target, "dial_failed")
		http.Error(w, "egress relay: destination unreachable", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		rl.refused(crewID, target, "no_hijack")
		http.Error(w, "egress relay: tunnel unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		rl.refused(crewID, target, "no_hijack")
		return
	}
	// The listener's read timeout armed a deadline for the request; a tunnel
	// lives as long as its stream.
	_ = client.SetDeadline(time.Time{})
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		rl.closed(crewID, target, "client_gone", 0, 0, rl.clock().Sub(start))
		return
	}
	revoked := func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return rl.revoked(ctx, workspaceID, crewID, host, allowPrivate, upstream.RemoteAddr())
	}
	up, down, ended := spliceTunnel(client, buf.Reader, upstream, tunnelBounds{
		idle: rl.limits.idle, lifetime: rl.limits.lifetime, recheckEvery: rl.limits.recheck, recheck: revoked,
	})
	rl.closed(crewID, target, ended, up, down, rl.clock().Sub(start))
}

// spliceTunnel copies both directions until either side ends, including any
// bytes the client sent after the CONNECT head that the server already
// buffered, and returns the byte counts client→upstream and upstream→client
// and why it ended: "closed", "idle" (no byte either way for idle) or
// "lifetime" (open longer than lifetime). A zero limit is off.
// revoked reports why an open tunnel must close now: its crew was deleted
// ("crew_gone"), or the crew's policy no longer allows the host or, for a
// private destination, private addresses ("policy_revoked"). A lookup that
// fails keeps the tunnel; the next recheck or the lifetime limit decides.
// schedulerStandInPrefix names the stand-in crew a crewless agent's
// scheduled run uses ("scheduler-" + workspace ID, see
// internal/api/scheduled_runtime.go).
const schedulerStandInPrefix = "scheduler-"

func isSchedulerStandIn(workspaceID, crewID string) bool {
	return workspaceID != "" && crewID == schedulerStandInPrefix+workspaceID
}

var (
	errRelayCrewGone          = errors.New("crew not found")
	errRelayPolicyUnavailable = errors.New("crew network policy unavailable")
)

func (rl *egressRelay) revoked(ctx context.Context, workspaceID, crewID, host string, allowedPrivate bool, remote net.Addr) string {
	if err := rl.crewLive(ctx, workspaceID, crewID); err != nil {
		if errors.Is(err, errRelayCrewGone) {
			return "crew_gone"
		}
		return ""
	}
	if err := rl.check(ctx, crewID, host); err != nil {
		if errors.Is(err, errRelayPolicyUnavailable) {
			return ""
		}
		return "policy_revoked"
	}
	if allowedPrivate {
		if a, ok := remote.(*net.TCPAddr); ok && httpsafe.IsBlockedIP(a.IP) {
			if private, err := rl.private(ctx, crewID); err == nil && !private {
				return "policy_revoked"
			}
		}
	}
	return ""
}

// tunnelBounds end a tunnel: after idle without a byte either way, at
// lifetime in any case, or when recheck (run every recheckEvery) names a
// reason.
type tunnelBounds struct {
	idle, lifetime, recheckEvery time.Duration
	recheck                      func() string
}

func spliceTunnel(client net.Conn, buffered *bufio.Reader, upstream net.Conn, b tunnelBounds) (up, down int64, ended string) {
	idle, lifetime := b.idle, b.lifetime
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	stop := make(chan struct{})
	var reason atomic.Value
	reason.Store("closed")
	if b.recheck != nil && b.recheckEvery > 0 {
		go func() {
			t := time.NewTicker(b.recheckEvery)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					if why := b.recheck(); why != "" {
						reason.Store(why)
						_ = client.Close()
						_ = upstream.Close()
						return
					}
				}
			}
		}()
	}
	if idle > 0 || lifetime > 0 {
		tick := idle / 4
		if lifetime > 0 && (tick <= 0 || lifetime/4 < tick) {
			tick = lifetime / 4
		}
		if tick < 10*time.Millisecond {
			tick = 10 * time.Millisecond
		}
		opened := time.Now()
		go func() {
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case now := <-t.C:
					why := ""
					if idle > 0 && now.Sub(time.Unix(0, last.Load())) >= idle {
						why = "idle"
					} else if lifetime > 0 && now.Sub(opened) >= lifetime {
						why = "lifetime"
					}
					if why != "" {
						reason.Store(why)
						_ = client.Close()
						_ = upstream.Close()
						return
					}
				}
			}
		}()
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		down, _ = io.Copy(activityWriter{client, &last}, upstream)
		_ = client.Close()
	}()
	var src io.Reader = client
	if buffered != nil && buffered.Buffered() > 0 {
		src = io.MultiReader(io.LimitReader(buffered, int64(buffered.Buffered())), client)
	}
	up, _ = io.Copy(activityWriter{upstream, &last}, src)
	_ = upstream.Close()
	wg.Wait()
	close(stop)
	return up, down, reason.Load().(string)
}

// activityWriter stamps the tunnel's last activity on every write.
type activityWriter struct {
	w    io.Writer
	last *atomic.Int64
}

func (a activityWriter) Write(p []byte) (int, error) {
	a.last.Store(time.Now().UnixNano())
	return a.w.Write(p)
}
