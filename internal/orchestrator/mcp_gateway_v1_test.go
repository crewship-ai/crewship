package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Credentials v2, MCP gateway v1 (PRD-credentials 1.0 §5.2, G-01, G-05).
//
// With Config.Credentials.MCPGatewayV1 on, every HTTP MCP server resolved from
// the binding table (it has a stable MCPServerConfig.ID) is written into the
// agent CLI's config as the sidecar route /mcp/gateway/v1/{id}, authenticated
// with the per-run agent token referenced from the env. The upstream
// credential never reaches the agent: not in a config file, not in an env
// var, not in an OAuth tokens.json, and not in the sidecar boot payload (the
// sidecar fetches it per agent from crewshipd). Flag off is today's behaviour.

const (
	gwServerID     = "srv_linear"
	gwHTTPCanary   = "CANARY-HTTP-7f3a91"  // MCPServerConfig.Credential.PlainValue
	gwEnvCanary    = "CANARY-ENV-52c0d4"   // req.Credentials value behind ${LINEAR_TOKEN}
	gwOAuthCanary  = "CANARY-OAUTH-9be1aa" // _OAUTH_ACCESS_TOKEN for an HTTP server
	gwStdioCanary  = "CANARY-STDIO-0d77e2" // credential behind a stdio server's ${GITHUB_TOKEN}
	gwWantURL      = "http://127.0.0.1:9119/mcp/gateway/v1/" + gwServerID
	gwWantAuth     = "Bearer ${CREWSHIP_AGENT_TOKEN}"
	gwGeminiAuth   = "Bearer ${" + geminiAgentTokenAliasEnv + "}"
	gwUpstreamURL  = "https://mcp.linear.app/mcp"
	gwAgentSlug    = "agent-x"
	gwRunID        = "run-1"
	gwWorkDir      = "/output/agent-x"
	gwContainerID  = "container-1"
	gwAgentTokenV2 = "agtv2.run-token-value"
)

// gwLinearServer is a table-resolved HTTP MCP server with a decrypted bearer
// credential, the shape internal/api resolveAgentMCPServers produces today.
func gwLinearServer() MCPServerConfig {
	return MCPServerConfig{
		ID:        gwServerID,
		Name:      "linear",
		Transport: "streamable-http",
		Endpoint:  gwUpstreamURL,
		Credential: &MCPCredential{
			PlainValue: gwHTTPCanary,
			Type:       "bearer",
		},
		DisabledTools: []string{"delete_issue"},
	}
}

// gwRequest builds a run that exercises every MCP credential channel at once:
// a raw crew .mcp.json entry for the same server carrying ${LINEAR_TOKEN}, the
// table server with a decrypted credential, the env credential behind the
// ${VAR}, and an OAuth access token.
func gwRequest(adapter string, gatewayOn bool) AgentRunRequest {
	req := AgentRunRequest{
		runEnv:     []string{"LINEAR_TOKEN=linear-value", "CREWSHIP_AGENT_TOKEN=agent-value"},
		AgentSlug:  gwAgentSlug,
		RunID:      gwRunID,
		CLIAdapter: adapter,
		CrewMCPConfigJSON: `{"mcpServers":{"linear":{"type":"http","url":"` + gwUpstreamURL +
			`","headers":{"Authorization":"Bearer ${LINEAR_TOKEN}"}}}}`,
		MCPServers: []MCPServerConfig{gwLinearServer()},
		Credentials: []Credential{
			{ID: "cred-linear", EnvVarName: "LINEAR_TOKEN", PlainValue: gwEnvCanary, Type: "API_KEY"},
			{ID: "cred-oauth", EnvVarName: "_OAUTH_ACCESS_TOKEN:cred-oauth", PlainValue: gwOAuthCanary, Type: "OAUTH2"},
		},
	}
	req.mcpGatewayV1 = gatewayOn
	return req
}

// gwContainer records every exec (argv, env, stdin) so a test can search all
// of it, and reports a healthy sidecar so the first-party MCP servers are
// advertised exactly as on a live container.
type gwContainer struct {
	captureContainer
	execs []provider.ExecConfig
	blobs []string // argv joined + stdin, per exec
}

func (c *gwContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	var stdin string
	if cfg.Stdin != nil {
		b := new(strings.Builder)
		buf := make([]byte, 4096)
		for {
			n, err := cfg.Stdin.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		stdin = b.String()
		cfg.Stdin = strings.NewReader(stdin)
	}
	c.execs = append(c.execs, cfg)
	c.blobs = append(c.blobs, strings.Join(cfg.Cmd, " ")+"\n"+strings.Join(cfg.Env, "\n")+"\n"+stdin)
	return c.captureContainer.Exec(ctx, cfg)
}

var gwB64RE = regexp.MustCompile(`[A-Za-z0-9+/]{12,}={0,2}`)

// gwExpand returns s plus every base64 blob in it decoded, recursively (the
// sidecar boot payload is base64 inside a script that may itself be encoded).
func gwExpand(s string) string {
	var b strings.Builder
	b.WriteString(s)
	for depth := 0; depth < 3; depth++ {
		next := ""
		for _, m := range gwB64RE.FindAllString(s, -1) {
			if dec, err := base64.StdEncoding.DecodeString(m); err == nil {
				next += "\n" + string(dec)
			}
		}
		if next == "" {
			break
		}
		b.WriteString(next)
		s = next
	}
	return b.String()
}

var gwClaudeRE = regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)' \| base64 -d > \S*\.mcp\.json`)

