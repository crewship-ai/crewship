package devcontainer

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// buildLogScrubber redacts secret-shaped tokens (KEY=secret, bearer tokens,
// API keys, etc.) from BuildKit log tails before they are emitted as provision
// events. The tail is arbitrary build output that can echo credentials baked
// into a feature/Dockerfile; without this, those secrets would land in live WS
// payloads and journal rows. Created once (pattern compilation is not free).
var buildLogScrubber = scrubber.New()

// FeatureImageTagPrefix is the Docker repository for intermediate BuildKit
// feature images (crewship-feat:{hash}). These are regenerable and never
// referenced by a crew row, so the orphan GC may prune them freely (subject to
// its age floor) — distinct from the final crewship-cache:* images.
const FeatureImageTagPrefix = "crewship-feat:"

// ImageBuilder builds a container image from a generated Dockerfile plus a
// staged build context. It abstracts the build engine so the Docker (BuildKit)
// implementation here can be joined later by a Kubernetes one (kaniko /
// buildkitd) without touching the provisioner — mirroring the ContainerProvider
// (Docker | K8s) pattern.
type ImageBuilder interface {
	// Available reports whether this builder can run in the current
	// environment. When false the provisioner falls back to the
	// container-commit path so provisioning never hard-fails on the build
	// engine being absent.
	Available() bool
	// Build builds contextDir/Dockerfile and tags the result `tag`. Build log
	// lines are delivered to onLog (may be nil). The build uses BuildKit so the
	// generated Dockerfile's `# syntax` directive and `RUN --mount=type=cache`
	// take effect.
	Build(ctx context.Context, contextDir, tag string, onLog func(string)) error
}

// UncachedImageBuilder is required for explicit rebuilds. A provider without
// this capability must fail rather than silently return stale tool versions.
type UncachedImageBuilder interface {
	BuildWithoutCache(ctx context.Context, contextDir, tag string, onLog func(string)) error
}

func buildProvisionImage(ctx context.Context, builder ImageBuilder, dir, tag string, onLog func(string), force bool) error {
	if !force {
		return builder.Build(ctx, dir, tag, onLog)
	}
	uncached, ok := builder.(UncachedImageBuilder)
	if !ok {
		return fmt.Errorf("devcontainer: image builder does not support explicit rebuilds")
	}
	return uncached.BuildWithoutCache(ctx, dir, tag, onLog)
}

// DockerBuildKitBuilder shells out to the Docker CLI with BuildKit enabled.
// Shelling to `docker build` (not the Docker SDK ImageBuild) is the most
// portable way to get full BuildKit behavior — cache mounts and the dockerfile
// frontend — identically on macOS, Linux and Windows wherever Docker Desktop /
// Engine is installed. Registry cache export (buildx `--cache-to`) is a Phase 2
// concern; local layer cache works with plain `docker build`.
type DockerBuildKitBuilder struct {
	bin    string // resolved docker-compatible CLI on PATH ("" = unavailable)
	logger *slog.Logger
	// host pins the build to one daemon: the endpoint the container provider
	// resolved, rather than whatever `docker context` happens to point at
	// (#1705). Empty = unpinned, the pre-#1705 behaviour, kept only for the
	// hand-built case where no provider client is available.
	host string

	// storeOnce guards zstdExport, probed once per builder from the daemon's
	// image store (see exportsWithZstd).
	storeOnce  sync.Once
	zstdExport bool
}

// daemonHoster is the one thing this builder needs from the provider's Docker
// SDK client: the endpoint it dialled. *client.Client satisfies it.
//
// Type-asserted rather than added to CommitClient because CommitClient is the
// *image* API surface and several tests implement it with fakes that have no
// daemon at all; a builder that cannot learn the endpoint simply stays
// unpinned instead of forcing every fake to grow a method.
type daemonHoster interface{ DaemonHost() string }

// NewDockerBuildKitBuilder probes for a BuildKit-capable CLI on PATH. Phase 1
// restricts itself to the `docker` CLI (Docker Desktop, Colima, OrbStack and
// Rancher all expose it) because BuildKit cache mounts behave consistently
// there; podman/buildah are intentionally not used here and route through the
// container-commit fallback instead.
func NewDockerBuildKitBuilder(logger *slog.Logger) *DockerBuildKitBuilder {
	if logger == nil {
		logger = slog.Default()
	}
	bin := ""
	if p, err := exec.LookPath("docker"); err == nil {
		bin = p
	}
	return &DockerBuildKitBuilder{bin: bin, logger: logger}
}

