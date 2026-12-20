package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// No live Docker calls. Fail closed on missing output, timeout or failed teardown.
type probeSandbox struct{}

func (probeSandbox) ContainerPath(context.Context, string) (string, error) {
	return "/opt/custom:/usr/bin", nil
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
	if !strings.Contains(args, "PATH=/opt/custom:/usr/bin ") || strings.Contains(args, "secret") || strings.Contains(args, "auth.json") || !strings.Contains(args, "CODEX_HOME="+provider.SandboxHome+" ") || !strings.Contains(args, "sandbox_mode=\"workspace-write\"") || s.Timeout <= 0 {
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
	current, err := verify("PATH=/opt/custom:/usr/bin", "TOKEN=secret")
	if err != nil || f.probes != 1 {
		t.Fatal(err)
	}
	if _, err := o.verifyCodexActivation(t.Context(), r, nil, stale); err == nil || !o.currentCodexActivation(r.AgentID, current) {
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
