package api

// The Test endpoint — exercises a stored credential against its
// provider (or stubs the call for offline providers) so the user
// can confirm the key works without leaving the UI. Long enough
// on its own to deserve a file. Extracted from credentials.go.
//
// Two flavours share the provider-specific probe logic:
//   - Test       — POST /api/v1/credentials/test, value supplied in body
//   - TestStored — POST /api/v1/credentials/{id}/test, value loaded from DB
//
// TestStored additionally records an AuditEventTest event so the
// detail-sheet "Test now" button feeds the timeline.

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// testResult is the JSON shape both Test and TestStored return.
type testResult struct {
	Valid  bool   `json:"valid"`
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
	// Supported reports whether a real upstream probe ran. It exists because
	// Valid alone cannot distinguish "we checked and it works" from "we have no
	// way to check" — the default branch below answers the latter with
	// Valid:true, which renders as a green tick. Valid keeps its long-standing
	// meaning for existing callers; Supported is the honest signal, and is what
	// the UI and CLI key off.
	Supported bool `json:"supported"`
}

// probeSupportedProviders is the single source of truth for which providers
// probeProvider can actually validate against an upstream API. It sits next to
// the probes so registering one and advertising it are the same edit.
//
// Before this existed the frontend kept its own answer — BrandEntry.cli in
// lib/credential-providers/registry.ts — which marked the five brands Crewship
// drives inside agent containers. That set is not the set with probes: GITHUB,
// GITLAB and VERCEL have real probes and are not cli:true, so the "Test value"
// button was hidden for three providers the server could validate. Same drift
// class as #1083 (provider→env-var), same remedy: decide in Go, tell the client.
//
// Keep in lockstep with the switch in probeProvider;
// TestProbeSupported_ProbelessRegistrationFails fails if they part ways — it
// drives every id below through probeProviderInner and rejects any that lands
// in the default branch.
//
// OPENAI_COMPAT is here (#2043) on the same terms ENDPOINT_URL already had, and
// the terms are what make it safe. Its endpoint is operator-supplied, so it is
// dialled only from the role-gated stored path (dialEndpoint), through
// probeLocalModelEndpoint's dialer: endpointDialControl runs after DNS with the
// concrete IP and refuses link-local/metadata, and redirects are never followed,
// so a 3xx cannot walk the probe onto a host the guard already refused.
//
// The probe asks for a model list and offers NO credential — not the stored
// apiKey, not the custom headers. Reachability is what an operator cannot
// otherwise find out; authentication is not worth making the Test button into a
// way to post the stored secret to a baseURL that whoever holds "update" on the
// credential can repoint at will.
var probeSupportedProviders = map[string]struct{}{
	"AWS_BEDROCK":   {},
	"ANTHROPIC":     {},
	"OPENAI":        {},
	"OPENAI_COMPAT": {},
	"GOOGLE":        {},
	"OPENROUTER":    {},
	"CURSOR":        {},
	"FACTORY":       {},
	"GITHUB":        {},
	"GITLAB":        {},
	"VERCEL":        {},
}

// probeNoValidationMsg is the default branch's answer: honest text wrapped in
// Valid:true (kept for backward compatibility — `supported` is the field a
// caller should read). Named because it is the exact signal
// TestProbeSupported_ProbelessRegistrationFails keys off: a provider listed in
// probeSupportedProviders that still produces this string has been advertised
// as probeable without a probe, which renders a green tick over a non-check.
const probeNoValidationMsg = "No validation available for this provider"

// probeSupported reports whether (provider, credType) has a real upstream check.
// Support is a function of both: an ENDPOINT_URL is probeable whatever the
// provider, because the stored value IS the target being dialled.
func probeSupported(provider, credType string) bool {
	if credType == string(CredTypeEndpointURL) {
		return true
	}
	if !credpolicy.TokenProbeAllowed(credType, provider) {
		return false
	}
	_, ok := probeSupportedProviders[provider]
	return ok
}

