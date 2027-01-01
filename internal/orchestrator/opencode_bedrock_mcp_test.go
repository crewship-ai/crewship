package orchestrator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

const (
	mcpLiteralToken = `typed-in "token" \1`
	mcpRouteToken   = "route-token-of-this-run"
)

// openCodeMCPRequest adds what a chat turn carries: the built-in servers and
// three the user declared, one holding a reference and two a typed-in value.
func openCodeMCPRequest(req AgentRunRequest) AgentRunRequest {
	req.AgentID, req.AgentSlug, req.CrewID, req.RunID = "agent", "ada", "crew", "run-1"
	req.ContainerID, req.WorkspaceID = "container", "ws"
	req.MemoryEnabled, req.sidecarActive, req.sidecarHealthy = true, true, true
	literal, _ := json.Marshal(mcpLiteralToken)
	req.CrewMCPConfigJSON = `{"mcpServers":{
		"by-ref":{"type":"http","url":"http://127.0.0.1:9119/mcp/by-ref","headers":{"Authorization":"Bearer ${CREWSHIP_AGENT_TOKEN}","X-Key":"` + routedProviderDummyKey + `"}},
		"typed":{"type":"http","url":"http://127.0.0.1:9119/mcp/typed?key=url-secret","headers":{"X-Typed":` + string(literal) + `}},
		"local":{"command":"true","env":{"LOCAL_TOKEN":"local-secret"}}}}`
	return req
}

// prepareOpenCodeMCP runs the real preflight and returns the environment of the
// run and the files written into the container, by path.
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
	}
	return env, files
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
	raw, _ := envValue(env, openCodeConfigEnv)
	var config struct {
		Model     string
		Policies  []map[string]string
		Providers map[string]json.RawMessage
		MCP       map[string]struct {
			Type, URL            string
			Codemode             *bool
			Headers, Environment map[string]string
		}
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	if config.Model != req.LLMModel || len(config.Policies) != 2 || len(config.Providers) != 1 {
		t.Fatalf("the provider part of the configuration changed: %s", raw)
	}
	for _, name := range []string{MemoryMCPServerName, NotifyMCPServerName, RoutinesMCPServerName, "crewship-issues", "by-ref"} {
		if got := config.MCP[name].Headers["Authorization"]; got != "Bearer {env:CREWSHIP_AGENT_TOKEN}" {
			t.Errorf("%s: Authorization = %q", name, got)
		}
	}
	for name, server := range config.MCP {
		if direct := server.Codemode != nil && !*server.Codemode; direct != (name == NotifyMCPServerName) {
			t.Errorf("%s: direct tools = %v", name, direct)
		}
	}

	// Every process of the agent inherits the variable.
	for _, secret := range []string{"agent-run-token", "url-secret", "local-secret", "typed-in", "never-in-agent-env"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the environment variable holds %q", secret)
		}
	}
	for field, want := range map[string]string{
		config.MCP["typed"].URL:                        "http://127.0.0.1:9119/mcp/typed?key=url-secret",
		config.MCP["typed"].Headers["X-Typed"]:         mcpLiteralToken,
		config.MCP["local"].Environment["LOCAL_TOKEN"]: "local-secret",
		config.MCP["by-ref"].Headers["X-Key"]:          routedProviderDummyKey,
	} {
		name, ok := strings.CutPrefix(field, "{file:"+agentHomeDir(req.AgentSlug, req.RunID)+"/")
		if got := files[strings.TrimSuffix(name, "}")]; !ok || got != want {
			t.Errorf("%q names a file holding %q, want %q", field, got, want)
		}
	}

	// The route token belongs to the provider alone.
	if strings.Count(raw, mcpRouteToken) != 1 || !strings.Contains(string(config.Providers["amazon-bedrock"]), mcpRouteToken) {
		t.Error("the route token is missing from the provider or reached an MCP server")
	}
}

func TestBedrockRunRefusesAnMCPConfigTooLargeToStart(t *testing.T) {
	req := openCodeMCPRequest(bedrockRunFixture(t))
	req.CrewMCPConfigJSON = `{"mcpServers":{"big":{"command":"true","args":["` + strings.Repeat("x", maxArgStrLen) + `"]}}}`
	_, err := addOpenCodeMCPToEnv(t.Context(), &adapterTestContainer{}, "ct", req, BuildEnvVarsSidecar(req, true), nil)
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}

func TestOtherOpenCodeProvidersKeepTheProjectFile(t *testing.T) {
	req := openCodeMCPRequest(AgentRunRequest{CLIAdapter: "OPENCODE", LLMProvider: "OLLAMA", LLMModel: "ollama/fixture", LocalModelBaseURL: "http://127.0.0.1:9119/v1"})
	env, files := prepareOpenCodeMCP(t, req)
	if raw, _ := envValue(env, openCodeConfigEnv); strings.Contains(raw, `"mcp"`) {
		t.Errorf("servers delivered twice: %s", raw)
	}
	var file struct {
		MCP map[string]struct{ Codemode *bool }
	}
	if err := json.Unmarshal([]byte(files["opencode.json"]), &file); err != nil {
		t.Fatal(err)
	}
	if notify := file.MCP[NotifyMCPServerName]; len(file.MCP) != 7 || notify.Codemode == nil || *notify.Codemode {
		t.Fatalf("opencode.json = %s", files["opencode.json"])
	}
}
