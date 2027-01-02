// Package toolchain qualifies immutable CLI artifacts independently of the
// runtime backend. Offline qualification is not an authenticated model test.
package toolchain

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

type Qualification = devcontainer.ToolchainQualification
type ToolResult = devcontainer.ToolchainProbe

// A daemon error can echo environment values, commands or probe output.
// Only log operation names and fixed audit fields supplied by the provider.
func logSandboxFailure(ctx context.Context, phase, field string, err error) {
	var failure *provider.SandboxError
	if errors.As(err, &failure) {
		phase, field = failure.Phase, failure.Field
	}
	slog.WarnContext(ctx, "offline CLI qualification failed", "phase", phase, "field", field)
}

// Qualify creates one disposable offline instance. It never receives credentials
// and never modifies an existing crew instance. A failing probe is evidence,
// not permission to relax the requested isolation profile.
func Qualify(ctx context.Context, runtime provider.SandboxRuntime, inventory *devcontainer.ToolchainInventory, loginPath string) (result Qualification) {
	result.Status = "unavailable"
	result.Tools = []ToolResult{}
	if inventory == nil {
		return
	}
	result.ImageID = inventory.ImageID
	if runtime == nil || (!runtime.SandboxCapabilities().Offline || runtime.SandboxCapabilities().MaxLifetime < 90*time.Second) || inventory.ImageID == "" || len(inventory.Tools) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	ref, err := runtime.CreateSandbox(ctx, provider.SandboxSpec{Lifetime: 90 * time.Second, ID: "toolchain-" + strings.ToLower(rand.Text()), ImageID: inventory.ImageID, MemoryBytes: 512 << 20, NanoCPUs: 1e9, PIDs: 64})
	if err != nil {
		logSandboxFailure(ctx, "create", "ContainerCreate", err)
		result.Status = "instance_failed"
		return
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := runtime.RemoveSandbox(cleanup, ref); err != nil {
			logSandboxFailure(cleanup, "cleanup", "RemoveSandbox", err)
			result.Status = "cleanup_failed"
		}
	}()
	state, err := runtime.InspectSandbox(ctx, ref)
	if err != nil || !state.Running || state.ImageID != inventory.ImageID {
		field := "ImageID"
		if err != nil {
			field = "ContainerInspect"
		} else if !state.Running {
			field = "State.Running"
		}
		logSandboxFailure(ctx, "inspect", field, err)
		result.Status = "instance_failed"
		return
	}
	result.Status = "passed"
	env := []string{"HOME=" + provider.SandboxHome, "DISABLE_AUTOUPDATER=1"}
	for _, kv := range devcontainer.MiseRuntimeEnv {
		value := kv[1]
		// Keep installed tools/config in the immutable image, but give shims
		// the same writable state/cache contract as ordinary crew launches.
		switch kv[0] {
		case "MISE_STATE_DIR":
			value = provider.SandboxHome + "/.local/state/mise"
		case "MISE_CACHE_DIR":
			value = provider.SandboxHome + "/.cache/mise"
		}
		env = append(env, kv[0]+"="+value)
	}
	if loginPath != "" {
		env = append(env, "PATH="+loginPath)
	}
	for _, tool := range inventory.Tools {
		observed := ToolResult{Binary: tool.Binary, Status: "unavailable"}
		if tool.Status == "observed" && tool.Version != "" && strings.HasPrefix(tool.Path, "/") {
			out, err := runtime.ExecSandbox(ctx, ref, provider.SandboxExec{Command: []string{tool.Path, "--version"}, Env: env, Timeout: 10 * time.Second, OutputLimit: 1024})
			switch {
			case err != nil:
				logSandboxFailure(ctx, "exec", "ExecSandbox", err)
				observed.Status = "probe_failed"
			case out.ExitCode != 0:
				logSandboxFailure(ctx, "exec", "ExitCode", nil)
				observed.Status = "probe_failed"
			case devcontainer.ObservedToolVersion(tool.Binary, out.Output) != tool.Version:
				observed.Status = "version_mismatch"
			default:
				observed.Status = "passed"
			}
		}
		result.Tools = append(result.Tools, observed)
		if observed.Status != "passed" {
			result.Status = "failed"
			return
		}
	}
	return
}
