package devcontainer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/phasetime"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// CommitClient is the subset of the Docker API needed for image provisioning.
// A real *client.Client satisfies this interface.

type CommitClient interface {
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ContainerCommit(ctx context.Context, containerID string, options client.ContainerCommitOptions) (client.ContainerCommitResult, error)
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
	ImagePull(ctx context.Context, refStr string, options client.ImagePullOptions) (client.ImagePullResponse, error)
	ImageInspect(ctx context.Context, imageID string, inspectOpts ...client.ImageInspectOption) (client.ImageInspectResult, error)
}

// ProgressCallback receives provisioning progress updates. Called synchronously
// from Provision(); implementations must be cheap and non-blocking. Step counts
// from 1 to total inclusive; total is fixed for the duration of one Provision
// call. Message exactly matches the corresponding entry in the step plan
// emitted via WithPlan, so a UI can drive a checklist by string equality.

type ProgressCallback func(step int, total int, message string)

// PlanCallback receives the full ordered list of step labels at the very start
// of a Provision call (before the first ProgressCallback fires). Lets a UI
// render the complete checklist immediately — done/active/pending — instead
// of revealing it one row at a time. Only fires for the actual provisioning
// path; cache hits and skip-path runs don't emit a plan because there's
// nothing meaningful to checklist.

type PlanCallback func(steps []string)

// ProvisionEvent is a structured, auditable record of one step in the container
// preparation pipeline. It is the wire format for the optional ProvisionSink so
// the caller (which holds the run/agent + journal/WS context) can persist every
// step. Stable Step/Status string constants mean the journal stays queryable
// across thousands of runs — an operator can always see exactly where a
// provision got stuck. Nothing in this pipeline fails silently: every failure
// emits a ProvStepFailed event AND propagates the underlying error.
type ProvisionEvent struct {
	Phase   string `json:"phase"` // ProvisionPhase
	Step    string `json:"step"`  // one of the ProvStep* constants
	Feature string `json:"feature,omitempty"`
	Status  string `json:"status,omitempty"` // one of the ProvStatus* constants
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
	Tag     string `json:"tag,omitempty"`
	// Reason is a machine-readable cause for steps that have one. Only
	// ProvStepCapacityHold sets it today, where it carries an
	// admission.Reason* token (host_memory, concurrency, …). A field rather
	// than a prefix inside Detail: the consumer that has to turn the cause
	// into a sentence should not be parsing one back out of prose.
	Reason string `json:"reason,omitempty"`
	// Digest is the OCI manifest digest ("sha256:…") of the image this step
	// concerns. Set on ProvStepImageResolved and carried forward onto
	// container_create / ready so the audit trail can answer "which image
	// actually produced this run?" without joining across steps (#1825).
	//
	// Empty means "no registry digest" — a locally-built devcontainer cache
	// image, or a daemon that reports no RepoDigests. Absence is meaningful
	// and must not be papered over with a placeholder: a reader has to be able
	// to tell "unpinned" from "pinned to X".
	Digest string `json:"digest,omitempty"`
	// Pinned reports whether Digest was established against the REGISTRY on
	// this start — the pull was addressed by digest, or the local copy matched
	// the digest the registry had just reported.
	//
	// False with a non-empty Digest means we know what ran but nothing
	// confirmed it this start: an offline host, a wedged credential helper, a
	// tag pull with no digest to pin to, or an operator-accepted stale copy.
	// That is a materially weaker claim and the audit trail says so rather than
	// letting a bare digest imply an assurance nobody made.
	Pinned     bool  `json:"pinned,omitempty"`
	DurationMs int64 `json:"duration_ms,omitempty"`
}

// ProvisionSink receives ProvisionEvents synchronously from Provision. A nil
// sink is a no-op (current behavior) so non-orchestrator callers and unit tests
// don't have to wire one. Implementations must be cheap and non-blocking — they
// run on the provisioning goroutine.
type ProvisionSink func(ProvisionEvent)

// ProvisionPhase labels every event from the container-preparation pipeline.
const ProvisionPhase = "provision"

