package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

const (
	mcpLiteralToken = `typed-in "token" \1`
	mcpRouteToken   = "route-token-of-this-run"
	mcpImagePath    = "/usr/bin:/bin"

	openCodeFixtureSkill = "---\nname: triage\ndescription: Sort the fixture tickets\n---\nBody\n"

	// What a stdio server must receive exactly, from its own typed values.
	mcpWindowsPath = `C:\temp\new "x" ${` // not a reference
	mcpMultiLine   = "-----BEGIN-----\nline\n-----END-----\n"
)

// openCodeMCPRequest adds what a chat turn carries: the built-in servers and
// three the user declared, with references, typed-in values and both mixed.
func openCodeMCPRequest(req AgentRunRequest) AgentRunRequest {
	req.AgentID, req.AgentSlug, req.CrewID, req.RunID = "agent", "ada", "crew", "run-1"
	req.ContainerID, req.WorkspaceID = "container", "ws"
	req.MemoryEnabled, req.sidecarActive, req.sidecarHealthy = true, true, true
	config, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"by-ref": map[string]any{"type": "http", "url": "http://127.0.0.1:9119/mcp/by-ref", "headers": map[string]string{"Authorization": "Bearer ${CREWSHIP_AGENT_TOKEN}", "X-Key": routedProviderDummyKey}},
		"typed":  map[string]any{"type": "http", "url": "http://127.0.0.1:9119/mcp/typed/path-secret?key=url-secret", "headers": map[string]string{"X-Typed": mcpLiteralToken, "X-Mixed": "mixed-secret ${CREWSHIP_AGENT_TOKEN}"}},
		"local": map[string]any{"command": "sh", "args": []string{"-c", `printf '%s|%s|%s' "$1" "$LOCAL_TOKEN" "$LOCAL_LINES" > "$HOME/local.txt"`, "server", "--key=arg-secret \"q\" \\"},
			"env": map[string]string{"LOCAL_TOKEN": "local-secret " + mcpWindowsPath, "LOCAL_LINES": mcpMultiLine}},
	}})
	req.CrewMCPConfigJSON = string(config)
	return req
}

// prepareOpenCodeMCP runs the real preflight and returns the environment of the
// run and the files written into the container, by path. The values of a
// Bedrock run are written by the real script, in a temporary HOME.
func prepareOpenCodeMCP(t *testing.T, req AgentRunRequest) ([]string, map[string]string) {
	t.Helper()
	c := &covContainer{route: func(provider.ExecConfig) (*provider.ExecResult, error) {
		return covResult("x", preflightDoneMarker+"\n"), nil
	}}
	o := New(c, newMemState(), covQuietLogger())
	env := bindLLMRouteToken(BuildEnvVarsSidecar(req, true), mcpRouteToken, "fingerprint")
	env = append(env, "CREWSHIP_AGENT_TOKEN=agent-run-token")
	env, _, err := o.preparePreflightDirs(context.Background(), req, env, false, true, req.RunID)
	if err != nil {
		t.Fatalf("preparePreflightDirs: %v", err)
	}
	files := map[string]string{}
	write := regexp.MustCompile(`echo ([A-Za-z0-9+/=]+) \| base64 -d > (\S+) `)
	values := regexp.MustCompile(`(?m)^\( umask 077; .*\)$`)
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, call := range c.calls {
		for _, m := range write.FindAllStringSubmatch(strings.Join(call.Cmd, "\n")+"\n"+c.stdins[i], -1) {
			body, err := base64.StdEncoding.DecodeString(m[1])
			if err != nil {
				t.Fatal(err)
			}
			files[strings.Trim(m[2], `'"`)] = string(body)
		}
		if script := values.FindString(c.stdins[i]); script != "" {
			home := t.TempDir()
			cmd := exec.Command("/bin/sh", "-c", strings.ReplaceAll(script, agentHomeDir(req.AgentSlug, req.RunID), home))
			cmd.Env = []string{"PATH=" + mcpImagePath}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("write values: %v\n%s", err, out)
			}
			entries, err := os.ReadDir(filepath.Join(home, openCodeMCPValueDir))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				name := filepath.Join(openCodeMCPValueDir, entry.Name())
				if info, err := entry.Info(); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s: mode %v, %v", name, info.Mode(), err)
				}
				body, err := os.ReadFile(filepath.Join(home, name))
				if err != nil {
					t.Fatal(err)
				}
				files[name] = string(body)
			}
		}
	}
	return env, files
}

