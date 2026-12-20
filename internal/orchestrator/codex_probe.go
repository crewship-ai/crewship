package orchestrator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

var errCodexProbe = errors.New("Codex shell unverified. Check the image and sandbox support on a qualified native installation, choose Claude Code, or use MINIMAL")

func codexNetworkAccess(req AgentRunRequest) bool {
	return codexSidecarTools(req) && req.runtimeNetworkKnown && (req.NetworkMode == "free" || req.NetworkMode == "restricted")
}

type codexGeneration struct {
	workspace, crew, container, start, image, profile, mode, revision, digest, lock string
	outer, network, sidecar, healthy, skip                                          bool
}

// InvalidateCodexShell also cancels publication from an in-flight check.
func (o *Orchestrator) InvalidateCodexShell(agentID string) { o.codexShell.Delete(agentID) }

// Per-agent admission serializes activation. Only a successful probe is reused.
// This never replaces the managed descriptor, consent or isolation checks.
func (o *Orchestrator) verifyCodexActivation(ctx context.Context, r AgentRunRequest) error {
	if !managedlaunch.WithTools(r.CLIAdapter, r.ToolProfile) {
		o.codexShell.Delete(r.AgentID)
		return nil
	}
	backend, ok := o.container.(provider.SandboxRuntime)
	if !ok || r.AgentID == "" || r.WorkspaceID == "" || r.CrewID == "" || !dockerutil.IsLocalImageID(r.runtimeImageID) {
		return errCodexProbe
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	started := func() string {
		s, err := o.container.ContainerStatus(ctx, r.ContainerID)
		if err != nil || s == nil || s.ID != r.ContainerID || s.State != "running" || s.ImageID != r.runtimeImageID {
			return ""
		}
		return s.Uptime // State.StartedAt changes even on restart of the same ID.
	}
	key := codexGeneration{workspace: r.WorkspaceID, crew: r.CrewID, container: r.ContainerID, start: started(), image: r.runtimeImageID,
		profile: r.ToolProfile, mode: r.NetworkMode, outer: r.codexOuterSandbox, network: codexNetworkAccess(r),
		sidecar: r.sidecarActive, healthy: r.sidecarHealthy, skip: r.SkipSidecar}
	if key.start == "" || ctx.Err() != nil {
		return errCodexProbe
	}
	binary := "codex"
	if d := r.managedLaunch; d != nil {
		key.revision, key.digest, key.lock = d.RevisionID, d.SHA256, d.LockSHA256
		binary = d.Path
	}
	if last, _ := o.codexShell.Load(r.AgentID); last == key {
		return nil
	}
	pending := new(codexGeneration)
	o.codexShell.Store(r.AgentID, pending)
	defer o.codexShell.CompareAndDelete(r.AgentID, pending)
	if err := probeCodexImage(ctx, backend, key, binary); err != nil {
		return err
	}
	if started() != key.start || ctx.Err() != nil {
		return errCodexProbe
	}
	if !o.codexShell.CompareAndSwap(r.AgentID, pending, key) {
		return errCodexProbe
	}
	return nil
}

// The disposable image has no crew volumes, credentials, network or run HOME.
// Its keeper bounds lifetime even if the daemon stops accepting removal calls.
func probeCodexImage(ctx context.Context, b provider.SandboxRuntime, key codexGeneration, binary string) (err error) {
	const lifetime = 30 * time.Second
	if caps := b.SandboxCapabilities(); !caps.Offline || caps.MaxLifetime < lifetime {
		return errCodexProbe
	}
	ref, err := b.CreateSandbox(ctx, provider.SandboxSpec{ID: "codex-" + rand.Text(), ImageID: key.image, Lifetime: lifetime, MemoryBytes: 512 << 20, NanoCPUs: 1e9, PIDs: 64})
	if err != nil {
		return errCodexProbe
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if b.RemoveSandbox(cleanup, ref) != nil {
			err = errCodexProbe
		}
	}()
	state, err := b.InspectSandbox(ctx, ref)
	if err != nil || !state.Running || state.ImageID != key.image {
		return errCodexProbe
	}
	env := []string{"HOME=" + provider.SandboxHome, "CODEX_HOME=" + provider.SandboxHome, "PATH=" + devcontainer.NativeToolPath(devcontainer.DefaultAgentPath), "DISABLE_AUTOUPDATER=1"}
	for _, kv := range devcontainer.MiseRuntimeEnv {
		value := kv[1]
		if kv[0] == "MISE_STATE_DIR" || kv[0] == "MISE_CACHE_DIR" {
			value = provider.SandboxHome + "/" + kv[0]
		}
		env = append(env, kv[0]+"="+value)
	}
	const marker = "crewship-codex-shell-ok"
	cmd := []string{"/bin/sh", "-c", "printf " + marker}
	if !key.outer {
		cmd = append([]string{binary, "sandbox", "-c", `sandbox_mode="workspace-write"`, "-c", fmt.Sprintf("sandbox_workspace_write.network_access=%t", key.network), "-c", "check_for_update_on_startup=false", "--"}, cmd...)
	}
	out, err := b.ExecSandbox(ctx, ref, provider.SandboxExec{Command: cmd, Env: env, Timeout: 15 * time.Second, OutputLimit: 4096})
	if err != nil || out.ExitCode != 0 || out.Output != marker || ctx.Err() != nil {
		return errCodexProbe
	}
	return nil
}
