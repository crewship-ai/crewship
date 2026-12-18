// Package httpsafe centralises SSRF defences for outbound HTTP. The
// codebase had several near-duplicate implementations of "build an
// http.Client whose dialer refuses private IPs"; consolidating them
// makes the guarantee easier to audit and easier for static analysis
// (CodeQL go/request-forgery) to see at every call site.
//
// Two layers:
//   - ValidateURL is a cheap string-level reject for the obvious red
//     flags (non-http(s) scheme, literal RFC1918/loopback host, embedded
//     userinfo). Run it before issuing a request.
//   - SafeTransport returns an http.Transport whose DialContext re-resolves
//     the host at connect time and refuses any private/loopback/link-local
//     IP. This catches DNS aliases that point at internal addresses
//     (localtest.me → 127.0.0.1, split-horizon DNS) and DNS-rebinding
//     attacks that flip a TOCTOU window between validation and dial.
//
// Use both: ValidateURL filters obvious abuse early without a network
// round-trip; SafeTransport is the irreducible guarantee that even a
// host name we believe is public can't actually route to an internal
// address. Either alone is a single point of failure.
package httpsafe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlocked is returned by SafeTransport's dialer when the resolved IP
// belongs to a private/loopback/link-local range.
var ErrBlocked = errors.New("httpsafe: blocked outbound connection to private/internal address")

// ErrInvalidURL is returned by ValidateURL for unfetchable URLs (wrong
// scheme, missing host, etc.).
var ErrInvalidURL = errors.New("httpsafe: invalid outbound URL")

// The blocked ranges split into two tiers so a caller can offer an
// explicit "allow private network" opt-in (e.g. a crew pointing an
// agent at an on-prem/LAN model endpoint) WITHOUT ever opening the
// ranges that have no legitimate self-host use:
//
//   - hardBlockedCIDRs: link-local (incl. cloud metadata 169.254.169.254),
//     multicast, reserved/benchmark/documentation, unspecified, NAT64.
//     Refused ALWAYS — the opt-in never relaxes these.
//   - privateReachableCIDRs: RFC1918, CGNAT, loopback, IPv6 ULA. Refused
//     by default; a caller may opt in to reach these (a real LAN Ollama
//     lives here, and so does host.docker.internal's gateway).
//
// IsBlockedIP (unchanged behaviour) refuses the union — every existing
// caller keeps the strict default. IsBlockedIPForEndpoint(ip, allowPrivate)
// is the opt-in-aware variant.
var hardBlockedCIDRs = mustCIDRs(
	"0.0.0.0/8",
	"169.254.0.0/16",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"255.255.255.255/32",
	"::/128",
	"64:ff9b::/96",
	"100::/64",
	"fe80::/10",
	"ff00::/8",
	// AWS EC2 IMDS over IPv6. This ULA address would otherwise fall into the
	// fc00::/7 soft tier below and become reachable once a crew opts into
	// private egress — but it's cloud metadata, which must stay blocked
	// regardless of the opt-in. Pin it into the hard tier (more specific than
	// fc00::/7, and IsHardBlockedIP checks this set).
	"fd00:ec2::254/128",
	// Alibaba Cloud ECS metadata lives inside CGNAT (100.64.0.0/10, soft
	// tier below). Like the AWS IPv6 address above it is cloud metadata, so it
	// stays blocked whatever the private-network opt-in says.
	"100.100.100.200/32",
	// IPv6 transition prefixes that carry an arbitrary IPv4 destination:
	// 6to4, Teredo and local-use NAT64. A relay would hand the dial to the
	// embedded address, so none of them is a legitimate endpoint here.
	"2002::/16",
	"2001::/32",
	"64:ff9b:1::/48",
)

var privateReachableCIDRs = mustCIDRs(
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"::1/128",
	"fc00::/7",
)

// blockedCIDRs is the union of both tiers — the strict default the
// existing SSRF surfaces (SafeTransport, ValidateURL, IsBlockedIP) rely on.
var blockedCIDRs = append(append([]*net.IPNet{}, hardBlockedCIDRs...), privateReachableCIDRs...)

