package orchestrator

// Coverage tests for exec_sidecar.go: PreRunInstallPackages, checkSidecar,
// startSidecar, credTypeToProvider. Uses covContainer, a scripted
// ContainerProvider fake that records every Exec call and lets each test
// route replies / exit codes per script.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// covContainer is a scripted ContainerProvider fake shared by the *_cov_test
// files. route (optional) inspects each ExecConfig and may return a reply;
// returning (nil, nil) falls through to a default empty-success result.
// inspect (optional) keys exit codes by ExecID.
type covContainer struct {
	mu    sync.Mutex
	calls []provider.ExecConfig
	// agentInspects counts the terminal agent-exec inspections, for the
	// detached-then-flips tests (#2626).
	agentInspects atomic.Int64
	// tmuxAliveOut / tmuxStopOut let a test flip the runtime-probe answers
	// after construction (#2626 detached-hold tests): the watcher must see
	// the runtime alive, then gone.
	tmuxMu       sync.Mutex
	tmuxAliveOut string
	tmuxStopOut  string
	// stdins holds each call's drained stdin, parallel to calls. The merged
	// preflight script (#1646) rides stdin rather than argv, so a fake that
	// only recorded Cmd would see an exec that says nothing about its work.
	stdins  []string
	route   func(cfg provider.ExecConfig) (*provider.ExecResult, error)
	inspect func(execID string) (bool, int, error)
	// expectedHash, when non-empty, makes covContainer implement the
	// sidecarHashReporter interface checkSidecar type-asserts for #1008
	// stale-sidecar detection. Empty (the default) leaves it fail-open.
	expectedHash string
}

// ExpectedSidecarHash lets covContainer stand in for a provider that knows the
// on-disk sidecar build hash (#1008).
func (c *covContainer) ExpectedSidecarHash() string { return c.expectedHash }

func (c *covContainer) snapshotCalls() []provider.ExecConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]provider.ExecConfig, len(c.calls))
	copy(out, c.calls)
	return out
}

func (c *covContainer) EnsureCrewRuntime(_ context.Context, _ provider.CrewConfig) (string, error) {
	return "cov-container", nil
}
func (c *covContainer) StopCrewRuntime(_ context.Context, _ string) error   { return nil }
func (c *covContainer) RemoveCrewRuntime(_ context.Context, _ string) error { return nil }
func (c *covContainer) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: id, ImageID: launchDescriptor().ImageID, Uptime: "first", State: "running"}, nil
}
func (c *covContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	// Drain stdin once, then hand the recorded call and the router each their
	// own reader over the same bytes, so an assertion on the merged preflight
	// script does not race the router that already consumed it.
	var stdin string
	if cfg.Stdin != nil {
		b, _ := io.ReadAll(cfg.Stdin)
		stdin = string(b)
	}
	recorded := cfg
	if stdin != "" {
		recorded.Stdin = strings.NewReader(stdin)
	}
	c.mu.Lock()
	c.calls = append(c.calls, recorded)
	c.stdins = append(c.stdins, stdin)
	c.mu.Unlock()
	if len(cfg.Cmd) > 1 && cfg.Cmd[0] == "codex" && cfg.Cmd[1] == "sandbox" {
		return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(probeOutput))}, nil
	}
	if c.route != nil {
		routed := cfg
		if stdin != "" {
			routed.Stdin = strings.NewReader(stdin)
		}
		res, err := c.route(routed)
		if res != nil || err != nil {
			return res, err
		}
	}
	// A container that really runs the merged preflight script ends it by
	// printing the completion marker; Flush requires that as proof the script
	// was delivered at all (#1779). Without it this fake would model a runtime
	// that silently drops stdin — a real failure mode, but not the one these
	// tests are about.
	// Likewise a real sidecar launch script ends by printing sidecarReadyLine
	// once its sidecar answers; startSidecar requires it next to exit 0.
	out := ""
	if stdin != "" && len(cfg.Cmd) == 1 && (cfg.Cmd[0] == "sh" || cfg.Cmd[0] == "/bin/sh") {
		out = preflightDoneMarker + "\n"
		if strings.Contains(stdin, "crewship-sidecar --addr") {
			out = sidecarReadyLine + "\n"
		}
	}
	return &provider.ExecResult{ExecID: "cov-default", Reader: io.NopCloser(strings.NewReader(out))}, nil
}
func (c *covContainer) ExecInspect(_ context.Context, execID string) (bool, int, error) {
	if c.inspect != nil {
		return c.inspect(execID)
	}
	return false, 0, nil
}
func (c *covContainer) ContainerStats(_ context.Context, _ string) (*provider.ContainerMetrics, error) {
	return nil, nil
}
func (c *covContainer) CrewContainerName(_ string, slug string) string {
	return "crewship-team-" + slug
}
func (c *covContainer) CopyToContainer(_ context.Context, _ string, _ string, _ io.Reader) error {
	return nil
}

