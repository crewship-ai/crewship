package orchestrator

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

func TestCodexReadinessShellEvidence(t *testing.T) {
	const start = `{"type":"item.started","item":{"type":"command_execution","id":"a","command":"ls"}}`
	const success = `{"type":"item.completed","item":{"type":"command_execution","id":"a","exit_code":0,"status":"completed"}}`
	const end = `{"type":"turn.completed","usage":{"input_tokens":10}}`
	for _, tc := range []struct {
		name, profile, adapter, want string
		lines                        []string
	}{
		{"paired", "FULL", "CODEX_CLI", "shell_verified", []string{start, success, end}},
		{"unpaired", "FULL", "CODEX_CLI", "", []string{success, end}},
		{"incomplete", "FULL", "CODEX_CLI", "", []string{start, success}},
		{"minimal", "MINIMAL", "CODEX_CLI", "", []string{start, success, end}},
		{"other", "FULL", "CLAUDE_CODE", "", []string{start, success, end}},
		{"denied", "CODING", "CODEX_CLI", "blocked", []string{string(codexStderrMarker("CODEX_CLI", []byte("bwrap: Creating new namespace failed: Operation not permitted")))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o Orchestrator
			var f inBandFailure
			for _, line := range tc.lines {
				parseCodexStreamJSON([]byte(line), f.observe)
			}
			req := AgentRunRequest{AgentID: "a", shellStart: "start", CLIAdapter: tc.adapter, ToolProfile: tc.profile, CrewID: "crew", WorkspaceID: "ws", ContainerID: "current", runtimeImageID: "sha256:" + strings.Repeat("a", 64)}
			o.beginShellObservation(&req)
			o.observeCodexShell(req, &f, 0)
			var got string
			if req.shellAttempt != nil && req.shellAttempt.result.Load() != nil {
				got = req.shellAttempt.result.Load().state
			}
			if got != tc.want {
				t.Fatalf("got %s want %s", got, tc.want)
			}
		})
	}
}

type readinessRuntime struct {
	provider.ContainerProvider
	provider.CrewRuntimeUseProvider
	id, image, start, output string
	restart                  bool
	network                  *provider.CrewRuntimeNetwork
	exit                     int
	calls                    []provider.ExecConfig
	outer, releases          int
}

func (p *readinessRuntime) FindCrewContainer(context.Context, string, string) (string, bool, error) {
	return p.id, true, nil
}
func (p *readinessRuntime) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: p.id, ImageID: p.image, Uptime: p.start, State: "running"}, nil
}
func (p *readinessRuntime) RetainCrewRuntimeUse(_ context.Context, crew, id string) (*provider.RuntimeUse, error) {
	return provider.NewRuntimeUseWithNetwork(crew, id, func() { p.releases++ }, p.network), nil
}
func (p *readinessRuntime) AttestCodexOuterSandbox(_ context.Context, _, _ string, d managedlaunch.Descriptor) error {
	if d.OuterSandbox {
		p.outer++
	}
	return nil
}

func (p *readinessRuntime) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	p.calls = append(p.calls, cfg)
	if p.restart {
		p.start = "replacement"
	}
	return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(p.output))}, nil
}
func (p *readinessRuntime) ExecInspect(context.Context, string) (bool, int, error) {
	return false, p.exit, nil
}

func TestCodexReadinessBindsObservationToRuntime(t *testing.T) {
	d := launchDescriptor()
	p := &readinessRuntime{id: "one", image: d.ImageID, start: "first"}
	o := &Orchestrator{container: p}
	check := func(agent string, outer bool, launch *managedlaunch.Descriptor, want string) {
		t.Helper()
		got := o.InspectCodexRuntime(t.Context(), "ws", "crew", "slug", d.ImageID, agent, "FULL", outer, launch)
		if !got.Inspected || got.Shell != want {
			t.Fatalf("got %+v want %q", got, want)
		}
	}
	r := AgentRunRequest{WorkspaceID: "ws", CrewID: "crew", AgentID: "a", ToolProfile: "FULL", CLIAdapter: "CODEX_CLI", ContainerID: p.id, runtimeImageID: p.image, shellStart: p.start, managedLaunch: d, codexOuterSandbox: true}
	o.beginShellObservation(&r)
	old := r
	o.beginShellObservation(&r)
	o.recordShell(r, managedlaunch.Blocked)
	o.recordShell(old, managedlaunch.ShellVerified)
	check("a", true, d, "blocked")
	check("b", true, d, "")
	o.recordShell(r, managedlaunch.ShellVerified)
	o.recordShell(old, managedlaunch.Blocked)
	check("a", true, d, "shell_verified")
	check("b", true, d, "")
	check("", true, d, "")
	check("a", false, nil, "")
	p.start = "second"
	check("a", true, d, "")
	p.start = "first"
	o.sidecarEnabled = true
	check("a", true, d, "")
	o.sidecarEnabled = false
	p.network = &provider.CrewRuntimeNetwork{Mode: "restricted"}
	check("a", true, d, "")
	p.network = nil
	d.RevisionID = "r2"
	check("a", true, d, "")
	d.RevisionID = "r1"
	p.id = "two"
	check("a", true, d, "")
	if p.outer != 10 || p.releases != 11 {
		t.Fatalf("attestations %d, releases %d", p.outer, p.releases)
	}
}

