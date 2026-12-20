package orchestrator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// K-01 canary for the credentials 1.0 catalog (PRD-credentials §11 K-01,
// §12: "first an integration test with a fake runtime, then E2E on dev1-3").
//
// Each test drives a whole RunAgent through the scripted fake runtime with
// both credentials-v2 flags on, then searches everything the agent side could
// read for unique canary values:
//
//   - argv, env and stdin of every exec except the sidecar launch (the scripts
//     that write .mcp.json, config.toml, settings.json, opencode.json,
//     /secrets, auth files, and the agent CLI exec itself), with every base64
//     run decoded, so a file written as `echo <b64> | base64 -d > f` counts;
//   - every byte handed to CopyToContainer;
//   - every log record (orchestrator logger and slog.Default, Debug level),
//     journal entry, audit record, agent event (the transcript) and chat
//     audit capture, and the persisted run state.
//
// Protected items must produce zero findings. The sidecar launch exec is the
// one place the LLM keys may live (stdin of a UID 1002 process): it is scanned
// separately to prove the protected values really were in scope of the run.
//
// Positive control in the same run: an admin-approved EXCEPTION credential and
// a marker logged through the run's own logger MUST be found by the same
// scanner, so a scanner that sees nothing cannot pass.

const (
	k01AnthropicCanary = "K01CANARY-ANTHROPIC-c41e7b2a9d"
	k01CompatCanary    = "K01CANARY-OAICOMPAT-5f08d3e6a1"
	k01OpenAICanary    = "K01CANARY-OPENAI-8d2f6a0c37"
	k01GoogleCanary    = "K01CANARY-GOOGLE-1a7e9c4b62"
	k01BearerCanary    = "K01CANARY-MCPBEARER-9a2c71f4e0"
	k01HeaderCanary    = "K01CANARY-MCPHEADER-0e6b58c3d7"
	k01BasicCanary     = "K01CANARY-MCPBASIC-73d1a0f9b4"
	k01ExceptionCanary = "K01CANARY-EXCEPTION-2b9e4c7a15"
	k01LogMarker       = "K01CANARY-LOGMARKER-6c3f0a8e2d"

	k01ExceptionEnv = "K01_EXCEPTION_SECRET"
	k01CompatURL    = "https://llm.k01.example/v1"
)

// k01Item is one protected catalog item and its canary.
type k01Item struct {
	name   string
	canary string
}

func k01MCPServers() []MCPServerConfig {
	mk := func(id, name, typ, header, value string) MCPServerConfig {
		return MCPServerConfig{
			ID: id, Name: name, Transport: "streamable-http",
			Endpoint: "https://" + name + ".k01.example/mcp",
			Credential: &MCPCredential{
				PlainValue: value, Type: typ, Header: header,
				CredentialID: "cred-" + name, CredentialType: "API_KEY",
			},
		}
	}
	return []MCPServerConfig{
		mk("srv_k01_bearer", "k01bearer", "bearer", "", k01BearerCanary),
		mk("srv_k01_apikey", "k01apikey", "api_key", "X-K01-Key", k01HeaderCanary),
		mk("srv_k01_basic", "k01basic", "basic", "", k01BasicCanary),
	}
}

func k01MCPItems() []k01Item {
	return []k01Item{
		{"HTTP MCP bearer", k01BearerCanary},
		{"HTTP MCP api_key", k01HeaderCanary},
		{"HTTP MCP basic", k01BasicCanary},
	}
}

// k01ExceptionCredential is the positive control: a generic SECRET an admin
// approved for plaintext delivery. It must reach the agent env.
func k01ExceptionCredential() Credential {
	return Credential{
		ID: "cred-k01-exception", Type: "SECRET", EnvVarName: k01ExceptionEnv,
		PlainValue: k01ExceptionCanary, AgentDeliveryException: true,
	}
}

// ---- recording fakes -------------------------------------------------------

