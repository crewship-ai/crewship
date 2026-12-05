package api

// Single source of truth for the credential `type` enum used by both
// Create and Update. Backend previously accepted any string in that
// column — a long-standing gap that let the wizard ship five values
// while the schema documented three. This file closes it: every type
// in validCredentialTypes is wizard-accessible and has explicit
// validation rules in validateCredentialPayload.
//
// The four "vault" types (USERPASS, SSH_KEY, CERTIFICATE, GENERIC_SECRET)
// were added in PR feat/credentials-vault-types alongside DB migration
// v93. Together with the original AI_CLI_TOKEN/API_KEY/CLI_TOKEN/SECRET/
// OAUTH2 set they form the full surface a Crewship workspace can
// inject into an agent container.
//
// Adding a new type: add it here, add its validation case in
// validateCredentialPayload, then extend the type handling in
// components/features/credentials/credential-form.tsx so users can
// actually pick it.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/geminiauth"
	"github.com/crewship-ai/crewship/internal/httpsafe"
	"github.com/crewship-ai/crewship/internal/llmroute"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// CredentialType is a string alias used to document intent at call
// sites — the DB column stays plain TEXT for migration simplicity.
type CredentialType = string

const (
	CredTypeAICLIToken    CredentialType = "AI_CLI_TOKEN"
	CredTypeAPIKey        CredentialType = "API_KEY"
	CredTypeCLIToken      CredentialType = "CLI_TOKEN"
	CredTypeSecret        CredentialType = "SECRET"
	CredTypeOAuth2        CredentialType = "OAUTH2"
	CredTypeUserPass      CredentialType = "USERPASS"
	CredTypeSSHKey        CredentialType = "SSH_KEY"
	CredTypeCertificate   CredentialType = "CERTIFICATE"
	CredTypeGenericSecret CredentialType = "GENERIC_SECRET"
	// CredTypeEndpointURL is a non-secret provider endpoint URL — the
	// OpenAI-compatible base URL of a local model host (Ollama, LM Studio,
	// llama.cpp) or a remote inference server (#955). It's stored and
	// resolved through the same vault/CLI/scope machinery as an API key so
	// the endpoint is configured uniformly (workspace default + per-agent
	// override) instead of via a server-global env var. Unlike every other
	// type its value is a destination, not a secret, so it is echoed back on
	// GET/list (see credentials read path) rather than redacted.
	CredTypeEndpointURL CredentialType = "ENDPOINT_URL"
	// CredTypeProviderLogin is a seat that pays for a model
	// (docs/prd/provider-logins.md §5.1, §10.2): a Claude Code setup-token,
	// the auth.json of a ChatGPT login, or a metered API key, with an owner,
	// a plan, an expiry and — where the provider has one — a refresh flow
	// the server runs. encrypted_value holds the access token / setup-token
	// / key; the rest are credential_fields parts (providerlogin.Part*),
	// the refresh token among them, sealed. The request carries `mode`
	// (subscription | api_key) and `value` = whatever the operator pasted;
	// the server splits it (providerlogin.Split).
	CredTypeProviderLogin CredentialType = providerlogin.Type
)

// validCredentialTypes is the closed set the Create path accepts. The
// map shape (vs slice) lets validateCredentialType run as O(1) on the
// hot path without allocating.
var validCredentialTypes = map[CredentialType]struct{}{
	CredTypeAICLIToken:    {},
	CredTypeAPIKey:        {},
	CredTypeCLIToken:      {},
	CredTypeSecret:        {},
	CredTypeOAuth2:        {},
	CredTypeUserPass:      {},
	CredTypeSSHKey:        {},
	CredTypeCertificate:   {},
	CredTypeGenericSecret: {},
	CredTypeEndpointURL:   {},
	CredTypeProviderLogin: {},
}

// validateCredentialType checks only the closed type enum — extracted
// so callers that don't have a payload to shape-check (manifest-pending
// slot creation) can still gate on the type without running the full
// per-type field validation.
func validateCredentialType(t string) string {
	if _, ok := validCredentialTypes[t]; !ok {
		return "type must be one of: AI_CLI_TOKEN, API_KEY, CLI_TOKEN, SECRET, OAUTH2, USERPASS, SSH_KEY, CERTIFICATE, GENERIC_SECRET, ENDPOINT_URL, PROVIDER_LOGIN"
	}
	return ""
}

