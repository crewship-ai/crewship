package orchestrator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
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
	workspace, crew, container, start, image, profile, mode, revision, digest, lock, path, binary string
	outer, network, sidecar, healthy, skip                                                        bool
}

// InvalidateCodexShell also cancels publication from an in-flight check.
func (o *Orchestrator) InvalidateCodexShell(agentID string) { o.codexShell.Delete(agentID) }

// Snapshot before preparation. A deleted entry can never be restored by a
// delayed probe, even if the agent changes away and back to the same profile.
func (o *Orchestrator) beginCodexActivation(r AgentRunRequest) *codexGeneration {
	if !managedlaunch.WithTools(r.CLIAdapter, r.ToolProfile) {
		o.InvalidateCodexShell(r.AgentID)
		return nil
	}
	entry, _ := o.codexShell.LoadOrStore(r.AgentID, new(codexGeneration))
	return entry.(*codexGeneration)
}

func (o *Orchestrator) currentCodexActivation(agent string, token *codexGeneration) bool {
	if token == nil {
		return true
	}
	current, _ := o.codexShell.Load(agent)
	return current == token
}

func (o *Orchestrator) verifyCodexActivation(ctx context.Context, r AgentRunRequest, env []string, token *codexGeneration) (*codexGeneration, error) {
	if token == nil {
		return nil, nil
	}
	backend, ok := o.container.(provider.SandboxRuntime)
	if !ok || r.AgentID == "" || r.WorkspaceID == "" || r.CrewID == "" || !dockerutil.IsLocalImageID(r.runtimeImageID) {
		return nil, errCodexProbe
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	started := func() string {
		s, err := o.container.ContainerStatus(ctx, r.ContainerID)
		if err != nil || s == nil || s.ID != r.ContainerID || s.State != "running" || dockerutil.ConfigImageID(s.ImageID) != r.runtimeImageID {
			return ""
		}
		return s.Uptime // State.StartedAt changes even on restart of the same ID.
	}
	start := started()
	key := codexGeneration{workspace: r.WorkspaceID, crew: r.CrewID, container: r.ContainerID, start: start, path: managedlaunch.SafePath, image: r.runtimeImageID,
		profile: r.ToolProfile, mode: r.NetworkMode, outer: r.codexOuterSandbox, network: codexNetworkAccess(r),
		sidecar: r.sidecarActive, healthy: r.sidecarHealthy, skip: r.SkipSidecar}
	if key.start == "" || ctx.Err() != nil {
		return nil, errCodexProbe
	}
	key.binary = "codex"
	if d := r.managedLaunch; d != nil {
		key.revision, key.digest, key.lock = d.RevisionID, d.SHA256, d.LockSHA256
		key.binary = d.Path
	} else {
		// Container environment is immutable for this instance. Use the same
		// lookup order as exec without forwarding the rest of the environment.
		path := token.path
		if token.container != r.ContainerID || token.start != start || token.binary != "codex" {
			inspector, ok := o.container.(provider.ContainerPathProvider)
			if !ok {
				return nil, errCodexProbe
			}
			var err error
			path, err = inspector.ContainerPath(ctx, r.ContainerID)
			if err != nil {
				return nil, errCodexProbe
			}
		}
		key.path = path
		// Never forward an agent/credential override to the offline probe.
		for _, kv := range env {
			if strings.HasPrefix(kv, "PATH=") && kv != "PATH="+path {
				return nil, errCodexProbe
			}
		}
		for _, dir := range strings.Split(path, ":") {
			if !strings.HasPrefix(dir, "/") {
				return nil, errCodexProbe
			}
		}
	}
	if ctx.Err() != nil || !o.currentCodexActivation(r.AgentID, token) {
		return nil, errCodexProbe
	}
	if *token == key {
		return token, nil
	}
	if err := probeCodexImage(ctx, backend, key); err != nil {
		return nil, err
	}
	if started() != start || ctx.Err() != nil {
		return nil, errCodexProbe
	}
	if !o.codexShell.CompareAndSwap(r.AgentID, token, &key) {
		return nil, errCodexProbe
	}
	return &key, nil
}

// The disposable image has no crew volumes, credentials, network or run HOME.
// Its keeper bounds lifetime even if the daemon stops accepting removal calls.
func probeCodexImage(ctx context.Context, b provider.SandboxRuntime, key codexGeneration) (err error) {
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
	if err != nil || !state.Running || dockerutil.ConfigImageID(state.ImageID) != key.image {
		return errCodexProbe
	}
	env := []string{"HOME=" + provider.SandboxHome, "CODEX_HOME=" + provider.SandboxHome, "PATH=" + key.path, "DISABLE_AUTOUPDATER=1"}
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
		cmd = append([]string{key.binary, "sandbox", "-c", `sandbox_mode="workspace-write"`, "-c", fmt.Sprintf("sandbox_workspace_write.network_access=%t", key.network), "-c", "check_for_update_on_startup=false", "--"}, cmd...)
	}
	out, err := b.ExecSandbox(ctx, ref, provider.SandboxExec{Command: cmd, Env: env, Timeout: 15 * time.Second, OutputLimit: 4096})
	if err != nil || out.ExitCode != 0 || out.Output != marker || ctx.Err() != nil {
		return errCodexProbe
	}
	return nil
}
