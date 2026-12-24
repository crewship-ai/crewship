package devcontainer

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

var featureIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,49}$`)

// DockerClient is the subset of the Docker API needed for feature installation.
// A real *client.Client satisfies this interface.
type DockerClient interface {
	ExecCreate(ctx context.Context, containerID string, options client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, execID string, options client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, execID string, options client.ExecInspectOptions) (client.ExecInspectResult, error)
	CopyToContainer(ctx context.Context, containerID string, options client.CopyToContainerOptions) (client.CopyToContainerResult, error)
}

// Installer installs devcontainer features into a running container via
// docker exec. Each feature is copied as a tar archive and its install.sh
// is executed as root.
type Installer struct {
	docker DockerClient
	logger *slog.Logger

	// How features are staged, remembered for the last scratch container: a
	// build has its own, so the engine is asked once per build.
	copyMu   sync.Mutex
	copyFor  string
	copyExec bool
}

// NewInstaller creates an Installer that uses docker for container operations.
func NewInstaller(docker DockerClient, logger *slog.Logger) *Installer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Installer{
		docker: docker,
		logger: logger,
	}
}

// InstallFeature copies the resolved feature into the container and runs its
// install.sh script as root. User-provided options are passed as uppercase
// environment variables (e.g., option key "version" becomes VERSION=value).
// RemoveBrokenAptSources runs the same remediation the image build does
// before its first feature (removeBrokenAptSourcesScript): a base image that
// ships a repository with a broken signing key otherwise fails the first
// feature's apt-get update on the exec path used by Podman.
func (inst *Installer) RemoveBrokenAptSources(ctx context.Context, containerID string) error {
	output, exitCode, err := inst.execInContainer(ctx, containerID, []string{"sh", "-c", removeBrokenAptSourcesScript}, nil)
	if err != nil {
		return fmt.Errorf("removing broken apt sources: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("removing broken apt sources: exit code %d: %s", exitCode, output)
	}
	return nil
}

func (inst *Installer) InstallFeature(ctx context.Context, containerID string, feature *ResolvedFeature, options map[string]any) error {
	featureID := feature.Metadata.ID

	// Validate feature ID is safe for filesystem paths.
	if !featureIDRe.MatchString(featureID) {
		return fmt.Errorf("invalid feature ID %q: must be alphanumeric with dots/hyphens/underscores", featureID)
	}

	destBase := "/tmp/devcontainer-features"
	destDir := destBase + "/" + featureID

	// Apply a 30-minute timeout for the entire feature installation.
	installCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	inst.logger.Info("installing feature", "id", featureID, "container", containerID)

	// 1. Pre-create destBase in the container via exec. CopyToContainer
	// requires the target parent directory to exist. Verify exit code.
	output, exitCode, err := inst.execInContainer(installCtx, containerID, []string{"mkdir", "-p", destBase}, nil)
	if err != nil {
		return fmt.Errorf("mkdir %s in container: %w", destBase, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("mkdir %s in container: exit code %d: %s", destBase, exitCode, output)
	}
	inst.logger.Debug("destBase created", "path", destBase, "output", output)

	// Remove the feature's files whatever happens: the rootless Podman copy
	// never overwrites (tar -k), so a rerun after a failure needs them gone.
	// Its own deadline, because the install may have ended by running out of it.
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		out, code, err := inst.execInContainer(cleanCtx, containerID, []string{"rm", "-rf", destDir}, nil)
		if err != nil || code != 0 {
			inst.logger.Warn("failed to clean up feature directory", "id", featureID, "exit_code", code, "output", out, "error", err)
		}
	}()

	// 2. Create tar archive of the feature directory (no prefix — tar entries
	// are relative paths that Docker extracts into destBase).
	tarBuf, err := createTarFromDir(feature.Dir, featureID)
	if err != nil {
		return fmt.Errorf("creating tar for feature %s: %w", featureID, err)
	}

	// 3. Stage only this feature, before running its installer.
	if err := inst.copyFeature(installCtx, containerID, destBase, tarBuf); err != nil {
		return fmt.Errorf("copying feature %s to container: %w", featureID, err)
	}

	// 3. Build environment variables from options + metadata defaults.
	env := buildFeatureEnv(containerID, featureID, feature.Metadata.Options, options)

	// 4. Execute install.sh as root, with the feature directory as CWD so that
	// relative paths inside install.sh (e.g., `./scripts/vendor/...`) resolve
	// against feature-provided resources. `bash -e` stops on first error, so a
	// failing command surfaces as non-zero exit instead of being silently
	// ignored. Scripts that explicitly opt out with `set +e` still work.
	installScript := destDir + "/install.sh"
	output, exitCode, err = inst.execInContainerInDir(installCtx, containerID, destDir, []string{"bash", "-e", installScript}, env)
	if err != nil {
		return fmt.Errorf("executing install.sh for feature %s: %w", featureID, err)
	}

	if output != "" {
		inst.logger.Debug("feature install output", "id", featureID, "output", output)
	}

	if exitCode != 0 {
		return fmt.Errorf("install.sh for feature %s exited with code %d: %s", featureID, exitCode, output)
	}

	inst.logger.Info("feature installed", "id", featureID)
	return nil
}

func (inst *Installer) copyFeature(ctx context.Context, containerID, dest string, archive io.Reader) error {
	useExec, err := inst.rootlessPodmanFeatureCopy(ctx, containerID)
	if err != nil {
		return err
	}
	if useExec {
		// Podman's archive API joins the running scratch container's mount
		// namespace in an OS thread of the service. When that is the process
		// leader, its altered root can outlive the copy and fail the later
		// SELinux peer check. Extract through the OCI exec instead. Minimal
		// custom images without tar retain the daemon copy path.
		_, code, err := inst.execInContainer(ctx, containerID, []string{"sh", "-c", "command -v tar >/dev/null"}, nil)
		if err != nil {
			return fmt.Errorf("check feature archive extractor: %w", err)
		}
		if code == 0 {
			output, code, err := inst.execInContainerStream(ctx, containerID, []string{"tar", "-xpkf", "-", "-C", dest}, "0:0", "", nil, false, archive)
			if err != nil {
				return fmt.Errorf("stream feature archive: %w", err)
			}
			if code != 0 {
				return fmt.Errorf("extract feature archive: exit code %d: %s", code, output)
			}
			return nil
		}
		if code != 1 && code != 127 {
			return fmt.Errorf("check feature archive extractor: exit code %d", code)
		}
	}
	_, err = inst.docker.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: dest,
		Content:         archive,
	})
	return err
}

// A read-only engine query that decides how a build continues. A busy engine
// has answered one after more than eight seconds, so each attempt gets a wide
// limit, and a missed one is repeated before the build is given up.
const (
	engineQueryTimeout  = 20 * time.Second
	engineQueryAttempts = 3
	engineQueryPause    = time.Second
)

// engineQuery runs a read-only query until it answers. Cancelling ctx ends it
// at once; an engine that never answers is an error, never a guess.
func (inst *Installer) engineQuery(ctx context.Context, what string, query func(context.Context) error) error {
	for attempt := 1; ; attempt++ {
		probe, cancel := context.WithTimeout(ctx, engineQueryTimeout)
		err := query(probe)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", what, ctx.Err())
		}
		if attempt == engineQueryAttempts {
			return fmt.Errorf("%s: the container engine did not answer after %d attempts; check that it is running and not overloaded, then build again: %w", what, attempt, err)
		}
		inst.logger.Warn("container engine query failed; retrying", "query", what, "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", what, ctx.Err())
		case <-time.After(engineQueryPause):
		}
	}
}

func (inst *Installer) rootlessPodmanFeatureCopy(ctx context.Context, containerID string) (bool, error) {
	daemon, ok := inst.docker.(interface {
		Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error)
		ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error)
	})
	if !ok {
		return false, nil
	}
	inst.copyMu.Lock()
	known, useExec := inst.copyFor == containerID, inst.copyExec
	inst.copyMu.Unlock()
	if known {
		return useExec, nil
	}

	var podman bool
	if err := inst.engineQuery(ctx, "detect feature copy runtime", func(ctx context.Context) (err error) {
		podman, err = dockerutil.DetectPodman(ctx, daemon)
		return err
	}); err != nil {
		return false, err
	}
	useExec = false
	if podman {
		if err := inst.engineQuery(ctx, "inspect Podman feature copy runtime", func(ctx context.Context) error {
			info, err := daemon.Info(ctx, client.InfoOptions{})
			useExec = err == nil && slices.Contains(info.Info.SecurityOptions, "name=rootless")
			return err
		}); err != nil {
			return false, err
		}
	}
	inst.copyMu.Lock()
	inst.copyFor, inst.copyExec = containerID, useExec
	inst.copyMu.Unlock()
	return useExec, nil
}

// execInContainer runs a command inside the container as root (0:0) and returns
// the combined stdout+stderr output, exit code, and any error.
func (inst *Installer) execInContainer(ctx context.Context, containerID string, cmd, env []string) (string, int, error) {
	return inst.execInContainerAsUser(ctx, containerID, cmd, "0:0", env)
}

// execInContainerInDir runs a command inside the container as root (0:0) with
// the given working directory. Used for feature install.sh so relative paths
// inside the script resolve against the feature's own directory layout.
func (inst *Installer) execInContainerInDir(ctx context.Context, containerID, workDir string, cmd, env []string) (string, int, error) {
	return inst.execInContainerFull(ctx, containerID, cmd, "0:0", workDir, env, false)
}

// execInContainerAsUser runs a command inside the container as the given user.
// This matches the ExecFunc signature needed by the mise integration.
func (inst *Installer) execInContainerAsUser(ctx context.Context, containerID string, cmd []string, user string, env []string) (string, int, error) {
	return inst.execInContainerFull(ctx, containerID, cmd, user, "", env, false)
}

// execCaptureInContainerAsUser requires complete machine-readable output.
func (inst *Installer) execCaptureInContainerAsUser(ctx context.Context, containerID string, cmd []string, user string, env []string) (string, int, error) {
	return inst.execInContainerFull(ctx, containerID, cmd, user, "", env, true)
}

// execInContainerFull is the single underlying exec path. workDir is optional —
// when empty, no WorkingDir override is applied and the container's default
// WORKDIR is used.
func (inst *Installer) execInContainerFull(ctx context.Context, containerID string, cmd []string, user, workDir string, env []string, exactOutput bool) (string, int, error) {
	return inst.execInContainerStream(ctx, containerID, cmd, user, workDir, env, exactOutput, nil)
}

func (inst *Installer) execInContainerStream(ctx context.Context, containerID string, cmd []string, user, workDir string, env []string, exactOutput bool, input io.Reader) (string, int, error) {
	execCfg := client.ExecCreateOptions{
		Cmd:          cmd,
		Env:          env,
		User:         user,
		WorkingDir:   workDir,
		AttachStdin:  input != nil,
		AttachStdout: true,
		AttachStderr: true,
	}

	exec, err := inst.docker.ExecCreate(ctx, containerID, execCfg)
	if err != nil {
		return "", -1, fmt.Errorf("exec create: %w", err)
	}

	resp, err := inst.docker.ExecAttach(ctx, exec.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", -1, fmt.Errorf("exec attach: %w", err)
	}
	defer resp.Close()
	stopRead := context.AfterFunc(ctx, resp.Close)
	defer stopRead()

	var written chan error
	if input != nil {
		written = make(chan error, 1)
		go func() {
			_, err := io.Copy(resp.Conn, input)
			written <- errors.Join(err, resp.CloseWrite())
		}()
	}
	mediaType, _ := resp.MediaType()
	output := &provisionExecOutput{exact: exactOutput}
	readErr := copyProvisionExecStream(output, resp.Reader, mediaType == "application/vnd.docker.multiplexed-stream")
	if written != nil {
		if readErr != nil {
			resp.Close()
		}
		if err := <-written; err != nil && readErr == nil {
			return output.String(), -1, fmt.Errorf("write exec input: %w", err)
		}
	}
	if ctx.Err() != nil {
		return "", -1, fmt.Errorf("read exec output: %w", ctx.Err())
	}
	if readErr != nil {
		return "", -1, fmt.Errorf("read exec output: %w", readErr)
	}

	// EOF confirms the stream ended, but the daemon can need another
	// scheduling turn to announce process exit. Never use a running exec's
	// default exit code as proof of completion. Podman can also report a
	// stopped session with exit code -1 before it records the real code; no
	// process exits with a negative code, so keep polling. A busy engine (a
	// rebuild while an agent runs) needs more than a couple of seconds.
	wait, cancel := context.WithTimeout(ctx, execExitWait)
	defer cancel()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		inspect, err := inst.docker.ExecInspect(wait, exec.ID, client.ExecInspectOptions{})
		if err != nil {
			return output.String(), -1, fmt.Errorf("exec inspect: %w", err)
		}
		if err := wait.Err(); err != nil {
			return output.String(), -1, fmt.Errorf("wait for exec exit: %w", err)
		}
		if !inspect.Running && inspect.ExitCode >= 0 {
			if memory, _ := ctx.Value(scratchMemoryLimitContextKey{}).(int64); inspect.ExitCode == 137 && memory > 0 {
				return output.String(), inspect.ExitCode, fmt.Errorf(
					"build command returned exit 137 (typically SIGKILL); check the engine's OOM events and the %d MiB scratch limit (container.build.scratch_memory_mb)", memory)
			}
			return output.String(), inspect.ExitCode, nil
		}
		select {
		case <-poll.C:
		case <-wait.Done():
			return output.String(), -1, fmt.Errorf("wait for exec exit: %w", wait.Err())
		}
	}
}

const maxProvisionExecOutput = 8 << 20

// execExitWait bounds how long a finished exec stream may wait for the engine
// to report the process's exit code.
const execExitWait = 15 * time.Second

// Keep a bounded prefix for human-readable hook/install logs while draining
// remaining output. Parsers must receive the entire output or an error.
type provisionExecOutput struct {
	buffer           bytes.Buffer
	exact, truncated bool
}

func (out *provisionExecOutput) Write(p []byte) (int, error) {
	remaining := maxProvisionExecOutput - out.buffer.Len()
	if len(p) <= remaining {
		return out.buffer.Write(p)
	}
	if out.exact {
		return 0, fmt.Errorf("exec output exceeded %d bytes", maxProvisionExecOutput)
	}
	out.truncated = true
	_, _ = out.buffer.Write(p[:remaining])
	return len(p), nil
}

func (out *provisionExecOutput) String() string {
	if out.truncated {
		return out.buffer.String() + "\n[remaining provisioning output omitted]"
	}
	return out.buffer.String()
}

// Docker multiplexes non-TTY output. Some compatibility engines say
// raw-stream even when they send frames, so keep accepting either layout.
// Stream each frame without allocating according to its declared size.
func copyProvisionExecStream(out io.Writer, stream *bufio.Reader, multiplexed bool) error {
	prefix, err := stream.Peek(4)
	if err != nil && err != io.EOF {
		return err
	}
	if !multiplexed && !looksMultiplexed(prefix) {
		_, err := io.Copy(out, stream)
		return err
	}
	var header [8]byte
	for {
		_, err := io.ReadFull(stream, header[:])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !looksMultiplexed(header[:]) {
			return fmt.Errorf("invalid Docker exec frame")
		}
		if header[0] == 3 {
			return fmt.Errorf("daemon reported an exec stream error")
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		if _, err := io.CopyN(out, stream, size); err != nil {
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
}

func looksMultiplexed(b []byte) bool {
	return len(b) >= 4 && b[0] <= 3 && b[1] == 0 && b[2] == 0 && b[3] == 0
}

// createTarFromDir creates a tar archive of the directory at srcDir. The
// archive entries are placed under the given prefix directory so that when
// extracted at a base path, the files land in {base}/{prefix}/.
func createTarFromDir(srcDir, prefix string) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	// Add prefix directory entry.
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeDir,
		Name:     prefix + "/",
		Mode:     0o755,
	}); err != nil {
		return nil, err
	}

	err := filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		// Compute relative path within the feature directory.
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil // skip the root directory itself
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = prefix + "/" + filepath.ToSlash(rel)

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		f.Close()
		return copyErr
	})
	if err != nil {
		return nil, err
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}

	return &buf, nil
}

// Feature-install-contract identity, per https://containers.dev/implementors/features/.
// The remote user is the non-root user common-utils creates (UID 1001); the
// container user is root (features install as root at build/exec time).
const (
	featureRemoteUser        = "agent"
	featureRemoteUserHome    = "/home/agent"
	featureContainerUser     = "root"
	featureContainerUserHome = "/root"
)

// featureContractEnv returns the standard devcontainer feature-install-contract
// variables that the runner MUST supply, shared by BOTH install paths:
// exec-install (buildFeatureEnv) and the BuildKit Dockerfile RUN (dockerfile.go).
// Keeping a single source prevents the two paths from drifting — a drift that
// previously left _REMOTE_USER_HOME unset on the BuildKit path and broke every
// feature whose install.sh copies out of $_REMOTE_USER_HOME. _CONTAINER_ID is
// path-specific (a runtime container id) and added by callers that have one.
func featureContractEnv() []string {
	return []string{
		"_REMOTE_USER=" + featureRemoteUser,
		"_REMOTE_USER_HOME=" + featureRemoteUserHome,
		"_CONTAINER_USER=" + featureContainerUser,
		"_CONTAINER_USER_HOME=" + featureContainerUserHome,
	}
}

// buildFeatureEnv constructs environment variables for a feature installation.
// Each option key is uppercased (e.g., "version" -> "VERSION=3.11").
// Standard devcontainer variables _CONTAINER_ID and _REMOTE_USER are included.
// containerID is the actual Docker container ID per the devcontainer spec.
//
// Defaults from the feature's own metadata (devcontainer-feature.json
// `options.<name>.default`) are applied when the user didn't explicitly set
// a value. Per https://containers.dev/implementors/features/#options-property,
// install.sh expects every declared option as an env var — most upstream
// scripts assume the default is filled in by the runner and break in subtle
// ways when the variable is empty (the canonical example: the official `git`
// feature's `[ "$VERSION" = "latest" ]` line erroring with "unary operator
// expected" when VERSION is unset).
//
// User-provided values always win over defaults, including empty strings —
// "user explicitly set version=”" is a valid (if rare) intent we don't
// override.
func buildFeatureEnv(containerID, featureID string, metadataOptions, userOptions map[string]any) []string {
	// Standard devcontainer feature-contract variables the runner MUST supply
	// (https://containers.dev/implementors/features/). _REMOTE_USER is the
	// non-root user common-utils creates (UID 1001, home /home/agent);
	// _CONTAINER_USER is the user the build-time exec runs as (root). Upstream
	// features rely on these — e.g. a feature that installs a tool as
	// $_REMOTE_USER then promotes it to a system path via
	// `cp "$_REMOTE_USER_HOME/.local/bin/<tool>" ...` silently became
	// `cp /.local/bin/<tool>` (failing the whole build) when _REMOTE_USER_HOME
	// was unset. featureContractEnv is shared with the BuildKit Dockerfile path
	// (dockerfile.go) so the two install paths can never drift apart again.
	env := append([]string{"_CONTAINER_ID=" + containerID}, featureContractEnv()...)

	// Apply defaults from feature metadata for options the user didn't set.
	for key, spec := range metadataOptions {
		if _, hasUserValue := userOptions[key]; hasUserValue {
			continue
		}
		specMap, ok := spec.(map[string]any)
		if !ok {
			continue
		}
		defVal, hasDefault := specMap["default"]
		if !hasDefault {
			continue
		}
		env = append(env, strings.ToUpper(key)+"="+fmt.Sprintf("%v", defVal))
	}

	// User-provided options. Listed second so they override any default
	// already in the slice (Docker exec uses the LAST value for duplicate
	// keys), and visible in the same form spec.io/.devcontainer/.json
	// authors expect: KEY=VALUE.
	for key, val := range userOptions {
		env = append(env, strings.ToUpper(key)+"="+fmt.Sprintf("%v", val))
	}

	return env
}
