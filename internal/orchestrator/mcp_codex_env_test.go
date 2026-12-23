package orchestrator

import (
	"bytes"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// eachShell runs the test with the shells /bin/sh is in crew images.
func eachShell(t *testing.T, test func(t *testing.T, shell string)) {
	for _, name := range []string{"bash", "dash"} {
		t.Run(name, func(t *testing.T) {
			shell, err := exec.LookPath(name)
			if err != nil {
				t.Fatal(err)
			}
			test(t, shell)
		})
	}
}

// Names with a meaning in the shell are left out; the rest arrives, and no
// value is ever run.
func TestCodexStdioServerReservedNames(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	agentEnv := map[string]string{"TOKEN": "a[$(touch " + marker + ")]", "UID": "agent-uid"}
	eachShell(t, func(t *testing.T, shell string) {
		for _, name := range []string{"UID", "EUID", "PPID", "OPTIND", "SHELLOPTS", "BASHOPTS", "BASH_ENV", "ENV", "IFS", "RANDOM", "SECONDS", "LINENO", "_"} {
			for _, env := range []map[string]string{
				{name: "${TOKEN}", "KEEP": "${TOKEN}"},
				{name: "a[$(touch " + marker + ")]", "KEEP": "${TOKEN}"},
				{"FROM": "${" + name + "}", "KEEP": "${TOKEN}"},
			} {
				var log bytes.Buffer
				s := codexStdioServerFor(mcpSpec{Name: "srv", Command: "server", Env: env}, AgentRunRequest{Credentials: []Credential{{EnvVarName: "TOKEN", PlainValue: "x"}}},
					slog.New(slog.NewTextHandler(&log, nil)))
				_, got := startCodexServer(t, shell, s, agentEnv)
				if want := map[string]string{"KEEP": agentEnv["TOKEN"]}; !reflect.DeepEqual(got, want) {
					t.Errorf("%v: environment = %q, want %q", env, got, want)
				}
				if strings.Count(log.String(), "reserved by the shell") != 1 || strings.Contains(log.String(), marker) {
					t.Errorf("%v: log = %s", env, &log)
				}
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Error("a value was run as a command")
		}
	})
}

// startCodexServer starts the server as Codex would: with the variables named
// in env_vars, the literal ones, and nothing else of agentEnv. The server
// reports its arguments and environment.
func startCodexServer(t *testing.T, shell string, s codexStdioServer, agentEnv map[string]string) (args []string, env map[string]string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$OUT/args\"\nenv -0 > \"$OUT/env\"\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shell, s.Args...)
	cmd.Args[0] = "sh" // what bash behaves by
	if s.Command == "server" {
		cmd = exec.Command(filepath.Join(dir, "server"), s.Args...)
	}
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "OUT=" + dir}
	if agentEnv["LANG"] != "" {
		cmd.Env = append(cmd.Env, "LANG="+agentEnv["LANG"])
	}
	for _, name := range s.EnvVars {
		if value, ok := agentEnv[name]; ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	for name, value := range s.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, _ := cmd.CombinedOutput()
	if code := cmd.ProcessState.ExitCode(); code != 7 {
		t.Fatalf("exit code %d, want the server's own 7: %s", code, out)
	}
	read := func(name string) []string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	}
	env = map[string]string{}
	for _, entry := range read("env") {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "PATH", "OUT", "PWD", "OLDPWD", "SHLVL", "_":
		default:
			env[name] = value
		}
	}
	return read("args"), env
}

func TestCodexStdioServerEnv(t *testing.T) { eachShell(t, testCodexStdioServerEnv) }