// probeProvider runs the provider-specific HTTP check and returns a
// structured result. Transport errors fold into result.Error so the
// HTTP layer can always emit 200.
// dialEndpoint gates the ONE probe that dials a caller-supplied host: an
// ENDPOINT_URL's reachability check. It must be false on the unauthenticated-
// body path (POST /credentials/test is RequireAuth-only, no workspace/role
// floor) so an arbitrary user can't turn the server into a blind-SSRF /
// internal-port-scan oracle against RFC1918/loopback. It is true only on the
// role-gated stored-credential path (TestStored: canRole "update" + workspace
// visibility), where the URL was already vetted at create/update time. Every
// other provider dials a FIXED vendor host (api.anthropic.com, …), never a
// user-chosen one, so they are unaffected by this flag.
func probeProvider(ctx context.Context, provider, ctype, value string, dialEndpoint bool) testResult {
	if !credpolicy.Known(ctype) {
		return testResult{Error: "Unknown credential type"}
	}
	if ctype == string(CredTypeEndpointURL) {
		// Reachability has its own role/SSRF boundary and never sends auth
		// material. Do not dispatch an endpoint through a vendor token probe.
		res := probeProviderInner(ctx, "NONE", ctype, value, dialEndpoint)
		res.Supported = dialEndpoint
		return res
	}
	if !credpolicy.TokenProbeAllowed(ctype, provider) {
		// Preserve the existing unprobeable-provider wire convention: valid
		// means no check failed, supported=false says no upstream check ran.
		// The CLI and UI use supported to avoid claiming a working login.
		return testResult{Valid: true, Supported: false,
			Error: "This credential is not an API key; an API-key probe cannot validate it"}
	}
	// Stamp Supported once, from the same table the client is told about, rather
	// than at each of the ~30 returns below — a per-return flag is a field
	// somebody eventually forgets on a new branch.
	res := probeProviderInner(ctx, provider, ctype, value, dialEndpoint)
	res.Supported = probeSupported(provider, ctype)
	if provider == "OPENAI_COMPAT" && !dialEndpoint {
		res.Supported = false // The raw path checks syntax without dialing.
	}
	return res
}

// A provider login's stored mode, not its type alone, determines whether the
// value is an API key. Subscription access tokens must never be sent to the
// API-key probe; metered API-key logins retain their existing check.
func probeProviderLogin(ctx context.Context, provider, mode, value string, dialEndpoint bool) testResult {
	if mode == providerlogin.ModeAPIKey {
		return probeProvider(ctx, provider, string(CredTypeAPIKey), value, dialEndpoint)
	}
	if provider == "ANTHROPIC" && mode == providerlogin.ModeSubscription {
		// A Claude setup-token has a dedicated OAuth probe. Preserve that
		// check; only ChatGPT/Google subscription tokens lack one here.
		return probeProvider(ctx, provider, string(CredTypeAICLIToken), value, dialEndpoint)
	}
	return probeProvider(ctx, provider, string(CredTypeProviderLogin), value, dialEndpoint)
}