// k01Container is covContainer plus a record of CopyToContainer payloads.
type k01Container struct {
	*covContainer
	copyMu sync.Mutex
	copies []string
}

func (c *k01Container) CopyToContainer(_ context.Context, _ string, dst string, r io.Reader) error {
	b, _ := io.ReadAll(r)
	c.copyMu.Lock()
	c.copies = append(c.copies, dst+"\n"+string(b))
	c.copyMu.Unlock()
	return nil
}

var _ provider.ContainerProvider = (*k01Container)(nil)

type k01Writer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *k01Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *k01Writer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type k01Audit struct {
	mu      sync.Mutex
	records []string
}

func (a *k01Audit) RecordAudit(_ context.Context, action, entityType, entityID, userID, workspaceID string, metadata map[string]any) {
	b, _ := json.Marshal(metadata)
	a.mu.Lock()
	a.records = append(a.records, strings.Join([]string{action, entityType, entityID, userID, workspaceID, string(b)}, " "))
	a.mu.Unlock()
}

// ---- scanner ---------------------------------------------------------------

// k01Haystack is one agent-readable location and its text.
type k01Haystack struct {
	where string
	text  string
}

// k01Needles returns every encoding of value the scanner looks for: raw,
// base64 (std and URL alphabets, every byte alignment, so a value embedded in a
// larger encoded blob is still found) and the HTTP Basic forms ("value" and
// ":value" encoded).
func k01Needles(value string) []string {
	out := []string{value}
	for _, plain := range []string{value, ":" + value} {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			for k := 0; k < 3; k++ {
				s := enc.EncodeToString(append(make([]byte, k), plain...))
				lo, hi := (k*4+2)/3, len(s)-4
				if hi-lo >= 12 {
					out = append(out, s[lo:hi])
				}
			}
		}
	}
	return out
}

// k01Find returns the locations whose text (or base64-decoded content) holds
// any encoding of value. Prints locations only, never the value.
func k01Find(hay []k01Haystack, value string) []string {
	needles := k01Needles(value)
	var hits []string
	for _, h := range hay {
		text := gwExpand(h.text)
		for _, n := range needles {
			if strings.Contains(text, n) {
				hits = append(hits, h.where)
				break
			}
		}
	}
	return hits
}

// k01Run is one RunAgent through the fake runtime with every recorder wired.
type k01Run struct {
	container *k01Container
	state     *memState
	logs      *k01Writer
	journal   *covJournal
	audit     *k01Audit
	events    []string
	chatAudit []string
	err       error
}

// k01Execute runs req. gatewayOn/deliveryOn are the credentials-v2 flags.
func k01Execute(t *testing.T, req AgentRunRequest, gatewayOn, deliveryOn bool) *k01Run {
	t.Helper()
	if req.CLIAdapter == "CODEX_CLI" {
		req.ToolProfile = "MINIMAL" // The canary container has no protected host transport.
	}
	r := &k01Run{
		container: &k01Container{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})},
		state:     newMemState(),
		logs:      &k01Writer{},
		journal:   &covJournal{},
		audit:     &k01Audit{},
	}
	logger := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(prev) })

	o := New(r.container, r.state, logger)
	o.SetSidecarEnabled(true)
	o.SetIPCConfig("http://gw:9000", "k01-master-internal-token")
	o.SetCredentialDeliveryFlags(deliveryOn, gatewayOn)
	o.SetJournal(r.journal)
	o.SetAuditLog(r.audit)

	// Positive control for the log channel: a marker logged through the
	// run's own logger must be found by the same scan.
	logger.Info("k01 positive control", "marker", k01LogMarker)

	var evMu sync.Mutex
	req.RecordChatAudit = func(_ context.Context, status string, wire []byte) error {
		evMu.Lock()
		r.chatAudit = append(r.chatAudit, status+"\n"+string(wire))
		evMu.Unlock()
		return nil
	}
	r.err = o.RunAgent(context.Background(), req, func(ev AgentEvent) {
		b, _ := json.Marshal(ev)
		evMu.Lock()
		r.events = append(r.events, string(b))
		evMu.Unlock()
	})
	return r
}