// NewDockerBuildKitBuilderFor is NewDockerBuildKitBuilder pinned to the daemon
// that `docker` (the SDK client the provisioner runs and cache-checks against)
// is connected to.
//
// It exists because the two halves of provisioning select their daemon by
// different mechanisms and could disagree in silence (#1705). The build shells
// out to the CLI, which resolves its endpoint from `docker context`; the "is it
// already built?" check and the container create go through the provider's own
// probed socket. `colima start` and a Rancher Desktop launch both make
// themselves the current context without touching /var/run/docker.sock, so on a
// machine with more than one runtime the default state is *split*: the image
// builds into daemon A and the create looks for the local-only tag on daemon B,
// fails to find it, tries to pull it from a registry, and reports
// `pull access denied ... may require 'docker login'` — an authentication error
// for a problem that has nothing to do with authentication.
//
// Pinning rather than detecting-and-refusing: a divergence that cannot happen
// needs no error message, and the operator's `docker context` is their own
// business — Crewship has no business failing because of where the human's
// shell points, only because of where its own daemon is.
//
// docker is the provisioner's SDK client (a CommitClient); anything that can
// report its endpoint pins the build, anything else leaves it unpinned.
func NewDockerBuildKitBuilderFor(logger *slog.Logger, docker any) *DockerBuildKitBuilder {
	b := NewDockerBuildKitBuilder(logger)
	if h, ok := docker.(daemonHoster); ok {
		b.host = strings.TrimSpace(h.DaemonHost())
	}
	return b
}

// Available reports whether a usable docker CLI was found.
func (b *DockerBuildKitBuilder) Available() bool {
	return b != nil && b.bin != ""
}

// featureBuilderEnv lets an operator keep feature installs in the temporary
// container even on a local socket, for example when that socket is itself a
// filtering proxy that denies POST /grpc. The only recognised value is
// "container"; anything else leaves the automatic choice in place.
const featureBuilderEnv = "CREWSHIP_DEVCONTAINER_FEATURE_BUILDER"

// endpoint is the daemon address the CLI will talk to: the pinned provider
// endpoint, else the inherited DOCKER_HOST. Empty means the CLI default, which
// only hand-built (unpinned) callers reach.
func (b *DockerBuildKitBuilder) endpoint() string {
	if b.host != "" {
		return b.host
	}
	return strings.TrimSpace(os.Getenv("DOCKER_HOST"))
}

// localDaemonEndpoint reports whether host names a local socket (unix:// or
// npipe://) or the CLI default.
//
// The Docker CLI builder only runs on a local socket. Through anything else —
// the production Compose socket proxy on tcp://, an alias for it, another
// filtering proxy, a remote daemon over tcp:// or ssh:// — Crewship cannot
// know whether POST /grpc is allowed, and when it is denied Buildx 0.30.1
// falls back to the docker-container driver and bootstraps a privileged
// builder through POST /containers/create, which such proxies do allow. A
// probe cannot pin Buildx's later driver choice, so the decision is made from
// the address before the CLI runs. A remote daemon loses BuildKit layer
// caching (slower installs), not functionality: features then install in the
// temporary container, the same path Podman uses. A filtering proxy exposed
// as a local unix socket is not detectable here; featureBuilderEnv covers it.
func localDaemonEndpoint(host string) bool {
	if host == "" {
		return true
	}
	scheme, _, ok := strings.Cut(host, "://")
	if !ok {
		return false
	}
	switch strings.ToLower(scheme) {
	case "unix", "npipe":
		return true
	}
	return false
}

// endpointScheme names an endpoint by its scheme only, for errors and logs:
// an ssh:// or tcp:// address can carry a user or an internal host name.
func endpointScheme(host string) string {
	if scheme, _, ok := strings.Cut(host, "://"); ok {
		return scheme + "://"
	}
	return "an unrecognised address"
}

// buildxProbeCache remembers per CLI binary and endpoint whether
// `docker buildx version` succeeded. Process-wide so every builder pinned to
// the same pair shares one probe; keyed by both so a different binary or
// daemon is probed again.
var buildxProbeCache = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

// hasBuildx reports whether the CLI has the Buildx plugin. Without it
// `DOCKER_BUILDKIT=1 docker build` fails before building (the stock Docker CLI
// in the server image ships without Buildx). A probe cut off by the context is
// not cached.
func (b *DockerBuildKitBuilder) hasBuildx(ctx context.Context) bool {
	key := b.bin + "\x00" + b.endpoint()
	buildxProbeCache.Lock()
	defer buildxProbeCache.Unlock()
	if ok, cached := buildxProbeCache.m[key]; cached {
		return ok
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// #nosec G204 — PATH-resolved binary and fixed arguments.
	cmd := exec.CommandContext(probeCtx, b.bin, "buildx", "version")
	cmd.Env = buildEnv(os.Environ(), b.host)
	err := cmd.Run()
	if err != nil && probeCtx.Err() != nil {
		return false
	}
	buildxProbeCache.m[key] = err == nil
	return err == nil
}

// featureBuildRoute decides, before any build command runs, whether features
// are baked with the Docker CLI builder. false sends them to the temporary
// container installer; reason says why. It never fails a provision: a builder
// that is not safely usable is simply not chosen, and a real build failure on
// a usable builder is still returned by the build itself.
func (b *DockerBuildKitBuilder) featureBuildRoute(ctx context.Context, daemon CommitClient) (bool, string) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(featureBuilderEnv)), "container") {
		return false, featureBuilderEnv + "=container"
	}
	if host := b.endpoint(); !localDaemonEndpoint(host) {
		return false, "daemon endpoint " + endpointScheme(host) + " is not a local socket"
	}
	if !b.supportsCommitDaemon(ctx, daemon) {
		return false, "daemon is not Docker"
	}
	if !b.hasBuildx(ctx) {
		return false, "docker CLI has no Buildx"
	}
	return true, ""
}

