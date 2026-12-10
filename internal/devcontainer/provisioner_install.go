package devcontainer

// Container creation + feature install pipeline. The methods here
// are called in order from Provision (provisioner.go); they're the
// 'do the work' half of the file split.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

func (p *Provisioner) aggregateFeatureRequirements(features []*ResolvedFeature, rootEnv map[string]string) AggregatedRequirements {
	req := AggregatedRequirements{ContainerEnv: map[string]string{}}
	for _, f := range features {
		if f == nil {
			continue
		}
		for k, v := range f.Metadata.ContainerEnv {
			if _, exists := req.ContainerEnv[k]; !exists {
				req.ContainerEnv[k] = v
			}
		}
		req.Mounts = append(req.Mounts, f.Metadata.Mounts...)
		if f.Metadata.Privileged {
			req.Privileged = true
		}
		if f.Metadata.Init {
			req.Init = true
		}
		req.CapAdd = append(req.CapAdd, f.Metadata.CapAdd...)
		req.SecurityOpt = append(req.SecurityOpt, f.Metadata.SecurityOpt...)
		req.PostStartCommands = append(req.PostStartCommands, NormalizeCommand(f.Metadata.PostStartCommand)...)
	}
	// Root-level containerEnv wins over feature-declared values.
	for k, v := range rootEnv {
		req.ContainerEnv[k] = v
	}
	return req
}

// NewProvisioner creates a Provisioner with all required dependencies.

func (p *Provisioner) createTempContainer(ctx context.Context, baseImage string) (string, error) {
	if err := p.ensureImage(ctx, baseImage); err != nil {
		return "", fmt.Errorf("pull base image %q: %w", baseImage, err)
	}
	resp, err := dockerutil.CreateContainer(ctx, p.docker, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: baseImage,
			Cmd:   []string{"sleep", "infinity"},
			User:  "0:0",
			// Narrows the sweeper's daemon-side list, but does NOT authorise
			// deletion on its own — this container is about to be committed
			// into a cache image, and the label rides along into every crew
			// container started from it. The name below is the marker the
			// sweeper acts on. See TempContainerLabelKey's doc comment.
			Labels: map[string]string{TempContainerLabelKey: TempContainerLabelValue},
		},
		HostConfig: &container.HostConfig{
			// Parity with runtime — some feature install scripts dial the host
			// (local registry mirrors, air-gapped package servers).
			ExtraHosts: []string{"host.docker.internal:host-gateway"},
			Resources:  p.scratchResources,
		},
		Name: tempContainerName(),
	})
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

// tempContainerName returns a name only a provisioner scratch container can
// have. Unlike the label, it cannot be inherited through `docker commit`,
// which is what lets the orphan sweeper delete leaked scratch containers
// without ever touching a live crew.
//
// Falls back to a nanosecond timestamp if the entropy source fails: a name
// collision only fails this one provisioning run with a clear Docker error,
// whereas dropping the prefix would produce a container the sweeper can
// never clean up.
func tempContainerName() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s%d", TempContainerNamePrefix, time.Now().UnixNano())
	}
	return TempContainerNamePrefix + hex.EncodeToString(buf)
}

// ensureImage makes sure the given image reference is present locally and, if
// reachable, matches the current remote digest. This replaces the previous
// "ImageList + tag match" approach which could silently reuse a stale `:latest`
// tag across hosts with identical configs — breaking reproducibility.
//
// Resolution order:
//  1. HEAD manifest on remote registry (best-effort, via dockerutil.DigestResolver).
//  2. ImageInspect locally for RepoDigests.
//  3. If both succeed and local RepoDigests contain the remote digest → done.
//  4. Otherwise (local missing, stale, or offline): attempt ImagePull. An
//     offline registry with a locally present image is accepted (we trust
//     the presence); a missing image is an error only if pull fails too.