// Stable step constants for ProvisionEvent.Step. Keep these in sync with any
// journal/WS consumers — they are the audit vocabulary.
const (
	ProvStepStart           = "provision.start"
	ProvStepResolveFeatures = "resolve_features"
	// ProvStepVerifyBinaries is the post-install check that every adapter
	// CLI the crew's agents need resolves for the agent user.
	ProvStepVerifyBinaries  = "verify_binaries"
	ProvStepImageBuildStart = "image_build_start"
	// ProvStepImageResolved records the runtime image the container is about
	// to be created from, together with the manifest digest it resolved to and
	// whether the pull was pinned to that digest (#1825). It is emitted after
	// ensureImage and before container_create, i.e. at the last moment the
	// answer can still change.
	//
	// A step of its own rather than a field bolted onto container_create,
	// because "which image" and "which container" are separately interesting:
	// a pull that resolves a digest and then fails to create a container has
	// still told the audit trail something true.
	//
	// SCOPE: emitted on the container-CREATE path only. A warm reuse skips
	// ensureImage entirely (that is the point of the warm cache), so its
	// answer comes from the image_resolved row of the create that produced the
	// container it is reusing. Emitting a per-reuse row would mean an extra
	// daemon inspect on a path deliberately kept to zero round-trips.
	ProvStepImageResolved     = "image_resolved"
	ProvStepFeatureInstall    = "feature_install"
	ProvStepImageBuildDone    = "image_build_done"
	ProvStepContainerCreate   = "container_create"
	ProvStepContainerEnvApply = "containerEnv_apply"
	ProvStepReady             = "ready"
	ProvStepCacheHit          = "provision.cache_hit"
	ProvStepFailed            = "provision.failed"
	// ProvStepBuildFailed marks the feature-BUILD failure event that carries
	// the bounded BuildKit stderr tail in Detail. The caller's sink routes it
	// to a durable journal.EntryProvisioningBuildFailed so the tail is
	// retrievable post hoc (#829), not only in the live stream.
	ProvStepBuildFailed = "provision.build_failed"
	// ProvStepCapacityHold marks a container start that admission control is
	// HOLDING because the host cannot afford it yet (#1668). Reason carries
	// the binding admission.Reason* token, Detail its numbers, and DurationMs
	// how long the start has been waiting SO FAR — this event is emitted while
	// the wait is still going, so DurationMs is elapsed time, not the duration
	// of a finished step. It is the difference between a run that is waiting
	// for capacity and a run that has hung: without it the wait is silent on
	// every surface the operator has.
	//
	// It is emitted repeatedly for a single start: when the binding reason
	// changes (host memory frees, but the concurrency bound is now what holds
	// it) and otherwise on an escalating schedule, so a long wait keeps saying
	// so without turning into a per-poll line (#1675). It is never terminal —
	// a held start still ends at ready or provision.failed.
	ProvStepCapacityHold   = "capacity_hold"
	ProvStepRuntimeDrain   = "runtime_drain"
	ProvStepRuntimeUpgrade = "runtime_upgrade"
)

// Stable status constants for ProvisionEvent.Status.
const (
	ProvStatusStarted   = "started"
	ProvStatusCompleted = "completed"
	ProvStatusFailed    = "failed"
)

// emitProvision delivers ev to sink (no-op when sink is nil), stamping the
// phase so callers never have to. Centralized so every emit site is consistent.
func emitProvision(sink ProvisionSink, ev ProvisionEvent) {
	if sink == nil {
		return
	}
	ev.Phase = ProvisionPhase
	sink(ev)
}

// elapsedMs is the millisecond duration since start, for the DurationMs field.
func elapsedMs(start time.Time) int64 { return time.Since(start).Milliseconds() }

// ProvisionOption configures a single Provision call. Use the With* helpers
// rather than constructing the underlying type directly.

type ProvisionOption func(*provisionOpts)

type provisionOpts struct {
	catalog      []AdapterCLI
	acquireImage func(context.Context, ...string) error
	forceRebuild bool
	onProgress   ProgressCallback
	onPlan       PlanCallback
	onProvision  ProvisionSink
	// requiredBinaries are the executables that must resolve for the agent
	// user from a non-login shell once everything is installed — the CLIs of
	// the crew's adapters (adapter_clis.go). Checked by verifyRequiredBinaries
	// in both provisioning paths; a miss fails the build with the binary's
	// name instead of surfacing as "No such file or directory" in a chat.
	requiredBinaries []string
}

// WithImageAcquisition reports actual normalized image references before use.
// The caller retains the corresponding leases until it publishes or rejects
// the result; intermediate feature images participate in the same lifetime.
func WithImageAcquisition(acquire func(context.Context, ...string) error) ProvisionOption {
	return func(o *provisionOpts) { o.acquireImage = acquire }
}

// WithForceRebuild bypasses both the final-image cache and installation-layer
// caches. It is per call, so rebuilding one crew cannot affect another job.
func WithForceRebuild(force bool) ProvisionOption {
	return func(o *provisionOpts) { o.forceRebuild = force }
}

// WithRequiredBinaries names the executables the finished image must be able
// to run as the agent user. Recorded on the result's Requirements so the API
// can tell whether a crew's cached image covers a new agent's adapter.
func WithRequiredBinaries(bins []string) ProvisionOption {
	return func(o *provisionOpts) { o.requiredBinaries = append([]string(nil), bins...) }
}

// WithProvisionSink attaches a structured event sink to a Provision call. Every
// step (resolve → build → per-feature → container create → env apply → ready,
// plus cache_hit and failure) emits one ProvisionEvent. Optional: a nil sink
// (or omitting the option) preserves current behavior. Routed by the caller
// into the journal (persisted/auditable) and the WS hub (live).
func WithProvisionSink(s ProvisionSink) ProvisionOption {
	return func(o *provisionOpts) { o.onProvision = s }
}

// WithProgress attaches a progress callback to a Provision call. The callback
// fires on coarse-grained milestones (pull, each feature install, mise install,
// commit) — not on raw BuildKit log lines, which would overwhelm a UI.
func WithProgress(cb ProgressCallback) ProvisionOption {
	return func(o *provisionOpts) { o.onProgress = cb }
}

// WithPlan attaches a one-shot plan callback. Fires once at the start of a
// real provisioning run with the full ordered list of step labels. Each label
// matches verbatim with the message later passed to WithProgress for that
// step — so a UI can map "incoming progress message" → "checklist row" by
// exact string equality.
func WithPlan(cb PlanCallback) ProvisionOption {
	return func(o *provisionOpts) { o.onPlan = cb }
}