// supportsCommitDaemon checks the same API client that will consume the
// feature image. A pathname named docker may be a Podman shim which ignores
// DOCKER_HOST and writes to a different store.
func (b *DockerBuildKitBuilder) supportsCommitDaemon(ctx context.Context, daemon CommitClient) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	podman, err := dockerutil.DetectPodman(probeCtx, daemon)
	if err != nil {
		b.logger.Debug("using container feature installer because engine detection failed", "error", err)
		return false
	}
	return !podman
}

// buildEnv is the environment handed to `docker build`: the parent's, with
// BuildKit on and — when host is set — the daemon pinned.
//
// Both DOCKER_HOST and DOCKER_CONTEXT are stripped from the inherited
// environment first, and the order matters. Measured against Docker CLI 29.x on
// macOS: DOCKER_CONTEXT alone selects that context's endpoint; DOCKER_HOST
// alone overrides the *stored current context*; and with both set DOCKER_HOST
// wins. Stripping DOCKER_CONTEXT rather than relying on that precedence keeps
// the guarantee from depending on a CLI behaviour that has no compatibility
// promise — the child sees exactly one endpoint selector, the one we set.
//
// Unpinned (host == "") the inherited values are left in place: that is the
// pre-#1705 behaviour, and the only callers who get it are ones with no
// provider client to pin to.
func buildEnv(parent []string, host string) []string {
	env := make([]string, 0, len(parent)+2)
	for _, kv := range parent {
		if host != "" && (strings.HasPrefix(kv, "DOCKER_HOST=") || strings.HasPrefix(kv, "DOCKER_CONTEXT=")) {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "DOCKER_BUILDKIT=1")
	if host != "" {
		env = append(env, "DOCKER_HOST="+host)
	}
	return env
}

// Build runs `docker build` with DOCKER_BUILDKIT=1 against contextDir.
func (b *DockerBuildKitBuilder) Build(ctx context.Context, contextDir, tag string, onLog func(string)) error {
	return b.buildRetryingNetwork(ctx, contextDir, tag, onLog, false)
}

// BuildWithoutCache re-runs installation layers for an explicit rebuild.
func (b *DockerBuildKitBuilder) BuildWithoutCache(ctx context.Context, contextDir, tag string, onLog func(string)) error {
	return b.buildRetryingNetwork(ctx, contextDir, tag, onLog, true)
}

// buildNetworkAttempts bounds the builds of one image when a feature's
// download breaks off. A retry reuses the layers that finished (also after a
// no-cache build, whose finished layers are now cached), so it repeats only
// the step that failed.
const buildNetworkAttempts = 3

// buildRetryBackoff is the pause before the first retry, doubled after.
var buildRetryBackoff = 5 * time.Second

// transientBuildFailure matches download failures a retry can fix: a
// connection reset, a broken HTTP/2 stream, a DNS or TLS hiccup, a timeout.
// It never matches a failure the build itself caused.
var transientBuildFailure = regexp.MustCompile(`curl: \((6|7|18|28|35|52|56|92)\)|Temporary failure resolving|Could not resolve host|Connection reset by peer|TLS handshake timeout|i/o timeout|unexpected EOF|Hash Sum mismatch`)

func (b *DockerBuildKitBuilder) buildRetryingNetwork(ctx context.Context, contextDir, tag string, onLog func(string), noCache bool) error {
	var err error
	for attempt := 1; attempt <= buildNetworkAttempts; attempt++ {
		err = b.build(ctx, contextDir, tag, onLog, noCache && attempt == 1)
		if err == nil || ctx.Err() != nil || !transientBuildFailure.MatchString(err.Error()) || attempt == buildNetworkAttempts {
			return err
		}
		b.logger.Warn("image build hit a network failure; retrying", "tag", tag, "attempt", attempt, "error_tail", lastLine(err.Error()))
		if onLog != nil {
			onLog(fmt.Sprintf("[crewship: a download broke off; retrying the build (attempt %d of %d)]", attempt+1, buildNetworkAttempts))
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * buildRetryBackoff):
		}
	}
	return err
}