// gwClaudeDoc pulls the .mcp.json the Claude writer produced.
func gwClaudeDoc(t *testing.T, c *gwContainer) map[string]map[string]any {
	t.Helper()
	for _, blob := range c.blobs {
		if m := gwClaudeRE.FindStringSubmatch(blob); m != nil {
			raw, err := base64.StdEncoding.DecodeString(m[1])
			if err != nil {
				t.Fatalf("decode .mcp.json: %v", err)
			}
			var doc struct {
				MCPServers map[string]map[string]any `json:"mcpServers"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("invalid .mcp.json: %v\n%s", err, raw)
			}
			return doc.MCPServers
		}
	}
	t.Fatalf("no .mcp.json written; execs: %q", c.blobs)
	return nil
}

func gwWrite(t *testing.T, writer func(context.Context, provider.ContainerProvider, string, AgentRunRequest, string, *slog.Logger) error, req AgentRunRequest) *gwContainer {
	t.Helper()
	c := &gwContainer{}
	if err := writer(context.Background(), c, gwContainerID, req, gwWorkDir, covQuietLogger()); err != nil {
		t.Fatalf("writer: %v", err)
	}
	return c
}

// gwFile returns the one file a spec-based writer wrote at path.
func gwFile(t *testing.T, c *gwContainer, path string) string {
	t.Helper()
	for _, w := range c.calls {
		if w.path == path {
			return w.body
		}
	}
	t.Fatalf("%s not written; got %+v", path, c.calls)
	return ""
}

func gwJSON(t *testing.T, body string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, body)
	}
	return doc
}

func gwEntry(t *testing.T, doc map[string]any, top, name string) map[string]any {
	t.Helper()
	servers, _ := doc[top].(map[string]any)
	entry, _ := servers[name].(map[string]any)
	if entry == nil {
		t.Fatalf("%s.%s missing in %v", top, name, doc)
	}
	return entry
}

func gwHeader(entry map[string]any, name string) string {
	h, _ := entry["headers"].(map[string]any)
	v, _ := h[name].(string)
	return v
}

// ---- Claude Code (.mcp.json) ----------------------------------------------

// TestGatewayV1_Claude_FlagOff_KeepsUpstreamAndEnvRef pins today's primary
// path: the raw crew entry is written as-is (upstream URL, ${LINEAR_TOKEN}).
func TestGatewayV1_Claude_FlagOff_KeepsUpstreamAndEnvRef(t *testing.T) {
	c := gwWrite(t, writeMCPClaude, gwRequest("CLAUDE_CODE", false))
	linear := gwClaudeDoc(t, c)["linear"]
	if linear["url"] != gwUpstreamURL {
		t.Fatalf("flag off must keep the upstream url, got %v", linear["url"])
	}
	if got := gwHeader(linear, "Authorization"); got != "Bearer ${LINEAR_TOKEN}" {
		t.Fatalf("flag off must keep the raw header, got %q", got)
	}
}

// TestGatewayV1_Claude_FlagOn_RawEntryReplacedByGateway proves a raw .mcp.json
// entry with the same name as a table server cannot bypass the gateway with
// its ${LINEAR_TOKEN} header (design §5.8, setupMCPConfig row).
func TestGatewayV1_Claude_FlagOn_RawEntryReplacedByGateway(t *testing.T) {
	c := gwWrite(t, writeMCPClaude, gwRequest("CLAUDE_CODE", true))
	linear := gwClaudeDoc(t, c)["linear"]
	if linear["type"] != "http" || linear["url"] != gwWantURL {
		t.Fatalf("linear must point at the sidecar gateway, got %v", linear)
	}
	if got := gwHeader(linear, "Authorization"); got != gwWantAuth {
		t.Fatalf("Authorization = %q, want %q", got, gwWantAuth)
	}
	if h, _ := linear["headers"].(map[string]any); len(h) != 1 {
		t.Fatalf("gateway entry must carry only the agent token header, got %v", h)
	}
}

// TestGatewayV1_Claude_FlagOn_LegacyFallbackHasNoPlainValue covers the legacy
// buildMCPConfig path (no raw JSON): flag off inlines PlainValue into the
// header (deprecated, pinned here), flag on writes the gateway entry.
func TestGatewayV1_Claude_FlagOn_LegacyFallbackHasNoPlainValue(t *testing.T) {
	for _, on := range []bool{false, true} {
		req := gwRequest("CLAUDE_CODE", on)
		req.CrewMCPConfigJSON = ""
		c := gwWrite(t, writeMCPClaude, req)
		linear := gwClaudeDoc(t, c)["linear"]
		auth := gwHeader(linear, "Authorization")
		if !on {
			if auth != "Bearer "+gwHTTPCanary || linear["url"] != gwUpstreamURL {
				t.Fatalf("flag off legacy path changed: %v", linear)
			}
			continue
		}
		if auth != gwWantAuth || linear["url"] != gwWantURL {
			t.Fatalf("flag on legacy path must route to the gateway, got %v", linear)
		}
	}
}

// TestGatewayV1_Claude_FlagOn_TableServerAddedNextToRawJSON: with raw JSON
// present the table server used to reach only the (unused) sidecar gateway.
// Flag on, it is advertised to the CLI through the gateway.
func TestGatewayV1_Claude_FlagOn_TableServerAddedNextToRawJSON(t *testing.T) {
	req := gwRequest("CLAUDE_CODE", true)
	req.CrewMCPConfigJSON = `{"mcpServers":{"fs":{"command":"/usr/bin/fs-mcp"}}}`
	doc := gwClaudeDoc(t, gwWrite(t, writeMCPClaude, req))
	if doc["linear"]["url"] != gwWantURL {
		t.Fatalf("table server must be written as gateway entry, got %v", doc["linear"])
	}
	if doc["fs"]["command"] != "/usr/bin/fs-mcp" {
		t.Fatalf("stdio raw entry must be kept, got %v", doc["fs"])
	}
}

func TestGatewayV1_BuildMCPConfigGateway_NoPlainValue(t *testing.T) {
	out, err := buildMCPConfigGateway([]MCPServerConfig{gwLinearServer(),
		{Name: "basic", ID: "srv_b", Transport: "http", Endpoint: "https://b.example/mcp",
			Credential: &MCPCredential{PlainValue: gwHTTPCanary, Type: "basic"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, gwHTTPCanary) || strings.Contains(out, base64.StdEncoding.EncodeToString([]byte(gwHTTPCanary))) {
		t.Fatalf("gateway build leaked the upstream credential: %s", out)
	}
	if !strings.Contains(out, `"url":"http://127.0.0.1:9119/mcp/gateway/v1/srv_b"`) {
		t.Fatalf("basic server not routed: %s", out)
	}
}

// ---- Codex / Gemini / OpenCode / Droid / Cursor ----------------------------

type gwAdapterCase struct {
	name   string
	writer func(context.Context, provider.ContainerProvider, string, AgentRunRequest, string, *slog.Logger) error
	path   string
	check  func(t *testing.T, body string, on bool)
}

func gwAdapterCases() []gwAdapterCase {
	return []gwAdapterCase{
		{"codex", writeMCPCodex, ".codex/config.toml", func(t *testing.T, body string, on bool) {
			if !on {
				if !strings.Contains(body, `url = "`+gwUpstreamURL+`"`) || !strings.Contains(body, `bearer_token_env_var = "LINEAR_TOKEN"`) {
					t.Fatalf("flag off codex changed:\n%s", body)
				}
				return
			}
			section := body[strings.Index(body, "[mcp_servers.linear]"):]
			section = section[:strings.Index(section, "\n\n")]
			want := "[mcp_servers.linear]\nurl = \"" + gwWantURL + "\"\nbearer_token_env_var = \"CREWSHIP_AGENT_TOKEN\""
			if section != want {
				t.Fatalf("codex gateway section:\n%s\nwant:\n%s", section, want)
			}
		}},
		{"gemini", writeMCPGemini, ".gemini/settings.json", func(t *testing.T, body string, on bool) {
			linear := gwEntry(t, gwJSON(t, body), "mcpServers", "linear")
			if !on {
				if linear["httpUrl"] != gwUpstreamURL || gwHeader(linear, "Authorization") != "Bearer ${LINEAR_TOKEN}" {
					t.Fatalf("flag off gemini changed: %v", linear)
				}
				return
			}
			if linear["httpUrl"] != gwWantURL || gwHeader(linear, "Authorization") != gwGeminiAuth {
				t.Fatalf("gemini gateway entry = %v, want httpUrl %s + %s", linear, gwWantURL, gwGeminiAuth)
			}
		}},
		{"opencode", writeMCPOpenCode, "opencode.json", func(t *testing.T, body string, on bool) {
			linear := gwEntry(t, gwJSON(t, body), "mcp", "linear")
			if !on {
				if linear["url"] != gwUpstreamURL || gwHeader(linear, "Authorization") != "Bearer linear-value" {
					t.Fatalf("flag off opencode changed: %v", linear)
				}
				return
			}
			if linear["type"] != "remote" || linear["url"] != gwWantURL || gwHeader(linear, "Authorization") != "Bearer agent-value" {
				t.Fatalf("opencode gateway entry = %v", linear)
			}
		}},
		{"droid", writeMCPDroid, ".factory/mcp.json", func(t *testing.T, body string, on bool) {
			linear := gwEntry(t, gwJSON(t, body), "mcpServers", "linear")
			if !on {
				if linear["url"] != gwUpstreamURL {
					t.Fatalf("flag off droid changed: %v", linear)
				}
				return
			}
			if linear["type"] != "http" || linear["url"] != gwWantURL || gwHeader(linear, "Authorization") != gwWantAuth {
				t.Fatalf("droid gateway entry = %v", linear)
			}
		}},
		{"cursor", writeMCPCursor, ".cursor/mcp.json", func(t *testing.T, body string, on bool) {
			linear := gwEntry(t, gwJSON(t, body), "mcpServers", "linear")
			if !on {
				if linear["url"] != gwUpstreamURL || gwHeader(linear, "Authorization") != "Bearer ${env:LINEAR_TOKEN}" {
					t.Fatalf("flag off cursor changed: %v", linear)
				}
				return
			}
			if linear["url"] != gwWantURL || gwHeader(linear, "Authorization") != "Bearer ${env:CREWSHIP_AGENT_TOKEN}" {
				t.Fatalf("cursor gateway entry = %v", linear)
			}
		}},
	}
}

// TestGatewayV1_AdapterConfigs is the per-adapter golden check, flag off and on.
func TestGatewayV1_AdapterConfigs(t *testing.T) {
	for _, tc := range gwAdapterCases() {
		for _, on := range []bool{false, true} {
			name := tc.name + "/off"
			if on {
				name = tc.name + "/on"
			}
			t.Run(name, func(t *testing.T) {
				c := gwWrite(t, tc.writer, gwRequest("X", on))
				body := gwFile(t, c, tc.path)
				tc.check(t, body, on)
				if on && (strings.Contains(body, "LINEAR_TOKEN") || strings.Contains(body, gwUpstreamURL)) {
					t.Fatalf("flag on: upstream url or upstream ${VAR} still in %s:\n%s", tc.path, body)
				}
			})
		}
	}
}

// TestGatewayV1_BlockedEndpointStillOmitted: the crew allowlist is checked
// against the ORIGINAL upstream host, not the loopback gateway URL.
func TestGatewayV1_BlockedEndpointStillOmitted(t *testing.T) {
	req := gwRequest("X", true)
	req.NetworkMode = "restricted"
	req.AllowedDomains = []string{"example.org"}
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if s.Name == "linear" {
			t.Fatalf("blocked upstream must not be advertised through the gateway: %+v", s)
		}
	}
}

// TestGatewayV1_ClaudePolicySkipsBlockedUpstream: the Claude .mcp.json path
// builds from raw JSON plus mcpConfigPolicyFor, not from normaliseMCPInputs, so
// it must apply the same allowlist. Found on dev1: a server whose upstream was
// off the crew allowlist still got a gateway entry and failed tools/list.
func TestGatewayV1_ClaudePolicySkipsBlockedUpstream(t *testing.T) {
	req := gwRequest("X", true)
	open := mcpConfigPolicyFor(req)
	if _, ok := open.gateway["linear"]; !ok || open.skip["linear"] {
		t.Fatalf("free network: linear must be gateway-routed, got gateway=%v skip=%v", open.gateway, open.skip)
	}
	req.NetworkMode = "restricted"
	req.AllowedDomains = []string{"example.org"}
	p := mcpConfigPolicyFor(req)
	if _, ok := p.gateway["linear"]; ok {
		t.Fatalf("blocked upstream still gateway-routed: %v", p.gateway)
	}
	if !p.skip["linear"] {
		t.Fatalf("blocked upstream not skipped: %v", p.skip)
	}
	out, err := applyMCPConfigPolicyToClaudeJSON(`{"mcpServers":{"linear":{"type":"http","url":"`+gwUpstreamURL+`"}}}`, p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, `"linear"`) {
		t.Fatalf("blocked server still in Claude config: %s", out)
	}
}

// TestGatewayV1_GeminiFirstPartyServersUseAlias: Gemini CLI redacts env vars
// whose name matches /TOKEN/i before expanding MCP headers
// (environmentSanitization.ts NEVER_ALLOWED_NAME_PATTERNS, v0.68.0), so with
// the flag on every ${CREWSHIP_AGENT_TOKEN} in the Gemini config, first-party
// sidecar servers included, uses the GEMINI_CLI_ alias that the sanitizer
// always keeps.
func TestGatewayV1_GeminiFirstPartyServersUseAlias(t *testing.T) {
	for _, on := range []bool{false, true} {
		req := gwRequest("GEMINI_CLI", on)
		req.MemoryEnabled = true
		body := gwFile(t, gwWrite(t, writeMCPGemini, req), ".gemini/settings.json")
		mem := gwEntry(t, gwJSON(t, body), "mcpServers", MemoryMCPServerName)
		want := gwWantAuth
		if on {
			want = gwGeminiAuth
		}
		if got := gwHeader(mem, "Authorization"); got != want {
			t.Fatalf("on=%v memory Authorization = %q, want %q", on, got, want)
		}
		if on && strings.Contains(body, "${CREWSHIP_AGENT_TOKEN}") {
			t.Fatalf("Gemini config still references the redacted name:\n%s", body)
		}
	}
}

// TestGatewayV1_GeminiAliasEnv proves the alias carries the run token's value,
// is exported only for Gemini with the flag on, and survives Gemini's
// sanitizer: GEMINI_CLI_ prefix is exempt before the value and name checks.
func TestGatewayV1_GeminiAliasEnv(t *testing.T) {
	base := []string{"HOME=/crew/runs/x", "CREWSHIP_AGENT_TOKEN=" + gwAgentTokenV2}
	cases := []struct {
		adapter string
		on      bool
		want    bool
	}{
		{"GEMINI_CLI", true, true},
		{"GEMINI_CLI", false, false},
		{"CLAUDE_CODE", true, false},
		{"CODEX", true, false},
	}
	for _, tc := range cases {
		req := AgentRunRequest{CLIAdapter: tc.adapter}
		req.mcpGatewayV1 = tc.on
		got := appendGeminiAgentTokenAlias(append([]string(nil), base...), req)
		has := envHasAssignment(got, geminiAgentTokenAliasEnv, gwAgentTokenV2)
		if has != tc.want {
			t.Fatalf("%s on=%v: alias present=%v, want %v (%q)", tc.adapter, tc.on, has, tc.want, got)
		}
		if !tc.want && len(got) != len(base) {
			t.Fatalf("%s on=%v: env changed: %q", tc.adapter, tc.on, got)
		}
	}
	if !strings.HasPrefix(geminiAgentTokenAliasEnv, "GEMINI_CLI_") {
		t.Fatalf("alias %q must start with GEMINI_CLI_ (exempt from Gemini redaction)", geminiAgentTokenAliasEnv)
	}
	// No run token, no alias (internal auth off).
	req := AgentRunRequest{CLIAdapter: "GEMINI_CLI"}
	req.mcpGatewayV1 = true
	if got := appendGeminiAgentTokenAlias([]string{"HOME=/x"}, req); len(got) != 1 {
		t.Fatalf("alias without a run token: %q", got)
	}
}

// ---- env, OAuth tokens, sidecar input --------------------------------------

// TestGatewayV1_EnvRefsNotFilledForGatewayServers: ${LINEAR_TOKEN} existed only
// to feed the HTTP header; flag on it is not injected into the agent env.
func TestGatewayV1_EnvRefsNotFilledForGatewayServers(t *testing.T) {
	off := injectMCPCredentialEnvVars(gwRequest("CLAUDE_CODE", false), nil, false, covQuietLogger())
	if !envHasAssignment(off, "LINEAR_TOKEN", gwEnvCanary) {
		t.Fatalf("flag off must keep today's env injection, got %q", off)
	}
	on := injectMCPCredentialEnvVars(gwRequest("CLAUDE_CODE", true), nil, false, covQuietLogger())
	if len(on) != 0 {
		t.Fatalf("flag on injected header-only credential env: %q", on)
	}
	if refs := collectRequestMCPEnvRefs(gwRequest("CLAUDE_CODE", true)); refs["LINEAR_TOKEN"] {
		t.Fatalf("flag on: LINEAR_TOKEN still collected as an MCP env ref")
	}
}

// TestGatewayV1_EnvRefsKeptForStdioSharingTheVar: a stdio server that also
// references the variable still gets it (exception path, not gateway).
func TestGatewayV1_EnvRefsKeptForStdioSharingTheVar(t *testing.T) {
	req := gwRequest("CLAUDE_CODE", true)
	req.Credentials[0].AgentDeliveryException = true
	req.MCPServers = append(req.MCPServers, MCPServerConfig{Name: "cli", Transport: "stdio", Command: "/usr/bin/x",
		Env: map[string]string{"TOKEN": "${LINEAR_TOKEN}"}})
	env := injectMCPCredentialEnvVars(req, nil, false, covQuietLogger())
	if !envHasAssignment(env, "LINEAR_TOKEN", gwEnvCanary) {
		t.Fatalf("stdio reference must still be served, got %q", env)
	}
}

// TestGatewayV1_OAuthTokensNotWrittenForGatewayServers: no tokens.json with the
// access token for an HTTP server the gateway serves.
func TestGatewayV1_OAuthTokensNotWrittenForGatewayServers(t *testing.T) {
	for _, on := range []bool{false, true} {
		c := &gwContainer{}
		req := gwRequest("CLAUDE_CODE", on)
		if err := injectMCPOAuthTokensForRun(context.Background(), c, gwContainerID, req, covQuietLogger()); err != nil {
			t.Fatal(err)
		}
		wrote := false
		for _, b := range c.blobs {
			if strings.Contains(gwExpand(b), gwOAuthCanary) {
				wrote = true
			}
		}
		if wrote != !on {
			t.Fatalf("on=%v: tokens.json written=%v", on, wrote)
		}
	}
}

// TestGatewayV1_OAuthTokensStillWrittenForStdio: stdio OAuth servers keep
// today's tokens.json (they have no protected path yet).
func TestGatewayV1_OAuthTokensStillWrittenForStdio(t *testing.T) {
	req := gwRequest("CLAUDE_CODE", true)
	req.MCPServers = append(req.MCPServers, MCPServerConfig{Name: "gdrive", Transport: "stdio", Command: "npx",
		Args: []string{"@x/gdrive"}})
	if got := mcpOAuthTokenServers(req); len(got) != 1 || got[0].Name != "gdrive" {
		t.Fatalf("OAuth token servers = %+v, want only gdrive", got)
	}
}

func gwSidecarInput(t *testing.T, on bool) (map[string]any, string) {
	t.Helper()
	c := &covContainer{}
	err := startSidecarWithOptions(context.Background(), c, "container-abcdef123456", "run-1", nil, nil, nil, nil, nil, nil,
		[]MCPServerConfig{gwLinearServer()}, "fp", covQuietLogger(), sidecarStartOptions{MCPGatewayV1: on})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range c.snapshotScripts() {
		if !strings.Contains(s, "crewship-sidecar") {
			continue
		}
		for _, m := range gwB64RE.FindAllString(s, -1) {
			raw, err := base64.StdEncoding.DecodeString(m)
			if err != nil {
				continue
			}
			var doc map[string]any
			if json.Unmarshal(raw, &doc) == nil && doc["credentials"] != nil || strings.Contains(string(raw), "config_fingerprint") {
				_ = json.Unmarshal(raw, &doc)
				return doc, string(raw)
			}
		}
	}
	t.Fatalf("sidecar input not found")
	return nil, ""
}

// TestGatewayV1_SidecarInput: flag on marks the sidecar input
// mcp_gateway_v1=true and carries no MCP server credentials (the sidecar
// fetches them per agent); flag off keeps today's payload.
func TestGatewayV1_SidecarInput(t *testing.T) {
	doc, raw := gwSidecarInput(t, false)
	if _, ok := doc["mcp_gateway_v1"]; ok || !strings.Contains(raw, gwHTTPCanary) {
		t.Fatalf("flag off sidecar input changed: %s", raw)
	}
	doc, raw = gwSidecarInput(t, true)
	if doc["mcp_gateway_v1"] != true {
		t.Fatalf("flag on: mcp_gateway_v1 missing: %s", raw)
	}
	if strings.Contains(raw, gwHTTPCanary) || strings.Contains(raw, `"mcp_servers"`) {
		t.Fatalf("flag on: MCP servers/credentials still pushed to sidecar: %s", raw)
	}
}

// ---- fingerprint -----------------------------------------------------------

// TestGatewayV1_FingerprintIncludesMCPServers: flag on, a binding change
// (server added, endpoint, disabled tools) or a credential rotation moves the
// sidecar config fingerprint; flag off it is today's credential-only value.
func TestGatewayV1_FingerprintIncludesMCPServers(t *testing.T) {
	const key = "master-internal-token"
	creds := []Credential{{ID: "c1", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-x", Type: "API_KEY"}}
	base := sidecarConfigFingerprint(key, creds)
	fp := func(on bool, servers ...MCPServerConfig) string {
		o := &Orchestrator{}
		req := AgentRunRequest{ContainerID: "ctr", AgentID: "a1", Credentials: creds, MCPServers: servers}
		req.mcpGatewayV1 = on
		return o.mcpGatewaySidecarFingerprint(key, base, req, true)
	}
	if got := fp(false, gwLinearServer()); got != base {
		t.Fatalf("flag off fingerprint changed: %q != %q", got, base)
	}
	ref := fp(true, gwLinearServer())
	if ref == base || ref == "" {
		t.Fatalf("flag on fingerprint must differ from credential-only, got %q", ref)
	}
	if strings.Contains(ref, gwHTTPCanary) {
		t.Fatal("fingerprint contains the credential")
	}
	rotated := gwLinearServer()
	rotated.Credential.PlainValue = "rotated"
	moved := gwLinearServer()
	moved.Endpoint = "https://mcp.linear.app/v2"
	tools := gwLinearServer()
	tools.DisabledTools = nil
	added := MCPServerConfig{ID: "srv_n", Name: "notion", Transport: "http", Endpoint: "https://n.example/mcp"}
	for name, got := range map[string]string{
		"rotation":       fp(true, rotated),
		"endpoint":       fp(true, moved),
		"disabled_tools": fp(true, tools),
		"added":          fp(true, gwLinearServer(), added),
		"none":           fp(true),
	} {
		if got == ref {
			t.Errorf("%s did not move the fingerprint", name)
		}
	}
	if fp(true, added, gwLinearServer()) != fp(true, gwLinearServer(), added) {
		t.Error("fingerprint depends on server order")
	}
	if sidecarConfigFingerprint("", creds) == "" && (&Orchestrator{}).mcpGatewaySidecarFingerprint("", "", AgentRunRequest{}, true) != "" {
		t.Error("no key must stay no fingerprint")
	}
}

// TestGatewayV1_FingerprintUnionAcrossCrewMembers: the sidecar is shared by
// the crew while MCP bindings are per agent. Without a crew union every
// alternating member would restart the shared sidecar (the #1160 thrash).
func TestGatewayV1_FingerprintUnionAcrossCrewMembers(t *testing.T) {
	const key = "k"
	o := &Orchestrator{}
	run := func(agent string, servers ...MCPServerConfig) string {
		req := AgentRunRequest{ContainerID: "ctr", AgentID: agent, MCPServers: servers}
		req.mcpGatewayV1 = true
		return o.mcpGatewaySidecarFingerprint(key, "base", req, true)
	}
	other := MCPServerConfig{ID: "srv_n", Name: "notion", Transport: "http", Endpoint: "https://n.example/mcp"}
	run("a", gwLinearServer())
	ab := run("b", other)
	if again := run("a", gwLinearServer()); again != ab {
		t.Fatalf("alternating members moved the fingerprint: %q then %q", ab, again)
	}
	// A read-only peek (mooring check) sees the same value without recording.
	req := AgentRunRequest{ContainerID: "ctr", AgentID: "a", MCPServers: []MCPServerConfig{gwLinearServer()}}
	req.mcpGatewayV1 = true
	if peek := o.mcpGatewaySidecarFingerprint(key, "base", req, false); peek != ab {
		t.Fatalf("peek = %q, want %q", peek, ab)
	}
}

// ---- stdio classification --------------------------------------------------

func gwStdioRequest(deliveryV2, exception bool, sensitivity string) AgentRunRequest {
	req := AgentRunRequest{
		AgentSlug: gwAgentSlug, RunID: gwRunID, CLIAdapter: "CODEX",
		MCPServers: []MCPServerConfig{{
			ID: "srv_gh", Name: "github", Transport: "stdio", Command: devcontainer.GitHubMCPServerPath,
			Args: []string{"stdio"}, Env: map[string]string{"GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}"},
		}},
		Credentials: []Credential{{ID: "cred-gh", EnvVarName: "GITHUB_TOKEN", PlainValue: gwStdioCanary, Type: "API_KEY",
			Sensitivity: sensitivity, AgentDeliveryException: exception}},
	}
	req.mcpGatewayV1 = true
	req.credDeliveryV2 = deliveryV2
	return req
}

// TestGatewayV1_StdioDecide covers the stdio classification matrix: every
// credential a stdio MCP server would receive is passed through
// creddelivery.Decide(ConsumerStdioMCP) first.
func TestGatewayV1_StdioDecide(t *testing.T) {
	cases := []struct {
		name        string
		deliveryV2  bool
		exception   bool
		sensitivity string
		wantFinding bool
		wantSkip    bool
		wantReason  string
	}{
		{"v2 off, no exception: warn only", false, false, "", true, false, creddelivery.ReasonNoProtectedPath},
		{"v2 on, no exception: server skipped", true, false, "", true, true, creddelivery.ReasonNoProtectedPath},
		{"v2 on, admin exception: delivered", true, true, "", false, false, ""},
		{"v2 off, SEALED: always enforced", false, true, creddelivery.SensitivitySealed, true, true, creddelivery.ReasonSealedAgent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := gwStdioRequest(tc.deliveryV2, tc.exception, tc.sensitivity)
			findings := classifyStdioMCPCredentials(req)
			if (len(findings) > 0) != tc.wantFinding {
				t.Fatalf("findings = %+v, want finding=%v", findings, tc.wantFinding)
			}
			if tc.wantFinding {
				f := findings[0]
				if f.Server != "github" || f.CredentialID != "cred-gh" || f.Decision.Reason != tc.wantReason || f.Enforced != tc.wantSkip {
					t.Fatalf("finding = %+v", f)
				}
			}
			specs, err := normaliseMCPInputs(req)
			if err != nil {
				t.Fatal(err)
			}
			kept := false
			for _, s := range specs {
				kept = kept || s.Name == "github"
			}
			if kept == tc.wantSkip {
				t.Fatalf("github kept=%v, want skip=%v", kept, tc.wantSkip)
			}
			env := injectMCPCredentialEnvVars(req, nil, false, covQuietLogger())
			if envHasAssignment(env, "GITHUB_TOKEN", gwStdioCanary) == tc.wantSkip {
				t.Fatalf("env injection does not follow the decision: %q", env)
			}
		})
	}
}

// TestGatewayV1_StdioDecide_LegacyCredential: the legacy table credential a
// stdio server carries (Credential.PlainValue → env in .mcp.json) is
// classified with its own metadata.
func TestGatewayV1_StdioDecide_LegacyCredential(t *testing.T) {
	req := AgentRunRequest{AgentSlug: gwAgentSlug, RunID: gwRunID, MCPServers: []MCPServerConfig{{
		Name: "db", Transport: "stdio", Command: "/usr/bin/db-mcp",
		Credential: &MCPCredential{PlainValue: gwStdioCanary, Type: "bearer", Header: "DB_TOKEN",
			CredentialID: "cred-db", CredentialType: "SECRET"},
	}}}
	req.mcpGatewayV1 = true
	req.credDeliveryV2 = true
	findings := classifyStdioMCPCredentials(req)
	if len(findings) != 1 || !findings[0].Enforced || findings[0].CredentialID != "cred-db" {
		t.Fatalf("findings = %+v", findings)
	}
	c := gwWrite(t, writeMCPClaude, req)
	for _, b := range c.blobs {
		if strings.Contains(gwExpand(b), gwStdioCanary) {
			t.Fatalf("refused stdio credential written to .mcp.json")
		}
	}
	if _, ok := gwClaudeDoc(t, c)["db"]; ok {
		t.Fatal("refused stdio server must be skipped")
	}
}

// TestGatewayV1_StdioDecide_BothFlagsOff: with both rollout flags off nothing
// is classified (today's behaviour).
func TestGatewayV1_StdioDecide_BothFlagsOff(t *testing.T) {
	req := gwStdioRequest(false, false, "")
	req.mcpGatewayV1 = false
	if f := classifyStdioMCPCredentials(req); len(f) != 0 {
		t.Fatalf("flags off must not classify, got %+v", f)
	}
}

// TestGatewayV1_StdioFindingJournaled: a refused stdio credential produces a
// run MCP-environment warning (the #5787 mechanism) naming the server and the
// reason, never the value.
func TestGatewayV1_StdioFindingJournaled(t *testing.T) {
	rec := &covJournal{}
	o := &Orchestrator{logger: covQuietLogger(), journal: rec}
	req := gwStdioRequest(true, false, "")
	o.reportStdioMCPCredentialFindings(context.Background(), req)
	if len(rec.entries) != 1 {
		t.Fatalf("journal entries = %d, want 1", len(rec.entries))
	}
	e := rec.entries[0]
	blob, _ := json.Marshal(e)
	if e.Severity != "warn" || !strings.Contains(e.Summary, "github") || strings.Contains(string(blob), gwStdioCanary) {
		t.Fatalf("entry = %s", blob)
	}
	if e.Payload["reason"] != "stdio_mcp_credential_refused" || e.Payload["decision_reason"] != creddelivery.ReasonNoProtectedPath {
		t.Fatalf("payload = %v", e.Payload)
	}
}

// ---- canary (G-01) ---------------------------------------------------------

// TestGatewayV1_Canary_NoUpstreamCredentialReachesAgent is the G-01 canary:
// with the flag on, no MCP upstream credential value appears in any file an
// adapter writes, any OAuth tokens.json, the agent env slice, or the sidecar
// boot payload. The per-run agent token is the only bearer the agent holds.
func TestGatewayV1_Canary_NoUpstreamCredentialReachesAgent(t *testing.T) {
	canaries := []string{gwHTTPCanary, gwEnvCanary, gwOAuthCanary}
	writers := map[string]func(context.Context, provider.ContainerProvider, string, AgentRunRequest, string, *slog.Logger) error{
		"CLAUDE_CODE": writeMCPClaude, "CODEX": writeMCPCodex, "GEMINI_CLI": writeMCPGemini,
		"OPENCODE": writeMCPOpenCode, "DROID": writeMCPDroid, "CURSOR": writeMCPCursor,
	}
	for adapter, writer := range writers {
		t.Run(adapter, func(t *testing.T) {
			req := gwRequest(adapter, true)
			c := gwWrite(t, writer, req)
			if err := injectMCPOAuthTokensForRun(context.Background(), c, gwContainerID, req, covQuietLogger()); err != nil {
				t.Fatal(err)
			}
			env := injectMCPCredentialEnvVars(req, []string{"CREWSHIP_AGENT_TOKEN=" + gwAgentTokenV2}, false, covQuietLogger())
			env = appendGeminiAgentTokenAlias(env, req)
			haystack := []string{strings.Join(env, "\n")}
			for _, b := range c.blobs {
				haystack = append(haystack, gwExpand(b))
			}
			for _, w := range c.calls {
				haystack = append(haystack, w.body)
			}
			_, sidecarRaw := gwSidecarInput(t, true)
			haystack = append(haystack, sidecarRaw)
			for _, h := range haystack {
				for _, canary := range canaries {
					if strings.Contains(h, canary) {
						t.Fatalf("canary %s reached the agent side:\n%s", canary, h)
					}
				}
			}
			// Positive control: the same harness finds the canaries with the flag off.
			off := gwRequest(adapter, false)
			offEnv := injectMCPCredentialEnvVars(off, nil, false, covQuietLogger())
			if !envHasAssignment(offEnv, "LINEAR_TOKEN", gwEnvCanary) {
				t.Fatal("positive control failed: flag off no longer injects the env canary")
			}
		})
	}
}
