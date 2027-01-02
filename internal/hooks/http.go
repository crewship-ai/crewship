package hooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// errHookRequestFailed is the fixed error a hook request returns when the
// transport fails for any reason other than a policy refusal.
var errHookRequestFailed = errors.New("could not reach the hook receiver")

// ErrSSRFBlocked is returned when a hook URL names an address the guard
// refuses. The guard is httpsafe's two tiers: link-local (cloud metadata
// IMDS over IPv4 and IPv6), multicast, reserved, benchmark and NAT64
// destinations are always blocked. Loopback, RFC1918, CGNAT and IPv6 ULA
// destinations are blocked unless the operator explicitly opts in via the
// env var below — internal LAN webhook receivers are common enough to be
// worth the override, but the default has to be strict so a misconfigured
// hook cannot hit cloud metadata or the crewshipd internal API on localhost.
var ErrSSRFBlocked = errors.New("ssrf guard: destination not allowed")

const allowPrivateEnvVar = "CREWSHIP_HOOKS_ALLOW_PRIVATE"

// hookProxyEnvVar names the egress proxy hook requests go through. Hooks never
// use the ambient HTTP_PROXY/HTTPS_PROXY: a proxy has to be chosen for them on
// purpose, because it changes what the address check can see.
//
// With a proxy set, the daemon dials only the proxy, and the proxy resolves and
// connects to the hook's host. The resolved-address check therefore does NOT
// apply to the target, and the proxy's own ACL is what keeps hooks off
// internal hosts. The proxy itself is trusted operator configuration, so it is
// dialled without the address check. What still applies: the scheme check,
// the literal-IP check on the hook URL and on every redirect, and the crew
// egress allowlist.
const hookProxyEnvVar = "CREWSHIP_HOOKS_PROXY_URL"

// hookProxyURL returns the configured hook proxy, nil when none is set, or an
// error for a value that is not an http(s) URL with a host. A bad value fails
// the request rather than silently going direct.
func hookProxyURL() (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv(hookProxyEnvVar))
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s must be an http or https URL with a host", hookProxyEnvVar)
	}
	return u, nil
}

// hookProxy is the transport's Proxy function: the operator's hook proxy, or
// a direct connection. It never reads HTTP(S)_PROXY.
func hookProxy(*http.Request) (*url.URL, error) {
	return hookProxyURL()
}

func allowPrivateHookDestinations() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(allowPrivateEnvVar))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// blockedAddrReason returns a non-empty reason if ip is unsafe to dial
// from a hook handler. Empty string = OK to dial. The decision is
// httpsafe.IsBlockedIPForEndpoint; this only words it for the journal.
func blockedAddrReason(ip net.IP) string {
	if ip == nil {
		return "unresolved address"
	}
	if httpsafe.IsHardBlockedIP(ip) {
		return "link-local, metadata, multicast or reserved address"
	}
	if !httpsafe.IsBlockedIPForEndpoint(ip, allowPrivateHookDestinations()) {
		return ""
	}
	if ip.IsLoopback() {
		return "loopback — set " + allowPrivateEnvVar + "=true to allow"
	}
	return "private network — set " + allowPrivateEnvVar + "=true to allow"
}

// hookDialContext is the authoritative SSRF defence: it resolves the host,
// refuses the dial when any resolved address is blocked, and connects to the
// address it checked, so a DNS rebind cannot swap the target. It runs on
// every dial, redirects included, and reads the opt-in at dial time.
func hookDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if proxy, perr := hookProxyURL(); perr == nil && proxy != nil {
		// Every request goes to the proxy (hookProxy), so this dial is to the
		// operator's proxy, not to the hook target.
		return hookProxyDialer.DialContext(ctx, network, addr)
	}
	conn, err := httpsafe.SafeDialContextForEndpoint(10*time.Second, allowPrivateHookDestinations())(ctx, network, addr)
	if err != nil && errors.Is(err, httpsafe.ErrBlocked) {
		return nil, fmt.Errorf("%w: %s: %w", ErrSSRFBlocked, addr, err)
	}
	return conn, err
}