func lastLine(s string) string {
	s = strings.TrimRight(s, "\n")
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func (b *DockerBuildKitBuilder) build(ctx context.Context, contextDir, tag string, onLog func(string), noCache bool) error {
	if !b.Available() {
		return fmt.Errorf("devcontainer: no BuildKit-capable docker CLI available")
	}
	// Second line of defence behind featureBuildRoute, for callers that cannot
	// fall back (a devcontainer build.dockerfile): never hand Buildx an
	// endpoint where it could bootstrap a privileged builder.
	if host := b.endpoint(); !localDaemonEndpoint(host) {
		return fmt.Errorf("devcontainer: refusing a Docker CLI image build through %s: only a local Docker socket is used for builds, because behind a proxy that denies /grpc Buildx can create a privileged builder; devcontainer features install without a build, a custom Dockerfile needs a local Docker socket", endpointScheme(host))
	}
	args := dockerBuildArgs(contextDir, tag, noCache, b.exportsWithZstd(ctx))
	// #nosec G204 — PATH-resolved binary and discrete build arguments.
	cmd := exec.CommandContext(ctx, b.bin, args...)
	cmd.Env = buildEnv(os.Environ(), b.host)
	if b.host != "" {
		b.logger.Debug("docker build pinned to the provider's daemon", "docker_host", b.host, "tag", tag)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("build stdout pipe: %w", err)
	}
	cmd.Stderr = cmd.Stdout // BuildKit writes progress to stderr; merge streams

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting docker build: %w", err)
	}

	// Stream log lines so the UI can show live per-layer progress, and keep a
	// bounded tail of the same stream so a failure can say WHY (#1730). The two
	// existing sinks are both usually absent at the moment of failure — onLog is
	// nil for any caller that did not pass WithProgress, and Debug is below the
	// default level — while the returned error is the only thing that reaches
	// the operator, CI and a test log.
	tail := newBoundedLog(buildErrTailLineCap, buildErrTailByteCap)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		tail.add(line)
		if onLog != nil {
			onLog(line)
		}
		b.logger.Debug("docker build", "line", line)
	}
	// A token-too-long stream stops the loop early and would otherwise leave
	// the tail silently short — the same class of bug as the one above.
	if scanErr := scanner.Err(); scanErr != nil {
		tail.add(fmt.Sprintf("[crewship: build output truncated: %v]", scanErr))
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("docker build failed for %s: %w%s", tag, err, buildOutputSuffix(tail))
	}
	return nil
}

// dockerBuildArgs is the `docker build` argument list. zstd selects an image
// export with zstd-compressed new layers instead of the default gzip.
func dockerBuildArgs(contextDir, tag string, noCache, zstd bool) []string {
	args := []string{"build"}
	if zstd {
		args = append(args, "--output", "type=image,name="+tag+",compression=zstd")
	} else {
		args = append(args, "--tag", tag)
	}
	args = append(args, "--file", filepath.Join(contextDir, "Dockerfile"))
	if noCache {
		args = append(args, "--no-cache")
	}
	return append(args, contextDir)
}

// exportsWithZstd reports whether builds should export with zstd. Only a
// daemon on the containerd image store compresses at export: on dev1 the
// default gzip took 20 s and the unpack 4 s for one new 1 GB agent CLI layer,
// against 4 s and 1 s with zstd. The classic overlay2 store keeps layers
// uncompressed, so its builds stay unchanged, and anything that does not
// answer like Docker (a podman-docker shim, an old CLI) keeps the plain
// `--tag` form it already accepts. Probed once; a failed probe means no.
func (b *DockerBuildKitBuilder) exportsWithZstd(ctx context.Context) bool {
	b.storeOnce.Do(func() {
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// #nosec G204 — PATH-resolved binary and fixed arguments.
		cmd := exec.CommandContext(probeCtx, b.bin, "info", "--format", "{{json .DriverStatus}}")
		cmd.Env = buildEnv(os.Environ(), b.host)
		out, err := cmd.Output()
		b.zstdExport = err == nil && containerdImageStore(string(out))
		b.logger.Debug("docker image store probed", "zstd_export", b.zstdExport, "error", err)
	})
	return b.zstdExport
}

// containerdImageStore reads `docker info --format '{{json .DriverStatus}}'`.
// Docker on the containerd image store reports
// [["driver-type","io.containerd.snapshotter.v1"]].
func containerdImageStore(driverStatus string) bool {
	var pairs [][]string
	if json.Unmarshal([]byte(strings.TrimSpace(driverStatus)), &pairs) != nil {
		return false
	}
	for _, kv := range pairs {
		if len(kv) == 2 && kv[0] == "driver-type" && kv[1] == "io.containerd.snapshotter.v1" {
			return true
		}
	}
	return false
}