// Provisioner orchestrates the full devcontainer provisioning flow: create a
// temporary container from the base image, install features, run post-create

// commands, and commit the result as a cached image.
type Provisioner struct {
	buildSlots       chan struct{}
	scratchResources container.Resources

	docker               CommitClient
	installer            *Installer
	downloader           *FeatureDownloader
	builder              ImageBuilder
	podmanFeatureBuilder *podmanFeatureBuilder
	// imageWaitTimeout / imageWaitInterval bound waitForImage. Zero = defaults.
	imageWaitTimeout  time.Duration
	imageWaitInterval time.Duration
	logger            *slog.Logger

	// digestResolver caches remote manifest digests used by ensureImage. Shared
	// helper (see internal/dockerutil) so the runtime Provider uses identical
	// semantics — one source of truth for "is my local copy stale?".
	digestResolver *dockerutil.DigestResolver

	// Cache of ImageList results to avoid an O(n) Docker call on every
	// imageExists/Provision check. Invalidated on Pull/Commit (our own
	// mutations) and on TTL expiry (external mutations via `docker rmi` etc.).
	// Short TTL so disk reclaim or manual rmi is reflected quickly.
	imageListMu    sync.Mutex
	imageListCache imageListCacheEntry

	toolchainReads toolchainReadCache

	// cacheTagLocks serialises provisions of one crewship-cache:<hash> tag
	// (see lockCacheTag). Entries exist only while held or awaited.
	cacheTagMu    sync.Mutex
	cacheTagLocks map[string]*cacheTagLock

	// instanceID is this installation's settled identity, normalised, or ""
	// (see SetInstanceID). It namespaces image tags and labels new images.
	instanceID string

	// buildPreflight is consulted before a build writes anything (see
	// SetBuildPreflight). nil = no check.
	buildPreflight BuildPreflight
}

// TempContainerLabelKey and TempContainerLabelValue identify temporary
// containers created by Provisioner.createTempContainer. Exported so the
// orphan-temp sweeper (internal/api/crew_provisioning.go) can filter on them.
//
// The label alone is NOT a safe identity marker, and must never again be
// treated as one. createTempContainer's container is the input to
// `docker commit`, and Docker copies the source container's config —
// labels included — into the committed crewship-cache:<hash> image. Every
// crew container started from that image therefore inherited
// crewship.temp=provision, unasked; the sweeper matched them and
// force-removed a healthy crew container an hour into its life
// (crewship-dev, 2026-07-20).
//
// Crew containers created since #1644 set this key to the empty string at
// create, which wins over the image's value (the daemon's label merge is
// keyed on key presence) and takes them out of the exact-value filter. That
// does not retire the rule above: containers created BEFORE that fix are
// still running with the inherited value, a key-only label filter matches
// the neutralised ones too, and any future image built from a labelled
// source repeats the trick.
//
// TempContainerNamePrefix is the marker that actually holds: a container
// name lives on the container and is never copied into an image, so no
// amount of committing can make a crew container answer to it. The label
// stays for `docker ps --filter label=` convenience and to narrow the
// daemon-side list; the name is what authorises deletion.
const (
	TempContainerLabelKey   = "crewship.temp"
	TempContainerLabelValue = "provision"

	TempContainerNamePrefix = "crewship-provision-"
)

// ProvisionResult contains the output of a successful provisioning run.
type ProvisionResult struct {
	buildChecked []AdapterCLI
	CachedImage  string                 // Docker: immutable local image ID; native build providers: image tag
	ConfigHash   string                 // full SHA-256 hex digest
	Requirements AggregatedRequirements // runtime requirements bubbled up from features
	// Features records what the build actually installed — ref, resolved
	// digest and feature version — so a crew's image can be audited rather
	// than guessed at. See provenance.go.
	Features []FeatureRecord
}

// AggregatedRequirements contains runtime requirements bubbled up from the
// set of features a crew installs. These must reach the runtime HostConfig
// for features like DinD to actually work (privileged + docker.sock mount).
//
// PostStartCommands are feature-declared postStartCommand hooks concatenated
// in install order; the root-level postStartCommand is appended by the
// runtime resolver (not here) so that root hooks run last — matching the
// devcontainer spec where user customizations override feature defaults.