var _ provider.ContainerProvider = (*covContainer)(nil)

// covScript inspects both shell transports without consuming a recorded reader.
func covScript(cfg provider.ExecConfig) string {
	if cfg.Stdin != nil {
		if seeker, ok := cfg.Stdin.(io.ReadSeeker); ok {
			pos, _ := seeker.Seek(0, io.SeekCurrent)
			body, _ := io.ReadAll(seeker)
			_, _ = seeker.Seek(pos, io.SeekStart)
			return string(body)
		}
	}
	return strings.Join(cfg.Cmd, " ")
}

// covStdin drains cfg.Stdin. SINGLE USE — the reader is consumed. Call it once
// per route invocation and reuse the string.
func covStdin(cfg provider.ExecConfig) string {
	if cfg.Stdin == nil {
		return ""
	}
	b, _ := io.ReadAll(cfg.Stdin)
	return string(b)
}

// snapshotScripts returns, per recorded call, its argv and its stdin joined —
// the whole of what that exec asked the container to do, wherever it rode.
func (c *covContainer) snapshotScripts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.calls))
	for i := range c.calls {
		out[i] = strings.Join(c.calls[i].Cmd, " ") + "\n" + c.stdins[i]
	}
	return out
}

// covPreflightFailure is the reply a merged preflight script gives when one of
// its steps exits non-zero: the trailing line that names the step. The
// matching ExecInspect exit code is keyed on the "preflight-fail" exec ID.
func covPreflightFailure(step string) *provider.ExecResult {
	return covResult("preflight-fail", preflightFailMarker+step+"\n")
}

func covQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func covResult(execID, body string) *provider.ExecResult {
	return &provider.ExecResult{ExecID: execID, Reader: io.NopCloser(strings.NewReader(body))}
}

// ---- PreRunInstallPackages ----

func TestPreRunInstallPackages_EmptyIsNoop(t *testing.T) {
	t.Parallel()
	c := &covContainer{}
	if err := PreRunInstallPackages(context.Background(), c, "ctr1", nil, covQuietLogger()); err != nil {
		t.Fatalf("expected nil error for empty package list, got %v", err)
	}
	if len(c.snapshotCalls()) != 0 {
		t.Errorf("expected zero execs for empty package list, got %d", len(c.snapshotCalls()))
	}
}

func TestPreRunInstallPackages_RejectsUnsafeNames(t *testing.T) {
	t.Parallel()
	c := &covContainer{}
	err := PreRunInstallPackages(context.Background(), c, "ctr1", []string{"curl", "evil;rm -rf /"}, covQuietLogger())
	if err == nil || !strings.Contains(err.Error(), "invalid package name") {
		t.Fatalf("expected invalid package name error, got %v", err)
	}
	if len(c.snapshotCalls()) != 0 {
		t.Errorf("no exec must run when validation fails, got %d calls", len(c.snapshotCalls()))
	}
}