// buildOutputSuffix renders the retained build-output window for attachment to
// a build error.
//
// Scrubbed on the way out: the window is arbitrary build output, and a
// feature's `RUN` can echo a build-arg, an env var or a `curl -H` header. This
// error travels to terminals, CI logs, journal rows and WS payloads, so it goes
// through the same scrubber the durable build_failed event already uses rather
// than becoming a second, unfiltered path for the same secrets.
//
// Empty output gets a sentence instead of an empty block: a `docker` that died
// without printing anything is itself the finding (the CLI never reached a
// daemon), and an empty block reads like the output was cut.
func buildOutputSuffix(tail *boundedLog) string {
	scrubbed := buildLogScrubber.Scrub(tail.tail())
	if strings.TrimSpace(scrubbed) == "" {
		return " — the build produced no output, which usually means the docker CLI never reached a daemon"
	}
	return "\ndocker build output (tail):\n" + scrubbed
}

// buildFeatureImage stages a build context for the resolved features and builds
// an intermediate image (tagged crewship-feat:{hash}) on top of baseImage using
// BuildKit. The returned tag is used as the base for the temp container that
// then runs mise/postCreate/env. emit reports plan progress (pull + per-feature)
// so the UI checklist advances identically to the container-commit path.
func (p *Provisioner) buildFeatureImage(ctx context.Context, podman *podmanFeatureBuilder, baseImage string, features []*ResolvedFeature, optionsByRef map[string]map[string]any, rootEnv map[string]string, emit func(string), sink ProvisionSink, force bool, acquire ...func(context.Context, ...string) error) (string, error) {
	emit(pullStepLabel(baseImage))
	usePodman := podman != nil
	acquireImage := func(id string) error {
		if len(acquire) > 0 && acquire[0] != nil {
			return acquire[0](ctx, id)
		}
		return nil
	}
	if usePodman {
		// The exec installer refreshes the selected base before it creates
		// its scratch container. Use the same rule and put the resolved
		// immutable parent in the renderer and feature key.
		id, err := p.podmanFeatureBase(ctx, baseImage)
		if err != nil {
			emitProvision(sink, ProvisionEvent{Step: ProvStepFailed, Status: ProvStatusFailed, Detail: ProvStepImageBuildStart, Error: err.Error()})
			return "", err
		}
		if !podman.supportsBase(id) {
			p.logger.Debug("using container installer for a Podman base without compatible config proof", "base", id)
			return "", nil
		}
		if err := acquireImage(id); err != nil {
			return "", err
		}
		baseImage = id
	}

	// An explicit rebuild exists to pick up the current agent CLI. Only the
	// layer that installs it (and those after it) is rebuilt; the base image
	// and features such as common-utils stay cached. Reinstalling all of them
	// with --no-cache cost about 40 s on Docker for the same result.
	targetedRebuild := force && !usePodman && hasAgentCLIFeature(features)
	rebuildToken := ""
	if targetedRebuild {
		rebuildToken = newAgentCLIRebuildToken()
	}
	contextDir, _, featTag, contextKey, err := stageFeatureBuildContext(p.instanceID, baseImage, features, optionsByRef, rootEnv, rebuildToken, usePodman)
	if err != nil {
		emitProvision(sink, ProvisionEvent{Step: ProvStepFailed, Status: ProvStatusFailed, Detail: ProvStepImageBuildStart, Error: err.Error()})
		return "", err
	}
	defer func() { _ = os.RemoveAll(contextDir) }()
	if len(acquire) > 0 && acquire[0] != nil {
		if err := acquire[0](ctx, featTag); err != nil {
			return "", err
		}
	}
	if usePodman {
		// Different final images can share the same feature image. Hold its
		// alias stable until the exact image ID is pinned to this build lease.
		unlock, err := p.lockCacheTag(ctx, featTag)
		if err != nil {
			return "", err
		}
		defer unlock()
	}
	imageRef := featTag

	buildStart := time.Now()
	emitProvision(sink, ProvisionEvent{
		Step:   ProvStepImageBuildStart,
		Status: ProvStatusStarted,
		Tag:    featTag,
		Detail: featureRefsSummary(features),
	})

	// Exact-tag hit: skip invoking the builder entirely. BuildKit also caches
	// layers, but this avoids the process spawn when nothing changed.
	exists := false
	if !force {
		if usePodman {
			pinned, pinErr := podman.pinFeatureTag(ctx, featTag, contextKey)
			if pinErr != nil && !isImageNotFound(pinErr) {
				return "", pinErr
			}
			if pinErr == nil {
				imageRef = pinned
				if err := acquireImage(imageRef); err != nil {
					return "", err
				}
				exists = true
			}
		} else {
			exists, _ = p.imageExists(ctx, featTag)
		}
	}
	if exists && !force {
		for _, f := range features {
			emit(featureStepLabel(f.Metadata.ID))
			emitProvision(sink, ProvisionEvent{Step: ProvStepFeatureInstall, Feature: f.Metadata.ID, Status: ProvStatusCompleted, Detail: "cached"})
		}
		p.logger.Info("reusing cached feature image", "tag", featTag)
		emitProvision(sink, ProvisionEvent{Step: ProvStepImageBuildDone, Status: ProvStatusCompleted, Tag: featTag, Detail: "cache_hit", DurationMs: elapsedMs(buildStart)})
		return imageRef, nil
	}

	// BuildKit bakes every feature in one invocation, so we can't observe a
	// per-feature completion mid-build. Emit `started` for each up front (so the
	// audit shows exactly which features the build covers), then `completed`
	// once the whole build lands.
	for _, f := range features {
		emit(featureStepLabel(f.Metadata.ID))
		emitProvision(sink, ProvisionEvent{Step: ProvStepFeatureInstall, Feature: f.Metadata.ID, Status: ProvStatusStarted})
	}
	if usePodman {
		p.logger.Info("building feature image via Podman", "tag", featTag, "features", featureRefsSummary(features),
			"rebuild", force, "resource_policy", "daemon_worker")
	} else {
		p.logger.Info("building feature image via BuildKit", "tag", featTag, "features", featureRefsSummary(features),
			"rebuild", force, "agent_cli_layer_rebuilt", targetedRebuild)
	}

	// Capture a bounded tail of the BuildKit log so a build failure carries the
	// output of the failing step without flooding the journal/WS on success.
	logTail := newBoundedLog(buildLogTailLineCap, buildLogTailByteCap)
	onLog := func(line string) {
		logTail.add(line)
		p.logger.Debug("feature image build", "line", line)
	}
	if usePodman {
		imageRef, err = podman.build(ctx, contextDir, featTag, contextKey, onLog, force)
		if err == nil {
			err = acquireImage(imageRef)
		}
	} else {
		err = buildProvisionImage(ctx, p.builder, contextDir, featTag, onLog, force && !targetedRebuild)
	}
	if err != nil {
		emitProvision(sink, ProvisionEvent{
			Step:       ProvStepFailed,
			Status:     ProvStatusFailed,
			Detail:     ProvStepImageBuildStart,
			Tag:        featTag,
			Error:      err.Error(),
			DurationMs: elapsedMs(buildStart),
		})
		// Persist the failing-step output as a dedicated build-failed event
		// carrying BOTH the error and the scrubbed tail. The sink routes it to
		// a durable provisioning.build_failed journal row so `crew provision
		// status` can show WHY the build failed after the live stream is gone
		// (#829) — not just the (potentially truncated) top-level Error.
		if tail := buildLogScrubber.Scrub(logTail.tail()); tail != "" {
			emitProvision(sink, ProvisionEvent{
				Step:   ProvStepBuildFailed,
				Status: ProvStatusFailed,
				Tag:    featTag,
				Error:  err.Error(),
				Detail: tail,
			})
		}
		return "", fmt.Errorf("building feature image: %w", err)
	}
	p.invalidateImageListCache()
	for _, f := range features {
		emitProvision(sink, ProvisionEvent{Step: ProvStepFeatureInstall, Feature: f.Metadata.ID, Status: ProvStatusCompleted})
	}
	emitProvision(sink, ProvisionEvent{Step: ProvStepImageBuildDone, Status: ProvStatusCompleted, Tag: featTag, DurationMs: elapsedMs(buildStart)})
	return imageRef, nil
}

