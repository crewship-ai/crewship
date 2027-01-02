package orchestrator

import (
	"context"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// ---------------------------------------------------------------------------
// PR-A F1: per-adapter wiring tests for the memory MCP server injection.
//
// Every MCP-capable adapter offers the tools to an opted-in agent with a
// configured sidecar, even without any user-declared servers.
//
// Cursor is intentionally NOT tested here — adapter_cursor.go
// SupportsMCP() returns false because cursor-agent's --print mode ignores
// .cursor/mcp.json. Wiring memory MCP into Cursor would mislead operators
// into thinking memory works there when it does not. See
// adapter_cursor.go SupportsMCP comment + the deferral note in the PR.
// ---------------------------------------------------------------------------

// decodeBase64FromShellScript extracts the first `echo <b64> | base64 -d`
// payload from a writeFileViaContainer-generated shell script and returns
// the decoded bytes. Used by the per-adapter tests below to peek at the
// JSON / TOML content the adapter wrote without standing up a real
// container.
func decodeBase64FromShellScript(t *testing.T, script string) string {
	t.Helper()
	// writeFileViaContainer emits: `... echo <BASE64> | base64 -d > <path> ...`
	re := regexp.MustCompile(`echo ([A-Za-z0-9+/=]+) \| base64 -d`)
	m := re.FindStringSubmatch(script)
	if m == nil {
		// setupMCPConfig uses single-quoted echo: `echo '<B64>' | base64 -d ...`
		re2 := regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)' \| base64 -d`)
		m = re2.FindStringSubmatch(script)
	}
	if m == nil {
		t.Fatalf("no base64 payload found in script: %s", script)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatalf("decode base64 from script: %v", err)
	}
	return string(raw)
}

// findScriptForPath returns the first shell script that mentions the given
// path substring. Each adapter's writer drops one file per WriteMCPConfig
// call; the path substring identifies which CLI's config we're looking at.
func findScriptForPath(t *testing.T, scripts []string, substr string) string {
	t.Helper()
	for _, s := range scripts {
		if strings.Contains(s, substr) {
			return s
		}
	}
	t.Fatalf("no script targeted %q; got %v", substr, scripts)
	return ""
}

// ----------------------------------------------------------------------
// CLAUDE_CODE: .mcp.json (Anthropic schema) → mcpServers.crewship-memory.url
// ----------------------------------------------------------------------

func TestClaudeAdapter_WriteMCPConfig_InjectsMemoryMCPServer(t *testing.T) {
	fake := &adapterTestContainer{}
	a := claudeCodeAdapter{}
	// No user-declared MCP — memory must still appear.
	req := AgentRunRequest{AgentSlug: "alpha", MemoryEnabled: true}
	if err := a.WriteMCPConfig(
		context.Background(), fake, "ct-claude", req, "/work", quietAdapterLogger(),
	); err != nil {
		t.Fatalf("WriteMCPConfig: %v", err)
	}
	script := findScriptForPath(t, fake.execScripts, ".mcp.json")
	body := decodeBase64FromShellScript(t, script)
	if !strings.Contains(body, `"crewship-memory"`) {
		t.Errorf("Claude .mcp.json missing crewship-memory entry; body=%s", body)
	}
	if !strings.Contains(body, "/mcp/memory") {
		t.Errorf("Claude .mcp.json missing /mcp/memory URL; body=%s", body)
	}
}

// ----------------------------------------------------------------------
// CODEX_CLI: .codex/config.toml → [mcp_servers.crewship-memory] url=...
// ----------------------------------------------------------------------

func TestCodexAdapter_WriteMCPConfig_InjectsMemoryMCPServer(t *testing.T) {
	fake := &adapterTestContainer{}
	a := codexAdapter{}
	req := AgentRunRequest{AgentSlug: "beta", MemoryEnabled: true}
	if err := a.WriteMCPConfig(
		context.Background(), fake, "ct-codex", req, "/work", quietAdapterLogger(),
	); err != nil {
		t.Fatalf("WriteMCPConfig: %v", err)
	}
	script := findScriptForPath(t, fake.execScripts, ".codex/config.toml")
	body := decodeBase64FromShellScript(t, script)
	if !strings.Contains(body, "[mcp_servers.crewship-memory]") {
		t.Errorf("Codex config.toml missing [mcp_servers.crewship-memory]; body=%s", body)
	}
	if !strings.Contains(body, "/mcp/memory") {
		t.Errorf("Codex config.toml missing /mcp/memory URL; body=%s", body)
	}
}

