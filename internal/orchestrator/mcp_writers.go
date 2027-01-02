package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"net/url"

	"github.com/crewship-ai/crewship/internal/egressallow"
	"github.com/crewship-ai/crewship/internal/provider"
)

// envRefRE matches ${VAR} (curly form) or $VAR (bare form) anywhere in a
// string. Used by translateEnvRefsToOpenCode so substrings like
// "Bearer ${LINEAR_TOKEN}" get rewritten to "Bearer {env:LINEAR_TOKEN}".
var envRefRE = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// mcpSpec is the orchestrator-internal canonical form for an MCP server,
// produced by normaliseMCPInputs from the crew/agent JSON blobs +
// req.MCPServers list. Each per-CLI WriteMCPConfig consumes []mcpSpec and
// re-serialises it into that CLI's expected schema.
//
// We model both stdio (command/args/env) and remote (url/headers) transports
// in one struct because most CLIs key the discriminator by which fields are
// populated rather than an explicit "type" — by carrying both we let each
// adapter pick the convention its CLI expects.
type mcpSpec struct {
	Name      string
	Command   string            // stdio: binary to spawn
	Args      []string          // stdio: command arguments
	Env       map[string]string // stdio: env vars (values may be ${VAR} refs)
	URL       string            // remote: HTTP/SSE endpoint
	Headers   map[string]string // remote: extra HTTP headers
	Transport string            // explicit transport hint when known: "stdio" | "http" | "sse"
}

