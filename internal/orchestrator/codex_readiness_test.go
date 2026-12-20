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
	start           string
	probes, removed int
	fail            string
	cancel          context.CancelFunc
}

func (f *shellFixture) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: id, ImageID: launchDescriptor().ImageID, Uptime: f.start, State: "running"}, nil
}
func (f *shellFixture) ExecSandbox(ctx context.Context, r provider.SandboxRef, s provider.SandboxExec) (provider.SandboxExecResult, error) {
	f.probes++
	args := strings.Join(append(s.Command, s.Env...), " ")
	if strings.Contains(args, "secret") || strings.Contains(args, "auth.json") || !strings.Contains(args, "CODEX_HOME="+provider.SandboxHome+" ") || !strings.Contains(args, "sandbox_mode=\"workspace-write\"") || s.Timeout <= 0 {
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
		err := o.verifyCodexActivation(ctx, r)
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