func (p *Provisioner) ensureImage(ctx context.Context, ref string) error {
	if dockerutil.IsLocalImageID(ref) {
		_, err := dockerutil.VerifiedCommitID(ctx, p.docker, ref)
		return err
	}
	// A feature image is built on this host and exists in no registry, so a
	// freshness lookup can only fail: it cost a registry round trip (up to
	// the HEAD timeout) on every BuildKit provisioning run and logged a
	// misleading "freshness unknown" warning. A present local copy is the
	// only copy there is. A missing one still takes the path below and fails
	// there with the pull error.
	if strings.HasPrefix(ref, FeatureImageTagPrefix) {
		if _, err := p.docker.ImageInspect(ctx, ref); err == nil {
			return nil
		}
	}
	remoteDigest := p.digestResolver.Remote(ctx, ref)

	inspectResult, inspectErr := p.docker.ImageInspect(ctx, ref)
	localPresent := inspectErr == nil
	if localPresent && remoteDigest != "" && dockerutil.RepoDigestsContain(inspectResult.RepoDigests, remoteDigest) {
		return nil
	}
	if localPresent && remoteDigest == "" {
		// Offline or auth-gated registry; trust local presence. This is a
		// fail-open: a permanently broken digest lookup (wedged credential
		// helper, blocked egress) silently pins the crew to a stale base image
		// with no other signal, so this is a Warn rather than a Debug.
		p.logger.Warn("base image freshness unknown; keeping the local copy without pulling — it may be stale. Check registry reachability and your Docker credential helper (~/.docker/config.json credsStore)",
			"ref", ref)
		return nil
	}

	action := "pulling base image"
	if localPresent {
		action = "local image stale, re-pulling"
	}
	p.logger.Info(action, "ref", ref, "remote_digest", remoteDigest)
	rc, err := p.docker.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		// If pull fails but image exists locally, proceed with stale copy and
		// warn. Otherwise surface the error.
		if localPresent {
			p.logger.Warn("pull failed; proceeding with local (possibly stale) image", "ref", ref, "error", err)
			return nil
		}
		return fmt.Errorf("pull image %q: %w", ref, err)
	}
	defer rc.Close()
	// Docker requires the stream to be fully read for the pull to complete.
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("read pull stream: %w", err)
	}
	// New or updated image may now be present locally — drop the cached list.
	p.invalidateImageListCache()
	return nil
}

// installFeatures downloads, sorts, and installs all features from the config.
// Returns the sorted slice of resolved features so callers can inspect
// metadata (containerEnv, mounts, lifecycle hooks, privileged, etc.) after
// installation.
//
// beforeInstall, if non-nil, fires once per feature immediately before its
// install.sh is executed — used by Provision() to drive the progress
// callback. Receives the resolved feature ID (e.g. "common-utils"), not the
// full ref. May be called from the same goroutine as the install itself.

// resolveFeatures downloads configured features and their hard dependencies,
// returning the sorted features and the per-ref options map. It performs no
// container work, so both the BuildKit and container-commit provisioning paths
// share it (and the result feeds aggregateFeatureRequirements either way).
func (p *Provisioner) resolveFeatures(ctx context.Context, cfg *Config) ([]*ResolvedFeature, map[string]map[string]any, error) {
	if len(cfg.Features) == 0 {
		return nil, nil, nil
	}
	// A provisioner built without a downloader (tests pass nil) must fail the
	// job, not dereference nil in a download goroutine and kill the process
	// (#4742).
	if p.downloader == nil {
		return nil, nil, errors.New("devcontainer features are declared but no feature downloader is configured")
	}

	// Sort feature refs for deterministic download order.
	refs := make([]string, 0, len(cfg.Features))
	for ref := range cfg.Features {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	// Download features concurrently (max 3 at once) — conservative semaphore
	// size balances wall-clock savings against Docker daemon + ghcr.io rate
	// limits. Preserves deterministic ordering in `resolved` via indexed slice
	// + WaitGroup; SortFeatures then re-orders by installsAfter dependencies,
	// so the same input config always produces the same install order.
	resolved := make([]*ResolvedFeature, len(refs))
	optionsByRef := make(map[string]map[string]any, len(cfg.Features))
	for _, ref := range refs {
		optionsByRef[ref] = cfg.Features[ref]
	}
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	var downloadErr error
	var errMu sync.Mutex
	errCtx, errCancel := context.WithCancel(ctx)
	defer errCancel()

	for i, ref := range refs {
		wg.Add(1)
		go func(idx int, r string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-errCtx.Done():
				return
			}
			defer func() { <-sem }()

			opts := cfg.Features[r]
			feature, err := p.downloader.Download(errCtx, r, opts)
			if err != nil {
				errMu.Lock()
				if downloadErr == nil {
					downloadErr = fmt.Errorf("downloading feature %s: %w", r, err)
					errCancel()
				}
				errMu.Unlock()
				return
			}
			resolved[idx] = feature
		}(i, ref)
	}
	wg.Wait()

	if downloadErr != nil {
		return nil, nil, downloadErr
	}

	// A worker waiting for a download slot may exit on parent cancellation
	// without setting downloadErr. Never publish a partial runtime contract.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	resolved, err := p.resolveFeatureDependencies(ctx, resolved, optionsByRef)
	return resolved, optionsByRef, err
}