func (p *Provisioner) podmanFeatureBase(ctx context.Context, baseImage string) (string, error) {
	if err := p.ensureImage(ctx, baseImage); err != nil {
		return "", fmt.Errorf("resolve Podman feature base %s: %w", baseImage, err)
	}
	inspected, err := p.docker.ImageInspect(ctx, baseImage)
	if err != nil {
		return "", fmt.Errorf("inspect Podman feature base %s: %w", baseImage, err)
	}
	id := dockerutil.ConfigImageID(inspected.ID)
	if id == "" {
		return "", fmt.Errorf("Podman feature base %s has no immutable image ID", baseImage)
	}
	return id, nil
}

// newAgentCLIRebuildToken returns a value no earlier build used, so the ARG
// that carries it is a cache miss.
func newAgentCLIRebuildToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// buildLogTailLineCap / buildLogTailByteCap bound the trailing BuildKit log we
// retain for a failure event — enough to see the failing RUN's output, capped
// on BOTH lines and bytes so a verbose build (or a few pathologically long
// lines) never balloons memory or the durable failure payload (#829).
const (
	buildLogTailLineCap = 100
	buildLogTailByteCap = 8 * 1024
)

// buildErrTailLineCap / buildErrTailByteCap bound the window attached to the
// RETURNED error of a failed build (#1730). Deliberately tighter than the
// durable-event caps above, because the two windows are read differently: the
// event payload is a stored record someone opens on purpose, while the error
// string is printed inline into a terminal, a CI log or a `go test` failure,
// where an 8 KB wall of layer progress buries the sentence it was added to
// show. A BuildKit failure block — the failing `RUN`'s output, its
// `#N ERROR:` line, the Dockerfile excerpt and the `failed to solve` summary —
// runs about 25-30 lines, so 40 covers it with room to spare.
const (
	buildErrTailLineCap = 40
	buildErrTailByteCap = 4 * 1024
)