func probeProviderInner(ctx context.Context, provider, ctype, value string, dialEndpoint bool) testResult {
	switch provider {
	case "AWS_BEDROCK":
		return probeBedrock(ctx, value)
	case "ANTHROPIC":
		// OAuth CLI tokens ARE checkable, and used to be reported as valid
		// without anyone asking. The comment that stood here claimed they
		// "cannot be validated via standard API" — disproven by
		// probeAnthropicCredential, which authenticates exactly this token
		// shape against /v1/messages with the oauth beta header, and which
		// onboarding has relied on all along.
		//
		// The cost of that claim was not academic: this function backs
		// /credentials/test, /credentials/{id}/test, the "Test now" button and
		// `crewship credential test-stored`. For the one credential type
		// onboarding accepts, every one of them answered "valid" having dialled
		// nothing. A key pasted anywhere but the wizard was never verified.
		if ctype == "AI_CLI_TOKEN" || isAnthropicOAuthToken(value) {
			r := probeAnthropicCredential(ctx, value, "")
			switch {
			case r.OK():
				return testResult{Valid: true, Status: r.Status}
			case r.ModelUnavailable():
				// /credentials/test answers one question: did Anthropic
				// authenticate this credential? A 404 model response is only
				// reachable after auth has succeeded, and the model used by
				// this cheap direct-API probe is not the Claude Code CLI alias
				// the agent will ultimately run. Treating that response as an
				// invalid token trapped valid setup-token users in onboarding.
				return testResult{
					Valid:  true,
					Status: r.Status,
					Error:  "Anthropic authenticated the token; model availability will be checked by Claude Code at runtime",
				}
			case r.Reached && r.Status == http.StatusTooManyRequests:
				return testResult{
					Valid:  true,
					Status: r.Status,
					Error:  "Rate limited (token authenticated but temporarily throttled)",
				}
			case r.Reached:
				// Reached and refused, or reached and answered something we
				// do not treat as success — either way an answer, not a guess.
				return testResult{Status: r.Status, Error: anthropicProbeMessage(r)}
			default:
				// Could not ask. Not valid, not invalid — and explicitly not
				// reported as either.
				return testResult{Error: anthropicProbeMessage(r)}
			}
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.anthropic.com/v1/models", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("x-api-key", value)
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid API key"}
		case http.StatusForbidden:
			return testResult{Status: resp.StatusCode, Error: "Access revoked"}
		case http.StatusTooManyRequests:
			return testResult{Valid: true, Status: resp.StatusCode, Error: "Rate limited (key is valid but temporarily throttled)"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "OPENAI":
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.openai.com/v1/models", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid API key"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "GOOGLE":
		req, err := http.NewRequestWithContext(ctx, "GET", "https://generativelanguage.googleapis.com/v1/models?key="+value, nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		if resp.StatusCode == http.StatusOK {
			return testResult{Valid: true, Status: resp.StatusCode}
		}
		return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}

	case "OPENROUTER":
		// OpenRouter exposes the key's own metadata (label, usage, limit) at
		// /api/v1/key — the cheapest endpoint that authenticates: no model
		// list, no credits spent.
		req, err := http.NewRequestWithContext(ctx, "GET", "https://openrouter.ai/api/v1/key", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return openRouterProbeResult(resp.StatusCode)

	case "OPENAI_COMPAT":
		// #2043: the credential most in need of a connectivity test was the only
		// LLM provider that could not get one. A hosted vendor's key is wrong in
		// exactly one way; a bring-your-own endpoint is unreachable from the
		// server, or fails TLS, or has the wrong path prefix, or serves no model
		// list — and every one of those used to arrive as a green
		// "No validation available".
		//
		// Only the base URL is used. The stored apiKey and custom headers are
		// deliberately not offered: see probeSupportedProviders.
		_, baseURL, _, err := providerEndpointFromValue(provider, value)
		if err != nil {
			return testResult{Error: err.Error()}
		}
		if baseURL == "" {
			return testResult{Error: "credential value carries no endpoint URL — expected {\"baseURL\":…} (e.g. https://gateway.internal/v1)"}
		}
		if !dialEndpoint {
			// Body path is RequireAuth-only, with no workspace or role floor.
			// Same line the ENDPOINT_URL branch holds below.
			return testResult{Valid: true, Error: "endpoint URL is well-formed (reachability is checked by testing the saved credential)"}
		}
		return probeLocalModelEndpoint(ctx, baseURL)

	case "CURSOR":
		// Cursor token validation: ping the auth endpoint with the token.
		// 401 → invalid; 200 → valid; 403 → API access not enabled on the
		// subscription (a Cursor-specific gotcha worth surfacing distinctly).
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api2.cursor.sh/v0/me", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid Cursor API key"}
		case http.StatusForbidden:
			return testResult{Status: resp.StatusCode, Error: "Cursor subscription does not have API access enabled — visit cursor.com/account"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "FACTORY":
		// Factory Droid token validation: ping app.factory.ai with the API key.
		req, err := http.NewRequestWithContext(ctx, "GET", "https://app.factory.ai/api/cli/auth/whoami", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid Factory API key"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "GITHUB":
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		req.Header.Set("User-Agent", "Crewship/1.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid token"}
		case http.StatusForbidden:
			return testResult{Status: resp.StatusCode, Error: "Token lacks required scopes"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "GITLAB":
		req, err := http.NewRequestWithContext(ctx, "GET", "https://gitlab.com/api/v4/user", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("PRIVATE-TOKEN", value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized:
			return testResult{Status: resp.StatusCode, Error: "Invalid token"}
		case http.StatusForbidden:
			return testResult{Status: resp.StatusCode, Error: "Token lacks required scopes"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	case "VERCEL":
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.vercel.com/v2/user", nil)
		if err != nil {
			return testResult{Error: "Failed to create request"}
		}
		req.Header.Set("Authorization", "Bearer "+value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return testResult{Error: "Connection failed: " + err.Error()}
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		switch resp.StatusCode {
		case http.StatusOK:
			return testResult{Valid: true, Status: resp.StatusCode}
		case http.StatusUnauthorized, http.StatusForbidden:
			return testResult{Status: resp.StatusCode, Error: "Invalid token"}
		default:
			return testResult{Status: resp.StatusCode, Error: fmt.Sprintf("Unexpected response: %d", resp.StatusCode)}
		}

	default:
		// A local-model endpoint (ENDPOINT_URL, e.g. Ollama/OpenAI-compatible)
		// is a real, testable target: the stored value IS the base URL. Only
		// DIAL it from the role-gated stored path (dialEndpoint); on the
		// unauthenticated body path, syntax-validate only — dialing a
		// user-supplied host there is an SSRF vector.
		if ctype == string(CredTypeEndpointURL) {
			if !dialEndpoint {
				if msg := validateEndpointURL(value); msg != "" {
					return testResult{Error: msg}
				}
				return testResult{Valid: true, Error: "endpoint URL is well-formed (reachability is checked by testing the saved credential)"}
			}
			return probeLocalModelEndpoint(ctx, value)
		}
		return testResult{Valid: true, Error: probeNoValidationMsg}
	}
}

// openRouterProbeResult maps an /api/v1/key response status onto the result the
// UI renders. Split out of the arm above — rather than inlined the way the older
// arms are — because it is the half worth testing and the only half that can be
// tested without dialling openrouter.ai: the arms that inline their switch are
// exercised only against the live vendor, which is to say not at all in CI.
//
// 429 is Valid deliberately. A throttled key is a working key, and reporting it
// as invalid sends the operator off to rotate a credential that was fine — the
// same distinction the ANTHROPIC arm draws.
func openRouterProbeResult(status int) testResult {
	switch status {
	case http.StatusOK:
		return testResult{Valid: true, Status: status}
	case http.StatusUnauthorized:
		return testResult{Status: status, Error: "Invalid OpenRouter API key"}
	case http.StatusForbidden:
		return testResult{Status: status, Error: "Key is disabled or lacks access"}
	case http.StatusTooManyRequests:
		return testResult{Valid: true, Status: status, Error: "Rate limited (key is valid but temporarily throttled)"}
	default:
		return testResult{Status: status, Error: fmt.Sprintf("Unexpected response: %d", status)}
	}
}

// Test validates a value supplied in the request body — no DB I/O.
// Used by the Add Credential wizard's inline "Test value" button.
func (h *CredentialHandler) Test(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		Type     string `json:"type"`
		Mode     string `json:"mode"`
		Value    string `json:"value"`
	}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if body.Value == "" {
		replyError(w, http.StatusBadRequest, "Value is required")
		return
	}
	if body.Type == "" {
		// Preserve the historical request shape used by token-only clients.
		body.Type = string(CredTypeAPIKey)
	}
	if !credpolicy.Known(body.Type) {
		replyError(w, http.StatusBadRequest, "Unknown credential type")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	// dialEndpoint=false: this path is RequireAuth-only (no workspace/role
	// floor), so it must NOT dial a caller-supplied ENDPOINT_URL host.
	if body.Type == string(CredTypeProviderLogin) {
		mode := body.Mode
		if mode == "" {
			if login, err := providerlogin.Split(body.Provider, "", body.Value); err == nil {
				mode = login.Mode
			}
		}
		writeJSON(w, http.StatusOK, probeProviderLogin(ctx, body.Provider, mode, body.Value, false))
		return
	}
	writeJSON(w, http.StatusOK, probeProvider(ctx, body.Provider, body.Type, body.Value, false))
}

// TestStored validates an existing credential by ID. Looks up + decrypts
// the stored value, runs the same probe, and records an AuditEventTest
// event so the detail-sheet timeline reflects the manual check.
//
// POST /api/v1/credentials/{credentialId}/test
func (h *CredentialHandler) TestStored(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())

	// Test-stored returns a real-time validity oracle that the audit
	// tab gates from MEMBER/VIEWER (see AuditTimeline). Keep the
	// privilege boundary consistent: only roles that can update a
	// credential may probe its current validity.
	if !canRole(role, "update") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Crew-scoped visibility: even within roles that can update, the
	// caller must still see the credential. Without this an admin in
	// workspace A would 200/404 before role-checks otherwise filter.
	visFilter, visArgs := credentialVisibilityFilter(role, user)
	args := append([]any{credID, workspaceID}, visArgs...)

	var (
		provider, ctype, encValue, allowedHosts string
		loginMode                               sql.NullString
	)
	err := h.db.QueryRowContext(r.Context(), `
		SELECT c.provider, c.type, c.encrypted_value, COALESCE(c.allowed_hosts, '[]'),
			(SELECT f.value FROM credential_fields f WHERE f.credential_id = c.id AND f.key = 'mode' LIMIT 1)
		FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL `+visFilter+`
	`, args...).Scan(&provider, &ctype, &encValue, &allowedHosts, &loginMode)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusNotFound, "Credential not found")
		return
	}
	if err != nil {
		h.logger.Error("test stored: lookup", "error", err, "credential_id", credID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// #5045: the probe sends the value to the provider's fixed host or to a
	// stored endpoint. A host-bound credential is never probed: no probe
	// destination is checked against its approved hosts, so refuse before the
	// value is decrypted.
	if _, bound, _ := credhostgate.Bound(allowedHosts); bound {
		replyError(w, http.StatusConflict, "this credential is bound to approved hosts, so it is not sent to a test endpoint; clear its hosts to test it")
		return
	}

	value, err := encryption.Decrypt(encValue)
	if err != nil {
		h.logger.Error("test stored: decrypt", "error", err, "credential_id", credID)
		replyError(w, http.StatusInternalServerError, "Failed to decrypt credential")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	// dialEndpoint=true: role-gated (canRole "update") + workspace-visible, and
	// the value was vetted at create/update, so reachability-dialing is safe.
	var res testResult
	if ctype == string(CredTypeProviderLogin) {
		res = probeProviderLogin(ctx, provider, loginMode.String, value, true)
	} else {
		res = probeProvider(ctx, provider, ctype, value, true)
	}

	// Audit goes outside the request path failure mode — log warn but
	// don't fail the test if the audit insert hiccups.
	meta := map[string]any{"supported": res.Supported}
	if res.Supported {
		meta["valid"] = res.Valid
	}
	// The provider's status tells a refused key (401/403) from a check that
	// could not reach the provider; readiness reports only the former.
	if res.Status != 0 {
		meta["status"] = res.Status
	}
	if res.Error != "" {
		meta["error"] = res.Error
	}
	// The verdict holds for the value that was tested and no other: a
	// refresh, rotation or write-back stores new ciphertext, and readiness
	// compares this fingerprint with the current one before it repeats it.
	meta["value_version"] = credentialValueVersion(encValue)
	recordCredentialEventBestEffort(r.Context(), h.db, h.logger, credID, AuditEventTest, "", clientIP(r), meta)

	writeJSON(w, http.StatusOK, res)
}

// DefaultEnvVar returns the conventional env var name for a CLI tool provider.
// GET /api/v1/credentials/default-env-var?provider=GITHUB