// installResolvedFeatures runs each feature's install.sh inside containerID in
// dependency order (the container-commit path). beforeInstall fires per feature
// for progress reporting.
func (p *Provisioner) installResolvedFeatures(ctx context.Context, containerID string, sorted []*ResolvedFeature, optionsByRef map[string]map[string]any, beforeInstall func(featureID string), sink ProvisionSink) error {
	if len(sorted) > 0 {
		if err := p.installer.RemoveBrokenAptSources(ctx, containerID); err != nil {
			return err
		}
	}
	for _, feature := range sorted {
		if beforeInstall != nil {
			beforeInstall(feature.Metadata.ID)
		}
		emitProvision(sink, ProvisionEvent{Step: ProvStepFeatureInstall, Feature: feature.Metadata.ID, Status: ProvStatusStarted})
		start := time.Now()
		opts := optionsByRef[feature.Ref]
		if err := p.installFeatureRetryingNetwork(ctx, containerID, feature, opts); err != nil {
			emitProvision(sink, ProvisionEvent{
				Step:       ProvStepFeatureInstall,
				Feature:    feature.Metadata.ID,
				Status:     ProvStatusFailed,
				Error:      err.Error(),
				DurationMs: elapsedMs(start),
			})
			return fmt.Errorf("installing feature %s: %w", feature.Metadata.ID, err)
		}
		emitProvision(sink, ProvisionEvent{
			Step:       ProvStepFeatureInstall,
			Feature:    feature.Metadata.ID,
			Status:     ProvStatusCompleted,
			DurationMs: elapsedMs(start),
		})
	}
	return nil
}

// runFeatureLifecycleCommands executes feature-level postCreateCommand hooks
// in install order. Effects are baked into the cached image. Runs as the
// agent user (1001:1001) to match the final runtime environment.

func (p *Provisioner) runFeatureLifecycleCommands(ctx context.Context, containerID string, features []*ResolvedFeature, exec ExecFunc) error {
	for _, feature := range features {
		if feature == nil || feature.Metadata.PostCreateCommand == nil {
			continue
		}
		cmds := NormalizeCommand(feature.Metadata.PostCreateCommand)
		for _, cmd := range cmds {
			p.logger.Info("running feature postCreateCommand",
				"feature", feature.Metadata.ID, "cmd", cmd)
			// strict mode — fail loud on first error, matches install.sh behavior.
			output, exitCode, err := exec(ctx, containerID,
				[]string{"bash", "-c", "set -e\n" + cmd},
				"1001:1001",
				[]string{"HOME=/home/agent", "USER=agent"},
			)
			if err != nil {
				return fmt.Errorf("feature %s postCreateCommand: %w", feature.Metadata.ID, err)
			}
			if exitCode != 0 {
				return fmt.Errorf("feature %s postCreateCommand exit %d: %s",
					feature.Metadata.ID, exitCode, output)
			}
			if output != "" {
				p.logger.Debug("feature postCreateCommand output",
					"feature", feature.Metadata.ID, "output", output)
			}
		}
	}
	return nil
}