func TestCodexReadinessRequiresFreshProbe(t *testing.T) {
	p := &readinessRuntime{id: "one", image: launchDescriptor().ImageID, start: "first", output: probeOutput}
	r := AgentRunRequest{AgentID: "a", AgentSlug: "alice", CrewID: "crew", WorkspaceID: "ws", ContainerID: p.id, runtimeImageID: p.image, CLIAdapter: "CODEX_CLI", ToolProfile: "FULL", runtimeNetworkKnown: true, NetworkMode: "restricted", sidecarActive: true, sidecarHealthy: true, UserMessage: "secret"}
	o := &Orchestrator{container: p}
	run := func(want bool) {
		t.Helper()
		o.beginShellObservation(&r)
		err := o.verifyCodexActivation(t.Context(), &r, []string{"HOME=/agent", "OPENAI_API_KEY=secret"}, "/work")
		if (err == nil) != want {
			t.Fatalf("want success %v got %v", want, err)
		}
	}
	run(true)
	cfg := p.calls[0]
	if cfg.User != "1001:1001" || strings.Contains(strings.Join(append(cfg.Cmd, cfg.Env...), " "), "secret") || !strings.Contains(strings.Join(cfg.Cmd, " "), "network_access=true") {
		t.Fatal(cfg)
	}
	p.output = ""
	run(false)
	o = &Orchestrator{container: p}
	run(false)
	p.output = "bwrap: Creating new namespace failed: Operation not permitted"
	p.exit = 1
	run(false)
	if r.shellAttempt.result.Load().state != "blocked" {
		t.Fatal("missing denial")
	}
	p.exit = 0
	p.output = probeOutput
	r.SkipSidecar = true
	run(true)
	if !strings.Contains(strings.Join(p.calls[4].Cmd, " "), "network_access=false") {
		t.Fatal("inherited network access")
	}
	p.restart = true
	run(false)
	p.restart = false
	o.codexSandboxPolicy = func(context.Context, string, string) (CodexSandboxPolicy, error) {
		return CodexSandboxPolicy{Enabled: true}, nil
	}
	run(false)
	p.start = ""
	run(false)
	r.ToolProfile = "MINIMAL"
	run(true)
	r.CLIAdapter = "CLAUDE_CODE"
	r.ToolProfile = "FULL"
	run(true)
	if len(p.calls) != 7 {
		t.Fatal("unexpected probes")
	}
}

type failedShellProbe struct {
	*launchContainer
	probed, launched bool
}

func (c *failedShellProbe) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if len(cfg.Cmd) > 1 && cfg.Cmd[0] == "codex" && cfg.Cmd[1] == "sandbox" {
		c.probed = true
		return &provider.ExecResult{ExecID: "bad-probe", Reader: io.NopCloser(strings.NewReader("unverified"))}, nil
	}
	if strings.Contains(strings.Join(cfg.Cmd, " "), "tmux new-session") {
		c.launched = true
	}
	return c.launchContainer.Exec(ctx, cfg)
}
func TestCodexReadinessRefusesActualLaunchWithoutProof(t *testing.T) {
	for _, assignment := range []bool{false, true} {
		c := &failedShellProbe{launchContainer: &launchContainer{}}
		o := New(c, newLockedMemState(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		gate := false
		req := AgentRunRequest{RunID: "probe-refusal", AgentID: "a", AgentSlug: "alice", WorkspaceID: "ws", CrewID: "crew", ContainerID: "one", ToolProfile: "CODING", CLIAdapter: "CODEX_CLI", UserMessage: "perform work", ExecGate: func(context.Context) error { gate = true; return nil }}
		run := o.RunAgent
		if assignment {
			run = o.RunAgentForAssignment
		}
		err := run(t.Context(), req, nil)
		if !errors.Is(err, errCodexProbe) || !c.probed || c.launched || gate {
			t.Fatalf("err %v, probe %v, task %v, gate %v", err, c.probed, c.launched, gate)
		}
	}
}