// hookProxyDialer dials the operator-configured hook proxy.
var hookProxyDialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

// defaultHTTPClient is shared across handler calls so we benefit from
// connection reuse. Timeout is also enforced per-call via
// http.NewRequestWithContext; the client-level Timeout is a belt-and-braces
// guard against a context leak. The Transport's DialContext is
// hookDialContext, so every dial (including redirects) goes through the
// SSRF guard.
//
// The transport ignores HTTP(S)_PROXY. With the ambient proxy honoured, the
// dial guard would see the proxy's address and pass it, and the proxy would
// then connect to whatever the hook URL names. An operator who needs a proxy
// sets CREWSHIP_HOOKS_PROXY_URL (see hookProxyEnvVar).
var defaultHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		Proxy:                 hookProxy,
		DialContext:           hookDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

// validateHookURL is a fast-fail static check on the URL before we even
// dispatch the request. Only http/https are allowed — file://, gopher://
// etc. would bypass the dialer entirely (handled by special transports).
// Pure-IP literals are also checked here so a misconfigured hook
// surfaces a useful error instead of "ssrf guard: ..." after the dial.
func validateHookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("scheme %q not allowed (http/https only)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("missing host")
	}
	// If the URL is an IP literal we can fail fast without DNS.
	if ip := httpsafe.ParseIPStripZone(host); ip != nil {
		if reason := blockedAddrReason(ip); reason != "" {
			return fmt.Errorf("%w: %s -> %s", ErrSSRFBlocked, host, reason)
		}
	}
	return nil
}