// installMise parses the mise config, installs the mise binary, and installs
// the configured tools inside the container.

func (p *Provisioner) installMise(ctx context.Context, containerID string, miseConfig string, exec ExecFunc) error {
	cfg, err := ParseMiseConfig(miseConfig)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	return p.installMiseConfig(ctx, containerID, cfg, exec)
}

// installMiseConfig installs an already parsed and validated configuration.
func (p *Provisioner) installMiseConfig(ctx context.Context, containerID string, cfg *MiseConfig, exec ExecFunc) error {
	if cfg.IsEmpty() {
		p.logger.Debug("mise config has no tools, skipping")
		return nil
	}

	execFn := exec

	p.logger.Info("installing mise binary", "container", containerID)
	if err := InstallMise(ctx, containerID, execFn); err != nil {
		return err
	}

	p.logger.Info("installing mise tools", "container", containerID, "tools", len(cfg.Tools))
	if err := InstallMiseTools(ctx, containerID, cfg, execFn); err != nil {
		return err
	}

	return nil
}

// runPostCreateCommands executes postCreateCommand entries as the agent user.

// verifyRequiredBinaries runs `command -v` for every required binary as the
// agent user with the PATH the agent will get at runtime (the tool dirs of
// tool_path.go in front of the shell's own). In the commit path this is a real
// exec; in the build path the recorder turns it into a RUN layer, so a build
// whose adapter CLI did not land stops right there. The failure names the
// binary and where it looked — the line an operator needs, and the line the
// chat used to hide behind "No such file or directory".
func (p *Provisioner) verifyRequiredBinaries(ctx context.Context, containerID string, bins []string, runtimeEnv map[string]string, exec ExecFunc) error {
	return verifyBinariesResolveWithEnv(ctx, containerID, bins, runtimeEnv, exec)
}

// VerifyBinariesResolve is verifyRequiredBinaries without the receiver, shared
// with the tests that drive the Dockerfile recorder directly. pathValue is the
// aggregated containerEnv PATH (feature dirs and the agent tool dirs); a
// `${containerEnv:PATH}` reference in it becomes the shell's own $PATH, so the
// search is the runtime's, not the temp container's bare one.
func VerifyBinariesResolve(ctx context.Context, containerID string, bins []string, pathValue string, exec ExecFunc) error {
	return verifyBinariesResolveWithEnv(ctx, containerID, bins, map[string]string{"PATH": pathValue}, exec)
}