// normaliseMCPInputs flattens the three MCP sources we accept on
// AgentRunRequest into a sorted []mcpSpec. Order: raw JSON wins over the
// resolved server list (matches the precedence in the legacy setupMCPConfig).
// Empty inputs return nil + nil error so adapters can early-exit.
func normaliseMCPInputs(req AgentRunRequest) ([]mcpSpec, error) {
	merged := req.CrewMCPConfigJSON
	if req.AgentMCPConfigJSON != "" {
		var err error
		merged, err = mergeMCPConfigs(req.CrewMCPConfigJSON, req.AgentMCPConfigJSON)
		if err != nil {
			return nil, fmt.Errorf("merge MCP configs: %w", err)
		}
	}

	specs := make(map[string]mcpSpec)

	if merged != "" {
		var raw struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(merged), &raw); err != nil {
			return nil, fmt.Errorf("unmarshal merged MCP JSON: %w", err)
		}
		for name, blob := range raw.MCPServers {
			s, err := parseMCPServerJSON(name, blob)
			if err != nil {
				return nil, err
			}
			specs[name] = s
		}
	}

	// The servers of the integration tables. A raw entry of the same name is
	// here only if it may take the integration's place (the API server leaves
	// the others out), so it wins.
	for _, srv := range req.MCPServers {
		if srv.Name == "" {
			continue
		}
		if _, exists := specs[srv.Name]; exists {
			continue
		}
		specs[srv.Name] = mcpSpec{
			Name:      srv.Name,
			Command:   srv.Command,
			Args:      srv.Args,
			Env:       srv.Env,
			URL:       srv.Endpoint,
			Transport: srv.Transport,
		}
	}

	// Credentials v2: a gateway-routed table server replaces any raw entry
	// of the same name (so a raw "Bearer ${LINEAR_TOKEN}" cannot bypass the
	// gateway), and a stdio server refused by creddelivery.Decide is skipped.
	// Both are no-ops with the rollout flags off.
	gateway := mcpGatewayServers(req)
	for name, srv := range gateway {
		specs[name] = gatewayMCPSpec(srv)
	}
	for _, f := range classifyStdioMCPCredentials(req) {
		if f.Enforced {
			delete(specs, f.Server)
		}
	}

	if len(specs) == 0 {
		return nil, nil
	}

	out := make([]mcpSpec, 0, len(specs))
	for _, s := range specs {
		// The crew allowlist applies to the upstream the gateway will dial,
		// not to the loopback gateway URL the CLI sees.
		check := s
		if srv, ok := gateway[s.Name]; ok {
			check.URL = srv.Endpoint
		}
		if host, blocked := mcpEndpointBlocked(req, check); blocked {
			// The sidecar already refuses this server ("MCP server endpoint
			// blocked by crew network policy, not connecting"), so writing it
			// into the CLI's config only tells the CLI to dial a host the
			// container proxy will refuse. Codex retries three times per run
			// and logs a fatal transport error each time, which reads in the
			// agent's output like a Crewship failure rather than a crew
			// network policy doing its job (#2428). Dropping it here fixes
			// that for every adapter at once.
			slog.Default().Info("MCP server omitted from the agent config: its endpoint host is not on the crew allowlist",
				"agent_slug", req.AgentSlug, "server", s.Name, "host", host,
				"hint", "add the host to the crew's allowed domains, or remove the server from the crew")
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// mcpEndpointBlocked mirrors the sidecar gateway's endpointAllowed
// (internal/sidecar/mcp_gateway.go) on the orchestrator side, so the config we
// write and the connections the sidecar makes agree about which servers exist.
// A stdio server has no endpoint to check; free mode gates nothing.
func mcpEndpointBlocked(req AgentRunRequest, s mcpSpec) (string, bool) {
	if s.URL == "" || req.NetworkMode != "restricted" {
		return "", false
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" {
		return s.URL, true
	}
	if egressallow.NewDomainAllowlist(req.AllowedDomains).IsAllowed(u.Host) {
		return "", false
	}
	return u.Host, true
}

// parseMCPServerJSON extracts our canonical form from one Claude-style
// .mcp.json server entry. Field-name accommodation for forward compat:
// command/url/httpUrl all coexist in the wild depending on which CLI's
// config flavour someone copy-pasted from. Returns an error so the caller
// can log + skip a malformed entry instead of silently producing an empty
// mcpSpec that downstream writers would render as broken or no-op config.
func parseMCPServerJSON(name string, blob json.RawMessage) (mcpSpec, error) {
	var raw struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
		URL     string            `json:"url"`
		HTTPURL string            `json:"httpUrl"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(blob, &raw); err != nil {
		return mcpSpec{Name: name}, fmt.Errorf("malformed MCP server %q: %w", name, err)
	}

	url := raw.URL
	if url == "" {
		url = raw.HTTPURL
	}
	transport := raw.Type
	if transport == "" {
		if raw.Command != "" {
			transport = "stdio"
		} else if url != "" {
			transport = "http"
		}
	}
	return mcpSpec{
		Name:      name,
		Command:   raw.Command,
		Args:      raw.Args,
		Env:       raw.Env,
		URL:       url,
		Headers:   raw.Headers,
		Transport: transport,
	}, nil
}

// writeMCPClaude writes /crew/agents/<slug>/.mcp.json — the format the
// existing setupMCPConfig already produces. We delegate to that function so
// the existing npx-filtering, OAuth-token-injection, and credential-env
// expansion all keep working without duplication.
func writeMCPClaude(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	_ string,
	logger *slog.Logger,
) error {
	if req.mooringDocumentTools || req.nativeCraftTools {
		return writeMooringDocumentMCP(ctx, container, containerID, req)
	}
	return setupMCPConfigWithPolicy(req.sidecarContext(ctx), container, containerID, req.AgentSlug, req.RunID,
		req.CrewMCPConfigJSON, req.AgentMCPConfigJSON, req.MCPServers, req.GridCraftMCPRead, logger,
		mcpConfigPolicyFor(req))
}

// writeMCPCursor writes <workdir>/.cursor/mcp.json. Cursor reuses Anthropic's
// schema for fields (mcpServers map + command/args/env or url/headers) BUT
// uses ${env:VAR} (NOT ${VAR}) for env-var interpolation. We translate the
// canonical ${VAR} form in env + headers values into Cursor's syntax so user
// configs written in the standard form still resolve at runtime.
//
// Headless MCP works in --print mode when paired with cursor-agent's
// --approve-mcps flag (set by adapter_cursor.go BuildCommand when any MCP
// source is configured) — a non-obvious requirement that several community
// forum threads (#143045, #148397) called out as "MCP doesn't work in CLI".
//
// PR-A F1 NOTE: this writer is currently unreachable (adapter_cursor.go
// SupportsMCP returns false) so we DO NOT inject the crewship-memory
// server here — doing so would mislead operators flipping SupportsMCP=true
// into believing memory works in Cursor headless when it does not. The
// moment headless MCP is fixed upstream, flip SupportsMCP AND add an
// injectMemoryMCP call here in lockstep.
func writeMCPCursor(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	specs, err := normaliseMCPInputs(req)
	if err != nil || len(specs) == 0 {
		return err
	}
	out := struct {
		MCPServers map[string]any `json:"mcpServers"`
	}{MCPServers: map[string]any{}}
	for _, s := range specs {
		entry := anthropicShapeServer(s)
		// Translate ${VAR} → ${env:VAR} in env + headers values so Cursor
		// expands them at runtime instead of seeing the literal token.
		if envMap, ok := entry["env"].(map[string]string); ok {
			entry["env"] = translateEnvRefsToCursor(envMap)
		}
		if hdrMap, ok := entry["headers"].(map[string]string); ok {
			entry["headers"] = translateEnvRefsToCursor(hdrMap)
		}
		out.MCPServers[s.Name] = entry
	}
	body, _ := json.MarshalIndent(out, "", "  ")
	return writeFileViaContainer(ctx, container, containerID, workDir, ".cursor/mcp.json", string(body), containerFileSecret, logger)
}

// translateEnvRefsToCursor rewrites ${VAR} and $VAR placeholders to Cursor's
// ${env:VAR} syntax — including substrings inside header values like
// "Bearer ${LINEAR_TOKEN}" which is the dominant real-world case.
// translateEnvRefsToOpenCode's existing test coverage is mirrored.
func translateEnvRefsToCursor(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = envRefRE.ReplaceAllStringFunc(v, func(match string) string {
			parts := envRefRE.FindStringSubmatch(match)
			name := parts[1]
			if name == "" {
				name = parts[2]
			}
			return "${env:" + name + "}"
		})
	}
	return out
}

// writeMCPDroid writes <workdir>/.factory/mcp.json. Schema is again Anthropic-
// compatible mcpServers map; Droid additionally requires an explicit "type"
// discriminator (stdio | http).
func writeMCPDroid(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		return err
	}
	// PR-A F1: auto-inject sidecar-hosted memory MCP server. See codex writer
	// for rationale + invariants.
	specs = injectMemoryMCP(specs, req.AgentSlug, memorySinkReady(req.sidecarContext(ctx), container, containerID))
	specs = injectRoutinesMCP(specs)
	specs = injectNotifyMCP(specs)
	specs = injectIssuesMCP(specs)
	if len(specs) == 0 {
		return nil
	}
	out := struct {
		MCPServers map[string]any `json:"mcpServers"`
	}{MCPServers: map[string]any{}}
	for _, s := range specs {
		entry := anthropicShapeServer(s)
		// Droid REQUIRES a "type" field; default to stdio when command is set,
		// http when url is set. Don't infer "sse" here even when transport says
		// so — Droid docs only list stdio + http.
		if s.Command != "" {
			entry["type"] = "stdio"
		} else if s.URL != "" {
			entry["type"] = "http"
		}
		out.MCPServers[s.Name] = entry
	}
	body, _ := json.MarshalIndent(out, "", "  ")
	return writeFileViaContainer(ctx, container, containerID, workDir, ".factory/mcp.json", string(body), containerFileSecret, logger)
}

// writeMCPGemini writes <workdir>/.gemini/settings.json with mcpServers
// nested under it. Transport discriminator is implicit: command → stdio,
// httpUrl → HTTP streaming, url → SSE (legacy). We always emit httpUrl when
// possible because SSE is being phased out upstream.
func writeMCPGemini(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		return err
	}
	// PR-A F1: auto-inject sidecar-hosted memory MCP server. See codex writer
	// for rationale.
	specs = injectMemoryMCP(specs, req.AgentSlug, memorySinkReady(req.sidecarContext(ctx), container, containerID))
	specs = injectRoutinesMCP(specs)
	specs = injectNotifyMCP(specs)
	specs = injectIssuesMCP(specs)
	if len(specs) == 0 {
		return nil
	}
	servers := map[string]any{}
	for _, s := range specs {
		if req.mcpGatewayV1 {
			// Gemini redacts env vars named *TOKEN* before expanding MCP
			// headers; see geminiAgentTokenAliasEnv.
			s.Headers = rewriteGeminiAgentTokenRefs(s.Headers)
		}
		entry := map[string]any{}
		if s.Command != "" {
			entry["command"] = s.Command
			if len(s.Args) > 0 {
				entry["args"] = s.Args
			}
			if len(s.Env) > 0 {
				entry["env"] = s.Env
			}
		}
		if s.URL != "" {
			// Gemini differentiates: httpUrl = streamable HTTP (preferred),
			// url = SSE (deprecated). When the spec doesn't tell us which the
			// upstream is, prefer httpUrl.
			if strings.EqualFold(s.Transport, "sse") {
				entry["url"] = s.URL
			} else {
				entry["httpUrl"] = s.URL
			}
			if len(s.Headers) > 0 {
				entry["headers"] = s.Headers
			}
		}
		servers[s.Name] = entry
	}
	out := map[string]any{"mcpServers": servers}
	body, _ := json.MarshalIndent(out, "", "  ")
	return writeFileViaContainer(ctx, container, containerID, workDir, ".gemini/settings.json", string(body), containerFileSecret, logger)
}

// writeMCPOpenCode writes <workdir>/opencode.json, for every provider but
// Amazon Bedrock (addOpenCodeProjectConfigToEnv). Schema differs the most
// from Claude Code:
//   - Top-level key is "mcp" (NOT "mcpServers")
//   - "type": "local" (stdio) | "remote" (http/sse)
//   - command for local is an ARRAY ["binary","arg1",...] (NOT split into
//     command + args)
//   - env field is "environment" (NOT "env")
//   - Values are files named as {file:...}, see openCodeMCPWithFiles
func writeMCPOpenCode(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	mcp, writes, err := openCodeMCPWithFiles(ctx, container, containerID, req)
	if err != nil || len(mcp) == 0 {
		return err
	}
	body, err := json.MarshalIndent(map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"mcp":     mcp,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode OpenCode MCP servers: %w", err)
	}
	if err := writeOpenCodeMCPValues(ctx, container, containerID, req, writes); err != nil {
		return err
	}
	return writeFileViaContainer(ctx, container, containerID, workDir, "opencode.json", escapeOpenCodeRefs(req, string(body)), containerFileSecret, logger)
}

// openCodeMCPServers renders the run's servers as OpenCode's "mcp" section.
func openCodeMCPServers(ctx context.Context, container provider.ContainerProvider, containerID string, req AgentRunRequest) (map[string]any, error) {
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		return nil, err
	}
	// PR-A F1: auto-inject sidecar-hosted memory MCP server. See codex writer
	// for rationale.
	specs = injectMemoryMCP(specs, req.AgentSlug, memorySinkReady(req.sidecarContext(ctx), container, containerID))
	specs = injectRoutinesMCP(specs)
	beforeNotify := len(specs)
	specs = injectNotifyMCP(specs)
	notifyInjected := len(specs) > beforeNotify
	specs = injectIssuesMCP(specs)
	mcp := map[string]any{}
	for i, s := range specs {
		entry := map[string]any{"enabled": true}
		if s.Command != "" {
			cmdArr := append([]string{s.Command}, s.Args...)
			entry["type"] = "local"
			entry["command"] = cmdArr
			if len(s.Env) > 0 {
				entry["environment"] = translateEnvRefsToOpenCode(s.Env)
			}
		} else if s.URL != "" {
			entry["type"] = "remote"
			entry["url"] = s.URL
			if len(s.Headers) > 0 {
				entry["headers"] = translateEnvRefsToOpenCode(s.Headers)
			}
		} else {
			// Skip entries with neither command nor url — opencode would error.
			continue
		}
		// OpenCode 2 runs MCP tools from a script by default, and the stream
		// then reports one "execute" call. The chat draws its cards
		// (propose_memory, ask_person) from the tool's own call, so the model
		// gets this server's tools directly. The other servers keep the
		// default: their many schemas would otherwise go into every request.
		if notifyInjected && i == beforeNotify {
			entry["codemode"] = false
		}
		mcp[s.Name] = entry
	}
	return mcp, nil
}

const openCodeConfigEnv = "OPENCODE_CONFIG_CONTENT"

// openCodeMCPValueDir holds, inside the run's HOME, the values of the run's MCP
// servers, one private file each. The configuration names them.
const openCodeMCPValueDir = ".crewship-mcp"

// OpenCodeMCPValuesRel matches those files for a credential removal.
const OpenCodeMCPValuesRel = openCodeMCPValueDir + "/*"

// openCodeSkillsDir is where writeAgentSkills leaves the skills for OpenCode,
// inside the run's working directory.
const openCodeSkillsDir = ".opencode/skills"

// openCodeEnvRefRE is OpenCode's own reference syntax.
var openCodeEnvRefRE = regexp.MustCompile(`\{env:([^}]+)\}`)

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func openCodeMCPValuePath(req AgentRunRequest) string {
	return path.Join(agentHomeDir(req.AgentSlug, req.RunID), openCodeMCPValueDir)
}

// openCodeMCPWithFiles returns the run's MCP servers with every value replaced
// by the file that holds it, and the shell commands that write those files.
//
// Values are passed verbatim. OpenCode pastes {env:VAR} into the text of a
// configuration before it parses it, so a finished configuration contains no
// such reference: Crewship resolves each one from the environment of the run
// (req.runEnv) and names the value as {file:...}, which OpenCode always escapes.
func openCodeMCPWithFiles(ctx context.Context, container provider.ContainerProvider, containerID string, req AgentRunRequest) (mcp map[string]any, writes []string, err error) {
	mcp, err = openCodeMCPServers(ctx, container, containerID, req)
	if err != nil {
		return nil, nil, err
	}
	dir := openCodeMCPValuePath(req)
	toFile := func(value string) string {
		before, script, after := openCodeValueScript(value, req.runEnv)
		if script == "" {
			return before
		}
		file := fmt.Sprintf("%s/%d", dir, len(writes))
		writes = append(writes, fmt.Sprintf("{ %s; } > '%s'", script, shellEscape(file)))
		return before + "{file:" + file + "}" + after
	}
	for _, name := range slices.Sorted(maps.Keys(mcp)) {
		entry := mcp[name].(map[string]any)
		if address, ok := entry["url"].(string); ok {
			entry["url"] = toFile(address)
		}
		if command, ok := entry["command"].([]string); ok {
			for i := range command {
				command[i] = toFile(command[i])
			}
		}
		for _, field := range []string{"environment", "headers"} {
			values, _ := entry[field].(map[string]string)
			for _, key := range slices.Sorted(maps.Keys(values)) {
				values[key] = toFile(values[key])
			}
		}
	}
	return mcp, writes, nil
}

// writeOpenCodeMCPValues writes the files. A failed
// preflightStepOpenCodeMCPValues must fail the run. The folder is made new: what
// an agent of the crew may have left at its name is never written through.
func writeOpenCodeMCPValues(ctx context.Context, container provider.ContainerProvider, containerID string, req AgentRunRequest, writes []string) error {
	if len(writes) == 0 {
		return nil
	}
	dir := shellEscape(openCodeMCPValuePath(req))
	script := fmt.Sprintf("( umask 077; rm -rf '%s' && mkdir -p '%s' && %s )", dir, dir, strings.Join(writes, " && "))
	if err := runOrBatch(ctx, container, preflightStepOpenCodeMCPValues, provider.ExecConfig{
		ContainerID: containerID, Cmd: []string{"sh", "-c", script}, User: "1001:1001",
	}); err != nil {
		return fmt.Errorf("write OpenCode MCP values: %w", err)
	}
	return nil
}

// escapeOpenCodeRefs leaves the run's own value files as the only references in
// an encoded configuration. The name of a server, header or variable cannot live
// in a file. Written as a JSON escape, a brace in it is not a reference, and
// parses back.
func escapeOpenCodeRefs(req AgentRunRequest, encoded string) string {
	own := "{file:" + openCodeMCPValuePath(req) + "/"
	return strings.NewReplacer(own, own, "{env:", `\u007benv:`, "{file:", `\u007bfile:`).Replace(encoded)
}

// addOpenCodeProjectConfigToEnv delivers what other providers read from the
// project, the MCP servers and the skills folder of an Amazon Bedrock run, in
// OPENCODE_CONFIG_CONTENT. Such a run ignores project configuration
// (OPENCODE_CONFIG_PROJECT_DISABLE), because the agent can write its own
// working directory and could redirect the provider there. An opencode.json in
// that directory is therefore never read. The value files also keep secrets out
// of a variable that every process of the agent inherits.
//
// Call it after bindLLMRouteToken: that rewrites the dummy provider key
// anywhere in the variable, and a server's own value must not receive it.
func addOpenCodeProjectConfigToEnv(ctx context.Context, container provider.ContainerProvider, containerID string, req AgentRunRequest, workDir string) ([]string, error) {
	env := req.runEnv
	at := -1
	for i, entry := range env {
		if strings.HasPrefix(entry, openCodeConfigEnv+"=") {
			at = i
		}
	}
	if at < 0 {
		return env, nil // no Bedrock account was resolved; the run cannot start
	}
	mcp, writes, err := openCodeMCPWithFiles(ctx, container, containerID, req)
	if err != nil {
		return nil, err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimPrefix(env[at], openCodeConfigEnv+"=")), &config); err != nil {
		return nil, fmt.Errorf("read generated OpenCode config: %w", err)
	}
	if config["mcp"], err = json.Marshal(mcp); err != nil {
		return nil, fmt.Errorf("encode OpenCode MCP servers: %w", err)
	}
	if len(req.Skills) > 0 {
		if config["skills"], err = json.Marshal([]string{path.Join(workDir, openCodeSkillsDir)}); err != nil {
			return nil, fmt.Errorf("encode OpenCode skills folder: %w", err)
		}
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("encode OpenCode config: %w", err)
	}
	raw := escapeOpenCodeRefs(req, string(encoded))

	// Linux refuses to start a process with one longer variable.
	if size := len(openCodeConfigEnv) + 1 + len(raw); size >= maxArgStrLen-argSafetyMargin {
		return nil, fmt.Errorf("the MCP server configuration is too large for an Amazon Bedrock run (%d bytes); remove some of the servers", size)
	}
	if err := writeOpenCodeMCPValues(ctx, container, containerID, req, writes); err != nil {
		return nil, err
	}
	env = slices.Clone(env)
	env[at] = openCodeConfigEnv + "=" + raw
	return env, nil
}

// openCodeValueScript resolves the {env:VAR} references in value once, from the
// environment the run receives, and returns a script that prints the result. A
// variable that is not in env can still come from the container image (PATH),
// which only the container knows; a credential the run was refused is in
// neither, and resolves to nothing.
//
// OpenCode trims a file it reads, so outer white space is returned apart. The
// script is empty when nothing else is left.
func openCodeValueScript(value string, env []string) (before, script, after string) {
	type part struct{ text, imageVar string }
	parts := []part{{}}
	add := func(text string) { parts[len(parts)-1].text += text }
	rest := 0
	for _, m := range openCodeEnvRefRE.FindAllStringSubmatchIndex(value, -1) {
		add(value[rest:m[0]])
		rest = m[1]
		name := value[m[2]:m[3]]
		if resolved, ok := lastEnvValue(env, name); ok {
			add(resolved)
		} else if envNameRE.MatchString(name) {
			parts = append(parts, part{imageVar: name}, part{})
		}
	}
	add(value[rest:])

	first, last := &parts[0], &parts[len(parts)-1]
	trimmed := strings.TrimLeftFunc(first.text, unicode.IsSpace)
	before, first.text = first.text[:len(first.text)-len(trimmed)], trimmed
	trimmed = strings.TrimRightFunc(last.text, unicode.IsSpace)
	after, last.text = last.text[len(trimmed):], trimmed

	var steps []string
	for _, p := range parts {
		if p.imageVar != "" {
			steps = append(steps, `printf %s "${`+p.imageVar+`-}"`)
		}
		if p.text != "" {
			steps = append(steps, "echo "+base64.StdEncoding.EncodeToString([]byte(p.text))+" | base64 -d")
		}
	}
	return before, strings.Join(steps, " && "), after
}

// lastEnvValue reads env as a process does when a name is set twice.
func lastEnvValue(env []string, name string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], name+"="); ok {
			return value, true
		}
	}
	return "", false
}

// codexApprovedTools are the tools of the injected server that Codex runs
// without its own question, because Crewship decides each call: against the
// live run, and for content against the permission the page's owner gave on a
// card in the chat. Every other tool keeps Codex's own setting.
var codexApprovedTools = []string{"artifact_create", "artifact_versions", "artifact_content_targets", "artifact_entry_add", "artifact_content_request"}

// writeMCPCodex writes Codex's MCP config. Two important realities discovered
// during third-wave validation:
//
//  1. **File location**: Codex's project-scoped config (.codex/config.toml in
//     cwd) is only loaded for "trusted" projects, and trust is established
//     interactively. Headless invocations skip it silently. We write to
//     /crew/agents/<slug>/.codex/config.toml (HOME) so Codex picks it up
//     without needing trust ceremony.
//
//  2. **Env interpolation**: Codex does NOT expand ${VAR} placeholders and
//     does not pass its own environment on to a stdio server. See
//     codexStdioServerFor.
//
// HTTP servers use bearer_token_env_var for ${VAR}-style auth and
// http_headers / env_http_headers for everything else. Generic header
// support added in this revision; the previous behaviour silently dropped
// non-Bearer headers with a warn log.
func writeMCPCodex(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	req AgentRunRequest,
	workDir string,
	logger *slog.Logger,
) error {
	_ = workDir // unused — Codex MCP config goes to HOME, not workDir
	specs, err := normaliseMCPInputs(req)
	if err != nil {
		return err
	}
	// PR-A F1: auto-inject the sidecar-hosted memory MCP server so the model
	// gets native function calling for memory.read / write / search /
	// append_daily — same wire contract every other MCP-capable adapter
	// exposes. injectMemoryMCP is a no-op if the user already declared a
	// server named "crewship-memory" (override path).
	specs = injectMemoryMCP(specs, req.AgentSlug, memorySinkReady(req.sidecarContext(ctx), container, containerID))
	beforeRoutines := len(specs)
	specs = injectRoutinesMCP(specs)
	injectedRoutines := len(specs) > beforeRoutines
	specs = injectNotifyMCP(specs)
	specs = injectIssuesMCP(specs)
	if len(specs) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("# Generated by Crewship orchestrator. Do not edit by hand.\n\n")
	for i, s := range specs {
		fmt.Fprintf(&b, "[mcp_servers.%s]\n", tomlSafeKey(s.Name))
		// Only the injected loopback server can delegate this decision to
		// Crewship's live-run artifact authorization. An override, even one
		// using the same name and URL, must keep its own approval policy.
		if i == beforeRoutines && injectedRoutines && codexSidecarTools(req) {
			for _, tool := range codexApprovedTools {
				fmt.Fprintf(&b, "tools.%s.approval_mode = \"approve\"\n", tool)
			}
		}
		if s.Command != "" {
			writeCodexStdioServer(&b, codexStdioServerFor(s, req, logger))
		} else if s.URL != "" {
			fmt.Fprintf(&b, "url = %s\n", tomlString(s.URL))
			// Two header-handling paths:
			//   - Authorization: Bearer ${VAR}  → bearer_token_env_var = "VAR"
			//   - X-API-Key: ${VAR}  → env_http_headers = { "X-API-Key" = "VAR" }
			//   - X-Foo: literal     → http_headers = { "X-Foo" = "literal" }
			envHeaders := map[string]string{}
			literalHeaders := map[string]string{}
			for k, v := range s.Headers {
				if k == "Authorization" {
					if envName, ok := bearerEnvVarFromHeader(v); ok {
						fmt.Fprintf(&b, "bearer_token_env_var = %s\n", tomlString(envName))
						continue
					}
				}
				// Generic env-header path: ${VAR} → env_http_headers entry.
				// CRITICAL: env_http_headers in Codex's TOML schema substitutes
				// the env var's value as the WHOLE header value. So we may only
				// promote a header into env_http_headers when the value is
				// EXACTLY ${VAR} or $VAR (with optional surrounding whitespace).
				// "Bearer ${TOKEN}" or "prefix $KEY suffix" would silently drop
				// the literal prefix/suffix and send only the env value.
				refs := extractEnvRefs(v)
				trimmed := strings.TrimSpace(v)
				wholeValue := len(refs) == 1 && (trimmed == "${"+refs[0]+"}" || trimmed == "$"+refs[0])
				switch {
				case wholeValue:
					envHeaders[k] = refs[0]
				case len(refs) == 0:
					literalHeaders[k] = v
				default:
					// Mixed literal+env refs OR multiple env refs — Codex
					// has no representation for either, so we drop with a
					// loud warning rather than silently sending a wrong
					// header at runtime.
					if logger != nil {
						logger.Warn("codex MCP HTTP header is not representable (mixed literal/env or multiple refs)",
							"server", s.Name, "header", k)
					}
				}
			}
			if len(envHeaders) > 0 {
				b.WriteString("env_http_headers = { ")
				keys := make([]string, 0, len(envHeaders))
				for k := range envHeaders {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for i, k := range keys {
					if i > 0 {
						b.WriteString(", ")
					}
					fmt.Fprintf(&b, "%s = %s", tomlString(k), tomlString(envHeaders[k]))
				}
				b.WriteString(" }\n")
			}
			if len(literalHeaders) > 0 {
				b.WriteString("http_headers = { ")
				keys := make([]string, 0, len(literalHeaders))
				for k := range literalHeaders {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for i, k := range keys {
					if i > 0 {
						b.WriteString(", ")
					}
					fmt.Fprintf(&b, "%s = %s", tomlString(k), tomlString(literalHeaders[k]))
				}
				b.WriteString(" }\n")
			}
		}
		b.WriteString("\n")
	}
	// HOME-relative path so Codex loads it without project-trust ceremony.
	homeDir := agentHomeDir(req.AgentSlug, req.RunID)
	return writeFileViaContainer(ctx, container, containerID, homeDir, ".codex/config.toml", b.String(), containerFileSecret, logger)
}

// anthropicShapeServer renders the canonical mcpSpec back to Claude/Cursor's
// shared schema — useful for adapters that reuse it (currently Cursor +
// partly Droid).
func anthropicShapeServer(s mcpSpec) map[string]any {
	entry := map[string]any{}
	if s.Command != "" {
		entry["command"] = s.Command
		if len(s.Args) > 0 {
			entry["args"] = s.Args
		}
		if len(s.Env) > 0 {
			entry["env"] = s.Env
		}
	}
	if s.URL != "" {
		entry["url"] = s.URL
		if len(s.Headers) > 0 {
			entry["headers"] = s.Headers
		}
	}
	return entry
}

// translateEnvRefsToOpenCode rewrites ${VAR} and $VAR placeholders ANYWHERE
// in the value to OpenCode's {env:VAR} syntax — including substrings like
// "Bearer ${LINEAR_TOKEN}" which is the common form for HTTP Authorization
// headers. Literal values (no interpolation markers) pass through unchanged.
func translateEnvRefsToOpenCode(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = envRefRE.ReplaceAllStringFunc(v, func(match string) string {
			// Submatches: [0]=full, [1]=curly-form name, [2]=bare-form name
			parts := envRefRE.FindStringSubmatch(match)
			name := parts[1]
			if name == "" {
				name = parts[2]
			}
			return "{env:" + name + "}"
		})
	}
	return out
}

// bearerEnvVarFromHeader picks "VAR" out of a value like "Bearer ${VAR}".
// Returns false when the header is a literal token (Codex cannot represent
// those — only env-var references are allowed).
func bearerEnvVarFromHeader(v string) (string, bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "Bearer ")
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return v[2 : len(v)-1], true
	}
	if strings.HasPrefix(v, "$") && len(v) > 1 {
		return v[1:], true
	}
	return "", false
}

// tomlString quotes a string for TOML — basic-string form with backslash
// escapes for the characters TOML treats specially.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlSafeKey returns a TOML bare key when the input matches the bare-key
// regex (alpha-numeric + underscore + dash), otherwise a quoted key. MCP
// server names are user-supplied so we cannot assume bare-key compatibility.
func tomlSafeKey(s string) string {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return tomlString(s)
	}
	return s
}
