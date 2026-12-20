package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

var errCodexProbe = errors.New("Codex shell unverified. Check the crew image, sandbox support and network policy, then retry. No agent command was launched")

const probeOutput = "crewship-codex-shell-ok"

func codexNetworkAccess(req AgentRunRequest) bool {
	return codexSidecarTools(req) && req.runtimeNetworkKnown && (req.NetworkMode == "free" || req.NetworkMode == "restricted")
}

// The fixed probe needs the run's actual lookup paths, never its prompt,
// model, API keys, proxy credentials or caller-supplied arguments.
func codexProbeConfig(req AgentRunRequest, env []string, dir string) (provider.ExecConfig, error) {
	args := []string{"codex", "sandbox", "-c", "sandbox_mode=\"workspace-write\"", "-c", fmt.Sprintf("sandbox_workspace_write.network_access=%t", codexNetworkAccess(req)), "-c", "check_for_update_on_startup=false", "--", "/bin/sh", "-c", "printf " + probeOutput}
	var paths []string
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "HOME", "PATH", "CODEX_HOME", "MISE_DATA_DIR", "MISE_CONFIG_DIR", "MISE_STATE_DIR", "MISE_CACHE_DIR", "MISE_GLOBAL_CONFIG_FILE", "MISE_TRUSTED_CONFIG_PATHS":
			paths = append(paths, entry)
		}
	}
	if req.managedLaunch != nil {
		// The launcher creates an exclusive PID file. Never consume the task identity.
		req.RunID = NewRunID()
		return managedExecConfig(req, args, paths, dir)
	}
	return provider.ExecConfig{Cmd: args, ContainerID: req.ContainerID, User: "1001:1001", WorkingDir: dir, Env: paths}, nil
}

func (o *Orchestrator) shellGeneration(ctx context.Context, req AgentRunRequest) string {
	s, err := o.container.ContainerStatus(ctx, req.ContainerID)
	if err != nil || s == nil || s.ID != req.ContainerID || s.State != "running" || s.ImageID != req.runtimeImageID || (s.ImageID != "" && !dockerutil.IsLocalImageID(s.ImageID)) {
		return ""
	}
	// Both providers expose StartedAt here. Without an image ID a fresh
	// probe can verify this run only. recordShell never caches that result.
	return s.Uptime
}

// Preparation may create an agent and build its image. Every nested activation
// requires fresh evidence inside this run's reservation, even after a PASS.
// Outer isolation has its own mandatory admission and kernel checks.
func (o *Orchestrator) verifyCodexActivation(ctx context.Context, req *AgentRunRequest, env []string, dir string) error {
	if !managedlaunch.WithTools(req.CLIAdapter, req.ToolProfile) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req.shellStart = o.shellGeneration(ctx, *req)
	if req.codexOuterSandbox {
		return nil
	}
	if req.shellStart == "" || req.AgentID == "" || req.CrewID == "" || req.WorkspaceID == "" || dir == "" {
		return errCodexProbe
	}
	cfg, err := codexProbeConfig(*req, env, dir)
	if err != nil {
		return errCodexProbe
	}
	result, err := o.container.Exec(ctx, cfg)
	if err != nil || result == nil || result.Reader == nil {
		return errCodexProbe
	}
	defer result.Reader.Close()
	stop := context.AfterFunc(ctx, func() { _ = result.Reader.Close() })
	defer stop()
	raw, err := io.ReadAll(io.LimitReader(result.Reader, 4097))
	if err != nil || len(raw) > 4096 || result.ExecID == "" {
		return errCodexProbe
	}
	exit, err := provider.WaitExecExit(ctx, o.container, result.ExecID, execProbeTimeout)
	if err != nil || ctx.Err() != nil || o.shellGeneration(ctx, *req) != req.shellStart {
		return errCodexProbe
	}
	if exit != 0 || string(raw) != probeOutput {
		if exit != 0 && codexCommandDiagnostic(string(raw)) == "namespace" {
			o.recordShell(*req, managedlaunch.Blocked)
			return errors.New(codexNamespace)
		}
		return errCodexProbe
	}
	if LegacyCodexOverride() {
		return errCodexProbe
	}
	if o.codexSandboxPolicy != nil {
		policy, err := o.codexSandboxPolicy(ctx, req.WorkspaceID, req.CrewID)
		if err != nil || policy.Enabled {
			return errCodexProbe
		}
	}
	if req.managedLaunch != nil {
		fresh, err := o.currentManagedDescriptor(ctx, *req)
		if err != nil || fresh == nil || fresh.RevisionID != req.managedLaunch.RevisionID || fresh.ImageID != req.managedLaunch.ImageID || fresh.Artifact != req.managedLaunch.Artifact || fresh.LockSHA256 != req.managedLaunch.LockSHA256 {
			return errCodexProbe
		}
	}
	if ctx.Err() != nil {
		return errCodexProbe
	}
	o.recordShell(*req, managedlaunch.ShellVerified)
	return nil
}
