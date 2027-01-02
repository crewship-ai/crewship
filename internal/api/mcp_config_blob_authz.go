package api

import (
	"sort"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Credentials v2 (security review 2, finding 2): a raw mcp_config_json entry
// for an HTTP MCP server whose headers, URL or env name a ${VAR} makes the CLI
// send that variable's value to the endpoint the entry names. Writing one is
// binding a credential to an endpoint, so it needs the rights a binding to a
// sensitive credential needs: OWNER or ADMIN. A MANAGER binds credentials to
// MCP servers through the integration bindings, which run the grant check
// (mcp_binding_authz.go).

// errMCPBlobCredentialRefs is the 403 body for a refused blob write.
const errMCPBlobCredentialRefs = "mcp_config_json references credential variables for an HTTP MCP server; only an OWNER or ADMIN may write that — bind the credential through the integration instead"

// mcpBlobHTTPCredentialRefs lists the ${VAR} names an mcp_config_json blob
// hands to an HTTP MCP server (headers, url, httpUrl or env of a non-stdio
// entry), sorted.
func mcpBlobHTTPCredentialRefs(blob string) []string {
	var out []string
	for name, consumers := range collectMCPEnvVarRefConsumers(blob) {
		if consumers[creddelivery.ConsumerAgentEnv] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// mcpBlobWriteRefused reports whether role may not write blob.
func mcpBlobWriteRefused(role, blob string) bool {
	return !canRole(role, "manage") && len(mcpBlobHTTPCredentialRefs(blob)) > 0
}