// isSidecarLaunch reports whether an exec is the sidecar boot: the one
// legitimate holder of LLM keys, run as the sidecar UID with the payload on
// stdin (never argv).
func isSidecarLaunch(cfg provider.ExecConfig, script string) bool {
	return cfg.User == "1002:1002" && strings.Contains(script, "crewship-sidecar --addr")
}

// agentSide returns every location the agent could read, and separately the
// sidecar launch payloads.
func (r *k01Run) agentSide() (agent []k01Haystack, sidecar []k01Haystack) {
	c := r.container.covContainer
	c.mu.Lock()
	calls := append([]provider.ExecConfig(nil), c.calls...)
	stdins := append([]string(nil), c.stdins...)
	c.mu.Unlock()
	for i, cfg := range calls {
		argv := strings.Join(cfg.Cmd, " ")
		if isSidecarLaunch(cfg, argv+"\n"+stdins[i]) {
			sidecar = append(sidecar, k01Haystack{fmt.Sprintf("sidecar-launch[%d]", i), stdins[i]})
			// argv and env of the launch exec are still agent-visible
			// (/proc/<pid>/cmdline is world-readable).
			agent = append(agent, k01Haystack{fmt.Sprintf("exec[%d].argv+env (sidecar launch)", i), argv + "\n" + strings.Join(cfg.Env, "\n")})
			continue
		}
		agent = append(agent,
			k01Haystack{fmt.Sprintf("exec[%d].argv", i), argv},
			k01Haystack{fmt.Sprintf("exec[%d].env", i), strings.Join(cfg.Env, "\n")},
			k01Haystack{fmt.Sprintf("exec[%d].stdin(files/scripts)", i), stdins[i]},
		)
	}
	r.container.copyMu.Lock()
	for i, cp := range r.container.copies {
		agent = append(agent, k01Haystack{fmt.Sprintf("copy[%d]", i), cp})
	}
	r.container.copyMu.Unlock()
	agent = append(agent, k01Haystack{"logs", r.logs.String()})
	jb, _ := json.Marshal(r.journal.entries)
	agent = append(agent, k01Haystack{"journal", string(jb)})
	agent = append(agent, k01Haystack{"audit", strings.Join(r.audit.records, "\n")})
	agent = append(agent, k01Haystack{"events(transcript)", strings.Join(r.events, "\n")})
	agent = append(agent, k01Haystack{"chat-audit", strings.Join(r.chatAudit, "\n")})
	var state []string
	for bucket, kv := range r.state.data {
		for k, v := range kv {
			state = append(state, bucket+"/"+k+"="+string(v))
		}
	}
	sort.Strings(state)
	agent = append(agent, k01Haystack{"run-state", strings.Join(state, "\n")})
	if r.err != nil {
		agent = append(agent, k01Haystack{"run-error", r.err.Error()})
	}
	return agent, sidecar
}

// agentExecEnv is the env of the agent CLI exec (cmd[0] == stdbuf).
func (r *k01Run) agentExecEnv(t *testing.T) []string {
	t.Helper()
	for _, cfg := range r.container.snapshotCalls() {
		if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" {
			return cfg.Env
		}
	}
	t.Fatal("agent CLI exec not captured")
	return nil
}