func mustCIDRs(specs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(specs))
	for _, s := range specs {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			panic("httpsafe: invalid hardcoded CIDR " + s + ": " + err.Error())
		}
		out = append(out, n)
	}
	return out
}

func ipInAny(ip net.IP, cidrs []*net.IPNet) bool {
	if ip == nil {
		return false
	}
	// To4 collapses an IPv4-mapped IPv6 address (::ffff:169.254.169.254)
	// to its 4-byte form so the v4 CIDRs match it — this is the classic
	// SSRF bypass and must be normalised before every containment check.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, c := range cidrs {
		if c.Contains(ip) {
			return true
		}
	}
	return false
}

// isIPv4Compatible reports whether ip is a deprecated IPv4-compatible IPv6
// address (::a.b.c.d). To4 does not collapse that form, so a v4 CIDR never
// matches it and ::169.254.169.254 would otherwise read as public. The
// unspecified address and ::1 are left to their own entries.
func isIPv4Compatible(ip net.IP) bool {
	if ip == nil || ip.To4() != nil {
		return false
	}
	ip16 := ip.To16()
	if ip16 == nil {
		return false
	}
	for _, b := range ip16[:12] {
		if b != 0 {
			return false
		}
	}
	return !(ip16[12] == 0 && ip16[13] == 0 && ip16[14] == 0 && ip16[15] <= 1)
}

// IsBlockedIP reports whether the given IP literal sits in a range
// SafeTransport refuses to dial (the strict union of both tiers).
// Exported for callers that already resolved the address themselves
// (e.g. WS upgrade flows).
func IsBlockedIP(ip net.IP) bool {
	return isIPv4Compatible(ip) || ipInAny(ip, blockedCIDRs)
}

// ParseIPStripZone parses an IP literal, first stripping any IPv6 zone
// identifier (e.g. "fe80::1%eth0" → "fe80::1"). Plain net.ParseIP returns nil
// for a zoned literal, which would let a zoned link-local address slip past an
// `ip != nil && IsBlockedIP(ip)` check at both credential-create and dial time.
// Returns nil for a non-IP host (a real hostname), so callers keep their
// "not a literal → defer to resolve-time guard" behaviour. Use this instead of
// net.ParseIP wherever an IsBlocked* check gates an SSRF-sensitive dial.
func ParseIPStripZone(host string) net.IP {
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return net.ParseIP(host)
}

// IsHardBlockedIP reports whether ip is in a range that must be refused
// even when a caller has opted in to private-network egress: link-local
// (cloud metadata 169.254.169.254 and its IPv4-mapped form), multicast,
// reserved/benchmark/documentation, unspecified, NAT64. No legitimate
// self-hosted endpoint lives here.
func IsHardBlockedIP(ip net.IP) bool {
	return isIPv4Compatible(ip) || ipInAny(ip, hardBlockedCIDRs)
}

// IsBlockedIPForEndpoint is the opt-in-aware gate. When allowPrivate is
// false it behaves exactly like IsBlockedIP (strict). When true it blocks
// only the hard tier — RFC1918/loopback/ULA/CGNAT become reachable, but
// link-local metadata and friends stay blocked.
func IsBlockedIPForEndpoint(ip net.IP, allowPrivate bool) bool {
	if allowPrivate {
		return IsHardBlockedIP(ip)
	}
	return IsBlockedIP(ip)
}

// ValidateURL parses raw and returns the parsed value when it is safe
// to fetch. "Safe" here is the cheap, no-network subset:
//
//   - scheme is http or https (allowSchemes can widen this)
//   - host is non-empty
//   - userinfo is absent (credentials in URLs are a code smell and the
//     downstream logger would leak them)
//   - host is not "localhost"
//   - if the host is an IP literal it isn't in a blocked range
//
// The DNS lookup that closes DNS-rebinding/split-horizon gaps is the
// job of SafeTransport's DialContext, not this function — keeping
// ValidateURL synchronous lets handler code reject early without
// burning a network round-trip on every API call.
//
// allowSchemes is nil → defaults to {"https"}. Pass {"http","https"}
// for cases where http URLs are legitimate (admin-configured intranet
// MCP servers).
func ValidateURL(raw string, allowSchemes ...string) (*url.URL, error) {
	return ValidateURLForEndpoint(raw, false, allowSchemes...)
}

