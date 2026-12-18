package api

// Reachability probe for an operator-configured local-model endpoint
// (ENDPOINT_URL credential — Ollama or any OpenAI-compatible server). Used by
// the credential "test" path (U5) and the CLI `doctor` check (U1) so a
// misconfigured or down endpoint surfaces up front instead of as an opaque
// mid-run failure.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// probeLocalModelEndpoint dials a local-model base URL and reports whether it
// answers with a model list, plus how many models it advertises.
//
// This is a SERVER-SIDE dial, so it is SSRF-aware: the dialer checks the
// resolved address at connect time with the shared httpsafe tiers, so a
// hostname that resolves to an internal address can't pivot. Link-local and
// cloud metadata (169.254.169.254 and AWS's fd00:ec2::254) are refused always.
// RFC1918, CGNAT, loopback and ULA are reachable only when the operator set
// CREWSHIP_ALLOW_PRIVATE_ENDPOINTS — the same ceiling the agent's own model
// traffic and Ollama discovery use, so the probe never reaches a LAN endpoint
// the runtime could not.
//
// The caller MUST still only reach it with an already-vetted, role-gated URL:
// the credential Test-STORED path (canRole "update" + workspace visibility,
// value from the DB). It must NOT be reached from the unauthenticated
// Test-body path with a caller-supplied URL — probeProvider's dialEndpoint
// gate enforces that. Transport errors come back as fixed messages, so the
// probe does not tell a closed port from a filtered one.
func probeLocalModelEndpoint(ctx context.Context, baseURL string) testResult {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return testResult{Error: "empty endpoint URL"}
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: 10 * time.Second,
				Control: endpointDialControl,
			}).DialContext,
			DisableKeepAlives: true,
		},
		// Never auto-follow a redirect — a 3xx to an internal host must not be
		// chased with the SSRF guard silently re-applied per hop.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// OpenAI-compatible: GET {base}/models -> {"data":[{"id":...}]}.
	if n, ok, err := probeCount(ctx, client, base+"/models", "data"); ok {
		return testResult{Valid: true, Status: http.StatusOK, Error: modelCountNote(n)}
	} else if err != "" && !strings.Contains(err, "status") {
		// Hard transport error (refused/timeout/blocked) — report it; don't
		// bother with the Ollama-native fallback, the host isn't answering.
		return testResult{Error: err}
	}

	// Ollama-native fallback: GET {root}/api/tags -> {"models":[{"name":...}]}.
	// A base may or may not carry the OpenAI-compatible "/v1" suffix; strip it
	// when present, otherwise probe the bare base — so a plain
	// "http://host:11434" (no /v1) still reaches /api/tags instead of being
	// reported unreachable because only /models was tried.
	root := strings.TrimSuffix(base, "/v1")
	if n, ok, _ := probeCount(ctx, client, root+"/api/tags", "models"); ok {
		return testResult{Valid: true, Status: http.StatusOK, Error: modelCountNote(n)}
	}

	return testResult{Error: "endpoint did not return a model list (tried /models and /api/tags) — check the URL and that the server is running"}
}

func modelCountNote(n int) string {
	if n == 0 {
		return "endpoint reachable, but it advertises no models — pull one first"
	}
	return fmt.Sprintf("endpoint reachable (%d model(s) available)", n)
}

// probeCount GETs url and counts the entries under the given JSON array key.
// Returns (count, ok, errMessage). ok is true only on a 2xx with a decodable
// array; errMessage carries a transport error ("connection refused", etc.) or a
// "status N" note so the caller can decide whether to try a fallback.
func probeCount(ctx context.Context, client *http.Client, url, arrayKey string) (int, bool, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, false, "invalid endpoint URL"
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, false, endpointProbeErrorMessage(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		io.Copy(io.Discard, resp.Body)
		return 0, false, fmt.Sprintf("status %d", resp.StatusCode)
	}
	// Cap the body so a hostile endpoint can't stream us to death.
	var payload map[string]json.RawMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return 0, false, "endpoint returned a non-JSON response"
	}
	raw, ok := payload[arrayKey]
	if !ok {
		return 0, false, "endpoint response missing the model list"
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return 0, false, "endpoint model list was not an array"
	}
	return len(arr), true, ""
}

// errEndpointBlocked marks a dial endpointDialControl refused.
var errEndpointBlocked = errors.New("endpoint address not allowed")

// endpointDialControl runs after DNS resolution with the concrete IP in
// address. It applies httpsafe's two tiers under the instance-wide
// private-endpoint ceiling, so a server-side endpoint probe can't be turned
// into a cloud-metadata SSRF or, without the operator's opt-in, a LAN scanner.
func endpointDialControl(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := httpsafe.ParseIPStripZone(host)
	if ip == nil {
		return nil // not an IP literal; the resolver already produced concrete IPs on real dials
	}
	if httpsafe.IsBlockedIPForEndpoint(ip, instanceAllowsPrivateEndpoints()) {
		return fmt.Errorf("%w: %s", errEndpointBlocked, ip)
	}
	return nil
}

// endpointProbeErrorMessage maps a transport error to a fixed message. The raw
// error separates refused from timed out from a TLS failure, which would make
// the probe a port scanner for whoever may test the credential.
func endpointProbeErrorMessage(err error) string {
	if errors.Is(err, errEndpointBlocked) {
		return "connection refused by policy: the endpoint resolves to a private or internal address (an operator can allow private endpoints with CREWSHIP_ALLOW_PRIVATE_ENDPOINTS)"
	}
	return "connection failed: could not reach the endpoint"
}