// verifyBinariesResolveWithEnv uses the same managed Mise locations as runtime.
// Only tool configuration paths cross this boundary: forwarding the entire
// containerEnv could expose unrelated credentials in recorded build commands.
func verifyBinariesResolveWithEnv(ctx context.Context, containerID string, bins []string, runtimeEnv map[string]string, exec ExecFunc) error {
	if len(bins) == 0 {
		return nil
	}
	quoted := make([]string, 0, len(bins))
	for _, b := range bins {
		quoted = append(quoted, shellQuote(b))
	}
	search := strings.TrimSpace(runtimeEnv["PATH"])
	if search == "" {
		search = NativeToolPath("${containerEnv:PATH}")
	}
	search = strings.ReplaceAll(search, "${containerEnv:PATH}", "$PATH")
	search = strings.ReplaceAll(search, "${PATH}", "$PATH")
	script := `export PATH="` + search + `"; ` +
		`missing=""; for b in ` + strings.Join(quoted, " ") + `; do command -v "$b" >/dev/null 2>&1 || missing="$missing $b"; done; ` +
		`[ -z "$missing" ] || { echo "crewship: adapter CLI not installed in this image:$missing (PATH=$PATH)" >&2; exit 1; }`
	for _, binary := range bins {
		if binary == "opencode" {
			script += `; opencode_version=$(opencode --version 2>/dev/null) && opencode_version=${opencode_version#opencode } && [ "$opencode_version" = "$(printf '%s' "$opencode_version" | tr -d '\r\n')" ] && printf '%s\n' "$opencode_version" | grep -Eq '^v?2\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.-]+)?$' || { echo 'crewship: OpenCode 2 is required; update the toolchain and reprovision' >&2; exit 1; }`
			break
		}
	}
	probeEnv := []string{"HOME=/home/agent", "USER=agent"}
	for _, kv := range MiseRuntimeEnv {
		value := kv[1]
		if override, ok := runtimeEnv[kv[0]]; ok {
			value = override
		}
		probeEnv = append(probeEnv, kv[0]+"="+value)
	}
	output, exitCode, err := exec(ctx, containerID,
		[]string{"sh", "-c", script},
		"1001:1001",
		probeEnv,
	)
	if err != nil {
		return fmt.Errorf("verify adapter binaries %v: %w", bins, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("adapter CLI image verification failed (%v): %s", bins, strings.TrimSpace(output))
	}
	return nil
}

// containerEnvSnapshot reads the temp container's environment as root — the
// base image's ENV, which is what a `${containerEnv:X}` reference means.
// Best-effort: on failure the map is nil and unresolvable references are
// dropped from the committed ENV lines (the runtime still expands them
// against the image when it creates the crew container).
func (p *Provisioner) containerEnvSnapshot(ctx context.Context, containerID string) map[string]string {
	if p.installer == nil {
		return nil
	}
	out, exitCode, err := p.installer.execCaptureInContainerAsUser(ctx, containerID, []string{"sh", "-c", "env"}, "0:0", nil)
	if err != nil || exitCode != 0 {
		return nil
	}
	env := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && k != "" {
			env[k] = v
		}
	}
	return env
}

func (p *Provisioner) runPostCreateCommands(ctx context.Context, containerID string, cfg *Config, exec ExecFunc) error {
	cmds := cfg.NormalizedPostCreateCommands()
	if len(cmds) == 0 {
		return nil
	}

	for _, cmd := range cmds {
		// strict mode — fail loud on first error, matches install.sh behavior.
		output, exitCode, err := exec(ctx, containerID,
			[]string{"bash", "-c", "set -e\n" + cmd},
			"1001:1001",
			[]string{"USER=agent", "HOME=/home/agent"},
		)
		if err != nil {
			return fmt.Errorf("postCreateCommand %q: %w", cmd, err)
		}
		if output != "" {
			p.logger.Debug("postCreateCommand output", "cmd", cmd, "output", output)
		}
		if exitCode != 0 {
			return fmt.Errorf("postCreateCommand %q exited with code %d: %s", cmd, exitCode, output)
		}
	}

	return nil
}

// captureLoginPath returns the agent user's LOGIN-shell PATH inside the
// provisioned container, or "" on any failure. It runs `bash -lc` as the agent
// user (UID 1001, HOME=/home/agent) so the value reflects /etc/profile,
// /etc/profile.d/* (where features such as pipx add /usr/local/py-utils/bin),
// /etc/environment, and the agent's own dotfiles — exactly the PATH a login
// shell would compute, and a superset of the bare image ENV PATH a non-login
// `docker exec` inherits.
//
// Best-effort by contract: every failure path returns "" (never an error) so a
// capture problem degrades to the runtime's well-known-dirs fallback rather
// than breaking the provisioning run.
func (p *Provisioner) captureLoginPath(ctx context.Context, containerID string) string {
	if p.installer == nil {
		return ""
	}
	// printf (no trailing newline) keeps the value clean; bash -lc forces a
	// login shell so profile.d contributions are applied.
	out, exitCode, err := p.installer.execCaptureInContainerAsUser(ctx, containerID,
		[]string{"bash", "-lc", `printf %s "$PATH"`},
		"1001:1001",
		[]string{"HOME=/home/agent", "USER=agent"},
	)
	if err != nil || exitCode != 0 {
		p.logger.Debug("login PATH capture failed; runtime will fall back to well-known dirs",
			"exit_code", exitCode, "error", err)
		return ""
	}
	// Defense in depth alongside the stdcopy demux at the exec reader: strip any
	// control/NUL bytes so a stray one can NEVER reach the container PATH (runc
	// rejects the whole container if PATH contains a NUL byte).
	path := sanitizeCapturedPath(out)
	// Sanity guard: a valid PATH always contains at least one absolute dir. A
	// blank or junk value (e.g. a shell that printed a warning) must not
	// override the image PATH, so treat it as a capture miss.
	if !strings.Contains(path, "/") {
		return ""
	}
	return path
}