// ----------------------------------------------------------------------
// GEMINI_CLI: .gemini/settings.json → mcpServers.crewship-memory.httpUrl
// ----------------------------------------------------------------------

func TestGeminiAdapter_WriteMCPConfig_InjectsMemoryMCPServer(t *testing.T) {
	fake := &adapterTestContainer{}
	a := geminiAdapter{}
	req := AgentRunRequest{AgentSlug: "gamma", MemoryEnabled: true}
	if err := a.WriteMCPConfig(
		context.Background(), fake, "ct-gemini", req, "/work", quietAdapterLogger(),
	); err != nil {
		t.Fatalf("WriteMCPConfig: %v", err)
	}
	script := findScriptForPath(t, fake.execScripts, ".gemini/settings.json")
	body := decodeBase64FromShellScript(t, script)
	if !strings.Contains(body, `"crewship-memory"`) {
		t.Errorf("Gemini settings.json missing crewship-memory; body=%s", body)
	}
	if !strings.Contains(body, "/mcp/memory") {
		t.Errorf("Gemini settings.json missing /mcp/memory URL; body=%s", body)
	}
}

// ----------------------------------------------------------------------
// OPENCODE: opencode.json → mcp.crewship-memory.type=remote url=...
// ----------------------------------------------------------------------

func TestOpenCodeAdapter_WriteMCPConfig_InjectsMemoryMCPServer(t *testing.T) {
	fake := &captureContainer{}
	a := opencodeAdapter{}
	req := AgentRunRequest{AgentSlug: "delta", RunID: "run-1", MemoryEnabled: true}
	if err := a.WriteMCPConfig(
		context.Background(), fake, "ct-opencode", req, "/work", quietAdapterLogger(),
	); err != nil {
		t.Fatalf("WriteMCPConfig: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("wrote %d files, want opencode.json", len(fake.calls))
	}
	body := fake.calls[0].body
	if !strings.Contains(body, `"crewship-memory"`) {
		t.Errorf("OpenCode opencode.json missing crewship-memory; body=%s", body)
	}
	if !strings.Contains(body, `"remote"`) {
		t.Errorf("OpenCode opencode.json missing type=remote; body=%s", body)
	}
	if !strings.Contains(body, "/mcp/memory") {
		t.Errorf("OpenCode opencode.json missing /mcp/memory URL; body=%s", body)
	}
}

// ----------------------------------------------------------------------
// FACTORY_DROID: .factory/mcp.json → mcpServers.crewship-memory.type=http
// ----------------------------------------------------------------------

func TestDroidAdapter_WriteMCPConfig_InjectsMemoryMCPServer(t *testing.T) {
	fake := &adapterTestContainer{}
	a := droidAdapter{}
	req := AgentRunRequest{AgentSlug: "epsilon", MemoryEnabled: true}
	if err := a.WriteMCPConfig(
		context.Background(), fake, "ct-droid", req, "/work", quietAdapterLogger(),
	); err != nil {
		t.Fatalf("WriteMCPConfig: %v", err)
	}
	script := findScriptForPath(t, fake.execScripts, ".factory/mcp.json")
	body := decodeBase64FromShellScript(t, script)
	if !strings.Contains(body, `"crewship-memory"`) {
		t.Errorf("Droid .factory/mcp.json missing crewship-memory; body=%s", body)
	}
	if !strings.Contains(body, `"http"`) {
		t.Errorf("Droid .factory/mcp.json missing type=http; body=%s", body)
	}
	if !strings.Contains(body, "/mcp/memory") {
		t.Errorf("Droid .factory/mcp.json missing /mcp/memory URL; body=%s", body)
	}
}

// ----------------------------------------------------------------------
// CURSOR_CLI: NOT tested for memory MCP — see file header. Verify the
// adapter still does not advertise MCP capability so this deferral is
// load-bearing in the rest of the system.
// ----------------------------------------------------------------------

func TestCursorAdapter_StillNoMCP_MemoryDeferred(t *testing.T) {
	a := cursorAdapter{}
	if a.SupportsMCP() {
		t.Fatal("Cursor adapter now advertises MCP — re-evaluate memory MCP wiring deferral and add a TestCursorAdapter_WriteMCPConfig_InjectsMemoryMCPServer test")
	}
}

// A healthy sidecar can outlive the agent that started it. Run the preflight
// for two different agents of the same crew, including a SkipSidecar worker.
func TestMemoryMCP_AgentOptIn(t *testing.T) {
	for _, adapter := range []string{"CODEX_CLI", "CLAUDE_CODE", "GEMINI_CLI", "OPENCODE", "FACTORY_DROID"} {
		t.Run(adapter, func(t *testing.T) {
			o, container, req := preflightFixture(t)
			req.CLIAdapter = adapter
			req.Credentials = nil
			const custom = "https://memory.example.invalid/mcp"
			for _, tc := range []struct {
				name                      string
				enabled, shared, override bool
			}{
				{"disabled", false, false, false},
				{"enabled", true, false, false},
				{"disabled on shared sidecar", false, true, false},
				{"enabled on shared sidecar", true, true, false},
				{"explicit while disabled", false, false, true},
				{"explicit while enabled", true, false, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					run := req
					run.MemoryEnabled = tc.enabled
					if tc.shared {
						run.AgentID, run.AgentSlug = "agent-2", "peer"
						run.SkipSidecar, run.sidecarHealthy, run.sidecarActive = true, false, false
					}
					if tc.override {
						run.AgentMCPConfigJSON = `{"mcpServers":{"crewship-memory":{"type":"http","url":"` + custom + `"}}}`
					}
					before := len(container.snapshot())
					if _, _, err := o.preparePreflightDirs(t.Context(), run, nil, true, false, "run-1"); err != nil {
						t.Fatal(err)
					}
					config := container.snapshot()[before:]
					if !mcpConfigMentions(config, "crewship-routines") {
						t.Fatal("unrelated MCP server missing")
					}
					if got := mcpConfigMentions(config, MemoryMCPServerName); got != (tc.enabled || tc.override) {
						t.Errorf("memory server present = %t", got)
					}
					if got := mcpConfigMentions(config, "/mcp/memory/"+run.AgentSlug); got != (tc.enabled && !tc.override) {
						t.Errorf("automatic memory URL present = %t", got)
					}
					if got := mcpConfigMentions(config, custom); got != tc.override {
						t.Errorf("explicit URL present = %t", got)
					}
				})
			}
		})
	}
}

