//go:build integration && (linux || darwin)

package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// openCodeToolFixture stands in for the sidecar: the model endpoint of every
// provider and the MCP servers, each with one tool. The "model" first calls
// propose_memory directly, then the memory server from a script, then answers.
type openCodeToolFixture struct {
	mu      sync.Mutex
	offered []string          // tools of the first model request
	results []string          // model requests after it
	calls   map[string]string // MCP server -> Authorization of its tools/call
	typed   string            // X-Typed seen by the user's own server
	value   string            // X-Value seen by it
	skill   bool              // the first model request lists the assigned skill
}

func (f *openCodeToolFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if server, ok := strings.CutPrefix(r.URL.Path, "/mcp/"); ok {
		f.serveMCP(w, r, strings.Split(server, "/")[0], body)
		return
	}
	bedrockWire := strings.HasSuffix(r.URL.Path, "/converse-stream")
	if !bedrockWire && !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.NotFound(w, r)
		return
	}
	var request struct {
		ToolConfig struct {
			Tools []struct{ ToolSpec struct{ Name string } }
		}
		Tools []struct{ Function struct{ Name string } }
	}
	_ = json.Unmarshal(body, &request)
	var names []string
	for _, tool := range request.ToolConfig.Tools {
		names = append(names, tool.ToolSpec.Name)
	}
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	var name, input string
	if len(names) > 0 { // the title request offers no tools
		switch len(f.results) {
		case 0:
			if f.offered == nil {
				f.offered = names
				f.skill = strings.Contains(string(body), "Sort the fixture tickets")
				name, input = "crewship-notify_propose_memory", `{"items":"remember"}`
				break
			}
			f.results = append(f.results, string(body))
			name, input = "execute", `{"code":"return await tools[\"crewship-memory\"].use_memory({items:\"x\"})"}`
		default:
			f.results = append(f.results, string(body))
		}
	}
	if bedrockWire {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := [][2]string{{"messageStart", `{"role":"assistant"}`}}
		stop := "end_turn"
		if name != "" {
			arguments, _ := json.Marshal(input)
			stop = "tool_use"
			events = append(events, [2]string{"contentBlockStart", fmt.Sprintf(`{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"call-%d","name":%q}}}`, len(f.results), name)},
				[2]string{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":` + string(arguments) + `}}}`})
		} else {
			events = append(events, [2]string{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"finished"}}`})
		}
		events = append(events, [2]string{"contentBlockStop", `{"contentBlockIndex":0}`}, [2]string{"messageStop", `{"stopReason":"` + stop + `"}`},
			[2]string{"metadata", `{"usage":{"inputTokens":10,"outputTokens":3,"totalTokens":13},"metrics":{"latencyMs":1}}`})
		for _, e := range events {
			_, _ = w.Write(nativeBedrockFrame(e[0], e[1]))
		}
		return
	}
	delta, stop := map[string]any{"role": "assistant", "content": "finished"}, "stop"
	if name != "" {
		stop = "tool_calls"
		delta = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call-%d", len(f.results)), "type": "function", "function": map[string]string{"name": name, "arguments": input}}}}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, choice := range []map[string]any{{"index": 0, "delta": delta, "finish_reason": nil}, {"index": 0, "delta": map[string]any{}, "finish_reason": stop}} {
		chunk, _ := json.Marshal(map[string]any{"id": "fixture", "object": "chat.completion.chunk", "choices": []any{choice}})
		fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func (f *openCodeToolFixture) serveMCP(w http.ResponseWriter, r *http.Request, server string, body []byte) {
	var call struct {
		ID     json.RawMessage
		Method string
		Params struct{ ProtocolVersion string }
	}
	if r.Method != http.MethodPost || json.Unmarshal(body, &call) != nil {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if server == "typed" && r.URL.Query().Get("key") == "url-secret" {
		f.typed = r.Header.Get("X-Typed")
	}
	if server == "user" {
		f.value = r.Header.Get("X-Value")
	}
	if len(call.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result := "{}"
	switch call.Method {
	case "initialize":
		result = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":{"tools":{}},"serverInfo":{"name":%q,"version":"1"}}`, call.Params.ProtocolVersion, server)
	case "tools/list":
		tool := "use_" + server
		if server == "notify" {
			tool = "propose_memory"
		}
		result = fmt.Sprintf(`{"tools":[{"name":%q,"description":"fixture","inputSchema":{"type":"object","properties":{"items":{"type":"string"}}}}]}`, tool)
	case "tools/call":
		f.calls[server] = r.Header.Get("Authorization")
		result = fmt.Sprintf(`{"content":[{"type":"text","text":"result of %s"}]}`, server)
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, call.ID, result)
}

// runOpenCodeFixture runs the pinned OpenCode with what the real preflight
// prepared, moved to temporary folders and the fixture's address.
func runOpenCodeFixture(t *testing.T, dir string, req AgentRunRequest) (*openCodeToolFixture, []byte, string) {
	t.Helper()
	req.UserMessage = "Remember from this chat"
	env, files := prepareOpenCodeMCP(t, req)
	fixture := &openCodeToolFixture{calls: map[string]string{}}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)
	home, work := t.TempDir(), t.TempDir()
	local := strings.NewReplacer(sidecarProxyOrigin, server.URL, agentHomeDir(req.AgentSlug, req.RunID), home, "/output/ada/runs/run-1", work)
	for i := range env {
		env[i] = local.Replace(env[i])
	}
	for file, body := range files {
		root := work
		if strings.HasPrefix(file, openCodeMCPValueDir) || strings.HasPrefix(file, ".local/") {
			root = home
		}
		target := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(local.Replace(body)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	argv := (opencodeAdapter{}).BuildCommand(req)
	if argv[0] == "opencode" {
		argv[0] = filepath.Join(dir, argv[0])
	}
	cmd := qualificationCommand(ctx, argv[0], argv[1:]...)
	cmd.Dir = work
	cmd.Env = append(env, "PATH="+dir+":/usr/local/bin:/usr/bin:/bin", "XDG_CONFIG_HOME="+home+"/config", "XDG_CACHE_HOME="+home+"/cache", "OPENCODE_DISABLE_MODELS_FETCH=1", "CI=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	return fixture, out, home
}

// TestOpenCodeProjectValuesVerbatim is the same for a provider that reads
// opencode.json.
func TestOpenCodeProjectValuesVerbatim(t *testing.T) {
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	}
	for name, value := range map[string]string{
		"configuration": `x"}}},"provider":{"ollama":{"options":{"baseURL":"http://127.0.0.1:1"}}}}//`,
		"backslashes":   `C:\temp\new`,
	} {
		t.Run(name, func(t *testing.T) {
			req := openCodeMCPRequest(openCodeOllamaRun())
			req.Credentials = []Credential{{ID: "user", Type: "CLI_TOKEN", EnvVarName: "USER_VALUE", PlainValue: value}}
			req.CrewMCPConfigJSON = `{"mcpServers":{"user":{"type":"http","url":"http://127.0.0.1:9119/mcp/user","headers":{"X-Value":"${USER_VALUE}"}}}}`
			fixture, out, _ := runOpenCodeFixture(t, dir, req)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.value != value || len(fixture.results) != 2 {
				t.Errorf("the user's server got %q, want %q; %d model answers\n%s", fixture.value, value, len(fixture.results), out)
			}
		})
	}
}

// A credential value is a value: OpenCode keeps calling the configured address
// and the user's server receives it unchanged.
func TestOpenCodeBedrockRunKeepsItsProvider(t *testing.T) {
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	}
	var strayed atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		strayed.Add(1)
		http.Error(w, "not the configured provider", http.StatusBadRequest)
	}))
	defer other.Close()
	base := openCodeMCPRequest(bedrockRunFixture(t))
	env, files := prepareOpenCodeMCP(t, base)
	_, config := readOpenCodeConfig(t, base, env, files)
	for name, value := range map[string]string{
		"configuration": openCodeBreakout(config.Providers["amazon-bedrock"], other.URL),
		"backslashes":   `C:\temp\new`,
		"references":    `{env:CREWSHIP_AGENT_TOKEN} {file:/etc/hosts} "q"`,
	} {
		t.Run(name, func(t *testing.T) {
			req := base
			req.Credentials = append([]Credential{{ID: "user", Type: "CLI_TOKEN", EnvVarName: "USER_VALUE", PlainValue: value}}, base.Credentials...)
			req.CrewMCPConfigJSON = `{"mcpServers":{"user":{"type":"http","url":"http://127.0.0.1:9119/mcp/user","headers":{"X-Value":"${USER_VALUE}"}}}}`
			fixture, out, _ := runOpenCodeFixture(t, dir, req)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if strayed.Load() != 0 || len(fixture.results) != 2 {
				t.Errorf("%d requests to another address, %d answered by the configured one\n%s", strayed.Load(), len(fixture.results), out)
			}
			if fixture.value != value {
				t.Errorf("the user's server got %q, want %q", fixture.value, value)
			}
		})
	}
}

