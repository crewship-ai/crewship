package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider"
)

func setupClaudeConfig(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	agentSlug, runID string,
	logger *slog.Logger,
) error {
	// E0: this run's own HOME, so two runs of one agent no longer share a
	// .claude.json (and the onboarding/subscription flags in it).
	homeDir := agentHomeDir(agentSlug, runID)
	script := fmt.Sprintf(`mkdir -p %s/.claude && `+
		`cat > %s/.claude.json << 'CFGEOF'
{"hasCompletedOnboarding":true,"hasAvailableSubscription":true,"autoUpdates":false}
CFGEOF
chmod 600 %s/.claude.json`, homeDir, homeDir, homeDir)

	cfg := provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", script},
		User:        "1001:1001",
	}

	if err := runOrBatch(ctx, container, preflightStepClaudeConfig, cfg); err != nil {
		return fmt.Errorf("write claude config: %w", err)
	}

	logger.Debug("claude config injected (no credentials on disk)", "container_id", shortID(containerID))
	return nil
}

// setupMCPConfig writes the MCP server configuration file into the container
// so Claude Code can discover external tools via --mcp-config flag.
//
// Primary path: merge crew + agent raw .mcp.json configs. Credentials stay as
// ${VAR} references — Claude Code expands them from the container env vars.
//
// Fallback path: build from resolved MCPServerConfig entries (legacy per-binding model
// where credentials are decrypted and injected into the JSON).
func setupMCPConfig(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	agentSlug, runID string,
	crewMCPJSON string,
	agentMCPJSON string,
	servers []MCPServerConfig,
	gridCraftRead bool,
	logger *slog.Logger,
) error {
	return setupMCPConfigWithPolicy(ctx, container, containerID, agentSlug, runID, crewMCPJSON, agentMCPJSON,
		servers, gridCraftRead, logger, mcpConfigPolicy{})
}

// mcpConfigPolicy is the credentials-v2 part of the Claude MCP config: the
// gateway-routed servers (flag MCPGatewayV1) and the stdio servers refused by
// creddelivery.Decide. The zero value is today's behaviour.
type mcpConfigPolicy struct {
	gatewayV1 bool
	gateway   map[string]MCPServerConfig
	skip      map[string]bool
}

func mcpConfigPolicyFor(req AgentRunRequest) mcpConfigPolicy {
	p := mcpConfigPolicy{gatewayV1: req.mcpGatewayV1, gateway: mcpGatewayServers(req)}
	// A gateway server whose upstream host is off the crew allowlist is left
	// out of the Claude config, as the other adapters' writers do
	// (resolveMCPSpecs): the gateway would refuse every call, so the entry
	// would only hand the agent a server that errors on tools/list.
	for name, srv := range p.gateway {
		if host, blocked := mcpEndpointBlocked(req, mcpSpec{Name: name, URL: srv.Endpoint}); blocked {
			slog.Default().Info("MCP server omitted from the agent config: its endpoint host is not on the crew allowlist",
				"agent_slug", req.AgentSlug, "server", name, "host", host,
				"hint", "add the host to the crew's allowed domains, or remove the server from the crew")
			delete(p.gateway, name)
			if p.skip == nil {
				p.skip = map[string]bool{}
			}
			p.skip[name] = true
		}
	}
	for _, f := range classifyStdioMCPCredentials(req) {
		if f.Enforced {
			if p.skip == nil {
				p.skip = map[string]bool{}
			}
			p.skip[f.Server] = true
		}
	}
	return p
}