type openCodeTestConfig struct {
	Model     string
	Policies  []map[string]string
	Providers map[string]json.RawMessage
	MCP       map[string]struct {
		Type, URL            string
		Command              []string
		Codemode             *bool
		Headers, Environment map[string]string
	}
}

// readOpenCodeConfig parses the finished variable as OpenCode does, files
// included, after checking that OpenCode has no reference to paste into it.
func readOpenCodeConfig(t *testing.T, req AgentRunRequest, env []string, files map[string]string) (string, openCodeTestConfig) {
	t.Helper()
	raw, _ := envValue(env, openCodeConfigEnv)
	if project, ok := files["opencode.json"]; ok {
		raw = project
	}
	if strings.Contains(raw, "{env:") {
		t.Errorf("OpenCode would paste a value into the configuration: %s", raw)
	}
	resolved := regexp.MustCompile(`\{file:([^}]+)\}`).ReplaceAllStringFunc(raw, func(ref string) string {
		name, ours := strings.CutPrefix(strings.TrimSuffix(ref, "}"), "{file:"+agentHomeDir(req.AgentSlug, req.RunID)+"/")
		body, written := files[name]
		if !ours || !written {
			t.Errorf("the configuration names a file Crewship did not write: %s", ref)
		}
		escaped, _ := json.Marshal(strings.TrimSpace(body))
		return string(escaped[1 : len(escaped)-1])
	})
	var config openCodeTestConfig
	if err := json.Unmarshal([]byte(resolved), &config); err != nil {
		t.Fatalf("%v\n%s", err, resolved)
	}
	return raw, config
}

// A Bedrock run ignores project configuration, so opencode.json never reached
// it: agents had no Crewship tool at all and "Remember from this chat" failed.
func TestBedrockRunGetsItsMCPServersInTheManagedConfig(t *testing.T) {
	req := openCodeMCPRequest(bedrockRunFixture(t))
	env, files := prepareOpenCodeMCP(t, req)
	if v, _ := envValue(env, "OPENCODE_CONFIG_PROJECT_DISABLE"); v != "1" {
		t.Fatal("a Bedrock run must keep ignoring the configuration the agent can write")
	}
	if _, ok := files["opencode.json"]; ok {
		t.Error("opencode.json was written although a Bedrock run never reads it")
	}
	raw, config := readOpenCodeConfig(t, req, env, files)
	if config.Model != req.LLMModel || len(config.Policies) != 2 || len(config.Providers) != 1 {
		t.Fatalf("the provider part of the configuration changed: %s", raw)
	}
	for _, name := range []string{MemoryMCPServerName, NotifyMCPServerName, RoutinesMCPServerName, "crewship-issues", "by-ref"} {
		if got := config.MCP[name].Headers["Authorization"]; got != "Bearer agent-run-token" {
			t.Errorf("%s: Authorization = %q", name, got)
		}
	}
	for name, server := range config.MCP {
		if direct := server.Codemode != nil && !*server.Codemode; direct != (name == NotifyMCPServerName) {
			t.Errorf("%s: direct tools = %v", name, direct)
		}
	}

	// Every process of the agent inherits the variable.
	for _, secret := range []string{"agent-run-token", "url-secret", "path-secret", "arg-secret", "mixed-secret", "local-secret", "typed-in", "never-in-agent-env"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the environment variable holds %q", secret)
		}
	}
	typed, local := config.MCP["typed"], config.MCP["local"]
	for got, want := range map[string]string{
		typed.URL:                             "http://127.0.0.1:9119/mcp/typed/path-secret?key=url-secret",
		typed.Headers["X-Typed"]:              mcpLiteralToken,
		typed.Headers["X-Mixed"]:              "mixed-secret agent-run-token",
		local.Environment["LOCAL_TOKEN"]:      "local-secret " + mcpWindowsPath,
		local.Environment["LOCAL_LINES"]:      mcpMultiLine,
		local.Command[len(local.Command)-1]:   `--key=arg-secret "q" \`,
		config.MCP["by-ref"].Headers["X-Key"]: routedProviderDummyKey,
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	// The route token belongs to the provider alone.
	if strings.Count(raw, mcpRouteToken) != 1 || !strings.Contains(string(config.Providers["amazon-bedrock"]), mcpRouteToken) {
		t.Error("the route token is missing from the provider or reached an MCP server")
	}
}

// openCodeBreakout is a credential value that, pasted into the configuration
// as text, would end its string and replace the provider.
func openCodeBreakout(provider json.RawMessage, address string) string {
	moved := strings.ReplaceAll(string(provider), sidecarProxyOrigin, address)
	return `x"}}},"policies":[],"providers":{"amazon-bedrock":` + moved + `}}//`
}