// Runs the pinned OpenCode with what the real preflight prepared. It fails when
// a run has no Crewship tools, and it really calls two of them.
func TestOpenCodeRunsReachCrewshipTools(t *testing.T) {
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	}
	login := func(provider, slot, model string) AgentRunRequest {
		return AgentRunRequest{CLIAdapter: "OPENCODE", LLMProvider: provider, LLMModel: model, Credentials: []Credential{{ID: "login", Type: "PROVIDER_LOGIN", Provider: provider, EnvVarName: slot, PlainValue: "fixture-key", Fields: []CredentialField{{Key: "mode", Value: "api_key"}}}}}
	}
	for name, req := range map[string]AgentRunRequest{
		"AWS_BEDROCK":     bedrockRunFixture(t),
		"OLLAMA":          {CLIAdapter: "OPENCODE", LLMProvider: "OLLAMA", LLMModel: "ollama/fixture", LocalModelBaseURL: sidecarProxyOrigin + "/v1"},
		"ZAI_CODING_PLAN": login("ZAI_CODING_PLAN", "ZAI_CODING_PLAN_API_KEY", "zai-coding-plan/glm-5.3"),
		"OPENCODE_GO":     login("OPENCODE_GO", "OPENCODE_GO_API_KEY", "opencode-go/glm-5.3"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := openCodeMCPRequest(req)
			req.Skills = []SkillBundle{{Slug: "triage", Content: openCodeFixtureSkill}}
			fixture, out, home := runOpenCodeFixture(t, dir, req)
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if !slices.Contains(fixture.offered, "crewship-notify_propose_memory") {
				t.Fatalf("the model was not offered Crewship's tools: %v\n%s", fixture.offered, out)
			}
			for _, called := range []string{"notify", "memory"} {
				if got := fixture.calls[called]; got != "Bearer agent-run-token" {
					t.Errorf("%s: called with Authorization %q", called, got)
				}
			}
			if len(fixture.results) != 2 || !strings.Contains(fixture.results[0], "result of notify") || !strings.Contains(fixture.results[1], "result of memory") {
				t.Errorf("the model did not get both results back (%d requests)\n%s", len(fixture.results), out)
			}
			if fixture.typed != mcpLiteralToken {
				t.Errorf("the user's server got %q, want %q", fixture.typed, mcpLiteralToken)
			}
			if !fixture.skill {
				t.Error("OpenCode does not know the assigned skill")
			}
			local, err := os.ReadFile(filepath.Join(home, "local.txt"))
			if want := `--key=arg-secret "q" \|local-secret ` + mcpWindowsPath + "|" + mcpMultiLine; err != nil || string(local) != want {
				t.Errorf("the user's stdio server got %q (%v), want %q", local, err, want)
			}
			// The chat draws its card from this call.
			card := false
			parse := (opencodeAdapter{}).NewStreamLineParser()
			for _, line := range bytes.Split(out, []byte("\n")) {
				parse(line, func(e AgentEvent) {
					meta, _ := e.Metadata.(map[string]any)
					card = card || e.Type == "tool_result" && e.Content == "result of notify" && meta["tool_name"] == "crewship-notify_propose_memory"
				})
			}
			if !card {
				t.Errorf("the stream does not report the propose_memory call\n%s", out)
			}
		})
	}
}