func setupMCPConfigWithPolicy(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	agentSlug, runID string,
	crewMCPJSON string,
	agentMCPJSON string,
	servers []MCPServerConfig,
	gridCraftRead bool,
	logger *slog.Logger,
	policy mcpConfigPolicy,
) error {
	if len(policy.skip) > 0 {
		kept := make([]MCPServerConfig, 0, len(servers))
		for _, s := range servers {
			if !policy.skip[s.Name] {
				kept = append(kept, s)
			}
		}
		servers = kept
	}
	var mcpJSON string
	hadMCPInput := crewMCPJSON != "" || agentMCPJSON != "" || len(servers) > 0

	// Primary path: raw JSON configs from crew/agent DB fields
	usedPrimaryPath := false
	if crewMCPJSON != "" || agentMCPJSON != "" {
		usedPrimaryPath = true
		merged, err := mergeMCPConfigs(crewMCPJSON, agentMCPJSON)
		if err != nil {
			return fmt.Errorf("merge MCP configs: %w", err)
		}
		// Check if any stdio servers in merged config require npx/npm.
		// If all servers are filtered out, filtered will be "" and we skip
		// writing the config file entirely (do not fall through to legacy).
		filtered, _ := filterMergedMCPConfigNpx(ctx, container, containerID, merged, logger)
		mcpJSON = filtered
	}

	// Fallback: legacy per-binding model (only when primary path was not used)
	if !usedPrimaryPath && mcpJSON == "" && len(servers) > 0 {
		servers = filterNpxServers(ctx, container, containerID, servers, logger)

		var err error
		if policy.gatewayV1 {
			mcpJSON, err = buildMCPConfigGateway(servers)
		} else {
			mcpJSON, err = buildMCPConfig(servers)
		}
		if err != nil {
			return fmt.Errorf("build MCP config: %w", err)
		}
	}

	// Credentials v2: gateway entries replace same-name raw entries and are
	// added for table servers the raw JSON does not name; refused stdio
	// servers are dropped from the raw JSON too.
	if len(policy.gateway) > 0 || len(policy.skip) > 0 {
		var err error
		mcpJSON, err = applyMCPConfigPolicyToClaudeJSON(mcpJSON, policy)
		if err != nil {
			return fmt.Errorf("apply MCP gateway policy: %w", err)
		}
	}

	if mcpJSON == "" {
		// No user/crew MCP input AND no resolved bindings: start from an
		// empty document so the memory injection step below has something
		// to add to. Pre-PR-A this early-returned when !hadMCPInput, but
		// PR-A F1 needs every Claude run to land at least the
		// crewship-memory server so the model gets native memory.* tool
		// calls regardless of whether the operator wired any other MCP
		// servers — short-circuiting here would silently skip the
		// guaranteed-on memory surface.
		mcpJSON = `{"mcpServers":{}}`
		_ = hadMCPInput
	}

	// PR-A F1: auto-inject the sidecar-hosted memory MCP server into the
	// final Claude .mcp.json. Safe even when the operator declared
	// crewship-memory themselves — injectMemoryMCPIntoClaudeJSON is a
	// no-op in that case (the user entry wins, see injectMemoryMCP).
	if injected, err := injectMemoryMCPIntoClaudeJSON(mcpJSON, agentSlug, memorySinkReady(ctx, container, containerID)); err == nil {
		mcpJSON = injected
	} else if logger != nil {
		// Don't fail the whole run — the model can still operate without
		// memory tools; just log so an operator inspecting startup sees the
		// degradation.
		logger.Warn("memory MCP injection failed; agent will have no memory tools", "error", err)
	}

	// Auto-inject the sidecar-hosted routine-authoring MCP server (save_routine
	// / list_routines) so the model authors routines as native tool calls
	// instead of shelling out to curl /pipelines/save. No-op if the operator
	// already declared a server named "crewship-routines".
	if injected, err := injectRoutinesMCPIntoClaudeJSON(mcpJSON); err == nil {
		mcpJSON = injected
	} else if logger != nil {
		logger.Warn("routines MCP injection failed; agent will have no save_routine tool", "error", err)
	}

	// Auto-inject the sidecar-hosted notification MCP server (notify_send /
	// list_notification_channels) so the agent can reach a human on a channel
	// it has been paired with. No-op if the operator already declared a
	// server named "crewship-notify".
	if injected, err := injectNotifyMCPIntoClaudeJSON(mcpJSON); err == nil {
		mcpJSON = injected
	} else if logger != nil {
		logger.Warn("notify MCP injection failed; agent will have no notify_send tool", "error", err)
	}

	if injected, err := injectIssuesMCPIntoClaudeJSON(mcpJSON); err == nil {
		mcpJSON = injected
	} else if logger != nil {
		logger.Warn("issues MCP injection failed; agent will use HTTP issue tools", "error", err)
	}

	if gridCraftRead {
		var err error
		mcpJSON, err = injectGridCraftMCPIntoClaudeJSON(mcpJSON)
		if err != nil {
			return fmt.Errorf("inject GridCraft MCP: %w", err)
		}
	}
	homeDir := agentHomeDir(agentSlug, runID)
	// Write config file (600 perms, owned by agent user).
	// Use base64 encoding to prevent shell injection if mcpJSON contains
	// the heredoc delimiter or other special characters.
	mcpB64 := base64.StdEncoding.EncodeToString([]byte(mcpJSON))
	script := fmt.Sprintf("echo '%s' | base64 -d > %s/.mcp.json && chmod 600 %s/.mcp.json",
		mcpB64, homeDir, homeDir)

	cfg := provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", script},
		User:        "1001:1001",
	}
	if err := runOrBatch(ctx, container, preflightStepMCPConfig, cfg); err != nil {
		return fmt.Errorf("write MCP config: %w", err)
	}

	logger.Debug("MCP config injected", "container_id", shortID(containerID))
	return nil
}