// sanitizeCapturedPath removes bytes that must never appear in a container PATH.
// The capture reads a container exec stream; a demux miss or a shell that
// emitted control characters can leave NUL/control bytes in the value, and runc
// rejects the container outright if PATH contains a NUL. We drop control bytes
// (< 0x20, plus DEL) and the U+FFFD replacement rune (what an undecodable
// stream-frame size byte becomes), keeping only printable path text.
func sanitizeCapturedPath(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '�' || r == 0x7f || r < 0x20 {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// writeAggregatedContainerEnv writes the merged (feature + root-level)
// containerEnv map to /etc/environment. Iteration order is deterministic.

func (p *Provisioner) writeAggregatedContainerEnv(ctx context.Context, containerID string, env map[string]string, exec ExecFunc) error {
	if len(env) == 0 {
		return nil
	}

	// Deterministic order so the committed image is reproducible.
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var lines []string
	for _, key := range keys {
		lines = append(lines, key+"="+env[key])
	}
	content := strings.Join(lines, "\n") + "\n"

	// Append to /etc/environment (preserves existing content).
	cmd := []string{"bash", "-c", fmt.Sprintf("printf '%%s' %q >> /etc/environment", content) +
		" && mkdir -p /etc/profile.d && printf '%s' " + shellQuote(AgentToolProfile()) +
		" > /etc/profile.d/zz-crewship-tools.sh && chmod 0644 /etc/profile.d/zz-crewship-tools.sh && {\n" +
		HomeProfileGuardScript(HomeProfileSeeds...) + "}"}
	_, exitCode, err := exec(ctx, containerID, cmd, "0:0", nil)
	if err != nil {
		return fmt.Errorf("writing containerEnv: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("writing containerEnv: exit code %d", exitCode)
	}

	return nil
}

// cleanupCaches removes package manager caches and temp files to reduce the
// committed image size. Entries intentionally cover the paths commonly touched
// by community feature install.sh scripts: apt, npm, pip, and the two tmp
// directories which many scripts use as scratch space.
//
// mise's build-time cache goes too. The build pins MISE_CACHE_DIR under
// /opt/mise (miseBuildEnv); the running container reads its cache from the
// agent's home on a read-only root (MiseRuntimeEnv), so what mise and npm
// cached there during `mise install` is never read again. It was 766 MB of a
// 982 MB commit layer on the one crew image measured (#5384). Only the cache
// is emptied; mise's data, config and shims are what the runtime uses.
//
// The one case where the runtime does read it: an operator whose containerEnv
// points MISE_CACHE_DIR at the build location (ensureAgentToolPath keeps an
// operator-set value). runtimeEnv is the aggregated containerEnv, and that
// directory is then left alone.
//
// The build-only path also empties mise’s cache in the installation RUN,
// before switching users, so those bytes never enter the installation layer.
//
// Uses `2>/dev/null || true` so missing directories on exotic base images do
// not fail the cleanup step.

func (p *Provisioner) cleanupCaches(ctx context.Context, containerID string, exec ExecFunc, runtimeEnv map[string]string) error {
	script := cleanupScript(runtimeReadsMiseBuildCache(runtimeEnv))
	cmd := []string{"bash", "-c", script}
	_, exitCode, err := exec(ctx, containerID, cmd, "0:0", nil)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("cache cleanup exited with code %d", exitCode)
	}
	return nil
}

// miseBuildCacheDir is where `mise install` caches at build time.
const miseBuildCacheDir = miseRoot + "/cache"

// runtimeReadsMiseBuildCache reports whether the running container was told
// to use the build-time cache directory as its mise cache.
func runtimeReadsMiseBuildCache(runtimeEnv map[string]string) bool {
	dir := strings.TrimSpace(runtimeEnv["MISE_CACHE_DIR"])
	dir = path.Clean(dir)
	return dir == miseBuildCacheDir || strings.HasPrefix(dir, miseBuildCacheDir+"/")
}

// cleanupScript renders the cache cleanup. Every listed directory is emptied
// and kept; keepMiseBuildCache leaves mise's build-time cache in place. The
// directories are container-side paths inside one script text, the form this
// step has always had.
func cleanupScript(keepMiseBuildCache bool) string {
	miseLine := "  " + miseBuildCacheDir + " \\\n"
	if keepMiseBuildCache {
		miseLine = ""
	}
	return "set -u\nfor path in \\\n" + miseLine + cleanupScriptTail
}

const cleanupScriptTail = `  /var/cache/apt \
  /var/lib/apt/lists \
  /var/tmp \
  /tmp \
  /root/.cache \
  /root/.npm \
  /root/.cargo/registry/cache \
  /root/.cargo/registry/src \
  /root/.yarn/cache \
  /home/agent/.cache/pip \
  /home/agent/.npm; do
` + emptyCacheDirectoryScript + `
done
# Keep mountpoints /tmp and /var/tmp themselves; recreate if the rm wiped them.
mkdir -p /tmp /var/tmp
chmod 1777 /tmp /var/tmp`

// Skip symlink cleanup roots: globbing their children would delete the target's
// contents, which a custom base may use for installed tools or runtime state.
const emptyCacheDirectoryScript = `  [ ! -L "$path" ] || continue
  rm -rf "$path"/* "$path"/.[!.]* "$path"/..?* 2>/dev/null || true`

// cleanupMiseBuildCache records cleanup in the same agent RUN as mise install.
// A later root RUN would only hide the downloaded bytes in a lower image layer.
func (p *Provisioner) cleanupMiseBuildCache(ctx context.Context, containerID string, exec ExecFunc, runtimeEnv map[string]string) error {
	if runtimeReadsMiseBuildCache(runtimeEnv) {
		return nil
	}
	script := "set -u\nfor path in " + shellQuote(miseBuildCacheDir) + "; do\n" + emptyCacheDirectoryScript + "\ndone"
	_, code, err := exec(ctx, containerID, []string{"bash", "-c", script}, "1001:1001", nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("mise cache cleanup exited with code %d", code)
	}
	return nil
}

// installFeatureRetryingNetwork reruns a feature whose install broke off on a
// download (transientBuildFailure), as the image build does. Feature
// installers are written to be rerun: they check what is already in place.
func (p *Provisioner) installFeatureRetryingNetwork(ctx context.Context, containerID string, feature *ResolvedFeature, opts map[string]any) error {
	var err error
	for attempt := 1; attempt <= buildNetworkAttempts; attempt++ {
		err = p.installer.InstallFeature(ctx, containerID, feature, opts)
		if err == nil || ctx.Err() != nil || !transientBuildFailure.MatchString(err.Error()) || attempt == buildNetworkAttempts {
			return err
		}
		p.logger.Warn("feature install hit a network failure; retrying", "feature", feature.Metadata.ID, "attempt", attempt)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * buildRetryBackoff):
		}
		if cleanErr := p.installer.removeStagedFeature(ctx, containerID, feature.Metadata.ID); cleanErr != nil {
			return fmt.Errorf("%w (retry: %w)", err, cleanErr)
		}
	}
	return err
}