// pendingSentinel values are written to credentials.encrypted_value
// (via encryption.Encrypt) when a credential row is created in the
// PENDING state — either because the OAuth dance hasn't completed
// or because a manifest declared the slot without supplying a value.
// The status='ACTIVE' filter on every resolver query is the primary
// guard; isPendingSentinel is a defence-in-depth check so a future
// code path that decrypts a row outside the filtered queries still
// drops the placeholder instead of injecting it as a real env var.
//
// The sentinels are intentionally unguessable byte sequences rather
// than human-readable strings: a real credential whose plaintext
// happens to be "pending_oauth" would otherwise be silently dropped
// at the resolver, which would surface as "credential not
// configured" with no obvious cause. The double-underscore-wrapped
// upper-snake-case form is conventional for "this is a system
// sentinel, not user data" and the embedded UUID-shaped suffix
// makes accidental collisions infeasible.
const (
	pendingSentinelOAuth    = "__CREWSHIP_PENDING_OAUTH_4f2c8a91-3b6d-4e5a-9f8c-1d2e3f4a5b6c__"
	pendingSentinelManifest = "__CREWSHIP_PENDING_MANIFEST_7e8d9a0b-1c2d-3e4f-5a6b-7c8d9e0f1a2b__"
	// pendingSentinelRequested fills a REQUESTED row — an agent asked a human
	// for a credential it does not have (#2376). The row carries the name,
	// type and tier the agent declared and no value until a human supplies
	// one; like the two above it is never ACTIVE, so no delivery query sees
	// it, and like them it is unguessable so a real value can never be
	// mistaken for it.
	pendingSentinelRequested = "__CREWSHIP_PENDING_REQUESTED_2b7e4c1d-9f3a-4e8b-a5c6-0d1e2f3a4b5c__"
)

// isPendingSentinel reports whether a decrypted credential value is
// one of the well-known placeholders we use for PENDING rows. Code
// that resolves credentials for env-var injection or token forwarding
// should bail when this returns true.
func isPendingSentinel(decrypted string) bool {
	return decrypted == pendingSentinelOAuth || decrypted == pendingSentinelManifest ||
		decrypted == pendingSentinelRequested
}

// maxCredentialValueLen caps a single credential value (and refresh
// token) at 64 KiB. Before this cap the only bound was the global 1 MB
// request-body limit — a single pathological "credential" could bloat
// the vault, the encrypted column, and every downstream injection path
// (env vars, /secrets files, OPENCODE_CONFIG_CONTENT). 64 KiB is
// comfortably above every real credential shape we store — RSA-4096
// private keys (~3 KiB), full certificate chains (~10-20 KiB), fat
// OAuth JWTs — while still bounding the row. ENDPOINT_URL keeps its
// stricter 2048-byte cap (maxEndpointValueLen) on top.
const maxCredentialValueLen = 64 * 1024

// credentialValueTooLongMsg is the shared 400 message for the cap so
// create/update/rotate report the limit identically.
const credentialValueTooLongMsg = "value is too long (max 65536 bytes)"

