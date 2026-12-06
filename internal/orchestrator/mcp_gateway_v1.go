package orchestrator

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/journal"
)

// Credentials v2: HTTP MCP servers through the sidecar MCP gateway
// (PRD-credentials 1.0 §5.2, G-01, G-05; Config.Credentials.MCPGatewayV1).
//
// With the flag on, every HTTP MCP server resolved from the binding table (it
// has a stable MCPServerConfig.ID) is advertised to the agent CLI under its
// own name but pointed at the sidecar route /mcp/gateway/v1/{id}, and the only
// bearer the CLI presents is the per-run agent token, referenced from the env.
// The sidecar fetches the upstream endpoint and credential per agent from
// crewshipd, so the upstream credential reaches no config file, no env var,
// no tokens.json and no sidecar boot payload.

// mcpGatewayV1Path is the sidecar route prefix. Must match the gateway route
// registered in internal/sidecar (contract fixed with the gateway stream).
const mcpGatewayV1Path = "/mcp/gateway/v1/"

// mcpGatewayAgentAuth is the header every gateway entry carries. ${VAR} is
// expanded by the CLI from its env; the token never lands in the file.
const mcpGatewayAgentAuth = "Bearer ${CREWSHIP_AGENT_TOKEN}"

// geminiAgentTokenAliasEnv carries the run token for Gemini CLI only.
//
// Gemini CLI (v0.68.0, packages/core/src/tools/mcp-client.ts) expands MCP
// header values from an environment passed through sanitizeEnvironment with
// enableEnvironmentVariableRedaction: true. Its NEVER_ALLOWED_NAME_PATTERNS
// include /TOKEN/i and /AUTH/i, so ${CREWSHIP_AGENT_TOKEN} expands to an empty
// string, and its NEVER_ALLOWED_VALUE_PATTERNS would also catch a JWT-shaped
// value. shouldRedactEnvironmentVariable returns "keep" for any name starting
// with GEMINI_CLI_ before every other check
// (services/environmentSanitization.ts), so the alias uses that prefix.
const geminiAgentTokenAliasEnv = "GEMINI_CLI_CREWSHIP_AGENT_BEARER"

const geminiCLIAdapter = "GEMINI_CLI"

// mcpGatewayURL is the loopback URL of one server behind the gateway.
func mcpGatewayURL(serverID string) string {
	return "http://" + memoryMCPSidecarAddr + mcpGatewayV1Path + url.PathEscape(serverID)
}

// mcpGatewayRouted reports whether srv is served through the gateway: a table
// server with a stable ID and an HTTP (streamable) endpoint. SSE servers keep
// today's direct path until the gateway speaks SSE upstream.
func mcpGatewayRouted(srv MCPServerConfig) bool {
	if srv.ID == "" || srv.Name == "" || srv.Endpoint == "" {
		return false
	}
	switch strings.ToLower(srv.Transport) {
	case "streamable-http", "http":
		return true
	}
	return false
}

// mcpGatewayServers returns the gateway-routed servers of a run by name, nil
// when the flag is off.
func mcpGatewayServers(req AgentRunRequest) map[string]MCPServerConfig {
	if !req.mcpGatewayV1 {
		return nil
	}
	var out map[string]MCPServerConfig
	for _, srv := range req.MCPServers {
		if !mcpGatewayRouted(srv) {
			continue
		}
		if out == nil {
			out = make(map[string]MCPServerConfig)
		}
		out[srv.Name] = srv
	}
	return out
}

// gatewayMCPSpec is the canonical spec for one gateway-routed server.
func gatewayMCPSpec(srv MCPServerConfig) mcpSpec {
	return mcpSpec{
		Name:      srv.Name,
		URL:       mcpGatewayURL(srv.ID),
		Transport: "http",
		Headers:   map[string]string{"Authorization": mcpGatewayAgentAuth},
	}
}

// gatewayClaudeEntry is the .mcp.json form of gatewayMCPSpec.
func gatewayClaudeEntry(srv MCPServerConfig) map[string]any {
	return map[string]any{
		"type":    "http",
		"url":     mcpGatewayURL(srv.ID),
		"headers": map[string]string{"Authorization": mcpGatewayAgentAuth},
	}
}