type AggregatedRequirements struct {
	// CatalogRejected is set after a catalog CLI update failed its version
	// check, to CatalogRejectionKey of the inputs that build used.
	CatalogRejected   string            `json:"catalogRejected,omitempty"`
	ContainerEnv      map[string]string `json:"containerEnv,omitempty"`
	Mounts            []FeatureMount    `json:"mounts,omitempty"`
	Privileged        bool              `json:"privileged,omitempty"`
	Init              bool              `json:"init,omitempty"`
	CapAdd            []string          `json:"capAdd,omitempty"`
	SecurityOpt       []string          `json:"securityOpt,omitempty"`
	PostStartCommands []string          `json:"postStartCommands,omitempty"`

	// LoginPath is the agent user's full LOGIN-shell PATH, captured once inside
	// the provisioned image at build time via `bash -lc`. Devcontainer features
	// (e.g. pipx-installed ansible at /usr/local/py-utils/bin) extend PATH only
	// through /etc/profile.d/*, which a non-login `docker exec` never sources —
	// so the agent's `claude` process, run via such an exec, can't find those
	// tools ("command not found: ansible"). Persisting the login PATH here lets
	// the runtime set it explicitly on the agent container so every provisioned
	// tool is reachable. Empty when capture failed or the crew wasn't
	// provisioned; the runtime then falls back to prepending the well-known
	// devcontainer bin dirs. NOT part of configHash — a pure runtime value.
	LoginPath string `json:"loginPath,omitempty"`
	// AdapterBinaries are the adapter CLIs this image was verified to run
	// (sorted). The agent handlers compare a new agent's adapter against it
	// to decide whether the crew must be rebuilt.
	AdapterBinaries []string            `json:"adapterBinaries,omitempty"`
	Toolchain       *ToolchainInventory `json:"toolchain,omitempty"`
	// AdapterReleasePolicy records which installer release policy built this
	// image. This is not an observed version (Toolchain carries that evidence).
	AdapterReleasePolicy map[string]string `json:"adapterReleasePolicy,omitempty"`
}

// aggregateFeatureRequirements merges runtime requirements across features.
// Root-level containerEnv takes precedence over feature-declared values.
// Privileged/Init are OR-ed; CapAdd/SecurityOpt are concatenated (callers may
// dedupe when applying to HostConfig). Feature-level postStartCommand hooks
// are flattened in install order.

func NewProvisioner(docker CommitClient, installer *Installer, downloader *FeatureDownloader, logger *slog.Logger) *Provisioner {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Provisioner{
		docker:     docker,
		installer:  installer,
		downloader: downloader,
		// Pinned to the same daemon this provisioner cache-checks and creates
		// against, so `docker context` cannot split the build off onto another
		// one (#1705).
		builder:        NewDockerBuildKitBuilderFor(logger, docker),
		logger:         logger,
		digestResolver: dockerutil.NewDigestResolver(0, 0), // package defaults
	}
	if os.Getenv(podmanFeatureBuilderEnv) == "1" {
		p.podmanFeatureBuilder = newPodmanFeatureBuilder(docker, os.Getenv(podmanFeatureBaseConfigsEnv))
	}
	return p
}

// runtimeFeatureRequirements builds the runtime contract from the exact graph
// used for the cache key and installer.
func (p *Provisioner) runtimeFeatureRequirements(resolved []*ResolvedFeature, cfg *Config, o *provisionOpts) AggregatedRequirements {
	req := p.aggregateFeatureRequirements(resolved, cfg.ContainerEnv)
	req.ContainerEnv = ensureAgentToolPath(req.ContainerEnv)
	req.AdapterBinaries = SortedBinaries(o.requiredBinaries)
	req.AdapterReleasePolicy = AdapterReleasePolicy(o.requiredBinaries)
	req.PostStartCommands = append(req.PostStartCommands, cfg.NormalizedPostStartCommands()...)
	return req
}

// SetImageBuilder overrides the image builder (tests inject a fake; callers can
// disable BuildKit by passing a builder whose Available() returns false).
func (p *Provisioner) SetImageBuilder(b ImageBuilder) { p.builder = b }

// Step label helpers — kept centralized so the plan emitted via WithPlan and
// the per-step messages emitted via WithProgress always agree on exact text.
// The UI matches incoming progress messages against plan entries by string
// equality to drive the checklist; if these ever drift, every row sits stuck
// on "pending" forever.

const (
	miseStepLabel   = "Installing language runtimes"
	commitStepLabel = "Committing image"
	// buildStepLabel is the commit path's counterpart on runtimes that build
	// the image instead of committing a container (#1779).
	buildStepLabel = "Building image"
)

func pullStepLabel(baseImage string) string {
	return "Pulling base image " + baseImage
}

func featureStepLabel(featureID string) string {
	return "Installing " + featureID
}

// featureLeafID extracts the leaf name from a feature reference.
//
//	ghcr.io/devcontainers/features/python:1 → "python"
//	common-utils:2                          → "common-utils"
//
// The leaf is what we display in the checklist and what install.sh-emitting
// features identify themselves by; matches `feature.Metadata.ID` after
// download for every feature we've seen in the wild.
func featureLeafID(ref string) string {
	ref = strings.TrimSpace(ref)
	// Drop a digest suffix first ("…/claude-code@sha256:ab…"), then a tag.
	if idx := strings.Index(ref, "@"); idx >= 0 {
		ref = ref[:idx]
	}
	if idx := strings.LastIndex(ref, ":"); idx >= 0 && idx > strings.LastIndex(ref, "/") {
		ref = ref[:idx]
	}
	if idx := strings.LastIndex(ref, "/"); idx >= 0 {
		return ref[idx+1:]
	}
	return ref
}

// commonUtilsFirst stable-sorts feature refs so any common-utils variant
// leads. The provisioning plan shown in the UI is built before features are
// downloaded (so progress appears immediately), so it can't run the full
// SortFeatures topological sort — but it can cheaply guarantee the one
// ordering users actually notice and that SortFeatures also enforces at
// install time: common-utils, which creates the agent user, comes first. The
// UI checklist matches steps to the plan by string equality, so plan order
// must mirror install order or rows stick on "pending".
func commonUtilsFirst(refs []string) {
	sort.SliceStable(refs, func(i, j int) bool {
		return isCommonUtilsRef(refs[i]) && !isCommonUtilsRef(refs[j])
	})
}