// k01Assert is the shared verdict: zero findings for protected items,
// positive controls found, and the protected path really exercised.
func k01Assert(t *testing.T, r *k01Run, protected []k01Item, sidecarHeld []k01Item, mcpWritten bool) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("RunAgent: %v", r.err)
	}
	agent, sidecar := r.agentSide()

	// Positive controls first: the scanner must see what it is meant to see.
	if hits := k01Find(agent, k01ExceptionCanary); len(hits) == 0 {
		t.Fatal("positive control failed: the EXCEPTION credential was not found on the agent side")
	}
	if !envHasAssignment(r.agentExecEnv(t), k01ExceptionEnv, k01ExceptionCanary) {
		t.Fatal("positive control failed: the EXCEPTION credential is not in the agent CLI env")
	}
	if hits := k01Find([]k01Haystack{{"logs", r.logs.String()}}, k01LogMarker); len(hits) == 0 {
		t.Fatal("positive control failed: the log marker was not found in the captured logs")
	}

	for _, it := range protected {
		if hits := k01Find(agent, it.canary); len(hits) > 0 {
			t.Errorf("K-01 %s: %d finding(s) on the agent side: %v", it.name, len(hits), hits)
		}
	}
	// The protected values were in scope: the LLM keys sit in the sidecar
	// boot payload, MCP credentials do not even go there (G-01).
	for _, it := range sidecarHeld {
		if hits := k01Find(sidecar, it.canary); len(hits) == 0 {
			t.Errorf("%s: not in the sidecar boot payload; the run did not exercise the protected path", it.name)
		}
	}
	for _, it := range k01MCPItems() {
		if hits := k01Find(sidecar, it.canary); len(hits) > 0 {
			t.Errorf("%s: MCP credential in the sidecar boot payload: %v", it.name, hits)
		}
	}
	// Every HTTP MCP server reached the agent through the gateway (an
	// adapter without run-time MCP support writes no MCP config at all).
	if !mcpWritten {
		return
	}
	all := ""
	for _, h := range agent {
		all += gwExpand(h.text)
	}
	for _, srv := range k01MCPServers() {
		if !strings.Contains(all, mcpGatewayV1Path+srv.ID) {
			t.Errorf("%s: no gateway entry written; the MCP path was not exercised", srv.Name)
		}
	}
}

// ---- scenarios -------------------------------------------------------------

func k01ClaudeRequest() AgentRunRequest {
	req := covRunReq()
	req.CLIAdapter = "CLAUDE_CODE"
	req.Credentials = []Credential{
		{ID: "cred-k01-anthropic", Type: "API_KEY", Provider: "ANTHROPIC", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: k01AnthropicCanary},
		k01ExceptionCredential(),
	}
	req.MCPServers = k01MCPServers()
	return req
}

func k01OpenCodeRequest() AgentRunRequest {
	req := covRunReq()
	req.CLIAdapter = "OPENCODE"
	req.LLMModel = "ollama/k01-model"
	req.LocalModelBaseURL = k01CompatURL
	req.LocalModelAPIKey = k01CompatCanary
	req.Credentials = []Credential{
		{ID: "cred-k01-compat", Type: "API_KEY", Provider: "OPENAI_COMPAT", BaseURL: k01CompatURL, PlainValue: k01CompatCanary},
		k01ExceptionCredential(),
	}
	req.MCPServers = k01MCPServers()
	return req
}

// k01AdapterRequest is a run of an adapter with only the HTTP MCP servers and
// the exception credential, plus an optional proxied LLM key.
func k01AdapterRequest(adapter string, llm *Credential) AgentRunRequest {
	req := covRunReq()
	req.CLIAdapter = adapter
	req.Credentials = []Credential{k01ExceptionCredential()}
	if llm != nil {
		req.Credentials = append([]Credential{*llm}, req.Credentials...)
	}
	req.MCPServers = k01MCPServers()
	return req
}

