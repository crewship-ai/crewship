package api

// env_mapping names a credential for a variable of an MCP server. These tests
// follow it from the manifest or the recipe, through the stored server and the
// run's resolver, to the config and environment the agent CLI starts with.
// Only the container is fake. Synthetic values only.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

const mcpEnvSecret = "synthetic-value-of-gh-token"

// recordingContainer keeps what a run writes and starts.
type recordingContainer struct {
	inbandAsgProvider
	mu      sync.Mutex
	scripts []string
	notices []string // of the run's activity
	env     []string
}

func (c *recordingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	script := strings.Join(cfg.Cmd, "\n")
	if cfg.Stdin != nil {
		raw, _ := io.ReadAll(cfg.Stdin)
		script += "\n" + string(raw)
	}
	c.mu.Lock()
	c.scripts = append(c.scripts, script)
	c.env = append(c.env, cfg.Env...)
	c.mu.Unlock()
	if strings.Contains(script, "command -v npx") {
		return &provider.ExecResult{ExecID: "npx", Reader: io.NopCloser(strings.NewReader("ok\n"))}, nil
	}
	if len(cfg.Env) == 0 && strings.Contains(script, "crewship-preflight-done") {
		// The setup script reports that it ran to its end.
		return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader("crewship-preflight-done\n"))}, nil
	}
	return c.inbandAsgProvider.Exec(ctx, cfg)
}

const (
	mcpConfigPath   = ".mcp.json"
	codexConfigPath = ".codex/config.toml"
)

var configPayload = regexp.MustCompile(`[A-Za-z0-9+/=]{16,}`)

// Check the destination first. Running a greedy payload-and-path regexp
// over every setup command is expensive under -race, especially when
// looking for a Claude write in a script containing a large Codex config.
func configWritePayload(script, path string) string {
	for line := range strings.Lines(script) {
		end := strings.LastIndex(line, path)
		if end < 0 {
			continue
		}
		if pipe := strings.LastIndex(line[:end], "base64 -d > "); pipe >= 0 {
			if payload := configPayload.FindString(line[:pipe]); payload != "" {
				return payload
			}
		}
	}
	return ""
}

// serverEnv returns the environment the named MCP server starts with: the
// variables of its config entry, with ${NAME} expanded from the environment of
// the agent CLI, which is how Claude Code reads the file.
func (c *recordingContainer) serverEnv(t *testing.T, server string) map[string]string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	agentEnv := map[string]string{}
	for _, entry := range c.env {
		name, value, _ := strings.Cut(entry, "=")
		agentEnv[name] = value
	}
	for _, script := range c.scripts {
		if payload := configWritePayload(script, codexConfigPath); payload != "" {
			raw, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				t.Fatal(err)
			}
			return codexServerEnv(t, string(raw), server, agentEnv)
		}
		payload := configWritePayload(script, mcpConfigPath)
		if payload == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			MCPServers map[string]struct {
				Env map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), mcpEnvSecret) {
			t.Error("the MCP config file holds the credential's value")
		}
		entry, ok := config.MCPServers[server]
		if !ok {
			t.Fatalf("the run's MCP config has no server %q", server)
		}
		for name, value := range entry.Env {
			entry.Env[name] = os.Expand(value, func(ref string) string {
				if v, ok := agentEnv[ref]; ok {
					return v
				}
				return "${" + ref + "}"
			})
		}
		return entry.Env
	}
	t.Fatal("the run wrote no MCP config")
	return nil
}

// codexServerEnv starts the named server the way Codex 0.177.4 does, which
// passes on the variables listed in env_vars and those in env, and returns the
// environment the server's own command sees.
func codexServerEnv(t *testing.T, config, server string, agentEnv map[string]string) map[string]string {
	t.Helper()
	if strings.Contains(config, mcpEnvSecret) {
		t.Error("the Codex config holds the credential's value")
	}
	_, section, ok := strings.Cut(config, "[mcp_servers."+server+"]\n")
	if !ok {
		t.Fatalf("the Codex config has no server %q", server)
	}
	section, _, _ = strings.Cut(section, "\n\n")
	var command string
	var args, envVars []string
	dir := t.TempDir()
	cmdEnv := []string{"PATH=" + dir + ":/usr/bin:/bin", "OUT=" + dir}
	for _, line := range strings.Split(section, "\n") {
		key, value, _ := strings.Cut(line, " = ")
		into := map[string]any{"command": &command, "args": &args, "env_vars": &envVars}[key]
		if key == "env" {
			// { A = "x", B = "y" }
			for _, m := range regexp.MustCompile(`([A-Za-z0-9_]+) = ("(?:[^"\\]|\\.)*")`).FindAllStringSubmatch(value, -1) {
				var text string
				if err := json.Unmarshal([]byte(m[2]), &text); err != nil {
					t.Fatal(err)
				}
				cmdEnv = append(cmdEnv, m[1]+"="+text)
			}
		} else if into == nil {
			t.Fatalf("unexpected line in the Codex config: %s", line)
		} else if err := json.Unmarshal([]byte(value), into); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	for _, name := range envVars {
		if value, ok := agentEnv[name]; ok {
			cmdEnv = append(cmdEnv, name+"="+value)
		}
	}
	for _, name := range []string{"server", "npx"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nenv > \"$OUT/env\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !filepath.IsAbs(command) {
		command = filepath.Join(dir, command)
	}
	cmd := exec.Command(command, args...)
	cmd.Env = cmdEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "env"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, value, _ := strings.Cut(line, "=")
		switch name {
		case "PATH", "OUT", "PWD", "OLDPWD", "SHLVL", "_":
		default:
			env[name] = value
		}
	}
	return env
}

