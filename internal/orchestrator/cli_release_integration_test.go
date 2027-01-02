//go:build integration && (linux || darwin)

package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// Explicit packaging/argv qualification against installed upstream releases.
// Supply an isolated directory populated with the selected public packages.
// No inherited provider credentials, host configuration or model calls are used.
func TestCurrentCLIReleaseCommands(t *testing.T) {
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR to the isolated upstream binaries")
	}
	for _, tc := range []struct {
		adapter string
		help    []string
		flags   []string
	}{
		{"OPENCODE", []string{"run", "--help"}, []string{"--format", "--model", "--standalone", "--thinking", "--file"}},
		{"CLAUDE_CODE", []string{"--help"}, []string{"--print", "--output-format", "--include-partial-messages", "--setting-sources", "--strict-mcp-config", "--tools", "--no-session-persistence"}},
		{"CODEX_CLI", []string{"exec", "--help"}, []string{"--json", "--sandbox", "--skip-git-repo-check", "--image"}},
		{"GEMINI_CLI", []string{"--help"}, []string{"--prompt", "--output-format", "--model"}},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			cli, ok := devcontainer.AdapterCLIFor(tc.adapter)
			if !ok {
				t.Fatal("missing provisioner recipe")
			}
			home := t.TempDir()
			env := []string{"HOME=" + home, "PATH=" + dir + ":/usr/local/bin:/usr/bin:/bin", "XDG_CONFIG_HOME=" + home + "/config", "XDG_DATA_HOME=" + home + "/data", "XDG_CACHE_HOME=" + home + "/cache", "DISABLE_AUTOUPDATER=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1", "CI=1"}
			run := func(args ...string) string {
				ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
				defer cancel()
				cmd := qualificationCommand(ctx, filepath.Join(dir, cli.Binary), args...)
				cmd.Env, cmd.Dir = env, home
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v\n%s", cli.Binary, args, err, out)
				}
				return string(out)
			}
			version := strings.TrimSpace(run("--version"))
			if got := devcontainer.ObservedToolVersion(cli.Binary, version); got != cli.Version {
				t.Fatalf("actual %q, expected %s", version, cli.Version)
			}
			help := run(tc.help...)
			for _, flag := range tc.flags {
				if !strings.Contains(help, flag) {
					t.Errorf("upstream removed %s", flag)
				}
			}
		})
	}
}

// Exercise the generated provider configuration and the real V2 wire format
// against a local synthetic endpoint, with no paid calls or inherited secrets.
func TestOpenCodeV2LocalEndpoint(t *testing.T) {
	if _, err := os.Stat("/etc/opencode"); err == nil {
		t.Fatal("run native qualification in an image without managed /etc/opencode configuration")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	}
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			requests.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Crewship fixture response\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/api/tags") {
			io.WriteString(w, `{"models":[{"name":"crewship-fixture"}]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/api/show") {
			io.WriteString(w, `{"capabilities":["completion","tools"]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	req := AgentRunRequest{CLIAdapter: "OPENCODE", LLMProvider: "OLLAMA", LLMModel: "ollama/crewship-fixture", LocalModelBaseURL: server.URL + "/v1", UserMessage: "Reply with the fixture response"}
	generated, ok := localModelConfigEnv(req, false)
	if !ok {
		t.Fatal("missing config")
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(generated, "OPENCODE_CONFIG_CONTENT=")), &config); err != nil {
		t.Fatal(err)
	}
	config["agents"] = map[string]any{"title": map[string]any{"model": "ollama/crewship-fixture"}}
	config["policies"] = []map[string]string{{"action": "provider.use", "resource": "*", "effect": "deny"}, {"action": "provider.use", "resource": "ollama", "effect": "allow"}}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	command := (opencodeAdapter{}).BuildCommand(req)
	cmd := qualificationCommand(ctx, filepath.Join(dir, "opencode"), command[1:]...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PATH=" + dir + ":/usr/local/bin:/usr/bin:/bin", "XDG_CONFIG_HOME=" + home + "/config", "XDG_DATA_HOME=" + home + "/data", "XDG_CACHE_HOME=" + home + "/cache", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_CONFIG_CONTENT=" + string(raw), "OPENCODE_CONFIG_PROJECT_DISABLE=1", "OPENCODE_DISABLE_CLAUDE_CODE=1", "CI=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("native run: %v\n%s", err, out)
	}
	parse := (opencodeAdapter{}).NewStreamLineParser()
	var text strings.Builder
	var failed bool
	for _, line := range bytes.Split(out, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		parse(line, func(e AgentEvent) {
			if e.Type == "text" {
				text.WriteString(e.Content)
			}
			if e.Type == "error" {
				failed = true
			}
		})
	}
	if failed || requests.Load() == 0 || !strings.Contains(text.String(), "Crewship fixture response") {
		t.Fatalf("requests=%d failed=%t text=%s\n%s", requests.Load(), failed, text.String(), out)
	}
}

// --max-turns is hidden from Claude's normal help in 2.1.325. Verify the
// adapter reaches a local provider with and without an explicit chat cap.
func TestCurrentClaudeCLIAdapterArguments(t *testing.T) {
	t.Run("interactive", func(t *testing.T) { checkClaudeCLIArguments(t, 0) })
	t.Run("explicit", func(t *testing.T) { checkClaudeCLIArguments(t, 1) })
}

func checkClaudeCLIArguments(t *testing.T, turns int) {
	if _, err := os.Stat("/etc/claude-code"); err == nil {
		t.Fatal("run native qualification without managed /etc/claude-code configuration")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	dir := os.Getenv("CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	if dir == "" {
		t.Fatal("set CREWSHIP_CLI_QUALIFICATION_BIN_DIR")
	}
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/messages" {
			requests.Add(1)
		}
		if r.Method != "POST" || r.URL.Path != "/v1/messages" {
			http.Error(w, "local fixture only", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct{ kind, body string }{
			{"message_start", `{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Crewship local qualification reply"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			io.WriteString(w, "event: "+event.kind+"\ndata: "+event.body+"\n\n")
		}

	}))
	defer server.Close()
	req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", LLMModel: "claude-sonnet-4-6", ToolProfile: "MINIMAL", InteractiveChat: true, MaxTurns: turns, UserMessage: "Reply with one word"}
	argv := (claudeCodeAdapter{}).BuildCommand(req)
	home := t.TempDir()
	// Provisioning creates this file in the container's /crew/runs tree.
	// Translate that container path to the isolated host qualification fixture.
	mcpPath := filepath.Join(home, "mcp.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for i, arg := range argv {
		if arg == "--mcp-config" && i+1 < len(argv) {
			argv[i+1] = mcpPath
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := qualificationCommand(ctx, filepath.Join(dir, "claude"), argv[1:]...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PATH=" + dir + ":/usr/local/bin:/usr/bin:/bin", "XDG_CONFIG_HOME=" + home + "/config", "XDG_DATA_HOME=" + home + "/data", "XDG_CACHE_HOME=" + home + "/cache", "DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ANTHROPIC_API_KEY=crewship-local-fixture", "ANTHROPIC_BASE_URL=" + server.URL, "CI=1"}
	out, err := cmd.CombinedOutput()
	if err != nil || requests.Load() == 0 || !strings.Contains(string(out), "Crewship local qualification reply") {
		t.Fatalf("argv did not reach local provider: %v requests=%d\n%s", err, requests.Load(), out)
	}
}

// Each native launcher may spawn children. Cancel its owned process group so
// a timed-out probe cannot leave a native CLI retrying after its wrapper dies.
func qualificationCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