// mcpExcludedServers names the servers whose own credential references must
// not be served from the agent env: gateway-routed servers (the gateway holds
// the credential) and stdio servers refused by creddelivery.Decide.
func mcpExcludedServers(req AgentRunRequest) map[string]bool {
	out := map[string]bool{}
	for name := range mcpGatewayServers(req) {
		out[name] = true
	}
	for _, f := range classifyStdioMCPCredentials(req) {
		if f.Enforced {
			out[f.Server] = true
		}
	}
	return out
}

// mcpCredentialPolicyActive reports whether any credentials-v2 MCP rule
// applies to this run. Both flags off is today's behaviour, byte for byte.
func (r AgentRunRequest) mcpCredentialPolicyActive() bool {
	return r.mcpGatewayV1 || r.credDeliveryV2
}

// rewriteGeminiAgentTokenRefs points every ${CREWSHIP_AGENT_TOKEN} reference
// at the Gemini-safe alias (see geminiAgentTokenAliasEnv).
func rewriteGeminiAgentTokenRefs(in map[string]string) map[string]string {
	if len(in) == 0 {
		return in
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		v = strings.ReplaceAll(v, "${CREWSHIP_AGENT_TOKEN}", "${"+geminiAgentTokenAliasEnv+"}")
		out[k] = strings.ReplaceAll(v, "$CREWSHIP_AGENT_TOKEN", "${"+geminiAgentTokenAliasEnv+"}")
	}
	return out
}

// appendGeminiAgentTokenAlias exports the run token under the Gemini-safe
// alias, only for Gemini runs with the gateway flag on. Same value as
// CREWSHIP_AGENT_TOKEN, so the value-based scrubbing already covers it.
func appendGeminiAgentTokenAlias(env []string, req AgentRunRequest) []string {
	if !req.mcpGatewayV1 || req.CLIAdapter != geminiCLIAdapter || envHasName(env, geminiAgentTokenAliasEnv) {
		return env
	}
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], "CREWSHIP_AGENT_TOKEN="); ok {
			if v == "" {
				return env
			}
			return append(env, geminiAgentTokenAliasEnv+"="+v)
		}
	}
	return env
}

// mcpOAuthTokenServers is the server list injectMCPOAuthTokens may write a
// tokens.json for. Flag on, gateway-routed servers are left out (the gateway
// presents the access token upstream) and so are refused stdio servers.
func mcpOAuthTokenServers(req AgentRunRequest) []MCPServerConfig {
	if !req.mcpCredentialPolicyActive() {
		return req.MCPServers
	}
	excluded := mcpExcludedServers(req)
	out := make([]MCPServerConfig, 0, len(req.MCPServers))
	for _, srv := range req.MCPServers {
		if excluded[srv.Name] {
			continue
		}
		out = append(out, srv)
	}
	return out
}

// ---- stdio classification --------------------------------------------------

// stdioMCPCredentialFinding is one credential a stdio MCP server would
// receive in its env that creddelivery.Decide refused.
type stdioMCPCredentialFinding struct {
	Server       string
	CredentialID string
	EnvVar       string
	Decision     creddelivery.Decision
	// Enforced: the server is skipped. True with DeliveryV2 on, and always
	// for SEALED and handle_only refusals (creddelivery compatibility rule).
	Enforced bool
}