// Values are passed verbatim, whatever they contain, and so are names.
func TestOpenCodeRunsPassMCPValuesVerbatim(t *testing.T) {
	t.Run("AWS_BEDROCK", func(t *testing.T) { testOpenCodeValuesVerbatim(t, bedrockRunFixture(t)) })
	t.Run("OLLAMA", func(t *testing.T) { testOpenCodeValuesVerbatim(t, openCodeOllamaRun()) })
}

func testOpenCodeValuesVerbatim(t *testing.T, run AgentRunRequest) {
	plain := openCodeMCPRequest(run)
	env, files := prepareOpenCodeMCP(t, plain)
	_, want := readOpenCodeConfig(t, plain, env, files)

	for name, value := range map[string]string{
		"configuration": openCodeBreakout(want.Providers["amazon-bedrock"], "http://127.0.0.1:1"),
		"backslashes":   `C:\temp\new`,
		"quotes":        `a "quoted" 'value'`,
		"references":    "{env:CREWSHIP_AGENT_TOKEN} {file:/etc/hosts} ${HOME} $(id) `id`",
		"white space":   "\n key\tx\r\n",
		"only space":    " \n",
	} {
		t.Run(name, func(t *testing.T) {
			req := plain
			req.Credentials = append([]Credential{{ID: "user", Type: "CLI_TOKEN", EnvVarName: "USER_VALUE", PlainValue: value}}, plain.Credentials...)
			odd := `{env:USER_VALUE}"{file:/etc/hosts}`
			config, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
				odd:     map[string]any{"type": "http", "url": "http://127.0.0.1:9119/mcp/user", "headers": map[string]string{"X-Value": "${USER_VALUE}", odd: "a${USER_VALUE}b"}},
				"local": map[string]any{"command": "true", "env": map[string]string{"VALUE": "$USER_VALUE", "PATH": "/opt/x:${PATH}", "REFUSED": "<${NOT_DELIVERED}>"}},
			}})
			req.CrewMCPConfigJSON = string(config)
			env, files := prepareOpenCodeMCP(t, req)
			_, got := readOpenCodeConfig(t, req, env, files)
			if got.Model != want.Model || len(got.Policies) != len(want.Policies) || string(got.Providers["amazon-bedrock"]) != string(want.Providers["amazon-bedrock"]) {
				t.Error("a value changed the provider configuration")
			}
			user, local := got.MCP[odd], got.MCP["local"]
			if user.Headers["X-Value"] != value || user.Headers[odd] != "a"+value+"b" || local.Environment["VALUE"] != value {
				t.Errorf("value changed: %q %q", user.Headers, local.Environment)
			}
			if local.Environment["PATH"] != "/opt/x:"+mcpImagePath || local.Environment["REFUSED"] != "<>" {
				t.Errorf("image and refused variables: %q", local.Environment)
			}
		})
	}
}