// validateCredentialPayload enforces per-type field requirements. It
// runs after the generic "value required unless OAUTH2" gate in the
// Create handler so this function can assume Value is populated for
// every type that needs it (it still checks Username for USERPASS
// because that's a USERPASS-specific requirement, not a generic one).
//
// Returns an empty string when the payload is valid, otherwise an
// end-user-readable error message suitable for a 400 response body.
func validateCredentialPayload(req *createCredentialRequest) string {
	if req.Provider == bedrock.Provider && req.Type != CredTypeProviderLogin {
		return "Bedrock model accounts must use PROVIDER_LOGIN with explicit Bedrock authentication"
	}

	if msg := validateCredentialType(req.Type); msg != "" {
		return msg
	}

	// Generic size cap first — applies to every type. The per-type
	// checks below may impose stricter limits (ENDPOINT_URL: 2048).
	if len(req.Value) > maxCredentialValueLen {
		return credentialValueTooLongMsg
	}
	if req.RefreshToken != nil && len(*req.RefreshToken) > maxCredentialValueLen {
		return "refresh_token is too long (max 65536 bytes)"
	}

	switch req.Type {
	case CredTypeUserPass:
		// Username is the cleartext identifier half of the credential
		// (e.g. "user@gmail.com"). The injected env var pair is
		// <NAME>_USERNAME + <NAME>_PASSWORD, both of which the agent
		// looks up by the credential's binding name — so missing
		// username here would silently inject an empty username at
		// runtime, breaking auth without a recoverable error.
		if req.Username == nil || strings.TrimSpace(*req.Username) == "" {
			return "username is required for USERPASS credentials"
		}

	case CredTypeSSHKey, CredTypeCertificate:
		if msg := credentialValueShapeError(req.Type, req.Value); msg != "" {
			return msg
		}

	case CredTypeGenericSecret:
		// Intentionally no shape check — the whole point of GENERIC_SECRET
		// is opaque values (webhook secrets, signing keys, custom tokens).
		// The generic "value required" gate in the Create handler is
		// enough.

	case CredTypeAICLIToken:
		// A Claude Code setup-token is opaque. An OpenAI login (#2428) is
		// not: it is Codex's whole auth.json, and a value Codex would refuse
		// — a bare token, a file missing id_token — must be refused HERE,
		// where the operator can read why, not at run time as a 401 that
		// blames the key. codexauth is the same parser the orchestrator
		// renders with, so what stores is exactly what delivers.
		if codexauth.IsLogin(req.Type, req.Provider) {
			if msg := codexauth.ShapeError(req.Value); msg != "" {
				return msg
			}
		}
		// A Google login is Gemini CLI's whole oauth_creds.json, on the
		// same terms: geminiauth is the parser the orchestrator renders
		// with, so a value that stores is a value that delivers.
		if geminiauth.IsLogin(req.Type, req.Provider) {
			if msg := geminiauth.ShapeError(req.Value); msg != "" {
				return msg
			}
		}

	case CredTypeAPIKey:
		// An API_KEY is an opaque secret for every provider that dials a
		// fixed vendor host — nothing to shape-check. The exception is a
		// provider whose route takes its upstream FROM the credential
		// (OPENAI_COMPAT): there the value is not a bare key but the
		// endpointValue object carrying the base URL the sidecar will dial,
		// so it earns the same gate an ENDPOINT_URL gets. Without this a
		// pasted bare key would store fine and fail at run time as a 502
		// from a provider with no upstream to reach.
		if providerNeedsEndpointValue(req.Provider) {
			// The strict write rule first, so its message (no plaintext
			// exemption) wins over the read-time gate's.
			if msg := endpointAuthTLSError(req.Value); msg != "" {
				return msg
			}
			if _, _, _, err := providerEndpointFromValue(req.Provider, req.Value); err != nil {
				return err.Error()
			}
		}

	case CredTypeProviderLogin:
		// The same split the Create path stores, run for its verdict only:
		// what stores is exactly what delivers, so a value the orchestrator
		// could not render (a bare key in subscription mode, an auth.json
		// without id_token, a provider with no login shape) is refused
		// here with the operator-facing reason.
		if _, err := providerlogin.Split(req.Provider, req.Mode, req.Value); err != nil {
			return err.Error()
		}

	case CredTypeEndpointURL:
		// The value is an OpenAI-compatible base URL (#955), not a secret.
		// Gate it to a well-formed absolute http/https URL so a typo lands
		// as a 400 at submit time rather than a container-start failure when
		// OpenCode tries to dial it. We deliberately do NOT enforce a path
		// like /v1 — different runtimes (Ollama vs vLLM vs LM Studio) expose
		// the OpenAI shim at different roots, and OpenCode's provider config
		// takes the base verbatim.
		if msg := validateEndpointURLForWrite(req.Value); msg != "" {
			return msg
		}
	}
	return ""
}