// classifyStdioMCPCredentials runs creddelivery.Decide(ConsumerStdioMCP) for
// every credential a stdio MCP server of this run would get in its env: the
// ${VAR} references in its env block resolved against req.Credentials, and the
// legacy table credential (MCPServerConfig.Credential). Only refusals are
// returned. Pure: no logging, no decryption (values are already decrypted
// upstream; the API stream moves Decide before decryption).
func classifyStdioMCPCredentials(req AgentRunRequest) []stdioMCPCredentialFinding {
	if !req.mcpCredentialPolicyActive() {
		return nil
	}
	byEnv := map[string]Credential{}
	for _, c := range req.Credentials {
		if c.EnvVarName != "" && c.PlainValue != "" {
			if _, seen := byEnv[c.EnvVarName]; !seen {
				byEnv[c.EnvVarName] = c
			}
		}
	}
	var out []stdioMCPCredentialFinding
	decide := func(server, envVar string, in creddelivery.Input) {
		in.Consumer = creddelivery.ConsumerStdioMCP
		in.Purpose = "agent_run"
		d := creddelivery.Decide(in)
		if d.Allow {
			return
		}
		enforced := req.credDeliveryV2 || d.Reason == creddelivery.ReasonSealedAgent || d.Reason == creddelivery.ReasonHandleOnly
		out = append(out, stdioMCPCredentialFinding{Server: server, CredentialID: in.CredentialID, EnvVar: envVar, Decision: d, Enforced: enforced})
	}
	for _, s := range stdioMCPSources(req) {
		names := make([]string, 0, len(s.env))
		for _, v := range s.env {
			names = append(names, extractEnvRefs(v)...)
		}
		sort.Strings(names)
		seen := map[string]bool{}
		for _, name := range names {
			c, ok := byEnv[name]
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			decide(s.name, name, creddelivery.Input{
				CredentialID: c.ID, Type: c.Type, Provider: c.Provider, Sensitivity: c.Sensitivity,
				HandleOnly: c.HandleOnly, Part: creddelivery.PartValue, LoginMode: c.decideLoginMode(),
				ExceptionApproved: c.AgentDeliveryException,
			})
		}
		if mc := s.cred; mc != nil && mc.PlainValue != "" {
			decide(s.name, mc.Header, creddelivery.Input{
				CredentialID: mc.CredentialID, Type: mc.CredentialType, Sensitivity: mc.Sensitivity,
				HandleOnly: mc.HandleOnly, Part: creddelivery.PartValue, ExceptionApproved: mc.AgentDeliveryException,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Server < out[j].Server })
	return out
}

type stdioMCPSource struct {
	name string
	env  map[string]string
	cred *MCPCredential
}

// stdioMCPSources lists the stdio servers of a run from both inputs: the raw
// crew/agent .mcp.json (agent entries override crew entries by name) and the
// binding table. A name present in both contributes both env blocks.
func stdioMCPSources(req AgentRunRequest) []stdioMCPSource {
	byName := map[string]*stdioMCPSource{}
	var order []string
	add := func(name string, env map[string]string, cred *MCPCredential) {
		s, ok := byName[name]
		if !ok {
			s = &stdioMCPSource{name: name, env: map[string]string{}}
			byName[name] = s
			order = append(order, name)
		}
		for k, v := range env {
			s.env[k] = v
		}
		if cred != nil {
			s.cred = cred
		}
	}
	if merged, err := mergeMCPConfigs(req.CrewMCPConfigJSON, req.AgentMCPConfigJSON); err == nil && merged != "" {
		var raw struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if json.Unmarshal([]byte(merged), &raw) == nil {
			for name, blob := range raw.MCPServers {
				if spec, err := parseMCPServerJSON(name, blob); err == nil && spec.Command != "" {
					add(name, spec.Env, nil)
				}
			}
		}
	}
	for _, srv := range req.MCPServers {
		if srv.Name == "" || (srv.Transport != "stdio" && srv.Command == "") {
			continue
		}
		add(srv.Name, srv.Env, srv.Credential)
	}
	sort.Strings(order)
	out := make([]stdioMCPSource, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out
}

// reportStdioMCPCredentialFindings emits one run MCP-environment warning per
// refused stdio credential (the #5787 activity mechanism). Never the value.
func (o *Orchestrator) reportStdioMCPCredentialFindings(ctx context.Context, req AgentRunRequest) {
	for _, f := range classifyStdioMCPCredentials(req) {
		summary := "MCP server " + f.Server + " was not started: a credential it needs has no protected delivery path and no admin exception."
		if !f.Enforced {
			summary = "MCP server " + f.Server + " receives a credential in plaintext without an admin exception; this will be refused when credential delivery v2 is enforced."
		}
		logger := o.loggerForRun(req)
		if logger != nil {
			logger.Warn(summary, "server", f.Server, "credential_id", f.CredentialID, "env_var", f.EnvVar,
				"mode", f.Decision.Mode, "decision_reason", f.Decision.Reason, "enforced", f.Enforced)
		}
		_, _ = o.journalForRun(req).Emit(ctx, JournalEntry{
			WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID,
			Type: string(journal.EntryRunMCPEnvironment), Severity: string(journal.SeverityWarn),
			ActorType: "orchestrator", Summary: summary,
			Payload: map[string]any{
				"reason": "stdio_mcp_credential_refused", "server": f.Server, "credential_id": f.CredentialID,
				"env_var": f.EnvVar, "mode": string(f.Decision.Mode), "decision_reason": f.Decision.Reason,
				"enforced": f.Enforced,
			},
			Refs: map[string]any{"chat_id": req.ChatID, "run_id": req.RunID},
		})
	}
}

// ---- sidecar fingerprint ---------------------------------------------------

// crewMCPGatewayState is the per-container union of gateway server identities.
type crewMCPGatewayState struct {
	mu      sync.Mutex
	byAgent map[string][]byte
}

// mcpGatewayServerIdentity is the canonical, sorted JSON of the gateway
// servers of one run: everything a binding change or a rotation moves. The
// credential value is included because the result is only ever used under
// the HMAC below, exactly like the LLM credentials in sidecarConfigFingerprint.
func mcpGatewayServerIdentity(req AgentRunRequest) []byte {
	type ident struct {
		ID            string         `json:"id"`
		Name          string         `json:"name"`
		Transport     string         `json:"transport"`
		Endpoint      string         `json:"endpoint"`
		DisabledTools []string       `json:"disabled_tools,omitempty"`
		Credential    *MCPCredential `json:"credential,omitempty"`
	}
	servers := mcpGatewayServers(req)
	ids := make([]ident, 0, len(servers))
	for _, s := range servers {
		tools := append([]string(nil), s.DisabledTools...)
		sort.Strings(tools)
		ids = append(ids, ident{ID: s.ID, Name: s.Name, Transport: strings.ToLower(s.Transport), Endpoint: s.Endpoint,
			DisabledTools: tools, Credential: s.Credential})
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].ID < ids[j].ID })
	b, _ := json.Marshal(ids)
	return b
}

// mcpGatewaySidecarFingerprint extends the credential fingerprint with the
// crew's gateway-routed MCP servers when the gateway flag is on, so a binding
// change or rotation restarts the shared sidecar instead of leaving it on a
// stale configuration. Flag off returns base unchanged.
//
// MCP bindings are per agent while the sidecar is per crew container, so the
// identity is the union across the members that ran in this container (the
// crewDesiredDomains pattern); hashing only the current agent's servers would
// restart the sidecar on every alternation between members (#1160).
// record=false is a read-only peek (the mooring qualification check).
func (o *Orchestrator) mcpGatewaySidecarFingerprint(key, base string, req AgentRunRequest, record bool) string {
	if !req.mcpGatewayV1 || key == "" || base == "" {
		return base
	}
	own := mcpGatewayServerIdentity(req)
	byAgent := map[string][]byte{req.AgentID: own}
	if req.ContainerID != "" {
		stateAny, _ := o.crewMCPGateway.LoadOrStore(req.ContainerID, &crewMCPGatewayState{})
		state := stateAny.(*crewMCPGatewayState)
		state.mu.Lock()
		for agent, b := range state.byAgent {
			if agent != req.AgentID {
				byAgent[agent] = b
			}
		}
		if record {
			if state.byAgent == nil {
				state.byAgent = map[string][]byte{}
			}
			state.byAgent[req.AgentID] = own
		}
		state.mu.Unlock()
	}
	agents := make([]string, 0, len(byAgent))
	for agent := range byAgent {
		agents = append(agents, agent)
	}
	sort.Strings(agents)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("crewship-sidecar-mcp-gateway-v1\x00"))
	mac.Write([]byte(base))
	for _, agent := range agents {
		mac.Write([]byte{0})
		mac.Write([]byte(agent))
		mac.Write([]byte{0})
		mac.Write(byAgent[agent])
	}
	return base + ":mcpgw1:" + hex.EncodeToString(mac.Sum(nil))[:16]
}