func TestPreRunInstallPackages_ExecError(t *testing.T) {
	t.Parallel()
	c := &covContainer{route: func(_ provider.ExecConfig) (*provider.ExecResult, error) {
		return nil, errors.New("docker down")
	}}
	err := PreRunInstallPackages(context.Background(), c, "ctr1", []string{"git"}, covQuietLogger())
	if err == nil || !strings.Contains(err.Error(), "pre-run install") {
		t.Fatalf("expected wrapped exec error, got %v", err)
	}
}

func TestPreRunInstallPackages_Success(t *testing.T) {
	t.Parallel()
	c := &covContainer{}
	if err := PreRunInstallPackages(context.Background(), c, "ctr-123456789012", []string{"git", "jq"}, covQuietLogger()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	calls := c.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 exec, got %d", len(calls))
	}
	if calls[0].User != "0:0" {
		t.Errorf("apt install must run as root, got user %q", calls[0].User)
	}
	script := covScript(calls[0])
	if !strings.Contains(script, "apt-get install -y -qq git jq") {
		t.Errorf("install script missing packages: %q", script)
	}
}

// ---- checkSidecar ----

func TestCheckSidecar_NilProvider(t *testing.T) {
	t.Parallel()
	if h := checkSidecar(context.Background(), nil, "ctr1"); h != nil {
		t.Errorf("nil provider must yield nil health, got %+v", h)
	}
}

func TestCheckSidecar_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     string
		execErr  error
		wantNil  bool
		wantMode string
	}{
		{name: "exec error", execErr: errors.New("boom"), wantNil: true},
		{name: "invalid json", body: "not json", wantNil: true},
		{name: "status not ok", body: `{"status":"starting","network_mode":"free"}`, wantNil: true},
		{name: "healthy free", body: `{"status":"ok","network_mode":"free"}`, wantMode: "free"},
		{name: "healthy restricted", body: `{"status":"ok","network_mode":"restricted"}`, wantMode: "restricted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &covContainer{route: func(_ provider.ExecConfig) (*provider.ExecResult, error) {
				if tc.execErr != nil {
					return nil, tc.execErr
				}
				return covResult("health", tc.body), nil
			}}
			h := checkSidecar(context.Background(), c, "ctr1")
			if tc.wantNil {
				if h != nil {
					t.Fatalf("expected nil health, got %+v", h)
				}
				return
			}
			if h == nil {
				t.Fatal("expected non-nil health")
			}
			if h.NetworkMode != tc.wantMode {
				t.Errorf("network mode = %q, want %q", h.NetworkMode, tc.wantMode)
			}
		})
	}
}

// ---- credTypeToProvider ----