// endpointValue is the structured on-disk shape of an ENDPOINT_URL
// credential (#961 Feature A). A credential may store EITHER a bare URL
// string (the #957 shape, still supported) OR this JSON object carrying an
// optional auth token / custom headers for an authenticated Ollama-behind-
// proxy or LiteLLM endpoint. Endpoint + key + headers = one credential
// object, matching how OpenRouter/LiteLLM/Dify/OpenCode model a BYO endpoint.
type endpointValue struct {
	BaseURL string            `json:"baseURL"`
	APIKey  string            `json:"apiKey,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// maxEndpointValueLen caps the stored ENDPOINT_URL value (baseURL + optional
// token + headers JSON). Generous for any real endpoint; bounds storage and
// the OPENCODE_CONFIG_CONTENT env var it is inlined into (#974 S7).
const maxEndpointValueLen = 2048

// parseEndpointValue decodes a stored ENDPOINT_URL credential value into its
// base URL and optional auth material. A value that begins with "{" is parsed
// as the JSON object above (and must carry a non-empty baseURL); anything else
// is treated as a bare base URL (the #957 back-compat shape) with no auth.
// Callers that only need the display URL can ignore apiKey/headers — the read
// path uses this to echo baseURL while never surfacing the secret.
func parseEndpointValue(value string) (baseURL, apiKey string, headers map[string]string, err error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", "", nil, fmt.Errorf("endpoint value is empty")
	}
	if strings.HasPrefix(v, "{") {
		var ev endpointValue
		if e := json.Unmarshal([]byte(v), &ev); e != nil {
			return "", "", nil, fmt.Errorf("endpoint value is not valid JSON: %w", e)
		}
		if strings.TrimSpace(ev.BaseURL) == "" {
			return "", "", nil, fmt.Errorf("endpoint JSON must include a non-empty baseURL")
		}
		return strings.TrimSpace(ev.BaseURL), ev.APIKey, ev.Headers, nil
	}
	return v, "", nil, nil
}

// buildEndpointValue serialises a base URL plus optional auth token/headers
// into the stored credential value. With no auth it returns the bare URL (so
// simple endpoints keep the #957 plaintext-URL shape and stay human-readable
// in a raw DB row); with auth it returns the compact JSON object.
func buildEndpointValue(baseURL, apiKey string, headers map[string]string) (string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if apiKey == "" && len(headers) == 0 {
		return baseURL, nil
	}
	raw, err := json.Marshal(endpointValue{BaseURL: baseURL, APIKey: apiKey, Headers: headers})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// providerNeedsEndpointValue reports whether a credential for this provider must
// carry an endpoint rather than a bare token — i.e. whether the provider has an
// llmroute spec whose upstream comes from the credential. It is the one place
// the API layer asks that question, so "which providers are BYO-endpoint" stays
// a property of the route table and never becomes a second list here.
func providerNeedsEndpointValue(provider string) bool {
	return llmroute.ProviderCarriesUpstream(provider)
}

// providerEndpointFromValue splits a stored credential value into the three
// pieces the sidecar boot payload carries separately: the bearer token, the
// upstream base URL, and any custom headers.
//
// Almost every provider dials a fixed vendor host, so its value IS the token and
// there is nothing to split — those return (value, "", nil, nil) and the payload
// is byte-identical to what it carried before phase 2. A provider whose route
// takes its upstream from the credential (OPENAI_COMPAT) has no fixed host, so
// its value must supply one: it is the endpointValue JSON (#961), and the split
// is what keeps the JSON blob from travelling as the token — pasting the whole
// object into an Authorization header would leak the base URL and the custom
// headers to the upstream on every call.
//
// The re-validation here is defence in depth, NOT the control. The authoritative
// SSRF decision is made at dial time inside the sidecar, which is the only place
// that sees both the post-DNS address and the crew's egress opt-in. What this
// buys is a value stored malformed (by a path that predates validateEndpointURL,
// or a hand-edited row) being refused with a named error instead of delivered
// blank, which would otherwise surface as an unexplained 502 with no audit trail.
func providerEndpointFromValue(provider, value string) (token, baseURL string, headers map[string]string, err error) {
	if provider == bedrock.Provider {
		a, e := bedrock.Parse(value)
		if e != nil {
			return "", "", nil, e
		}
		return value, a.Endpoint(), nil, nil
	}

	if !providerNeedsEndpointValue(provider) {
		return value, "", nil, nil
	}
	if msg := validateEndpointURL(value); msg != "" {
		return "", "", nil, errors.New(msg)
	}
	baseURL, token, headers, err = parseEndpointValue(value)
	if err != nil {
		return "", "", nil, err
	}
	return token, baseURL, headers, nil
}

// validateEndpointURL enforces that an ENDPOINT_URL credential value carries an
// absolute http(s) base URL with a host. It accepts either a bare URL or the
// JSON object shape (#961), validating the baseURL inside. Returns an
// end-user-readable 400 message or "" when valid. Kept separate so the run-time
// resolver can reuse the exact same gate before handing a stored URL to
// OpenCode's config.
func validateEndpointURL(value string) string {
	// #974 S7: cap the stored value. It is later inlined verbatim into
	// OPENCODE_CONFIG_CONTENT; an unbounded value is both a storage and an
	// env-bloat vector. 2 KiB is generous for baseURL+token+headers.
	if len(value) > maxEndpointValueLen {
		return "endpoint value is too long (max 2048 bytes)"
	}
	baseURL, apiKey, headers, err := parseEndpointValue(value)
	if err != nil {
		if strings.TrimSpace(value) == "" {
			return "endpoint URL is required for ENDPOINT_URL credentials"
		}
		return "endpoint value must be a URL or a {\"baseURL\":…} object (e.g. http://host:11434/v1)"
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return "endpoint URL must be a valid URL (e.g. http://host:11434/v1)"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "endpoint URL must use http or https (e.g. http://host:11434/v1)"
	}
	if u.Host == "" {
		return "endpoint URL must include a host (e.g. http://host:11434/v1)"
	}
	// #974 S7: reject userinfo (http://user:pass@host). It smuggles a
	// credential into the URL where it evades the auth-token handling, and
	// user@host display confusion is a phishing/SSRF-adjacent footgun.
	if u.User != nil {
		return "endpoint URL must not embed credentials (user:pass@host); pass a token via --auth-token instead"
	}
	// #974 S3: a bearer token / custom headers attached to a plaintext http
	// endpoint would be sent in cleartext. Require https UNLESS the host is a
	// loopback or RFC1918 literal — the on-prem/LAN Ollama case where the
	// operator controls the wire and TLS is often absent.
	//
	// This lenient rule is now only the READ-time gate (resolve and delivery
	// of values stored before the stricter write rule). Writes go through
	// validateEndpointURLForWrite, which allows no plaintext exemption, and
	// the sidecar refuses to inject such a credential into an http upstream
	// at run time with a named 502 — so a stored LAN value fails loudly
	// instead of being skipped silently here.
	if apiKey != "" || len(headers) > 0 {
		allowPlaintext := false
		if ip := net.ParseIP(u.Hostname()); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
			allowPlaintext = true
		}
		if u.Scheme != "https" && !allowPlaintext {
			return "an endpoint with an auth token or custom headers must use https, or the token would be sent in cleartext (http is allowed only for a loopback/private-network host)"
		}
	}
	// SSRF create-time gate (#961): reject a literal IP that no legitimate
	// endpoint could ever be — cloud metadata (169.254.169.254), link-local,
	// multicast, reserved. These are hard-blocked even for crews that opt in
	// to private-network egress, so refusing them at create time is a pure
	// win (clear error now vs a silent run-time refusal later). A literal
	// RFC1918/loopback IP is allowed HERE — the credential is workspace-scoped
	// but the private-egress opt-in is per-crew, so the authoritative decision
	// is made at run time; rejecting private literals at create would break
	// the legitimate on-prem/LAN case (e.g. http://192.168.1.222:11434/v1).
	// ParseIPStripZone (not net.ParseIP) so a zoned link-local literal like
	// fe80::1%eth0 — which net.ParseIP returns nil for — can't slip past this
	// hard-block gate (#988 review).
	if ip := httpsafe.ParseIPStripZone(u.Hostname()); ip != nil && httpsafe.IsHardBlockedIP(ip) {
		return "endpoint URL points at a link-local/metadata/reserved address (" + ip.String() + "), which is never a valid model endpoint"
	}
	return ""
}

// validateEndpointURLForWrite is the gate for a value being CREATED, UPDATED
// or ROTATED: validateEndpointURL plus endpointAuthTLSError.
func validateEndpointURLForWrite(value string) string {
	// The strict TLS rule first: the read-time gate's message for a public
	// http host still mentions the loopback/LAN exemption, which writes no
	// longer have.
	if msg := endpointAuthTLSError(value); msg != "" {
		return msg
	}
	return validateEndpointURL(value)
}

// endpointAuthTLSError refuses an endpoint value that carries an API key or
// custom headers with a non-https base URL. There is no loopback or private-
// network exemption: the sidecar injects the key and dials the upstream, and
// from the sidecar 127.0.0.1 is the agent's own network namespace while an
// RFC1918 hop is shared with other containers. A bare endpoint (no secret)
// may still use http. Returns "" for a value with nothing to protect or one
// that does not parse (the shape gate reports that).
func endpointAuthTLSError(value string) string {
	baseURL, apiKey, headers, err := parseEndpointValue(value)
	if err != nil || (apiKey == "" && len(headers) == 0) {
		return ""
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "an endpoint with an auth token or custom headers must use https; the token is never sent over plaintext http (remove the token for an unauthenticated local endpoint)"
	}
	return ""
}

// credentialValueShapeError enforces the per-type value-shape gate for
// the two PEM-shaped credential types, returning the end-user-readable
// 400 message ("" when the value passes or the type carries no shape
// rule). Shared by the Create path (validateCredentialPayload) and the
// Update path's merged-payload validation so the messages stay
// byte-identical.
//
// Parsing is shared with native material normalization. Validation errors never
// contain a credential value. The stored text is preserved; canonical text is
// rendered only when delivered to the native file.
func credentialValueShapeError(credType CredentialType, value string) string {
	if err := credpolicy.ValidateFileValue(credType, value); err != nil {
		return err.Error()
	}
	return ""
}

// looksLikePEM is a deliberately cheap structural check, not a parser.
// Native writes use ValidateFileValue instead; this structural helper is
// retained for the legacy marker regression coverage.
//
// `marker` is the PEM type label, e.g. "PRIVATE KEY" or "CERTIFICATE".
// For private keys we accept both "PRIVATE KEY" and "RSA PRIVATE KEY"
// / "OPENSSH PRIVATE KEY" / "EC PRIVATE KEY" by matching the suffix.
//
// BOTH the BEGIN and END labels must match the marker — a payload
// shaped like `-----BEGIN PUBLIC KEY-----\n…\n-----END CERTIFICATE-----`
// would otherwise sail through the SSH_KEY check because the BEGIN
// label looked unrelated to "PRIVATE KEY" but `strings.Contains(v,
// "-----END ")` was trivially true. Real PEMs always have matching
// labels; mismatched pairs are either copy-paste accidents or
// hostile shapes.
//
// TrimSpace before stripping the dashes catches CRLF line endings —
// a key exported from a Windows openssl build, or pasted from
// Notepad, lands here as `-----BEGIN ... PRIVATE KEY-----\r\n…` and
// the naked IndexByte('\n') leaves a stray `\r` glued to the closing
// `-----`. Without the early trim, TrimSuffix("-----") silently
// no-ops on the `…KEY-----\r` form and we'd reject a valid key.
func looksLikePEM(value, marker string) bool {
	// Empty marker is a programmer error — HasSuffix(any, "") is
	// trivially true, so without this guard a future caller that
	// forgot to pass a label would silently accept any PEM-shaped
	// blob. Fail closed so the foot-gun never reaches production.
	if marker == "" {
		return false
	}
	v := strings.TrimSpace(value)
	if !strings.HasPrefix(v, "-----BEGIN ") {
		return false
	}
	if !strings.Contains(v, "-----END ") {
		return false
	}

	beginLabel := pemLabel(v, "-----BEGIN ")
	if !labelMatchesMarker(beginLabel, marker) {
		return false
	}
	// END label sits on the last non-empty line. Extract it via the
	// last LF — if there's no LF in the value, the whole thing is one
	// line (which can't have both a BEGIN and END block anyway, but
	// we already gated on Contains above so the single-line case
	// would mean the payload is malformed).
	endLine := v
	if nl := strings.LastIndexByte(v, '\n'); nl >= 0 {
		endLine = v[nl+1:]
	}
	endLine = strings.TrimSpace(endLine)
	if !strings.HasPrefix(endLine, "-----END ") {
		return false
	}
	endLabel := pemLabel(endLine, "-----END ")
	return labelMatchesMarker(endLabel, marker)
}

// labelMatchesMarker returns true when the PEM label is exactly the
// marker (e.g. "PRIVATE KEY" matches "PRIVATE KEY") or a
// space-separated variant (e.g. "OPENSSH PRIVATE KEY" matches
// "PRIVATE KEY"). The space gate keeps `XPRIVATE KEY` from sneaking
// past — a naked HasSuffix lets any string ending in the marker pass,
// which is the entire foot-gun this function exists to close.
func labelMatchesMarker(label, marker string) bool {
	if label == marker {
		return true
	}
	return strings.HasSuffix(label, " "+marker)
}

// pemLabel pulls the label out of a PEM armour line — given
// "-----BEGIN OPENSSH PRIVATE KEY-----" and "-----BEGIN ", returns
// "OPENSSH PRIVATE KEY". Works for END lines too by passing
// "-----END ". Callers pass an already-trimmed first/last line.
func pemLabel(line, prefix string) string {
	firstLine := line
	if nl := strings.IndexByte(firstLine, '\n'); nl >= 0 {
		firstLine = firstLine[:nl]
	}
	firstLine = strings.TrimSpace(firstLine)
	stripped := strings.TrimSuffix(strings.TrimPrefix(firstLine, prefix), "-----")
	return strings.TrimSpace(stripped)
}