// eachCLI runs the test once per agent CLI: what a server receives must not
// depend on which one the agent uses.
func eachCLI(t *testing.T, test func(t *testing.T, s *manifestServer)) {
	for _, cli := range []string{"CLAUDE_CODE", "CODEX_CLI"} {
		t.Run(cli, func(t *testing.T) {
			s := newEnvMappingServer(t)
			mustExec(t, s.db, `UPDATE agents SET cli_adapter = ?`, cli)
			test(t, s)
		})
	}
}

// runAgent resolves the agent as a chat does and runs it in the fake container.
func (s *manifestServer) runAgent(t *testing.T, slug string) *recordingContainer {
	t.Helper()
	agentID, _ := s.find(t, "/api/v1/agents", "slug", slug)["id"].(string)
	quiet := slog.New(slog.DiscardHandler)
	info, err := chatbridge.NewIPCResolver(s.url, mcpEnvInternalToken, quiet).
		ResolveAgent(context.Background(), agentID, manifestFieldsWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	container := &recordingContainer{}
	req := info.ToAgentRunRequest(chatbridge.AgentRunOverrides{
		ChatID: "chat-1", ContainerID: "container-1", UserMessage: "hello", LLMModel: info.LLMModel, TimeoutSecs: 5,
	})
	req.RunID = "run-1"
	o := orchestrator.New(container, newInbandAsgState(), quiet)
	o.SetJournal(container)
	if err := o.RunAgent(context.Background(), req, func(orchestrator.AgentEvent) {}); err != nil {
		t.Fatalf("run: %v", err)
	}
	return container
}

const mcpEnvInternalToken = "synthetic-internal-token"

func (c *recordingContainer) Emit(_ context.Context, e orchestrator.JournalEntry) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.Payload["reason"] == "mcp_config_notice" {
		c.notices = append(c.notices, e.Summary)
	}
	return "", nil
}

// setToken gives the credential a value.
func (s *manifestServer) setToken(t *testing.T) {
	t.Helper()
	sealed, err := encryption.Encrypt(mcpEnvSecret)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s.db, `UPDATE credentials SET encrypted_value = ?, status = 'ACTIVE' WHERE name = 'GH_TOKEN'`, sealed)
}

func wantServerEnv(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the MCP server starts with %v, want %v", got, want)
	}
}

const mcpEnvCrewYAML = `
apiVersion: crewship/v1
kind: Crew
metadata: {name: Env crew, slug: env-crew}
spec:
  credentials:
    - {env: GH_TOKEN, provider: GITHUB, type: CLI_TOKEN}
  mcp_servers:
    - {name: bundled, transport: stdio, command: server, env_mapping: {SERVER_TOKEN: GH_TOKEN}}
    - {name: samename, transport: stdio, command: server, env_mapping: {GH_TOKEN: GH_TOKEN}}
  agents:
    - {slug: env-agent, name: Env agent, cli_adapter: CLAUDE_CODE, prompt: Hello., env_refs: [GH_TOKEN]}
`

const mcpEnvIntegrationYAML = `
apiVersion: crewship/v1
kind: Integration
metadata: {name: standalone, slug: standalone}
spec:
  transport: stdio
  command: server
  env: {MODE: production}
  env_mapping: {SERVER_TOKEN: GH_TOKEN}
`

func newEnvMappingServer(t *testing.T) *manifestServer {
	t.Helper()
	s := newManifestServer(t, WithInternalToken(mcpEnvInternalToken))
	s.apply(t, s.bundle(t, s.parse(mcpEnvCrewYAML)))
	s.setToken(t)
	return s
}