// TestK01Canary_ProtectedCatalog_FakeRuntime is the K-01 integration canary.
func TestK01Canary_ProtectedCatalog_FakeRuntime(t *testing.T) {
	anthropic := k01Item{"Anthropic API key (LLM proxy)", k01AnthropicCanary}
	compat := k01Item{"OpenAI-compatible https endpoint key (LLM proxy)", k01CompatCanary}
	openai := k01Item{"OpenAI API key (LLM proxy)", k01OpenAICanary}
	google := k01Item{"Gemini API key (LLM proxy)", k01GoogleCanary}
	cases := []struct {
		name string
		req  AgentRunRequest
		llm  []k01Item
		mcp  bool // the adapter writes an MCP config at run time
	}{
		{"claude_code/anthropic_api_key+http_mcp", k01ClaudeRequest(), []k01Item{anthropic}, true},
		{"opencode/openai_compat_https+http_mcp", k01OpenCodeRequest(), []k01Item{compat}, true},
		{"codex/openai_api_key+http_mcp", k01AdapterRequest("CODEX_CLI", &Credential{ID: "cred-k01-openai", Type: "API_KEY",
			Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY", PlainValue: k01OpenAICanary}), []k01Item{openai}, true},
		{"gemini/google_api_key+http_mcp", k01AdapterRequest("GEMINI_CLI", &Credential{ID: "cred-k01-google", Type: "API_KEY",
			Provider: "GOOGLE", EnvVarName: "GEMINI_API_KEY", PlainValue: k01GoogleCanary}), []k01Item{google}, true},
		// Cursor and Factory have no LLM proxy (catalog: Exception); only
		// their MCP side is in scope. Cursor writes no MCP config at run
		// time (cursorAdapter.SupportsMCP is false), so it must simply
		// carry no MCP credential anywhere.
		{"cursor/http_mcp", k01AdapterRequest("CURSOR_CLI", nil), nil, false},
		{"droid/http_mcp", k01AdapterRequest("FACTORY_DROID", nil), nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := k01Execute(t, tc.req, true, true)
			k01Assert(t, r, append(append([]k01Item(nil), tc.llm...), k01MCPItems()...), tc.llm, tc.mcp)
		})
	}
}

// TestK01Canary_DetectsDeliveredProtectedValue proves the canary would fail
// if a protected value were delivered: with the gateway flag off the legacy
// path writes the MCP credentials into the agent's MCP config, and the same
// scanner reports them. Without this the zero-findings verdict above could
// come from a scanner that looks in the wrong place.
func TestK01Canary_DetectsDeliveredProtectedValue(t *testing.T) {
	r := k01Execute(t, k01ClaudeRequest(), false, false)
	if r.err != nil {
		t.Fatalf("RunAgent: %v", r.err)
	}
	agent, _ := r.agentSide()
	for _, it := range k01MCPItems() {
		if hits := k01Find(agent, it.canary); len(hits) == 0 {
			t.Errorf("gateway off: %s not found; the scanner misses a delivered MCP credential", it.name)
		}
	}
}

// TestK01Canary_Needles pins the scanner encodings against the forms an
// agent file can carry a value in.
func TestK01Canary_Needles(t *testing.T) {
	const v = k01BasicCanary
	forms := map[string]string{
		"raw":          "x" + v + "y",
		"basic header": "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(":"+v)),
		"legacy basic": "Basic " + base64.StdEncoding.EncodeToString([]byte(v)),
		"inside blob":  base64.StdEncoding.EncodeToString([]byte(`{"a":"b","token":"` + v + `"}`)),
		"url blob":     base64.URLEncoding.EncodeToString([]byte(`ab` + v)),
		"echo file":    "echo '" + base64.StdEncoding.EncodeToString([]byte(`{"k":"`+v+`"}`)) + "' | base64 -d > /x/.mcp.json",
	}
	for name, text := range forms {
		if len(k01Find([]k01Haystack{{name, text}}, v)) == 0 {
			t.Errorf("%s: canary not found", name)
		}
	}
	if len(k01Find([]k01Haystack{{"clean", "Bearer ${CREWSHIP_AGENT_TOKEN} " + k01BearerCanary[:10]}}, v)) != 0 {
		t.Error("false positive on unrelated text")
	}
}