// ValidateURLForEndpoint is ValidateURL with the two-tier private-network
// opt-in wired into its literal-IP reject (IsBlockedIPForEndpoint): the hard
// tier (link-local/IMDS/multicast/reserved) is refused ALWAYS, and the soft
// tier (loopback/RFC1918/ULA) is refused only when allowPrivate is false.
// allowPrivate=false is byte-for-byte identical to ValidateURL — every existing
// caller keeps the strict posture. Callers that legitimately reach LAN/on-prem
// endpoints (LAN webhooks, an on-prem MCP server, a routine http step under the
// allowPrivateHTTP test hatch) pass true so a redirect to a loopback/RFC1918
// literal is validated the same way its dialer will treat it, while cloud
// metadata stays blocked regardless.
func ValidateURLForEndpoint(raw string, allowPrivate bool, allowSchemes ...string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo not allowed in outbound URL", ErrInvalidURL)
	}
	if len(allowSchemes) == 0 {
		allowSchemes = []string{"https"}
	}
	schemeOK := false
	for _, s := range allowSchemes {
		if strings.EqualFold(u.Scheme, s) {
			schemeOK = true
			break
		}
	}
	if !schemeOK {
		return nil, fmt.Errorf("%w: scheme %q not in %v", ErrInvalidURL, u.Scheme, allowSchemes)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrInvalidURL)
	}
	// "localhost" is loopback, so it is refused exactly when a loopback
	// literal would be: always on the strict path, never once the caller
	// opted in to private endpoints (which opens 127.0.0.0/8 and ::1).
	if strings.EqualFold(host, "localhost") && !allowPrivate {
		return nil, fmt.Errorf("%w: localhost not allowed", ErrInvalidURL)
	}
	if ip := ParseIPStripZone(host); ip != nil && IsBlockedIPForEndpoint(ip, allowPrivate) {
		return nil, fmt.Errorf("%w: literal private/internal IP %s not allowed", ErrInvalidURL, ip)
	}
	return u, nil
}

// SafeDialContext returns a DialContext-shaped dialer with the same
// SSRF defences SafeTransport applies to HTTP traffic — resolve-then-
// connect-to-the-resolved-IP so a DNS rebind can't pick a different
// destination between the check and the dial, and refuse any address
// in a blocked CIDR.
//
// Exported (rather than kept private inside SafeTransport) so non-HTTP
// callers that still speak TCP — a raw database wire protocol, for
// instance — get the exact same guarantee instead of hand-rolling a
// second, easier-to-drift copy of this logic.
func SafeDialContext(timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("httpsafe: invalid address %q: %w", addr, err)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("httpsafe: DNS resolution failed for %s: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("httpsafe: no addresses for %s", host)
		}
		for _, ip := range ips {
			if IsBlockedIP(ip.IP) {
				return nil, fmt.Errorf("%w: %s", ErrBlocked, ip.IP)
			}
		}
		// Connect directly to the first resolved IP so that a
		// second resolver call (DNS rebind) can't pick a different
		// destination between our check and the dial.
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
}

// SafeTransport returns an http.Transport whose DialContext refuses to
// connect to any address that resolves into a blocked CIDR. Pair with
// ValidateURL for the full defence in depth — see package doc.
func SafeTransport() *http.Transport {
	return &http.Transport{
		DialContext:           SafeDialContext(10 * time.Second),
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
	}
}