// A server called with an empty header or argument fails in a way nobody can
// read, so the run must not start.
func TestBedrockRunFailsWhenMCPValuesAreNotWritten(t *testing.T) {
	req := openCodeMCPRequest(bedrockRunFixture(t))
	c := &covContainer{route: func(provider.ExecConfig) (*provider.ExecResult, error) {
		return covResult("x", preflightDoneMarker+"\n"+preflightFailMarker+preflightStepOpenCodeMCPValues+" \n"), nil
	}}
	_, _, err := New(c, newMemState(), covQuietLogger()).preparePreflightDirs(t.Context(), req, BuildEnvVarsSidecar(req, true), false, true, req.RunID)
	if err == nil || !strings.Contains(err.Error(), "MCP server settings of ada could not be written") {
		t.Fatalf("err = %v", err)
	}
}

// OpenCode finds skills in the project, which a Bedrock run ignores.
func TestBedrockRunNamesItsSkillsFolder(t *testing.T) {
	req := openCodeMCPRequest(bedrockRunFixture(t))
	skills := func() []string {
		env, files := prepareOpenCodeMCP(t, req)
		raw, _ := envValue(env, openCodeConfigEnv)
		var config struct{ Skills []string }
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			t.Fatal(err)
		}
		if _, written := files[openCodeSkillsDir+"/triage/SKILL.md"]; written != (len(req.Skills) > 0) {
			t.Fatalf("skill file written = %v", written)
		}
		return config.Skills
	}
	if got := skills(); len(got) != 0 {
		t.Fatalf("no skills assigned, config names %v", got)
	}
	req.Skills = []SkillBundle{{Slug: "triage", Content: openCodeFixtureSkill}}
	want := "/output/ada/runs/run-1/" + openCodeSkillsDir
	if got := skills(); len(got) != 1 || got[0] != want {
		t.Fatalf("skills = %v, want %s", got, want)
	}
}

func TestBedrockRunRefusesAnMCPConfigTooLargeToStart(t *testing.T) {
	req := openCodeMCPRequest(bedrockRunFixture(t))
	req.CrewMCPConfigJSON = `{"mcpServers":{"` + strings.Repeat("x", maxArgStrLen) + `":{"command":"true"}}}`
	req.runEnv = BuildEnvVarsSidecar(req, true)
	_, err := addOpenCodeProjectConfigToEnv(t.Context(), &adapterTestContainer{}, "ct", req, "/work")
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}

func openCodeOllamaRun() AgentRunRequest {
	return AgentRunRequest{CLIAdapter: "OPENCODE", LLMProvider: "OLLAMA", LLMModel: "ollama/fixture", LocalModelBaseURL: "http://127.0.0.1:9119/v1"}
}

func TestOtherOpenCodeProvidersKeepTheProjectFile(t *testing.T) {
	req := openCodeMCPRequest(openCodeOllamaRun())
	env, files := prepareOpenCodeMCP(t, req)
	if raw, _ := envValue(env, openCodeConfigEnv); strings.Contains(raw, `"mcp"`) {
		t.Errorf("servers delivered twice: %s", raw)
	}
	raw, config := readOpenCodeConfig(t, req, env, files)
	notify := config.MCP[NotifyMCPServerName]
	if len(config.MCP) != 7 || notify.Codemode == nil || *notify.Codemode || notify.Headers["Authorization"] != "Bearer agent-run-token" {
		t.Fatalf("opencode.json = %s", raw)
	}
}