func TestMCPEnvMapping_ReachesServer(t *testing.T) { eachCLI(t, testMCPEnvReachesServer) }

func testMCPEnvReachesServer(t *testing.T, s *manifestServer) {
	s.apply(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML)))
	run := s.runAgent(t, "env-agent")
	wantServerEnv(t, run.serverEnv(t, "bundled"), map[string]string{"SERVER_TOKEN": mcpEnvSecret})
	wantServerEnv(t, run.serverEnv(t, "samename"), map[string]string{"GH_TOKEN": mcpEnvSecret})
	wantServerEnv(t, run.serverEnv(t, "standalone"), map[string]string{"SERVER_TOKEN": mcpEnvSecret, "MODE": "production"})
	s.wantUnchanged(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML)))
}

func TestMCPEnvMapping_RecipeReachesServer(t *testing.T) { eachCLI(t, testRecipeReachesServer) }

func testRecipeReachesServer(t *testing.T, s *manifestServer) {
	resp, err := s.client.Post("/api/v1/recipes/code-review-crew/install", map[string]any{
		"credential_values": map[string]string{"ANTHROPIC_API_KEY": "synthetic-model-key", "GH_TOKEN": mcpEnvSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("install: %d %s", resp.StatusCode, raw)
	}
	var installed struct {
		CrewID string `json:"crew_id"`
	}
	if err := json.Unmarshal(raw, &installed); err != nil {
		t.Fatal(err)
	}
	// The recipe creates the crew without agents: move one there that has the credential.
	mustExec(t, s.db, `UPDATE agents SET crew_id = ? WHERE slug = 'env-agent'`, installed.CrewID)
	wantServerEnv(t, s.runAgent(t, "env-agent").serverEnv(t, "github"),
		map[string]string{"GITHUB_PERSONAL_ACCESS_TOKEN": mcpEnvSecret})
}

// A bare name stored by an earlier version stays literal text: the run must
// not hand out a secret on a guess. Applying the manifest again repairs it,
// and the plan says so without showing a value.
func TestMCPEnvMapping_StoredBareName(t *testing.T) { eachCLI(t, testStoredBareName) }

func testStoredBareName(t *testing.T, s *manifestServer) {
	s.apply(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML)))
	mustExec(t, s.db, `UPDATE workspace_mcp_servers SET env_json = '{"SERVER_TOKEN":"GH_TOKEN","OLD":"typed-by-hand"}'`)
	wantServerEnv(t, s.runAgent(t, "env-agent").serverEnv(t, "standalone"),
		map[string]string{"SERVER_TOKEN": "GH_TOKEN", "OLD": "typed-by-hand"})

	plan := s.apply(t, s.bundle(t, s.parse(mcpEnvIntegrationYAML))).Render()
	for _, want := range []string{"adds variable MODE", "replaces the value entered for SERVER_TOKEN, which is lost", "removes variable OLD"} {
		if !strings.Contains(plan, want) {
			t.Errorf("the plan does not say %q:\n%s", want, plan)
		}
	}
	if strings.Contains(plan, "typed-by-hand") || strings.Contains(plan, mcpEnvSecret) {
		t.Errorf("the plan shows a stored value:\n%s", plan)
	}
	wantServerEnv(t, s.runAgent(t, "env-agent").serverEnv(t, "standalone"),
		map[string]string{"SERVER_TOKEN": mcpEnvSecret, "MODE": "production"})
}

func TestWarnBareCredentialNames(t *testing.T) {
	var log strings.Builder
	h := &InternalHandler{logger: slog.New(slog.NewTextHandler(&log, nil))}
	h.warnBareCredentialNames("a1", []mcpServerEntry{{Name: "srv", Env: map[string]string{"BARE": "GH_TOKEN", "REF": "${GH_TOKEN}", "MODE": "production"}}},
		[]mcpCredEntry{{EnvVar: "GH_TOKEN", Value: mcpEnvSecret}})
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "variable=BARE") || strings.Contains(got, mcpEnvSecret) {
		t.Errorf("log = %s", got)
	}
}

// The crew, its agent and its integration are all new in one file.
func TestManifestApply_NewCrewWithStandaloneDocuments(t *testing.T) {
	s := newManifestServer(t)
	integration := s.parse(mcpEnvIntegrationYAML)
	delete(integration["spec"].(map[string]any), "env") // the reader below expects references only
	setPath(integration, "spec.scope", "crew")
	setPath(integration, "spec.crew_slug", "solo")
	docs := []map[string]any{integration, s.parse(routineYAML), s.parse(standaloneAgentYAML), s.parse(standaloneCrewYAML)}
	delete(docs[3]["spec"].(map[string]any)["services"].([]any)[0].(map[string]any), "env_refs")
	s.apply(t, s.bundle(t, docs...))
	if got := s.object(t, "agent", "solo", "solo-agent")["crew_slug"]; got != "solo" {
		t.Errorf("the agent is in crew %v", got)
	}
	s.object(t, "mcp", "solo", "standalone")
	s.wantUnchanged(t, s.bundle(t, docs...))
}