func TestCredTypeToProvider_Table(t *testing.T) {
	t.Parallel()
	tests := []struct {
		env  string
		want string
	}{
		{"ANTHROPIC_API_KEY", "ANTHROPIC"},
		{"OPENAI_API_KEY", "OPENAI"},
		{"GOOGLE_API_KEY", "GOOGLE"},
		{"GEMINI_API_KEY", "GOOGLE"},
		{"CURSOR_API_KEY", "CURSOR"},
		{"FACTORY_API_KEY", "FACTORY"},
		{"RANDOM_TOKEN", ""},
		{"", ""},
	}
	for _, tc := range tests {
		if got := credTypeToProvider(Credential{EnvVarName: tc.env}); got != tc.want {
			t.Errorf("credTypeToProvider(%q) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// ---- startSidecar ----

// covSidecarInputRE extracts the base64 stdin payload from the launch script:
// echo '<b64>' | /bin/base64 -d | /usr/local/bin/crewship-sidecar --addr ...
var covSidecarInputRE = regexp.MustCompile(`echo '([A-Za-z0-9+/=]+)' \| /bin/base64 -d \| /usr/local/bin/crewship-sidecar`)

func covDecodeSidecarInput(t *testing.T, script string) map[string]any {
	t.Helper()
	m := covSidecarInputRE.FindStringSubmatch(script)
	if len(m) != 2 {
		t.Fatalf("sidecar launch script did not match payload pattern: %q", script)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatalf("decode sidecar payload: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal sidecar payload: %v", err)
	}
	return out
}

func TestStartSidecar_SuccessPayloadShape(t *testing.T) {
	t.Parallel()
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		// The launch script (including "crewship-sidecar --addr") rides
		// stdin, not argv (see the security fix in startSidecar) — so the
		// launch exec is identified by its stdin content, not cfg.Cmd.
		if strings.Contains(covStdin(cfg), "crewship-sidecar --addr") {
			return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
		}
		return nil, nil
	}}
	creds := []Credential{
		{ID: "c1", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-test", Priority: 2},
		{ID: "c2", EnvVarName: "SOMETHING_ELSE", PlainValue: "ignored"}, // unmapped → skipped
	}
	memCfg := &SidecarMemoryConfig{
		Enabled: true, BasePath: "/crew/agents/bob/.memory",
		AgentSlug: "bob", AgentRole: "lead", CrewMemoryPath: "/crew/shared/.memory",
	}
	ipcCfg := &SidecarIPCConfig{BaseURL: "http://host:9000", Token: "tok", AgentID: "a1", WorkspaceID: "ws1"}
	routeAuth := &SidecarRouteAuth{Key: "crew-route-key"}
	members := []SidecarCrewMember{{ID: "m1", Slug: "eva", Name: "Eva"}}
	policy := &SidecarNetworkPolicy{Mode: "restricted", AllowedDomains: []string{"api.github.com"}}
	servers := []MCPServerConfig{
		{Name: "remote", Transport: "streamable-http", Endpoint: "https://mcp.example.com"},
		{Name: "local", Transport: "stdio", Command: "npx"},
	}

	err := startSidecar(context.Background(), c, "container-abcdef123456", "test-run", creds, memCfg, ipcCfg, routeAuth, members, policy, servers, "config-fp", covQuietLogger())
	if err != nil {
		t.Fatalf("startSidecar: %v", err)
	}

	calls := c.snapshotCalls()
	// Expect: memory perms prep (root) + sidecar launch (1002).
	if len(calls) != 2 {
		t.Fatalf("expected 2 execs (prep + launch), got %d", len(calls))
	}
	prep, launch := calls[0], calls[1]
	// NOT root: agent containers drop ALL capabilities, so a root exec
	// cannot chown (no CAP_CHOWN) — the prep runs as the agent uid with
	// the sidecar gid and uses owner rights only (mkdir/chgrp/chmod).
	if prep.User != "1001:1002" {
		t.Errorf("memory prep must run as 1001:1002 (capability-free), got %q", prep.User)
	}
	prepScript := covScript(prep)
	if !strings.Contains(prepScript, "/crew/agents/bob/.memory") || !strings.Contains(prepScript, "/crew/shared/.memory") {
		t.Errorf("prep script missing memory paths: %q", prepScript)
	}
	// Every crew member's tier is prepped, not just the requesting
	// agent's — members share the sidecar (CRE-137).
	if !strings.Contains(prepScript, "/crew/agents/eva/.memory") {
		t.Errorf("prep script must cover crew members' tiers: %q", prepScript)
	}
	if !strings.Contains(prepScript, "chgrp -R 1002") || strings.Contains(prepScript, "chown") {
		t.Errorf("prep script must chgrp (owner right) — chown needs CAP_CHOWN which is dropped: %q", prepScript)
	}
	if launch.User != "1002:1002" {
		t.Errorf("sidecar must run as UID 1002, got %q", launch.User)
	}
	if len(launch.Cmd) != 1 || launch.Cmd[0] != "/bin/sh" {
		t.Errorf("sidecar launch must run /bin/sh with no operands (script/creds ride stdin, never argv), got Cmd=%v", launch.Cmd)
	}

	input := covDecodeSidecarInput(t, covStdin(launch))
	credsOut, _ := input["credentials"].([]any)
	if len(credsOut) != 1 {
		t.Fatalf("expected 1 mapped credential, got %v", input["credentials"])
	}
	c0 := credsOut[0].(map[string]any)
	if c0["provider"] != "ANTHROPIC" || c0["token"] != "sk-test" {
		t.Errorf("credential mapping wrong: %v", c0)
	}
	np, _ := input["network_policy"].(map[string]any)
	if np["mode"] != "restricted" {
		t.Errorf("network policy not forwarded: %v", input["network_policy"])
	}
	mcps, _ := input["mcp_servers"].([]any)
	if len(mcps) != 1 {
		t.Fatalf("only streamable-http MCP servers must reach the sidecar, got %v", input["mcp_servers"])
	}
	if mcps[0].(map[string]any)["name"] != "remote" {
		t.Errorf("wrong MCP server forwarded: %v", mcps[0])
	}
	cm, _ := input["crew_members"].([]any)
	if len(cm) != 1 || cm[0].(map[string]any)["slug"] != "eva" {
		t.Errorf("crew members not forwarded: %v", input["crew_members"])
	}
	ipc, _ := input["ipc"].(map[string]any)
	if ipc["base_url"] != "http://host:9000" {
		t.Errorf("ipc config not forwarded: %v", input["ipc"])
	}
	if input["config_fingerprint"] != "config-fp" {
		t.Errorf("config fingerprint not forwarded: %v", input["config_fingerprint"])
	}
	route, _ := input["route_auth"].(map[string]any)
	if route["key"] != "crew-route-key" {
		t.Errorf("route auth not forwarded: %v", input["route_auth"])
	}
}

func TestStartSidecar_MemoryPrepFailuresAreNonFatal(t *testing.T) {
	t.Parallel()
	// Case 1: the prep exec itself errors — sidecar still starts.
	c1 := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if cfg.User == "0:0" {
			return nil, errors.New("prep exploded")
		}
		return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
	}}
	mem := &SidecarMemoryConfig{Enabled: true, BasePath: "/crew/agents/x/.memory"}
	if err := startSidecar(context.Background(), c1, "ctr-123456789012", "test-run", nil, mem, nil, nil, nil, nil, nil, "", covQuietLogger()); err != nil {
		t.Fatalf("prep exec error must not fail startSidecar: %v", err)
	}

	// Case 2: prep exits non-zero — logged, sidecar still starts.
	c2 := &covContainer{
		route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			if cfg.User == "0:0" {
				return covResult("prep-exec", "permission denied"), nil
			}
			return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
		},
		inspect: func(execID string) (bool, int, error) {
			if execID == "prep-exec" {
				return false, 1, nil
			}
			return false, 0, nil
		},
	}
	if err := startSidecar(context.Background(), c2, "ctr-123456789012", "test-run", nil, mem, nil, nil, nil, nil, nil, "", covQuietLogger()); err != nil {
		t.Fatalf("prep non-zero exit must not fail startSidecar: %v", err)
	}
}

