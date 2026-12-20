package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

// No live Docker calls. Fail closed on missing output, timeout or failed teardown.
type probeSandbox struct{}

func (probeSandbox) CodexImageArtifact(context.Context, provider.SandboxRef, string) (*managedlaunch.Artifact, error) {
	return &launchDescriptor().Artifact, nil
}
func (probeSandbox) SandboxCapabilities() provider.SandboxCapabilities {
	return provider.SandboxCapabilities{Offline: true, MaxLifetime: time.Minute}
}
func (probeSandbox) CreateSandbox(_ context.Context, s provider.SandboxSpec) (provider.SandboxRef, error) {
	if len(s.Mounts) != 0 || s.Lifetime > time.Minute {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	return provider.SandboxRef{ID: s.ID, ImageID: s.ImageID}, nil
}
func (probeSandbox) InspectSandbox(_ context.Context, r provider.SandboxRef) (provider.SandboxState, error) {
	return provider.SandboxState{Running: true, ImageID: r.ImageID}, nil
}
func (probeSandbox) ExecSandbox(context.Context, provider.SandboxRef, provider.SandboxExec) (provider.SandboxExecResult, error) {
	return provider.SandboxExecResult{Output: "crewship-codex-shell-ok"}, nil
}
func (probeSandbox) RemoveSandbox(ctx context.Context, _ provider.SandboxRef) error { return ctx.Err() }

type shellFixture struct {
	launchContainer
	onStatus, onProbe func()
	start             string
	probes, removed   int
	fail              string
	cancel            context.CancelFunc
}

func (f *shellFixture) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	if f.onStatus != nil {
		f.onStatus()
	}
	return &provider.ContainerStatus{ID: id, ImageID: strings.TrimPrefix(launchDescriptor().ImageID, "sha256:"), Uptime: f.start, State: "running"}, nil
}
func (f *shellFixture) ExecSandbox(ctx context.Context, r provider.SandboxRef, s provider.SandboxExec) (provider.SandboxExecResult, error) {
	f.probes++
	if f.onProbe != nil {
		f.onProbe()
	}
	args := strings.Join(append(s.Command, s.Env...), " ")
	if s.Command[0] != launchDescriptor().Path || !strings.Contains(args, "PATH="+managedlaunch.SafePath+" ") || strings.Contains(args, "secret") || strings.Contains(args, "auth.json") || !strings.Contains(args, "CODEX_HOME="+provider.SandboxHome+" ") || !strings.Contains(args, "sandbox_mode=\"workspace-write\"") || s.Timeout <= 0 {
		return provider.SandboxExecResult{}, provider.ErrSandboxDenied
	}
	switch f.fail {
	case "timeout":
		f.cancel()
		return provider.SandboxExecResult{}, context.DeadlineExceeded
	case "empty":
		return provider.SandboxExecResult{}, nil
	case "restart":
		f.start += "x"
	}
	return f.probeSandbox.ExecSandbox(ctx, r, s)
}
func (f *shellFixture) RemoveSandbox(ctx context.Context, r provider.SandboxRef) error {
	if ctx.Err() == nil {
		f.removed++
	}
	if f.fail == "cleanup" {
		return provider.ErrSandboxDenied
	}
	return ctx.Err()
}
func TestCodexActivation(t *testing.T) {
	f := &shellFixture{start: "first"}
	o := &Orchestrator{container: f}
	r := AgentRunRequest{AgentID: "a", CrewID: "crew", WorkspaceID: "ws", ContainerID: "same", runtimeImageID: launchDescriptor().ImageID, CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", UserMessage: "secret", Credentials: []Credential{{PlainValue: "secret"}}}
	check := func(fail string, n int) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.fail, f.cancel = fail, cancel
		token := o.beginCodexActivation(r)
		_, err := o.verifyCodexActivation(ctx, r, nil, token)
		if (err == nil) != (fail == "") || f.probes != n || f.removed != n {
			t.Fatalf("%q: probes=%d removed=%d err=%v", fail, f.probes, f.removed, err)
		}
	}
	check("", 1)
	check("", 1)
	f.start = "second"
	check("", 2)
	r.AgentID = "b"
	check("timeout", 3)
	check("empty", 4)
	check("cleanup", 5)
	check("restart", 6)
	check("", 7)
	r.sidecarActive, r.sidecarHealthy, r.runtimeNetworkKnown, r.NetworkMode = true, true, true, "restricted"
	check("", 8)
	o.InvalidateCodexShell(r.AgentID)
	check("", 9)
	r.ToolProfile = "MINIMAL"
	check("", 9)
	r.ToolProfile = "FULL"
	r.CLIAdapter = "CLAUDE_CODE"
	check("", 9)
}

