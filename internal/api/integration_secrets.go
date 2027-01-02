package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// Integration secret visibility.
//
// An MCP server row carries its credentials in two JSON columns: env_json
// (environment passed to a stdio server, commonly API keys) and config_json
// (for HTTP servers, the request headers, commonly a bearer token). Binding
// rows add config_override_json, which replaces config_json for one agent.
// The read routes for these rows are open to every workspace member, so
// before this every VIEWER could read every literal key an admin had pasted
// into an integration.
//
// The values are now returned only to the role that may change them:
// canRole "manage" (OWNER / ADMIN), the gate on PATCH and DELETE of both
// workspace and crew integrations. Everyone else receives the same JSON shape
// with each value replaced by integrationSecretRedacted, so the UI can still
// show which variables and headers an integration defines.

// integrationSecretRedacted replaces every value a non-privileged reader may
// not see. It is refused on write (integrationJSONHasRedacted) so an export
// taken by a MEMBER and re-applied by an ADMIN cannot overwrite a real secret
// with the placeholder.
const integrationSecretRedacted = "[redacted]"

// canReadIntegrationSecrets reports whether role may read env_json,
// config_json and config_override_json values.
func canReadIntegrationSecrets(role string) bool {
	return canRole(role, "manage")
}

// redactIntegrationJSON returns raw with every scalar value replaced by
// integrationSecretRedacted while keeping object keys and array shape. JSON
// null stays null (it carries nothing). A value that does not parse is
// withheld entirely: echoing it raw is exactly the leak this guards.
func redactIntegrationJSON(raw *string) *string {
	if raw == nil || *raw == "" {
		return raw
	}
	var v any
	if err := json.Unmarshal([]byte(*raw), &v); err != nil {
		return nil
	}
	out, err := json.Marshal(redactJSONValue(v))
	if err != nil {
		return nil
	}
	s := string(out)
	return &s
}

func redactJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, inner := range t {
			t[k] = redactJSONValue(inner)
		}
		return t
	case []any:
		for i, inner := range t {
			t[i] = redactJSONValue(inner)
		}
		return t
	case nil:
		return nil
	default:
		return integrationSecretRedacted
	}
}

// integrationJSONHasRedacted reports whether raw contains the redaction
// placeholder as a value anywhere. Writes carrying it are refused.
func integrationJSONHasRedacted(raw *string) bool {
	if raw == nil || *raw == "" {
		return false
	}
	var v any
	if err := json.Unmarshal([]byte(*raw), &v); err != nil {
		return false
	}
	return jsonValueHasRedacted(v)
}

func jsonValueHasRedacted(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for _, inner := range t {
			if jsonValueHasRedacted(inner) {
				return true
			}
		}
	case []any:
		for _, inner := range t {
			if jsonValueHasRedacted(inner) {
				return true
			}
		}
	case string:
		return t == integrationSecretRedacted
	}
	return false
}

// errIntegrationRedactedWrite is the 400 body for a write that carries the
// placeholder a non-privileged read returned.
const errIntegrationRedactedWrite = "env_json, config_json, config_override_json, args_json, mcp_config_json and endpoint must not contain the \"" + integrationSecretRedacted + "\" placeholder; send the real value or omit the field"

// rejectRedactedIntegrationWrite reports true (after writing a 400) when any
// of the given JSON fields carries the redaction placeholder.
func rejectRedactedIntegrationWrite(w http.ResponseWriter, fields ...*string) bool {
	for _, f := range fields {
		if integrationJSONHasRedacted(f) {
			replyError(w, http.StatusBadRequest, errIntegrationRedactedWrite)
			return true
		}
	}
	return false
}

// redactWorkspaceMCPServer strips secret values from s unless role may read them.
func redactWorkspaceMCPServer(role string, s *workspaceMCPServerResponse) {
	if canReadIntegrationSecrets(role) {
		return
	}
	s.EnvJSON = redactIntegrationJSON(s.EnvJSON)
	s.ConfigJSON = redactIntegrationJSON(s.ConfigJSON)
	s.ArgsJSON = redactIntegrationJSON(s.ArgsJSON)
	s.Endpoint = redactEndpointURL(s.Endpoint)
}

// redactCrewMCPServer strips secret values from s unless role may read them.
func redactCrewMCPServer(role string, s *crewMCPServerResponse) {
	if canReadIntegrationSecrets(role) {
		return
	}
	s.EnvJSON = redactIntegrationJSON(s.EnvJSON)
	s.ConfigJSON = redactIntegrationJSON(s.ConfigJSON)
	s.ArgsJSON = redactIntegrationJSON(s.ArgsJSON)
	s.Endpoint = redactEndpointURL(s.Endpoint)
}