// httpHandler POSTs a JSON body to handler_config.url and translates the
// response status into an Outcome. 2xx = Pass, 4xx/5xx = Block, transport
// errors = Error. If handler_config.secret is set the body is signed with
// HMAC-SHA256 and the hex digest shipped in X-Crewship-Signature so the
// receiver can verify the request originated from this workspace.
func httpHandler(ctx context.Context, db *sql.DB, h Hook, ec EventContext) (Result, error) {
	start := time.Now()

	rawURL, _ := h.HandlerConfig["url"].(string)
	if rawURL == "" {
		return Result{
			Outcome: OutcomeError,
			Message: "http handler missing handler_config.url",
			Latency: time.Since(start),
		}, fmt.Errorf("http: empty url")
	}
	if err := validateHookURL(rawURL); err != nil {
		return Result{
			Outcome: OutcomeBlock,
			Message: "url rejected: " + err.Error(),
			Latency: time.Since(start),
		}, err
	}

	// Crew egress allowlist (the same crews.network_mode/allowed_domains dial
	// the agent-container sidecar proxy enforces): a hook authored under a
	// restricted crew cannot POST to a host outside that crew's allowlist.
	// Checked here, before any bytes leave — this is the allowlist layer on
	// top of the SSRF dialer above, resolved from the one shared source.
	if u, perr := url.Parse(rawURL); perr == nil {
		if err := egresspolicy.Check(ctx, db, ec.CrewID, u.Host); err != nil {
			return Result{
				Outcome: OutcomeBlock,
				Message: "crew egress policy: " + err.Error(),
				Latency: time.Since(start),
			}, err
		}
	}

	body := map[string]any{
		"event":        string(ec.Event),
		"workspace_id": ec.WorkspaceID,
		"crew_id":      ec.CrewID,
		"agent_id":     ec.AgentID,
		"mission_id":   ec.MissionID,
		"tool_name":    ec.ToolName,
		"llm_provider": ec.LLMProvider,
		"llm_model":    ec.LLMModel,
		"cost_usd":     ec.CostUSD,
		"severity":     ec.Severity,
		"payload":      ec.Payload,
		"ts":           time.Now().UTC().Format(time.RFC3339Nano),
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return Result{
			Outcome: OutcomeError,
			Message: "marshal body: " + err.Error(),
			Latency: time.Since(start),
		}, err
	}

	// Per-call timeout overrides the shared client default when specified.
	timeout := 30 * time.Second
	if t, ok := h.HandlerConfig["timeout_secs"].(float64); ok && t > 0 {
		timeout = time.Duration(t) * time.Second
	}
	if t, ok := h.HandlerConfig["timeout_secs"].(int); ok && t > 0 {
		timeout = time.Duration(t) * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(cctx, http.MethodPost, rawURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return Result{
			Outcome: OutcomeError,
			Message: "build request: " + err.Error(),
			Latency: time.Since(start),
		}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "crewship-hooks/1")

	if secret, ok := h.HandlerConfig["secret"].(string); ok && secret != "" {
		sig := signBody([]byte(secret), bodyBytes)
		req.Header.Set("X-Crewship-Signature", "sha256="+sig)
	}

	// #1367: the crew allowlist must be re-checked on EVERY hop, not just the
	// pre-flight host above — otherwise an allowlisted host can 302-redirect the
	// signed hook body to a non-allowlisted one, silently bypassing the crew
	// boundary. Wrap the SSRF-guarded transport in the shared gated client whose
	// CheckRedirect re-runs the same egresspolicy.Check per hop, so the guarantee
	// is by construction rather than something this handler has to remember.
	client := egresspolicy.Client(egresspolicy.DBChecker(db, ec.CrewID), egresspolicy.Options{
		Timeout:      timeout,
		Schemes:      []string{"http", "https"},
		AllowPrivate: allowPrivateHookDestinations(),
		Transport:    defaultHTTPClient.Transport,
	})
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		// The transport's own error names the resolved address and tells a
		// refused port from a timeout. The message and the returned error both
		// land in the journal, which members read who cannot see the target,
		// so each case gets fixed text that keeps only the sentinel.
		//
		// SSRF rejections wear an OutcomeBlock so the journal makes the
		// reason visible (Error implies transport hiccup, not a policy
		// decision).
		if errors.Is(err, ErrSSRFBlocked) {
			return Result{
				Outcome: OutcomeBlock,
				Message: "ssrf guard: destination not allowed",
				Latency: latency,
			}, ErrSSRFBlocked
		}
		// #1367: a redirect refused by the crew allowlist (or SSRF re-check) on a
		// hop is a policy decision, not a transport error — surface it as a Block.
		if errors.Is(err, egresspolicy.ErrEgressBlocked) {
			return Result{
				Outcome: OutcomeBlock,
				Message: "crew egress policy (redirect): destination not allowed",
				Latency: latency,
			}, fmt.Errorf("%w: redirect refused", egresspolicy.ErrEgressBlocked)
		}
		if errors.Is(err, httpsafe.ErrBlocked) || errors.Is(err, httpsafe.ErrInvalidURL) {
			return Result{
				Outcome: OutcomeBlock,
				Message: "crew egress policy (redirect): destination not allowed",
				Latency: latency,
			}, fmt.Errorf("%w: redirect refused", ErrSSRFBlocked)
		}
		return Result{
			Outcome: OutcomeError,
			Message: "request failed: " + errHookRequestFailed.Error(),
			Latency: latency,
		}, errHookRequestFailed
	}
	defer resp.Body.Close()

	// Only the status is kept. The response body is drained, not recorded:
	// the journal is readable by members who cannot read the hook's target,
	// so recording it would hand them whatever that endpoint answers.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	payload := map[string]any{
		"status": resp.StatusCode,
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return Result{
			Outcome: OutcomePass,
			Message: fmt.Sprintf("http %d", resp.StatusCode),
			Latency: latency,
			Payload: payload,
		}, nil
	default:
		return Result{
			Outcome: OutcomeBlock,
			Message: fmt.Sprintf("http %d", resp.StatusCode),
			Latency: latency,
			Payload: payload,
		}, nil
	}
}

// signBody returns the lowercase hex HMAC-SHA256 of body keyed on secret.
// Receivers validate by recomputing the same value and comparing with
// hmac.Equal so the comparison is constant-time. The format mirrors
// GitHub / Stripe webhook conventions for least surprise.
func signBody(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
