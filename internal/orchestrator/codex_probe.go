package orchestrator

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

var errCodexProbe = errors.New("Codex shell unverified. Check the native Codex artifact, read-only image and offline sandbox support, choose Claude Code, or use MINIMAL")

func codexNetworkAccess(req AgentRunRequest) bool {
	return codexSidecarTools(req) && req.runtimeNetworkKnown && (req.NetworkMode == "free" || req.NetworkMode == "restricted")
}

type codexGeneration struct {
	workspace, crew, container, start, image, profile, mode, revision, digest, lock, binary string
	managed, outer, network, sidecar, healthy, skip                                         bool
}

// A settings change detaches this slot. Publication within it must not
// invalidate another request waiting for the same agent's admission.
type codexSlot struct {
	verified atomic.Pointer[codexGeneration]
}

func (o *Orchestrator) InvalidateCodexShell(agent string) { o.codexShell.Delete(agent) }
func (o *Orchestrator) beginCodexActivation(r AgentRunRequest) *codexSlot {
	if !managedlaunch.WithTools(r.CLIAdapter, r.ToolProfile) {
		o.InvalidateCodexShell(r.AgentID)
		return nil
	}
	slot, _ := o.codexShell.LoadOrStore(r.AgentID, new(codexSlot))
	return slot.(*codexSlot)
}

func (o *Orchestrator) currentCodexActivation(agent string, slot *codexSlot) bool {
	current, _ := o.codexShell.Load(agent)
	return current == slot
}
func (o *Orchestrator) codexStart(ctx context.Context, r AgentRunRequest) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	s, err := o.container.ContainerStatus(ctx, r.ContainerID)
	if err != nil || s == nil || s.ID != r.ContainerID || s.State != "running" || dockerutil.ConfigImageID(s.ImageID) != r.runtimeImageID {
		return ""
	}
	return s.Uptime
}
func (o *Orchestrator) verifyCodexActivation(ctx context.Context, r AgentRunRequest, env []string, slot *codexSlot) (*codexGeneration, error) {
	if slot == nil {
		return nil, nil
	}
	backend, ok := o.container.(provider.SandboxRuntime)
	if !ok || r.AgentID == "" || r.WorkspaceID == "" || r.CrewID == "" || !dockerutil.IsLocalImageID(r.runtimeImageID) {
		return nil, errCodexProbe
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	previous := slot.verified.Load()
	key := codexGeneration{workspace: r.WorkspaceID, crew: r.CrewID, container: r.ContainerID, start: o.codexStart(ctx, r), image: r.runtimeImageID,
		profile: r.ToolProfile, mode: r.NetworkMode, outer: r.codexOuterSandbox, network: codexNetworkAccess(r),
		sidecar: r.sidecarActive, healthy: r.sidecarHealthy, skip: r.SkipSidecar}
	if key.start == "" || ctx.Err() != nil || !o.currentCodexActivation(r.AgentID, slot) {
		return nil, errCodexProbe
	}
	if d := r.managedLaunch; d != nil {
		key.managed, key.revision, key.digest, key.lock, key.binary = true, d.RevisionID, d.SHA256, d.LockSHA256, d.Path
	} else {
		for _, kv := range env {
			if strings.HasPrefix(kv, "PATH=") {
				return nil, errCodexProbe
			}
		}
		if previous != nil && !previous.managed {
			key.binary, key.digest = previous.binary, previous.digest
		}
	}
	if previous != nil && *previous == key {
		return previous, nil
	}
	if err := probeCodexImage(ctx, backend, &key); err != nil {
		return nil, err
	}
	if o.codexStart(ctx, r) != key.start || ctx.Err() != nil || !o.currentCodexActivation(r.AgentID, slot) || !slot.verified.CompareAndSwap(previous, &key) {
		return nil, errCodexProbe
	}
	return &key, nil
}

func (o *Orchestrator) checkCodexExec(ctx context.Context, r AgentRunRequest, slot *codexSlot, key *codexGeneration) error {
	if key == nil {
		return nil
	}
	if o.codexStart(ctx, r) != key.start || !o.currentCodexActivation(r.AgentID, slot) || slot.verified.Load() != key {
		slot.verified.CompareAndSwap(key, nil)
		return errCodexProbe
	}
	return nil
}

// The disposable image has no crew volumes, credentials, network or run HOME.
// Its keeper bounds lifetime even if the daemon stops accepting removal calls.
func probeCodexImage(ctx context.Context, b provider.SandboxRuntime, key *codexGeneration) (err error) {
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
	if !key.managed {
		reader, ok := b.(interface {
			CodexImageArtifact(context.Context, provider.SandboxRef, string) (*managedlaunch.Artifact, error)
		})
		if !ok {
			return errCodexProbe
		}
		artifact, err := reader.CodexImageArtifact(ctx, ref, key.container)
		if err != nil || artifact == nil || !managedlaunch.ImagePath(artifact.Path) || artifact.Format != "static_elf" || len(artifact.SHA256) != 64 {
			return errCodexProbe
		}
		key.binary, key.digest = artifact.Path, artifact.SHA256
	}
	env := []string{"HOME=" + provider.SandboxHome, "CODEX_HOME=" + provider.SandboxHome, "PATH=" + managedlaunch.SafePath, "DISABLE_AUTOUPDATER=1"}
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