// --- args_json, mcp_config_json and endpoint URLs (credentials PRD 1.0) ---
//
// The same rule covers three more places a pasted secret commonly ends up:
//
//   - args_json of a stdio server ("--api-key", "sk-..."): every argument is
//     replaced, like env_json, because an argument list has no keys to tell
//     a flag from its value.
//   - mcp_config_json of a crew or an agent: the legacy Claude-style
//     {"mcpServers": {...}} blob, holding env, headers and args of every
//     server verbatim. Keys are kept, values replaced.
//   - an endpoint URL: userinfo, every query value, the fragment and any
//     path segment that looks like a token are replaced; scheme, host, port
//     and the readable path stay, so the UI still shows where it points.
//
// Writes carrying the placeholder in any of them are refused (400).

// redactedURLToken stands in for a redacted URL part while net/url encodes
// the URL; it is swapped for integrationSecretRedacted afterwards so the
// brackets are not percent-encoded.
const redactedURLToken = "CREWSHIPREDACTEDURLPART"

// secretPathPrefixes are well-known token prefixes that mark a path segment
// as a secret even when it is short.
var secretPathPrefixes = []string{"sk-", "sk_", "pk_", "rk_", "ghp_", "gho_", "ghs_", "ghu_", "github_pat_", "glpat-", "xox", "ya29.", "AKIA"}

// looksLikeSecretPathSegment reports whether a URL path segment is likely a
// credential (Zapier-style /mcp/<token>/sse URLs, signed paths).
func looksLikeSecretPathSegment(seg string) bool {
	if seg == "" {
		return false
	}
	for _, p := range secretPathPrefixes {
		if strings.HasPrefix(seg, p) && len(seg) >= len(p)+8 {
			return true
		}
	}
	if len(seg) < 24 {
		return false
	}
	var letters, digits int
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letters++
		case r == '-' || r == '_' || r == '.' || r == '~':
		default:
			return false
		}
	}
	return letters > 0 && digits > 0
}

// redactEndpointURL returns raw with the secret-bearing parts of the URL
// replaced. A value that does not parse as a URL with a host is replaced
// whole: echoing it raw is the leak this guards.
func redactEndpointURL(raw *string) *string {
	if raw == nil || *raw == "" {
		return raw
	}
	u, err := url.Parse(strings.TrimSpace(*raw))
	if err != nil || u.Host == "" {
		out := integrationSecretRedacted
		return &out
	}
	if u.User != nil {
		u.User = url.User(redactedURLToken)
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k, vs := range q {
			for i := range vs {
				vs[i] = redactedURLToken
			}
			q[k] = vs
		}
		u.RawQuery = q.Encode()
	}
	if u.Fragment != "" {
		u.Fragment = redactedURLToken
		u.RawFragment = ""
	}
	if u.Path != "" {
		segs := strings.Split(u.Path, "/")
		changed := false
		for i, seg := range segs {
			if looksLikeSecretPathSegment(seg) {
				segs[i] = redactedURLToken
				changed = true
			}
		}
		if changed {
			u.Path = strings.Join(segs, "/")
			u.RawPath = ""
		}
	}
	out := strings.ReplaceAll(u.String(), redactedURLToken, integrationSecretRedacted)
	return &out
}

// endpointHasRedacted reports whether an endpoint carries the placeholder,
// literally or percent-encoded.
func endpointHasRedacted(raw *string) bool {
	if raw == nil || *raw == "" {
		return false
	}
	low := strings.ToLower(*raw)
	if strings.Contains(low, integrationSecretRedacted) || strings.Contains(low, "%5bredacted%5d") {
		return true
	}
	if dec, err := url.PathUnescape(*raw); err == nil && strings.Contains(strings.ToLower(dec), integrationSecretRedacted) {
		return true
	}
	return false
}

// rejectRedactedEndpointWrite reports true (after writing a 400) when an
// endpoint carries the placeholder a non-privileged read returned.
func rejectRedactedEndpointWrite(w http.ResponseWriter, endpoints ...*string) bool {
	for _, e := range endpoints {
		if endpointHasRedacted(e) {
			replyError(w, http.StatusBadRequest, errIntegrationRedactedWrite)
			return true
		}
	}
	return false
}

// redactMCPConfigBlob strips the values of a crew or agent mcp_config_json
// blob unless role may read integration secrets.
func redactMCPConfigBlob(role string, raw *string) *string {
	if canReadIntegrationSecrets(role) {
		return raw
	}
	return redactIntegrationJSON(raw)
}

// mcpConfigBlobHasRedacted reports whether a crew or agent mcp_config_json
// write carries the placeholder anywhere.
func mcpConfigBlobHasRedacted(raw string) bool {
	return integrationJSONHasRedacted(&raw)
}

// redactCredentialEndpointURLs strips userinfo, query values and token-like
// path segments from the base URL of ENDPOINT_URL credentials unless role may
// read integration secrets. The apiKey and headers of such a credential never
// leave the server (decryptEndpointURLForRead); this covers a token pasted
// into the URL itself.
func redactCredentialEndpointURLs(role string, rows []credentialResponse) {
	if canReadIntegrationSecrets(role) {
		return
	}
	for i := range rows {
		rows[i].EndpointURL = redactEndpointURL(rows[i].EndpointURL)
	}
}