// boundedLog keeps only the last `lineCap` lines appended to it — a fixed-size
// tail buffer for capturing the end of a build log cheaply. tail() additionally
// clamps the joined result to byteCap bytes.
type boundedLog struct {
	lineCap int
	byteCap int
	lines   []string
}

func newBoundedLog(lineCap, byteCap int) *boundedLog {
	return &boundedLog{lineCap: lineCap, byteCap: byteCap}
}

func (b *boundedLog) add(line string) {
	b.lines = append(b.lines, line)
	if len(b.lines) > b.lineCap {
		// Re-slice to the last lineCap lines; copy to release the head storage.
		tail := make([]string, b.lineCap)
		copy(tail, b.lines[len(b.lines)-b.lineCap:])
		b.lines = tail
	}
}

// tail joins the retained lines and, if the result exceeds byteCap, keeps only
// the trailing byteCap bytes — the failing step's output is at the END — cut
// forward to the next line boundary so we never emit a partial leading line.
func (b *boundedLog) tail() string {
	joined := strings.Join(b.lines, "\n")
	if b.byteCap > 0 && len(joined) > b.byteCap {
		joined = joined[len(joined)-b.byteCap:]
		if nl := strings.IndexByte(joined, '\n'); nl >= 0 && nl+1 <= len(joined) {
			joined = joined[nl+1:]
		}
	}
	return joined
}

// stageBuildContext materializes a build context directory for the given
// features: it writes the generated Dockerfile and copies each feature's
// extracted directory to <context>/features/{id}. Returns the context dir and
// the feature-image tag derived from the Dockerfile content AND the staged
// feature file contents (so any change to base image, features, options, or a
// feature's own files yields a new tag and a clean rebuild). The caller is
// responsible for removing contextDir.
func stageBuildContext(baseImage string, features []*ResolvedFeature, optionsByRef map[string]map[string]any, rootEnv map[string]string) (contextDir, dockerfile, tag string, err error) {
	return stageOwnedBuildContext("", baseImage, features, optionsByRef, rootEnv)
}

// stageOwnedBuildContext is stageBuildContext for an installation with a
// settled identity: the feature image is labelled with its origin and tagged
// inside the installation's namespace. BuildKit still shares the layers
// themselves across installations. An empty instanceID stages the legacy,
// unowned form.
func stageOwnedBuildContext(instanceID, baseImage string, features []*ResolvedFeature, optionsByRef map[string]map[string]any, rootEnv map[string]string) (contextDir, dockerfile, tag string, err error) {
	dir, dockerfile, tag, _, err := stageFeatureBuildContext(instanceID, baseImage, features, optionsByRef, rootEnv, "", false)
	return dir, dockerfile, tag, err
}