func TestStartSidecar_ExecError(t *testing.T) {
	t.Parallel()
	c := &covContainer{route: func(_ provider.ExecConfig) (*provider.ExecResult, error) {
		return nil, errors.New("no such container")
	}}
	err := startSidecar(context.Background(), c, "ctr1", "test-run", nil, nil, nil, nil, nil, nil, nil, "", covQuietLogger())
	if err == nil || !strings.Contains(err.Error(), "start sidecar") {
		t.Fatalf("expected start sidecar error, got %v", err)
	}
}

func TestStartSidecar_InspectError(t *testing.T) {
	t.Parallel()
	c := &covContainer{
		inspect: func(_ string) (bool, int, error) { return false, 0, errors.New("inspect broken") },
	}
	err := startSidecar(context.Background(), c, "ctr1", "test-run", nil, nil, nil, nil, nil, nil, nil, "", covQuietLogger())
	if err == nil || !strings.Contains(err.Error(), "inspect sidecar exec") {
		t.Fatalf("expected inspect error, got %v", err)
	}
}

func TestStartSidecar_HealthCheckFailure(t *testing.T) {
	t.Parallel()
	c := &covContainer{
		route: func(_ provider.ExecConfig) (*provider.ExecResult, error) {
			return covResult("sidecar-start", "sidecar health check failed"), nil
		},
		inspect: func(_ string) (bool, int, error) { return false, 1, nil },
	}
	err := startSidecar(context.Background(), c, "ctr-123456789012", "test-run", nil, nil, nil, nil, nil, nil, nil, "", covQuietLogger())
	if err == nil || !strings.Contains(err.Error(), "sidecar health check failed (exit 1)") {
		t.Fatalf("expected health check failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "sidecar health check failed") {
		t.Errorf("error must carry the captured output: %v", err)
	}
}

func TestStartSidecarRedactsBeforeTakingExcerpt(t *testing.T) {
	const secret = "opaque-value-with-sensitive-suffix"
	for _, padding := range []int{2032, sidecarDiagnosticLimit} {
		inspections := 0
		c := &covContainer{
			route: func(provider.ExecConfig) (*provider.ExecResult, error) {
				return covResult("sidecar-start", secret+strings.Repeat(".", padding)+"failure"), nil
			},
			inspect: func(string) (bool, int, error) {
				inspections++
				if inspections == 1 {
					return true, 0, nil
				}
				return false, 1, nil
			},
		}
		err := startSidecar(t.Context(), c, "container", "run", []Credential{{PlainValue: secret}}, nil, nil, nil, nil, nil, nil, "", covQuietLogger())
		if err == nil || strings.Contains(err.Error(), "suffix") || len(err.Error()) > 2200 {
			t.Fatalf("unexpected diagnostic, padding %d", padding)
		}
		if padding == 2032 && !strings.HasSuffix(err.Error(), "failure") {
			t.Fatal("lost bounded log excerpt")
		}
		if padding == sidecarDiagnosticLimit && !strings.Contains(err.Error(), "oversized") {
			t.Fatal("returned a partial diagnostic")
		}
	}
}

// covBase64BlobRE finds base64-alphabet runs long enough to plausibly be an
// encoded payload, so the argv-leak test below can decode ANY such run in Cmd
// rather than hard-coding the pre-fix `echo '<b64>' | base64 -d` shape — the
// point of the test is that no encoding of the secret reaches argv, by
// whatever wrapping.
var covBase64BlobRE = regexp.MustCompile(`[A-Za-z0-9+/]{24,}={0,2}`)

// TestStartSidecar_CredentialsNeverInArgv is the regression test for the
// sh -c argv leak: the sidecar launch exec used to pass its whole script —
// including the base64-encoded credential JSON — as a `sh -c <script>`
// argument. That argv is exposed via /proc/<pid>/cmdline, which is
// world-readable (mode 0444) regardless of the exec's User, so the UID 1002
// mem-read mitigation did nothing to protect it. The fix moves the script
// (and the embedded credentials) onto the exec's stdin.
//
// This test fails against the pre-fix code: it decodes every long base64 run
// found in each recorded ExecConfig.Cmd and fails if any decodes to bytes
// containing the planted credential marker.
func TestStartSidecar_CredentialsNeverInArgv(t *testing.T) {
	t.Parallel()
	c := &covContainer{}
	const marker = "sk-test-marker-f83a1c6e9d20"
	creds := []Credential{
		{ID: "c1", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: marker, Priority: 1},
	}
	if err := startSidecar(context.Background(), c, "ctr-123456789012", "test-run", creds, nil, nil, nil, nil, nil, nil, "", covQuietLogger()); err != nil {
		t.Fatalf("startSidecar: %v", err)
	}

	calls := c.snapshotCalls()
	if len(calls) == 0 {
		t.Fatal("expected at least one exec call")
	}
	for _, call := range calls {
		argv := strings.Join(call.Cmd, "\x00")
		if strings.Contains(argv, marker) {
			t.Fatalf("credential plaintext leaked directly into exec argv: %q", call.Cmd)
		}
		for _, blob := range covBase64BlobRE.FindAllString(argv, -1) {
			raw, err := base64.StdEncoding.DecodeString(blob)
			if err != nil {
				continue
			}
			if strings.Contains(string(raw), marker) {
				t.Fatalf("credential material reached exec argv (base64-decoded): %q, argv=%q", raw, call.Cmd)
			}
		}
	}
}

// covHealthySidecar is a covContainer route that answers the sidecar
// health probe (checkSidecar) with an OK status, so the 2b health gate
// treats the memory sink as reachable. Tests that want to exercise
// memory-tool injection wire this as the container route.
func covHealthySidecar(cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if strings.Contains(covScript(cfg), "9119/health") {
		return &provider.ExecResult{
			ExecID: "cov-health",
			Reader: io.NopCloser(strings.NewReader(`{"status":"ok","network_mode":"free"}`)),
		}, nil
	}
	return nil, nil
}

// setTmuxAlive flips the has-session probe answer ("PRESENT"/"ABSENT").
func (c *covContainer) setTmuxAlive(out string) {
	c.tmuxMu.Lock()
	c.tmuxAliveOut = out
	c.tmuxMu.Unlock()
}

// setTmuxStop flips the kill probe answer.
func (c *covContainer) setTmuxStop(out string) {
	c.tmuxMu.Lock()
	c.tmuxStopOut = out
	c.tmuxMu.Unlock()
}

// On dev2 and dev3 the confined launch exec ran env(1) with
// LD_TRACE_LOADED_OBJECTS set, so ld.so printed the auxv and the libraries
// of /usr/bin/env and exited 0 without running the launch script. startSidecar
// took exit 0 as a started sidecar and the run logged "sidecar ready" with no
// sidecar process. Exit 0 without the script's ready line must fail.
func TestStartSidecar_ExitZeroWithoutReadyLineFails(t *testing.T) {
	t.Parallel()
	lddOutput := "AT_SYSINFO_EHDR:      0x7fad9b209000\nAT_EXECFN:            /usr/bin/env\n" +
		"\tlinux-vdso.so.1 (0x00007fad9b209000)\n\tlibc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007fad9b01b000)\n"
	for name, out := range map[string]string{"ldd output": lddOutput, "no output": "", "ready line not last": sidecarReadyLine + "\nmore\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if strings.Contains(covStdin(cfg), "crewship-sidecar --addr") {
					return covResult("sidecar-start", out), nil
				}
				return nil, nil
			}}
			err := startSidecar(context.Background(), c, "ctr-123456789012", "test-run", nil, nil, nil, nil, nil, nil, nil, "", covQuietLogger())
			if err == nil || !strings.Contains(err.Error(), "without reporting a ready sidecar") {
				t.Fatalf("startSidecar = %v, want a launch without the ready line to fail", err)
			}
			if strings.Contains(err.Error(), "AT_") {
				t.Fatalf("error echoes output that did not come from the launch script: %v", err)
			}
		})
	}
}

// The /health probes are positive checks already: output that is not the
// sidecar's health JSON with status "ok" is no sidecar, even with exit 0. This
// pins that against the loader dump a broken privileged exec printed.
func TestSidecarHealthProbes_ExitZeroGarbageIsNotHealthy(t *testing.T) {
	t.Parallel()
	for _, out := range []string{"AT_SYSINFO_EHDR:      0x7fad9b209000\n\tlibc.so.6 => /lib/x86_64-linux-gnu/libc.so.6\n", "", `{"status":"starting"}`} {
		c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			return covResult("health", out), nil
		}}
		if h := checkSidecar(context.Background(), c, "ctr"); h != nil {
			t.Errorf("checkSidecar(%q) = %+v, want nil", out, h)
		}
		if h := mooringDocumentSidecarHealth(context.Background(), c, "ctr"); h != nil {
			t.Errorf("mooringDocumentSidecarHealth(%q) = %+v, want nil", out, h)
		}
	}
}