func TestCodexActivationGeneration(t *testing.T) {
	f := &shellFixture{start: "first"}
	o := &Orchestrator{container: f}
	r := AgentRunRequest{AgentID: "a", CrewID: "crew", WorkspaceID: "ws", ContainerID: "same", CLIAdapter: "CODEX_CLI", ToolProfile: "CODING"}
	r.runtimeImageID = o.observeRunImage(t.Context(), r.ContainerID)
	if r.runtimeImageID != launchDescriptor().ImageID {
		t.Fatal("bare image ID lost")
	}
	verify := func(env ...string) (*codexGeneration, error) {
		return o.verifyCodexActivation(t.Context(), r, env, o.beginCodexActivation(r))
	}
	if _, err := verify("PATH=/secret"); err == nil || f.probes != 0 {
		t.Fatal("forwarded run override")
	}
	f.onStatus = func() { o.InvalidateCodexShell(r.AgentID) }
	if _, err := verify(); err == nil || f.probes != 0 {
		t.Fatal("invalidation before publication lost")
	}
	f.onStatus = nil
	stale := o.beginCodexActivation(r)
	o.InvalidateCodexShell(r.AgentID)
	slot := o.beginCodexActivation(r)
	current, err := verify("TOKEN=secret")
	if err != nil || f.probes != 1 {
		t.Fatal(err)
	}
	if _, err := o.verifyCodexActivation(t.Context(), r, nil, stale); err == nil || !o.currentCodexActivation(r.AgentID, slot) || slot.verified.Load() != current {
		t.Fatal("late run replaced newer evidence")
	}
	f.onStatus = func() { o.InvalidateCodexShell(r.AgentID) }
	if _, err := verify(); err == nil || f.probes != 1 {
		t.Fatal("reused invalidated activation")
	}
	f.onStatus = nil
	f.onProbe = func() { o.InvalidateCodexShell(r.AgentID) }
	if _, err := verify(); err == nil || f.probes != 2 || f.removed != 2 {
		t.Fatal("invalidation during probe lost")
	}
	f.onProbe = nil
	if _, err := verify(); err != nil || f.probes != 3 {
		t.Fatal("invalidated probe reused", err)
	}
}

func TestCodexQueuedActivation(t *testing.T) {
	f := &shellFixture{start: "first"}
	o := &Orchestrator{container: f}
	r := AgentRunRequest{AgentID: "a", CrewID: "crew", WorkspaceID: "ws", ContainerID: "same", CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", runtimeImageID: launchDescriptor().ImageID}
	// Both requests enter before the first acquires per-agent admission.
	first, second := o.beginCodexActivation(r), o.beginCodexActivation(r)
	for _, slot := range []*codexSlot{first, second} {
		key, err := o.verifyCodexActivation(t.Context(), r, nil, slot)
		if err != nil || key.binary != launchDescriptor().Path || f.probes != 1 {
			t.Fatal(err, f.probes)
		}
		if err = o.checkCodexExec(t.Context(), r, slot, key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCodexRefusesUnqualifiedTransport(t *testing.T) {
	for _, private := range []bool{false, true} {
		f := &shellFixture{start: "first"}
		o := New(f, newLockedMemState(), slog.Default())
		req := AgentRunRequest{AgentID: "a", AgentSlug: "fixture", RunID: "codex-image", WorkspaceID: "ws", CrewID: "crew", ContainerID: "same", CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", UserMessage: "hello", TimeoutSecs: 5, strictContentPrivacy: private}
		if !private {
			req.HostOutputDir = t.TempDir() // Unsupported capture must not fall through to tmux.
		}
		err := o.RunAgent(t.Context(), req, nil)
		if err == nil || !private && (!errors.Is(err, ErrExecRefused) || !strings.Contains(err.Error(), "qualified host capture")) || len(f.commands) != 0 || f.probes != 0 {
			t.Fatal(err, len(f.commands), f.probes)
		}
	}
}

type codexHostFixture struct {
	shellFixture
	hostCaptureProvider
	captured provider.ExecConfig
}

func (f *codexHostFixture) QualifyHostCapture(context.Context, string) (bool, error) {
	return true, nil
}
func (f *codexHostFixture) PrepareHostCapture(_ context.Context, cfg provider.ExecConfig, _ string, _ []string) (string, json.RawMessage, error) {
	f.captured = cfg
	return "", nil, errors.New("stop at host handoff")
}
func TestCodexHostCaptureDirectArgv(t *testing.T) {
	f := &codexHostFixture{}
	f.start = "first"
	o := New(f, newLockedMemState(), slog.Default())
	req := AgentRunRequest{AgentID: "a", AgentSlug: "fixture", RunID: "codex-image", WorkspaceID: "ws", CrewID: "crew", ContainerID: "same", CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", UserMessage: "hello", TimeoutSecs: 5, HostOutputDir: t.TempDir()}
	req.ExecGate = func(context.Context) error {
		if f.captured.Cmd != nil {
			t.Fatal("host handoff before gate")
		}
		return nil
	}
	err := o.RunAgent(t.Context(), req, nil)
	cfg := f.captured
	if err == nil || f.probes != 1 || cfg.ExpectedStartedAt != "first" || len(cfg.Cmd) < 2 || cfg.Cmd[0] != launchDescriptor().Path || cfg.Cmd[1] != "exec" {
		t.Fatal(err, cfg.Cmd)
	}
}
func TestCodexManagedGateRestart(t *testing.T) {
	t.Setenv("CREWSHIP_MANAGED_LAUNCH_CREWS", "crew")
	f := &shellFixture{start: "first"}
	o := New(f, newLockedMemState(), slog.Default())
	o.SetManagedLaunchResolver(func(context.Context, string, string, string) (*managedlaunch.Descriptor, error) {
		return launchDescriptor(), nil
	})
	use := provider.NewRuntimeUse("crew", "same", func() {})
	defer use.Release()
	req := AgentRunRequest{RuntimeUse: use, AgentID: "a", AgentSlug: "fixture", RunID: "codex-image", WorkspaceID: "ws", CrewID: "crew", ContainerID: "same", CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", UserMessage: "hello", TimeoutSecs: 5}
	req.ExecGate = func(context.Context) error { f.start = "second"; return nil }
	err := o.RunAgent(t.Context(), req, nil)
	if !errors.Is(err, ErrExecRefused) || f.start != "second" || o.beginCodexActivation(req).verified.Load() != nil {
		t.Fatal(err, f.start)
	}
	for _, c := range f.commands {
		if c.ExpectedStartedAt != "" {
			t.Fatal("restarted command launched")
		}
	}
}