// A server of the raw JSON config that has fields the integration tables
// cannot hold keeps them, run after run, next to the servers of the tables.
func TestMCPConfigJSON_KeepsHeaders(t *testing.T) {
	const literal = "synthetic-typed-header"
	eachCLI(t, func(t *testing.T, s *manifestServer) {
		crewID, _ := s.find(t, "/api/v1/crews", "slug", "env-crew")["id"].(string)
		mustExec(t, s.db, `UPDATE crews SET network_mode = 'free'`)
		resp, err := s.client.Patch("/api/v1/crews/"+crewID, map[string]any{"mcp_config_json": `{"mcpServers":{
			"plain":{"command":"server","env":{"GH_TOKEN":"${GH_TOKEN}"}},
			"remote":{"type":"http","url":"https://mcp.example.com/mcp","headers":{"Authorization":"Bearer ${GH_TOKEN}","X-Team":"` + literal + `"}}}}`})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("set the config: %d", resp.StatusCode)
		}
		for range 2 {
			run := s.runAgent(t, "env-agent")
			wantServerEnv(t, run.serverEnv(t, "bundled"), map[string]string{"SERVER_TOKEN": mcpEnvSecret})
			wantServerEnv(t, run.serverEnv(t, "plain"), map[string]string{"GH_TOKEN": mcpEnvSecret})
			config := run.mcpConfig(t)
			for _, want := range []string{"https://mcp.example.com/mcp", "GH_TOKEN", "X-Team", literal} {
				if !strings.Contains(config, want) {
					t.Errorf("the run's config has no %q:\n%s", want, config)
				}
			}
			if !slices.Contains(run.env, "GH_TOKEN="+mcpEnvSecret) {
				t.Error("the header's credential is not in the agent's environment")
			}
			s.find(t, "/api/v1/crews/"+crewID+"/integrations", "name", "plain")
		}
	})
}

// An entry that stays in the raw JSON obeys the integration of its name.
func TestMCPConfigJSON_ObeysSwitchedOffIntegration(t *testing.T) {
	const config = `{"mcpServers":{"bundled":{"command":"server","cwd":"/work"}}}`
	for name, tc := range map[string]struct {
		change string
		runs   bool
	}{
		"on":            {`UPDATE crew_mcp_servers SET enabled = 1`, true},
		"off":           {`UPDATE crew_mcp_servers SET enabled = 0`, false},
		"other agents":  {`UPDATE crew_mcp_servers SET default_access = 'bound-only'`, false},
		"agent opt-out": {`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, enabled) SELECT 'b1', a.id, m.id, 'crew', 0 FROM agents a, crew_mcp_servers m WHERE m.name = 'bundled'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newEnvMappingServer(t)
			// An OWNER puts the server in the integration's place.
			crewID, _ := s.find(t, "/api/v1/crews", "slug", "env-crew")["id"].(string)
			resp, err := s.client.Patch("/api/v1/crews/"+crewID, map[string]any{"mcp_config_json": config})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			var blob string
			if err := s.db.QueryRow(`SELECT mcp_config_json FROM crews`).Scan(&blob); err != nil || !strings.Contains(blob, "/work") {
				t.Fatalf("stored config = %q, %v", blob, err)
			}
			mustExec(t, s.db, tc.change)
			if got := strings.Contains(s.runAgent(t, "env-agent").mcpConfig(t), "/work"); got != tc.runs {
				t.Errorf("the run has the server: %v, want %v", got, tc.runs)
			}
			var stored string
			if err := s.db.QueryRow(`SELECT mcp_config_json FROM crews`).Scan(&stored); err != nil || stored != blob {
				t.Errorf("stored config = %q, %v", stored, err)
			}
		})
	}
}

// mcpConfig returns the MCP config file the run wrote.
func (c *recordingContainer) mcpConfig(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, script := range c.scripts {
		for _, path := range []string{mcpConfigPath, codexConfigPath} {
			if payload := configWritePayload(script, path); payload != "" {
				raw, err := base64.StdEncoding.DecodeString(payload)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
		}
	}
	t.Fatal("the run wrote no MCP config")
	return ""
}