// stageFeatureBuildContext is stageOwnedBuildContext with an optional agent
// CLI rebuild token (DockerfileBuild.AgentCLIRebuild). The token changes only
// the Dockerfile written into the context: the tag and the acquisition key are
// derived from the Dockerfile without it, so an explicit rebuild replaces the
// image under the same tag instead of leaving one more tag behind per click.
func stageFeatureBuildContext(instanceID, baseImage string, features []*ResolvedFeature, optionsByRef map[string]map[string]any, rootEnv map[string]string, agentCLIRebuild string, podmanFeatureLayer bool) (contextDir, dockerfile, tag, buildKey string, err error) {
	spec := DockerfileBuild{
		BaseImage:          baseImage,
		Features:           features,
		OptionsByRef:       optionsByRef,
		RootEnv:            rootEnv,
		Labels:             imageBuildLabels(instanceID, ImageKindFeature, ""),
		PodmanFeatureLayer: podmanFeatureLayer,
	}
	dockerfile, err = GenerateDockerfile(spec)
	if err != nil {
		return "", "", "", "", err
	}
	built := dockerfile
	if agentCLIRebuild != "" {
		spec.AgentCLIRebuild = agentCLIRebuild
		if built, err = GenerateDockerfile(spec); err != nil {
			return "", "", "", "", err
		}
	}

	contextDir, err = os.MkdirTemp("", "crewship-build-*")
	if err != nil {
		return "", "", "", "", fmt.Errorf("creating build context: %w", err)
	}
	// Best-effort cleanup on any error after this point.
	cleanup := func() { _ = os.RemoveAll(contextDir) }

	for _, f := range features {
		if f == nil {
			continue
		}
		dst := filepath.Join(contextDir, featureContextDir, f.Metadata.ID)
		if err = copyTree(f.Dir, dst); err != nil {
			cleanup()
			return "", "", "", "", fmt.Errorf("staging feature %s: %w", f.Metadata.ID, err)
		}
	}

	// Derive the tag from the Dockerfile AND the staged feature contents. The
	// Dockerfile alone only captures base image + refs + options; hashing the
	// actual feature files means a feature that republishes new content under
	// the same mutable ref (e.g. ":2") yields a new tag and a clean rebuild,
	// instead of the exact-tag fast path silently reusing a stale image.
	// Hash the STAGED copies, not the shared cache directories: the copy is
	// this build's private snapshot, so the tag describes exactly the bytes
	// sent to the builder and a concurrent cache refill cannot change the
	// tree underneath the walk.
	staged := make([]stagedFeature, 0, len(features))
	for _, f := range features {
		if f == nil {
			continue
		}
		staged = append(staged, stagedFeature{id: f.Metadata.ID, dir: filepath.Join(contextDir, featureContextDir, f.Metadata.ID)})
	}
	contentHash, err := hashStagedInputs(dockerfile, staged)
	if err != nil {
		cleanup()
		return "", "", "", "", fmt.Errorf("hashing build inputs: %w", err)
	}
	// Derive the key from the payload with an empty key, then append the
	// derived value. The derivation excludes itself; staged bytes and returned
	// Dockerfile still match exactly. This avoids a self-referential hash.
	if ImageNamespace(instanceID) != "" {
		keyLabel := "\nLABEL \"" + ImageAcquisitionKeyLabel + "\"=\"" + contentHash + "\"\n"
		built += keyLabel
	}
	// From here on the staged Dockerfile is the one with the token and key.
	dockerfile = built
	if err = os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		cleanup()
		return "", "", "", "", fmt.Errorf("writing Dockerfile: %w", err)
	}
	return contextDir, dockerfile, featureImageTag(instanceID, contentHash), contentHash, nil
}

// hashBuildInputs returns a hex content hash over the generated Dockerfile and
// the full contents of every feature directory (path, mode, and bytes), walked
// in lexical order for determinism. Folding feature file bytes into the tag is
// what makes the cache key honor content changes, not just the Dockerfile.
func hashBuildInputs(dockerfile string, features []*ResolvedFeature) (string, error) {
	staged := make([]stagedFeature, 0, len(features))
	for _, f := range features {
		if f == nil {
			continue
		}
		staged = append(staged, stagedFeature{id: f.Metadata.ID, dir: f.Dir})
	}
	return hashStagedInputs(dockerfile, staged)
}

type stagedFeature struct{ id, dir string }

func hashStagedInputs(dockerfile string, features []stagedFeature) (string, error) {
	h := sha256.New()
	h.Write([]byte(dockerfile))
	for _, f := range features {
		// Domain separator keyed by feature id so reordering or renaming a
		// feature changes the hash even with identical file bytes.
		fmt.Fprintf(h, "\x00feat:%s\x00", f.id)
		root := f.dir
		walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil // dirs/symlinks/etc. — only regular file bytes matter
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s\x00%o\x00", rel, info.Mode().Perm())
			data, err := os.ReadFile(path) // #nosec G304 — feature-cache path we extracted
			if err != nil {
				return err
			}
			h.Write(data)
			return nil
		})
		if walkErr != nil {
			return "", walkErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyTree recursively copies the directory at src into dst, creating dst.
// Symlinks are dereferenced; only regular files and directories are copied
// (devcontainer features are plain files — scripts, configs, JSON).
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil // skip sockets/devices/etc.
		}
		return copyFile(path, target, info.Mode().Perm())
	})
}

func copyFile(src, dst string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src) // #nosec G304 — src is a feature-cache path we extracted
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	// OpenFile's perm is masked by the process umask; set it exactly so the
	// staged snapshot (which is what the image tag is hashed from) carries
	// the same modes as the cache entry it was copied from.
	return os.Chmod(dst, perm)
}

// featureRefsSummary is a small helper for logs: a compact comma list of leaf
// ids in order. Kept here so both the builder and provisioner can describe a
// build without pulling in the whole feature list.
func featureRefsSummary(features []*ResolvedFeature) string {
	ids := make([]string, 0, len(features))
	for _, f := range features {
		if f != nil {
			ids = append(ids, f.Metadata.ID)
		}
	}
	return strings.Join(ids, ",")
}