func cleanupProvisioningContainer(docker CommitClient, id string, timeout time.Duration) {
	stopCtx, stop := context.WithTimeout(context.Background(), timeout)
	noGrace := 0
	_, _ = docker.ContainerStop(stopCtx, id, client.ContainerStopOptions{Timeout: &noGrace})
	stop()

	// Even a stop that used its entire allowance must leave time to remove
	// the scratch container.
	removeCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, _ = docker.ContainerRemove(removeCtx, id, client.ContainerRemoveOptions{Force: true})
}

// provisionerSchemaVersion invalidates all cached images when this changes.
// Bump when:
//   - Provisioning logic changes meaningfully (feature install order, env injection, etc.)
//   - Core mount layout changes
//   - Any backward-incompatible runtime change

func (p *Provisioner) Provision(ctx context.Context, baseImage string, cfg *Config, miseConfig string, opts ...ProvisionOption) (*ProvisionResult, error) {
	o := &provisionOpts{}
	for _, fn := range opts {
		fn(o)
	}

	runStart := time.Now()
	emitEvt := func(ev ProvisionEvent) { emitProvision(o.onProvision, ev) }
	// fail emits a structured provision.failed event for `step` and returns the
	// (already-wrapped) error unchanged, so no failure path is silent and the
	// error still propagates to the caller.
	fail := func(step string, err error) (*ProvisionResult, error) {
		emitEvt(ProvisionEvent{Step: ProvStepFailed, Status: ProvStatusFailed, Detail: step, Error: setupfail.Wrap(step, "", err).Error()})
		return nil, setupfail.AtStep(step, err)
	}

	emitEvt(ProvisionEvent{Step: ProvStepStart, Detail: baseImage})

	// The runtime account is part of what is built and of the cache key, so
	// it is settled before either: a config stored by an older version (the
	// legacy uid/gid keys common-utils ignored) builds once with an explicit
	// agent/1001 account, and a conflicting declaration fails here with the
	// fix instead of building an image whose runtime user does not exist.
	if _, err := cfg.NormalizeDeclaredAgentUser(); err != nil {
		return fail(ProvStepStart, err)
	}

	// Runtimes with no `commit` (Apple Containers) provision by building the
	// whole image instead. Dispatching here rather than at the call site keeps
	// every caller — the HTTP trigger, the dispatch gate, the seed — on one
	// entry point, and keeps the cache lookup, the requirements JSON and the
	// job bookkeeping identical for both. See provisioner_build.go (#1779).
	if p.docker == nil {
		return p.provisionByBuild(ctx, baseImage, cfg, miseConfig, o, runStart)
	}

	if o.acquireImage != nil {
		if err := o.acquireImage(ctx, baseImage); err != nil {
			return fail(ProvStepStart, err)
		}
	}

	// The final image key includes verified hard dependency inputs. Resolve
	// once, before looking up an image whose key could predate that graph.
	spans := phasetime.New()
	resolveStart := time.Now()
	resolvedFeatures, optionsByRef, err := p.resolveFeatures(ctx, cfg)
	if err != nil {
		return fail(ProvStepResolveFeatures, err)
	}
	graphSalt, err := featureDependencyHashSalt(resolvedFeatures, optionsByRef)
	if err != nil {
		return fail(ProvStepResolveFeatures, err)
	}
	spans.Mark("resolve_features")
	resolveElapsed := elapsedMs(resolveStart)
	hash := configHash(baseImage, cfg, miseConfig, dockerfileGenFingerprint(baseImage, cfg)+requiredBinariesHashSalt(o.requiredBinaries)+graphSalt)
	tag := p.cacheTag(hash)
	if o.acquireImage != nil {
		if err := o.acquireImage(ctx, tag); err != nil {
			return fail(ProvStepStart, err)
		}
	}

	// One provision per tag at a time; the cache check below runs under the
	// lock, so a caller that waited finds the first one's image (#4816).
	unlockTag, err := p.lockCacheTag(ctx, tag)
	if err != nil {
		return fail(ProvStepStart, err)
	}
	defer unlockTag()

	// 1. Check cache.
	exists, err := p.imageExists(ctx, tag)
	if err != nil {
		return fail(ProvStepStart, err)
	}
	if exists && !o.forceRebuild {
		inspected, err := p.docker.ImageInspect(ctx, tag)
		if err != nil {
			return fail(ProvStepStart, fmt.Errorf("resolve cached artifact: %w", err))
		}
		inspected.ID = dockerutil.ConfigImageID(inspected.ID)
		if inspected.ID == "" {
			return fail(ProvStepStart, fmt.Errorf("cached artifact has no valid immutable image identity"))
		}
		p.logger.Info("using cached image", "tag", tag)
		if o.onProgress != nil {
			o.onProgress(1, 1, "Using cached image")
		}
		// Even a no-build provision is audited: cache_hit → ready.
		emitEvt(ProvisionEvent{Step: ProvStepCacheHit, Status: ProvStatusCompleted, Tag: tag})
		// The requirements are part of the result even when the image is
		// reused: the caller stores them as the crew's runtime contract, and
		// an empty set here used to be written back as NULL — a cache hit
		// silently dropped the privileged flag, the mounts, the env and the
		// verified adapter CLIs of the build before it.
		req := p.runtimeFeatureRequirements(resolvedFeatures, cfg, o)
		req.Toolchain = p.inspectToolchain(ctx, inspected.ID, o.requiredBinaries)
		emitEvt(ProvisionEvent{Step: ProvStepReady, Status: ProvStatusCompleted, Tag: tag, DurationMs: elapsedMs(runStart)})
		return &ProvisionResult{CachedImage: inspected.ID, ConfigHash: hash, Requirements: req, Features: featureRecords(resolvedFeatures)}, nil
	}

	// Skip provisioning when the crew and its adapters need no image customizations.
	if !cfg.NeedsProvision() && len(cfg.ContainerEnv) == 0 && miseConfig == "" && len(o.requiredBinaries) == 0 {
		p.logger.Debug("skipping provisioning - config has no customizations")
		if o.onProgress != nil {
			o.onProgress(1, 1, "No customizations needed")
		}
		emitEvt(ProvisionEvent{Step: ProvStepReady, Status: ProvStatusCompleted, Detail: "no customizations", DurationMs: elapsedMs(runStart)})
		return &ProvisionResult{CachedImage: "", ConfigHash: hash}, nil
	}

	// From here on the build pulls and writes image data.
	releaseBuild, err := p.acquireBuild(ctx, o.onProvision)
	if err != nil {
		return fail(ProvStepCapacityHold, err)
	}
	defer releaseBuild()

	if err := p.checkBuildPreflight(ctx); err != nil {
		return fail(ProvStepStoragePreflight, err)
	}

	p.logger.Info("provisioning devcontainer image", "base", baseImage, "tag", tag)
	// One INFO line per build with the time of each phase (provisioning
	// timings); the scratch container's commit is the phase to watch.
	spans.Mark("cache_lookup")
	defer func() { spans.Log(p.logger, "provisioning timings", "tag", tag, "rebuild", o.forceRebuild) }()

	// The UI checklist includes the hard dependencies in install order.
	plan := make([]string, 0, 3+len(resolvedFeatures))
	plan = append(plan, pullStepLabel(baseImage))
	for _, feature := range resolvedFeatures {
		plan = append(plan, featureStepLabel(feature.Metadata.ID))
	}
	if miseConfig != "" {
		plan = append(plan, miseStepLabel)
	}
	plan = append(plan, commitStepLabel)
	total := len(plan)

	if o.onPlan != nil {
		// Defensive copy — the callback may store the slice and we mutate
		// `plan` no further, but a clone is cheap insurance against future
		// edits creating an alias.
		dup := make([]string, len(plan))
		copy(dup, plan)
		o.onPlan(dup)
	}

	step := 0
	emit := func(message string) {
		step++
		if o.onProgress != nil {
			o.onProgress(step, total, message)
		}
	}

	emitEvt(ProvisionEvent{
		Step:       ProvStepResolveFeatures,
		Status:     ProvStatusCompleted,
		Detail:     featureRefsSummary(resolvedFeatures),
		DurationMs: resolveElapsed,
	})

	// Choose the build engine. With BuildKit available we bake the features
	// into an intermediate image so each feature is a cached layer (adding a
	// feature only rebuilds its layer and what follows); otherwise the features
	// install sequentially in the temp container. Either way the temp container
	// then runs mise, postCreate hooks and env baking before the final commit —
	// so this is a surgical swap of just the feature-install step.
	effectiveBase := baseImage
	var podman *podmanFeatureBuilder
	if len(resolvedFeatures) > 0 && ImageNamespace(p.instanceID) != "" && p.podmanFeatureBuilder.supportsBuild(ctx, resolvedFeatures, optionsByRef) {
		podman = p.podmanFeatureBuilder
	}
	useBuildKit := podman == nil && len(resolvedFeatures) > 0 && p.builder != nil && p.builder.Available()
	// The choice is made here, before any build command runs: through a
	// socket proxy, a remote daemon or a CLI without Buildx the features
	// install in the temporary container below (#5420). See
	// localDaemonEndpoint for why an address, not a probe, decides.
	if builder, ok := p.builder.(*DockerBuildKitBuilder); useBuildKit && ok {
		var reason string
		useBuildKit, reason = builder.featureBuildRoute(ctx, p.docker)
		if !useBuildKit {
			p.logger.Info("installing devcontainer features in a temporary container", "reason", reason, "tag", tag)
		}
	}
	useImageBuilder := podman != nil || useBuildKit
	if useImageBuilder {
		if useBuildKit {
			p.logger.Info("feature build is governed by the daemon worker resource policy", "tag", tag)
		}
		// buildFeatureImage emits image_build_start, per-feature feature_install,
		// image_build_done, and on any failure provision.failed (with the build
		// log tail) — so we just propagate its error here.
		featImage, berr := p.buildFeatureImage(ctx, podman, baseImage, resolvedFeatures, optionsByRef, cfg.ContainerEnv, emit, o.onProvision, o.forceRebuild, o.acquireImage)
		if berr != nil {
			return nil, berr
		}
		if featImage == "" {
			useImageBuilder = false
		} else {
			effectiveBase = featImage
			spans.Mark("feature_image_build")
		}
	} else {
		emit(pullStepLabel(baseImage))
	}

	// 2. Create temporary container from the (possibly feature-baked) base.
	containerID, err := p.createTempContainer(ctx, effectiveBase)
	if err != nil {
		// The image we were about to run from is not there after all — most
		// likely the memoised list said the feature image existed and the
		// daemon has since lost it. Drop the list so the next attempt relists
		// and rebuilds instead of tripping on the same stale entry (#2431).
		if isImageNotFound(err) {
			p.invalidateImageListCache()
		}
		return fail(ProvStepContainerCreate, fmt.Errorf("creating temp container: %w", err))
	}
	emitEvt(ProvisionEvent{Step: ProvStepContainerCreate, Status: ProvStatusCompleted, Detail: containerID})
	spans.Mark("scratch_create")

	// Ensure cleanup on any exit path.
	//
	// No grace period: the scratch container's PID 1 is `sleep infinity`,
	// which ignores SIGTERM, and whatever it held is either committed by now
	// or being thrown away. A default stop waited the runtime's full 10
	// seconds on every provisioning run before the job could report done,
	// on Docker and on Podman alike ("failed to exit within 10s of signal
	// 15"). A zero timeout is an immediate kill on both; the force removal
	// alone is not, because Podman's force removal still stops with the
	// container's own timeout first.
	defer func() {
		cleanupProvisioningContainer(p.docker, containerID, 10*time.Second)
		spans.Mark("scratch_cleanup")
	}()

	// 3. Start the container.
	if _, err := p.docker.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		if isImageNotFound(err) {
			p.invalidateImageListCache()
		}
		return fail("container_start", fmt.Errorf("starting temp container: %w", err))
	}
	spans.Mark("scratch_start")
	if memory := p.scratchResources.Memory >> 20; memory > 0 {
		ctx = context.WithValue(ctx, scratchMemoryLimitContextKey{}, memory)
	}

	// 4. Install features in the container only when BuildKit didn't already
	// bake them into effectiveBase. installResolvedFeatures emits per-feature
	// feature_install started/completed/failed events through the sink.
	if !useImageBuilder {
		if err := p.installResolvedFeatures(ctx, containerID, resolvedFeatures, optionsByRef, func(featureID string) {
			emit(featureStepLabel(featureID))
		}, o.onProvision); err != nil {
			return fail(ProvStepFeatureInstall, err)
		}
		spans.Mark("feature_install")
	}

	// 4b. Hand /home/agent to the agent user before anything runs as 1001.
	// Feature scripts run as root and leave root-owned paths behind (and some
	// base images ship the home root-owned to begin with) — see
	// EnsureAgentHomeOwnership. Must sit after feature install and before mise
	// and the lifecycle hooks below.
	if err := EnsureAgentHomeOwnership(ctx, containerID, p.installer.execInContainerAsUser); err != nil {
		return fail("agent_home", err)
	}
	spans.Mark("agent_home")

	// 5. Handle mise configuration.
	if miseConfig != "" {
		emit(miseStepLabel)
		if err := p.installMise(ctx, containerID, miseConfig, p.installer.execInContainerAsUser); err != nil {
			return fail("mise", fmt.Errorf("mise provisioning: %w", err))
		}
		spans.Mark("mise")
	}

	// 6a. Run feature-level postCreateCommand hooks. Baked into cached image.
	if err := p.runFeatureLifecycleCommands(ctx, containerID, resolvedFeatures, p.installer.execInContainerAsUser); err != nil {
		return fail("feature_post_create", err)
	}

	// 6b. Run root-level postCreateCommand as agent user (1001:1001).
	spans.Mark("feature_post_create")
	if err := p.runPostCreateCommands(ctx, containerID, cfg, p.installer.execInContainerAsUser); err != nil {
		return fail("post_create", err)
	}
	spans.Mark("post_create")
	if cfg.GitHubMCPServer {
		if err := installGitHubMCPServer(ctx, containerID, p.installer.execInContainerAsUser); err != nil {
			return fail("github_mcp_server", err)
		}
		spans.Mark("github_mcp_server")
	}

	// 7. Aggregate containerEnv (features + root-level; root wins on a key
	// conflict) with the agent's own tool dirs first — see tool_path.go.
	requirements := p.aggregateFeatureRequirements(resolvedFeatures, cfg.ContainerEnv)
	requirements.ContainerEnv = ensureAgentToolPath(requirements.ContainerEnv)
	requirements.AdapterBinaries = SortedBinaries(o.requiredBinaries)
	requirements.AdapterReleasePolicy = AdapterReleasePolicy(o.requiredBinaries)

	// 7a. Move native CLIs into the image, then verify every required binary
	// from the agent's aggregated runtime PATH.
	if err := relocateHomeAgentCLIs(ctx, containerID, o.requiredBinaries, requirements.ContainerEnv, p.installer.execInContainerAsUser); err != nil {
		return fail(ProvStepVerifyBinaries, err)
	}
	if err := p.verifyRequiredBinaries(ctx, containerID, o.requiredBinaries, requirements.ContainerEnv, p.installer.execInContainerAsUser); err != nil {
		return fail(ProvStepVerifyBinaries, err)
	}
	spans.Mark("verify_binaries")

	// 7b. Write the aggregated containerEnv to /etc/environment.
	// Append root-level postStartCommand hooks after feature hooks — user
	// intent wins over feature defaults.
	requirements.PostStartCommands = append(
		requirements.PostStartCommands,
		cfg.NormalizedPostStartCommands()...,
	)
	envStart := time.Now()
	emitEvt(ProvisionEvent{Step: ProvStepContainerEnvApply, Status: ProvStatusStarted, Detail: fmt.Sprintf("%d vars", len(requirements.ContainerEnv))})
	if err := p.writeAggregatedContainerEnv(ctx, containerID, requirements.ContainerEnv, p.installer.execInContainerAsUser); err != nil {
		return fail(ProvStepContainerEnvApply, err)
	}
	emitEvt(ProvisionEvent{Step: ProvStepContainerEnvApply, Status: ProvStatusCompleted, DurationMs: elapsedMs(envStart)})

	// 7b. Capture the agent user's LOGIN-shell PATH from the fully-provisioned
	// container (features installed, /etc/profile.d populated, /etc/environment
	// written). The runtime sets this verbatim on the agent container so a
	// non-login `docker exec` sees the same PATH a login shell would — making
	// pipx/feature tools under /usr/local/py-utils/bin reachable. Best-effort:
	// a capture failure leaves LoginPath empty and the runtime falls back to
	// prepending the well-known dirs, so this can never break provisioning.
	requirements.LoginPath = p.captureLoginPath(ctx, containerID)

	expectedClaude := expectedClaudeFeatureVersion(cfg, miseConfig, o.requiredBinaries)
	if err := writeToolchainInventory(ctx, containerID, o.requiredBinaries, requirements.ContainerEnv, p.installer.execInContainerAsUser, expectedClaude); err != nil {
		if expectedClaude != "" && includesSelection(o.catalog, AdapterCLI{Binary: "claude", Version: expectedClaude}) {
			err = &CatalogVersionError{Err: err}
		}
		return fail("toolchain_inventory", err)
	}

	// 8. Clean up caches inside the container.
	if err := p.cleanupCaches(ctx, containerID, p.installer.execInContainerAsUser, requirements.ContainerEnv); err != nil {
		p.logger.Warn("cache cleanup failed", "error", err)
	}

	spans.Mark("env_inventory_cleanup")
	// 9. Commit the container as a cached image.
	emit(commitStepLabel)
	// The aggregated env goes into the image config too (`docker commit
	// --change 'ENV …'`), not only into /etc/environment: a non-login exec
	// never reads /etc/environment, and the image must be usable on its own.
	// `${containerEnv:X}` references are expanded against the base image's
	// env here — a committed ENV line is applied to the image config as-is,
	// with no build-time substitution the way a Dockerfile ENV gets.
	// Provenance labels close the change list. They also replace the kind the
	// temp container inherited from an owned feature image.
	ownerLabels, err := imageLabelDirectives(imageBuildLabels(p.instanceID, ImageKindCrew, hash))
	if err != nil {
		return fail("commit", err)
	}
	committed, commitErr := p.docker.ContainerCommit(ctx, containerID, client.ContainerCommitOptions{
		Reference: tag,
		Changes:   append(imageEnvChanges(requirements.ContainerEnv, p.containerEnvSnapshot(ctx, containerID)), ownerLabels...),
	})
	if commitErr != nil {
		return fail("commit", fmt.Errorf("committing container: %w", commitErr))
	}
	imageID, err := dockerutil.VerifiedCommitID(ctx, p.docker, committed.ID)
	if err != nil {
		return fail("commit", err)
	}
	// New crewship-cache:* tag is now present locally — drop cached list.
	p.invalidateImageListCache()
	spans.Mark("commit")

	requirements.Toolchain = p.inspectToolchain(ctx, imageID, o.requiredBinaries)
	spans.Mark("toolchain_inspect")
	p.logger.Info("provisioned cached image",
		"tag", tag,
		"privileged", requirements.Privileged,
		"mounts", len(requirements.Mounts),
		"cap_add", len(requirements.CapAdd),
	)
	emitEvt(ProvisionEvent{Step: ProvStepReady, Status: ProvStatusCompleted, Tag: tag, DurationMs: elapsedMs(runStart)})
	return &ProvisionResult{
		CachedImage:  imageID,
		ConfigHash:   hash,
		Requirements: requirements,
		Features:     featureRecords(resolvedFeatures),
	}, nil
}

// createTempContainer creates a temporary container from the base image,
// configured for provisioning (root user, writable filesystem).
//
// Deliberate asymmetry vs. runtime (EnsureCrewRuntime):
//   - Provisioning runs as root with mutable rootfs — install.sh scripts must
//     write to /usr, /etc, /var. The committed image then runs read-only at
//     runtime.
//   - ExtraHosts mirrors the runtime HostConfig so features that probe the
//     host (npm proxy, mise's internal registry lookups, curl-based download
//     scripts) behave consistently between provision and runtime.
//
// If a feature's FeatureMetadata requires ReadonlyRootfs we ignore it for the
// provisioning phase (contradicts the write-phase goal); the flag is honoured
// at runtime via AggregatedRequirements instead.
//
// Note: do NOT mount /tmp as tmpfs — Docker's CopyToContainer has issues
// finding paths created via exec inside tmpfs mounts. The container's normal
// /tmp (union filesystem layer) works correctly with both exec and
// CopyToContainer.