// An opted-in Codex agent may inherit a sidecar started by an opted-out
// crewmate. Check both the normal reuse and SkipSidecar paths without
// restarting the shared process or probing twice.
func TestMemoryMCP_CodexReusesSidecar(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        bool
	}{
		{"boot without memory", `,"memory_configured":false`, false},
		{"boot with memory", `,"memory_configured":true`, true},
		{"older sidecar", "", true},
	} {
		for _, path := range []string{"reuse", "skip"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				o, c, req := preflightFixture(t)
				o.SetSidecarEnabled(true)
				o.SetIPCConfig("http://crewshipd:8080", "master")
				req.CLIAdapter, req.RunID = "CODEX_CLI", "run-2"
				req.Credentials = nil
				req.SkipSidecar = path == "skip"
				req.sidecarActive, req.sidecarHealthy = false, false
				fp := sidecarConfigFingerprint("master", nil)
				probes := 0
				c.stdout = func(cfg provider.ExecConfig, stdin string) string {
					if healthySidecarStdout(cfg, stdin) != "" {
						probes++
						return `{"status":"ok","network_mode":"free","config_fingerprint":"` + fp + `"` + tc.field + `}`
					}
					if strings.Contains(strings.Join(cfg.Cmd, " "), "--stop-sidecar") || strings.Contains(stdin, "crewship-sidecar --addr") {
						t.Error("a memory setting must not restart the sidecar")
					}
					return ""
				}
				if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err != nil {
					t.Fatal(err)
				}
				if _, _, err := o.preparePreflightDirs(t.Context(), req, nil, true, false, req.RunID); err != nil {
					t.Fatal(err)
				}
				if probes != 1 || !req.MemoryEnabled {
					t.Fatalf("probes=%d, memory enabled=%v", probes, req.MemoryEnabled)
				}
				if got := mcpConfigMentions(c.snapshot(), MemoryMCPServerName); got != tc.want {
					t.Errorf("memory server present = %t, want %t", got, tc.want)
				}
			})
		}
	}
}

func TestMemoryMCP_CodexNudgeRespectsOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		o, _, req := preflightFixture(t)
		req.MemoryEnabled, req.CLIAdapter = enabled, "CODEX_CLI"
		o.SetMemoryMetrics(highMetrics{})
		if err := o.assembleSystemPrompt(t.Context(), &req); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(req.UserMessage, "[MEMORY NUDGE]") != enabled ||
			strings.Contains(req.SystemPrompt, "[MEMORY INSTRUCTIONS]") != enabled {
			t.Errorf("memory nudge and instructions must match memory_enabled=%t", enabled)
		}
		if !strings.Contains(req.UserMessage, "[COST AWARENESS]") {
			t.Error("memory opt-in must not suppress cost awareness")
		}
	}
}