// SafeDialContextForEndpoint is SafeDialContext with the two-tier endpoint gate
// (IsBlockedIPForEndpoint): the hard tier (link-local/IMDS/multicast/reserved)
// is always blocked, and the soft tier (loopback/RFC1918/ULA) is reachable only
// when allowPrivate is true. For callers that legitimately reach LAN/on-prem
// endpoints — LAN webhooks, an on-prem MCP server — while still hard-blocking
// cloud metadata. Re-resolves and dials the resolved IP so a DNS rebind can't
// swap the destination after the check, on every hop.
func SafeDialContextForEndpoint(timeout time.Duration, allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("httpsafe: invalid address %q: %w", addr, err)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("httpsafe: DNS resolution failed for %s: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("httpsafe: no addresses for %s", host)
		}
		for _, ip := range ips {
			if IsBlockedIPForEndpoint(ip.IP, allowPrivate) {
				return nil, fmt.Errorf("%w: %s", ErrBlocked, ip.IP)
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
}

// SafeTransportForEndpoint is SafeTransport with the allowPrivate opt-in wired
// into its dialer (SafeDialContextForEndpoint). allowPrivate=false is identical
// to SafeTransport's strict posture.
func SafeTransportForEndpoint(allowPrivate bool) *http.Transport {
	return &http.Transport{
		DialContext:           SafeDialContextForEndpoint(10*time.Second, allowPrivate),
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
	}
}

// RewriteRoundTripper retargets every outbound request to `Target`
// while preserving the path / method / headers / body. Intended for
// test wiring only: tests pass a validation-passing URL like
// "https://test.example/path" and install a RewriteRoundTripper that
// reroutes the bytes to an httptest.NewServer on 127.0.0.1. This
// keeps the production code path's inline ValidateURL guard
// unconditional — CodeQL go/request-forgery sees a single, complete
// sanitiser chain because the bypass lives entirely in the transport
// layer.
//
// Production code must not construct one; the type is only exported
// so test packages outside internal/api can reuse the same trick
// (skills, future packages with their own http.Client).
type RewriteRoundTripper struct {
	Target *url.URL
}

// RoundTrip implements http.RoundTripper. Clones the request so the
// caller's URL value isn't mutated, swaps the scheme + host, and
// hands off to http.DefaultTransport. The original Host header is
// preserved so handlers that key off it still see the "logical" host.
func (rt *RewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme = rt.Target.Scheme
	r.URL.Host = rt.Target.Host
	return http.DefaultTransport.RoundTrip(r)
}

// TrustedEndpointClient returns a client for dialling an OPERATOR-AUTHORED
// endpoint — the Keeper judge URL and the status probe of that same URL, today.
//
// It is deliberately more permissive than SafeClient: RFC1918, loopback and ULA
// stay reachable, because operators run a model server on localhost or a LAN box
// and a judge that cannot reach it is a fail-closed outage dressed up as a
// security verdict. The HARD tier still applies — IsHardBlockedIP keeps cloud
// metadata and link-local (169.254/16 and its IPv6 forms), multicast and the
// unspecified address unreachable. That two-tier shape is the same one crew
// endpoints already use.
//
// Redirects are not followed: a permissive host must not be able to bounce the
// dial into a blocked one, and no caller here needs a 3xx.
//
// Both call sites share this constructor on purpose. Two copies of a trust
// decision about the same stored value is how they drift, and the read path
// (a reachability probe whose answer is a boolean an admin can see) is the one
// that would be quietly weaker.
func TrustedEndpointClient(timeout time.Duration) *http.Client {
	dialTimeout := 10 * time.Second
	if timeout < dialTimeout {
		dialTimeout = timeout
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: dialTimeout,
				Control: func(_, address string, _ syscall.RawConn) error {
					host, _, err := net.SplitHostPort(address)
					if err != nil {
						return err
					}
					ip := ParseIPStripZone(host)
					if ip == nil {
						return nil
					}
					if IsHardBlockedIP(ip) {
						return fmt.Errorf("httpsafe: endpoint resolves to a blocked address (%s)", ip)
					}
					return nil
				},
			}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// SafeClient returns an http.Client with SafeTransport and the given
// total timeout (request + response). A CheckRedirect is wired in to
// re-validate every 3xx hop so a permissive host can't bounce into a
// blocked one.
func SafeClient(timeout time.Duration, allowSchemes ...string) *http.Client {
	if len(allowSchemes) == 0 {
		allowSchemes = []string{"https"}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: SafeTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("httpsafe: too many redirects")
			}
			if _, err := ValidateURL(req.URL.String(), allowSchemes...); err != nil {
				return err
			}
			return nil
		},
	}
}