// applyMCPConfigPolicyToClaudeJSON rewrites a Claude .mcp.json document
// under the credentials-v2 policy. Empty input starts an empty document.
func applyMCPConfigPolicyToClaudeJSON(in string, policy mcpConfigPolicy) (string, error) {
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if in != "" {
		if err := json.Unmarshal([]byte(in), &doc); err != nil {
			return "", err
		}
	}
	if doc.MCPServers == nil {
		doc.MCPServers = map[string]json.RawMessage{}
	}
	for name := range policy.skip {
		delete(doc.MCPServers, name)
	}
	for name, srv := range policy.gateway {
		b, err := json.Marshal(gatewayClaudeEntry(srv))
		if err != nil {
			return "", err
		}
		doc.MCPServers[name] = b
	}
	if len(doc.MCPServers) == 0 {
		return "", nil
	}
	out, err := json.Marshal(map[string]any{"mcpServers": doc.MCPServers})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// injectMCPOAuthTokensForRun is the run-path entry: under the credentials-v2
// flags, gateway-routed servers (and refused stdio servers) get no tokens.json
// with the access token — the gateway presents it upstream.
func injectMCPOAuthTokensForRun(ctx context.Context, container provider.ContainerProvider, containerID string, req AgentRunRequest, logger *slog.Logger) error {
	return injectMCPOAuthTokens(ctx, container, containerID, req.AgentSlug, req.RunID, mcpOAuthTokenServers(req), gatedMCPOAuthTokenCredentials(req), logger)
}

// injectMCPOAuthTokens writes tokens.json files into the container for MCP
// servers that use OAUTH2 credentials.  This allows MCP servers (which expect
// local token files) to use tokens obtained through Crewship's OAuth flow
// without requiring the user to re-authenticate inside the container.
//
// Supports multiple OAuth MCP servers — each gets its own token from the
// matching _OAUTH_ACCESS_TOKEN:<credID> credential.
func injectMCPOAuthTokens(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID, agentSlug, runID string,
	mcpServers []MCPServerConfig,
	credentials []Credential,
	logger *slog.Logger,
) error {
	// Group OAuth access tokens by credential ID.
	oauthTokens := make(map[string]string) // credID → plaintext access token
	for _, c := range credentials {
		if strings.HasPrefix(c.EnvVarName, "_OAUTH_ACCESS_TOKEN:") && c.PlainValue != "" {
			credID := strings.TrimPrefix(c.EnvVarName, "_OAUTH_ACCESS_TOKEN:")
			oauthTokens[credID] = c.PlainValue
		}
	}
	if len(oauthTokens) == 0 {
		return nil
	}

	// Build a map: credential ID → which servers use it (via OAUTH2 credential refs).
	credForServer := make(map[string]string) // serverName → credID
	for _, c := range credentials {
		if c.Type == "OAUTH2" && !strings.HasPrefix(c.EnvVarName, "_OAUTH_ACCESS_TOKEN:") {
			// This is a CLIENT_ID or CLIENT_SECRET ref — find which server uses it.
			// Match only exact env var references: "${ENV_VAR_NAME}" or literal "ENV_VAR_NAME".
			for _, srv := range mcpServers {
				for _, v := range srv.Env {
					if v == c.EnvVarName || v == "${"+c.EnvVarName+"}" {
						credForServer[srv.Name] = c.ID
					}
				}
			}
		}
	}

	// E0: MCP OAuth token files are per RUN. They are the clearest case for
	// it — a refresh performed by one run used to overwrite the token file
	// the other run's CLI was still authenticating with.
	homeDir := agentHomeDir(agentSlug, runID)

	for _, srv := range mcpServers {
		if srv.Name == "" {
			continue
		}

		// Find the access token for this server.
		var accessToken string
		if credID, ok := credForServer[srv.Name]; ok {
			accessToken = oauthTokens[credID]
		}
		// Fallback: only use an unambiguous token when exactly one OAuth credential exists.
		if accessToken == "" && len(oauthTokens) == 1 {
			for _, tok := range oauthTokens {
				accessToken = tok
			}
		}
		if accessToken == "" {
			continue
		}

		// Derive config dir name from npm package args.
		configDirName := sanitizeMCPName(srv.Name)
		for _, arg := range srv.Args {
			if strings.Contains(arg, "/") || strings.HasPrefix(arg, "@") {
				parts := strings.Split(arg, "/")
				configDirName = sanitizeMCPName(parts[len(parts)-1])
			}
		}

		// Write tokens to BOTH the package-name dir and the server-name dir,
		// since different MCP servers look in different locations.
		srvNameSafe := sanitizeMCPName(srv.Name)
		tokenPaths := []string{
			path.Join(homeDir, ".config", configDirName, "tokens.json"),
		}
		if configDirName != srvNameSafe {
			tokenPaths = append(tokenPaths, path.Join(homeDir, ".config", srvNameSafe, "tokens.json"))
		}

		// Standard OAuth token file format — compatible with most MCP servers.
		tokensJSON, _ := json.Marshal(map[string]interface{}{
			"access_token": accessToken,
			"token_type":   "Bearer",
			"expiry_date":  9999999999999,
		})

		tokB64 := base64.StdEncoding.EncodeToString(tokensJSON)

		for _, tp := range tokenPaths {
			dir := path.Dir(tp)
			// Use shell-safe quoting to prevent injection via crafted server names.
			script := fmt.Sprintf(
				"mkdir -p '%s' && printf '%%s' '%s' | base64 -d > '%s' && chmod 600 '%s'",
				shellEscape(dir), tokB64, shellEscape(tp), shellEscape(tp),
			)
			cfg := provider.ExecConfig{
				ContainerID: containerID,
				Cmd:         []string{"sh", "-c", script},
				User:        "1001:1001",
			}
			// #1646: this loop was one to two execs PER OAuth MCP server.
			if err := runOrBatch(ctx, container, "mcp-oauth:"+tp, cfg); err != nil {
				logger.Warn("write MCP OAuth tokens", "server", srv.Name, "path", tp, "error", err)
				continue
			}
			logger.Debug("MCP OAuth tokens injected", "server", srv.Name, "path", tp)
		}
	}

	return nil
}

// mcpNameUnsafeRE matches characters that must be stripped from MCP server/package
// names. Hoisted to package level so it compiles once at init, not per call.

// setupSystemPromptFiles dispatches to the adapter's SetupSystemPrompt method.
// Each adapter knows whether it needs to drop AGENTS.md / .cursor/rules /
// CLAUDE.md into the working directory or whether it accepts the system prompt
// via a CLI flag (Claude Code, Gemini). Kept as a free function so the call
// site in orchestrator_run.go does not need to look up the adapter itself.
func setupSystemPromptFiles(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	return getAdapter(req.CLIAdapter).SetupSystemPrompt(ctx, container, containerID, req, workDir, logger)
}