func testCodexStdioServerEnv(t *testing.T, shell string) {
	const secret = "synthetic $(touch x) \"quoted\" 'value'\nline"
	agentEnv := map[string]string{"TOKEN": secret, "OTHER": "synthetic-other", "UNRELATED": "synthetic-unrelated", "HTTP_PROXY": "http://127.0.0.1:9119"}
	args := []string{"two words", `"double" 'single'`, "$(exit 3) `exit 4` $TOKEN", "first\nsecond", "", "-c"}
	for name, tc := range map[string]struct {
		env, want map[string]string
		wrapped   bool
	}{
		"none":            {nil, map[string]string{}, false},
		"literal":         {map[string]string{"MODE": "production", "PRICE": "$5"}, map[string]string{"MODE": "production", "PRICE": "$5"}, false},
		"same name":       {map[string]string{"TOKEN": "${TOKEN}"}, map[string]string{"TOKEN": secret}, false},
		"renamed":         {map[string]string{"SERVER_TOKEN": "${TOKEN}", "MODE": "production"}, map[string]string{"SERVER_TOKEN": secret, "MODE": "production"}, true},
		"both names":      {map[string]string{"SERVER_TOKEN": "${TOKEN}", "TOKEN": "${TOKEN}"}, map[string]string{"SERVER_TOKEN": secret, "TOKEN": secret}, true},
		"swapped":         {map[string]string{"TOKEN": "${OTHER}", "OTHER": "${TOKEN}"}, map[string]string{"TOKEN": "synthetic-other", "OTHER": secret}, true},
		"overridden":      {map[string]string{"TOKEN": "literal", "SERVER_TOKEN": "${TOKEN}"}, map[string]string{"TOKEN": "literal", "SERVER_TOKEN": secret}, true},
		"mixed":           {map[string]string{"URL": `https://"u":${OTHER}@host/$(id)`}, map[string]string{"URL": `https://"u":synthetic-other@host/$(id)`}, true},
		"missing":         {map[string]string{"SERVER_TOKEN": "${ABSENT}", "ABSENT": "${ABSENT}", "MODE": "x"}, map[string]string{"MODE": "x"}, true},
		"bad name":        {map[string]string{"A;exit 9": "${TOKEN}"}, map[string]string{}, false},
		"nothing to drop": {map[string]string{"HERE": "${LANG}"}, map[string]string{"HERE": "C", "LANG": "C"}, true},
		"base env":        {map[string]string{"HERE": "${HTTP_PROXY}"}, map[string]string{"HERE": "http://127.0.0.1:9119"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			got := codexStdioServerFor(mcpSpec{Name: "srv", Command: "server", Args: args, Env: tc.env}, AgentRunRequest{}, nil)
			if wrapped := got.Command == "/bin/sh"; wrapped != tc.wrapped {
				t.Errorf("wrapped = %v", wrapped)
			}
			if tc.wrapped {
				for value := range map[string]bool{"https://": true, "$(id)": true, args[0]: true} {
					if strings.Contains(got.Args[1], value) {
						t.Errorf("the script holds %q:\n%s", value, got.Args[1])
					}
				}
			}
			agent := maps.Clone(agentEnv)
			if name == "nothing to drop" {
				agent["LANG"] = "C"
			}
			gotArgs, env := startCodexServer(t, shell, got, agent)
			if !reflect.DeepEqual(gotArgs, args) {
				t.Errorf("arguments = %q, want %q", gotArgs, args)
			}
			if !reflect.DeepEqual(env, tc.want) {
				t.Errorf("environment = %q, want %q", env, tc.want)
			}
		})
	}
}

// The wrapper becomes the server: same process, so signals reach it.
func TestCodexStdioServerKeepsTheProcess(t *testing.T) {
	s := codexStdioServerFor(mcpSpec{Name: "srv", Command: "/bin/sh", Args: []string{"-c", "echo $$"}, Env: map[string]string{"A": "${B}"}}, AgentRunRequest{}, nil)
	cmd := exec.Command(s.Command, s.Args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != strconv.Itoa(pid) {
		t.Errorf("the server runs as %s, Codex started %d", got, pid)
	}
}

func TestCodexStdioServerNetworkAndLog(t *testing.T) {
	var log bytes.Buffer
	req := AgentRunRequest{sidecarActive: true, Credentials: []Credential{{EnvVarName: "TOKEN", PlainValue: "synthetic-secret"}}}
	s := codexStdioServerFor(mcpSpec{Name: "srv", Command: "server", Env: map[string]string{"A": "${TOKEN}", "B": "${ABSENT}", "NO_PROXY": "own"}},
		req, slog.New(slog.NewTextHandler(&log, nil)))
	want := []string{"ABSENT", "HTTPS_PROXY", "HTTP_PROXY", "NODE_USE_ENV_PROXY", "TOKEN", "http_proxy", "https_proxy", "no_proxy"}
	if !reflect.DeepEqual(s.EnvVars, want) {
		t.Errorf("env_vars = %v, want %v", s.EnvVars, want)
	}
	if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "credential=ABSENT") || strings.Contains(got, "synthetic-secret") {
		t.Errorf("log = %s", got)
	}
}

func TestUndeliveredMCPBindings(t *testing.T) {
	bound := &MCPCredential{PlainValue: "synthetic-secret"}
	req := AgentRunRequest{CLIAdapter: "CODEX_CLI", MCPServers: []MCPServerConfig{
		{ID: "1", Name: "local", Transport: "stdio", Command: "server", Credential: bound},
		{ID: "2", Name: "remote", Transport: "streamable-http", Endpoint: "https://mcp.example.com", Credential: bound},
		{ID: "3", Name: "open", Transport: "stdio", Command: "server"},
	}}
	names := func() (out []string) {
		for _, s := range undeliveredMCPBindings(req) {
			out = append(out, s.Name)
		}
		return out
	}
	if got := names(); !reflect.DeepEqual(got, []string{"local", "remote"}) {
		t.Errorf("Codex: %v", got)
	}
	req.mcpGatewayV1 = true
	if got := names(); !reflect.DeepEqual(got, []string{"local"}) {
		t.Errorf("Codex with the gateway: %v", got)
	}
	req.credDeliveryV2 = true // local is refused, which has its own message
	if got := names(); got != nil {
		t.Errorf("Codex with enforced delivery: %v", got)
	}
	req.CLIAdapter = "CLAUDE_CODE"
	if got := names(); got != nil {
		t.Errorf("Claude Code: %v", got)
	}
}
