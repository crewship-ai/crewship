package api

import (
	"encoding/json"
	"net/http"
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
const errIntegrationRedactedWrite = "env_json, config_json and config_override_json must not contain the \"" + integrationSecretRedacted + "\" placeholder; send the real value or omit the field"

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
}

// redactCrewMCPServer strips secret values from s unless role may read them.
func redactCrewMCPServer(role string, s *crewMCPServerResponse) {
	if canReadIntegrationSecrets(role) {
		return
	}
	s.EnvJSON = redactIntegrationJSON(s.EnvJSON)
	s.ConfigJSON = redactIntegrationJSON(s.ConfigJSON)
}
