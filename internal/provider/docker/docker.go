package docker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/go-connections/sockets"
	"github.com/docker/go-connections/tlsconfig"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/runtimestage"
	"github.com/crewship-ai/crewship/internal/quota"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

var _ provider.ContainerProvider = (*Provider)(nil)
var _ provider.ExecPIDProvider = (*Provider)(nil)
var _ provider.InteractiveExecProvider = (*Provider)(nil)
var _ provider.VolumeManager = (*Provider)(nil)

// Config holds Docker provider configuration for container creation and runtime selection.
type Config struct {
	// ReportRuntimeReadiness makes RuntimeReady answer for the mandatory bind
	// sources. Set only when the operator explicitly chose the docker provider.
	ReportRuntimeReadiness bool

	InstanceID  string                              // persisted installation identity; empty disables auto cleanup labels.
	OwnerActive func(context.Context, string) error // installed once before serving requests.

	QuotaCatalog    quota.Catalog // trusted host helper; nil rejects quota-enabled services
	RuntimeImage    string
	DefaultRuntime  string // "runc" | "runsc" (gVisor) | "kata-runtime" | "sysbox-runc"
	Network         string
	OutputBasePath  string
	ContainerPrefix string // Container name prefix (e.g. "crewship" -> "crewship-team-{slug}"). Allows multi-instance isolation.

	// SidecarBinaryPath is the host path to crewship-sidecar to bind-mount
	// into crew containers at /usr/local/bin/crewship-sidecar. Empty = no
	// bind mount (fall back to baked-in binary in the default image).
	SidecarBinaryPath string

	// EntrypointPath is the host path to entrypoint.sh to bind-mount into
	// crew containers at /usr/local/bin/entrypoint.sh. When set, the
	// container's Entrypoint is forced to that path so custom base images
	// (debian, ubuntu, etc.) use our init script instead of /bin/sh.
	EntrypointPath string

	// AgentCLIBinaryPath is the static Linux client installed with the server.
	// RequireAgentCLI is enabled by the product entrypoint; zero-value embedded
	// providers that never advertise SDK commands retain their existing contract.
	AgentCLIBinaryPath       string
	ExpectedAgentCLICommit   string
	RequiredAgentCLICommands []string
	RequireAgentCLI          bool
	agentCLIArtifact         *runtimestage.AgentCLIArtifact
	agentCLIError            error
	stagedSidecar            bool
	stagedEntrypoint         bool

	// Admission holds a container start until the host can afford it (#1668).
	// nil disables admission control entirely, which is the pre-#1668
	// behaviour and what every test that builds a Provider by hand gets.
	//
	// Carried on Config rather than set by a later SetAdmission call so it is
	// fixed before the first EnsureCrewRuntime can run, and so it cannot be
	// lost by a decorator: wrapping the provider in a ContainerProvider
	// facade would have been the tidier-looking place for this gate, but the
	// value is type-asserted to nine optional interfaces plus, at
	// internal/server/server.go, to the concrete *docker.Provider — a wrapper
	// silently turns devcontainer provisioning off.
	Admission provider.AdmissionGate

	// EgressFenceCrews lists crews (slug or id) that get the network-layer
	// egress fence (#1368, pilot). Empty disables it everywhere.
	EgressFenceCrews []string
	// CrewNetworkAll extends per-crew networking to every crew (#2240).
	CrewNetworkAll bool
	// CrewNetworkAuto asks for CrewNetworkAll where this deployment can do it.
	// New settles it once (settleAutoCrewNetworks).
	CrewNetworkAuto bool
	// CrewNetworkSource says in words where the choice comes from.
	CrewNetworkSource string
	// CrewNetworkCrews lists crews (slug or id) that get their own network
	// even when CrewNetworkAll is off.
	CrewNetworkCrews []string
	// CrewNetworkPool is the IPv4 range crew-network subnets come from;
	// empty means defaultCrewNetworkPool.
	CrewNetworkPool string
}

// DetectResult contains info about the detected container runtime.
type DetectResult struct {
	// Runtime is one of "docker" | "podman" | "colima" | "orbstack" | "rancher".
	// There is deliberately no "nerdctl": containerd has no Docker REST API for
	// the moby client to talk to, so that value was never reachable — see
	// containerdSocketPaths.
	Runtime string
	Socket  string // socket path used (display); on Windows the npipe path
	Host    string // full Docker client URL (unix://…, npipe://…, or DOCKER_HOST verbatim)
	Version string // server version string
}

// Provider implements provider.ContainerProvider using the Docker API.
// It auto-detects the container runtime (Docker, Podman, Colima, OrbStack, etc.)
// and manages crew containers with security isolation (non-root, cap-drop ALL).
type Provider struct {
	// crewNetworkShared says why an automatic choice stayed on the shared
	// network; crewNetworkSettled that it was confirmed for separate ones.
	// Both are written in New only.
	crewNetworkShared  string
	crewNetworkSettled bool

	// Tests can supply the host status of a simulated Podman process.
	sandboxProcessStatus func(context.Context, string, int) ([]byte, error)

	// mountWarnings keeps each dropped-mount warning to one line per crew,
	// source and target instead of one per reuse check (crew_mounts.go).
	mountWarnings sync.Map
	// anonymousVolumes caches the engine's anonymous verdict per 64-hex
	// volume name for a few minutes (volume_anonymous.go), and libpodAnonWarn keeps the libpod fallback warning to
	// one line (volume_anonymous.go).
	anonymousVolumes sync.Map
	libpodAnonWarn   sync.Once
	imageReferences  provider.ImageReferenceAcquirer
	// fenced maps a crew container id to the State.StartedAt at which its
	// egress fence was installed. A restart recreates the network namespace
	// and drops the fence, so a different StartedAt means "install again".
	fenced sync.Map
	// fenceTeams maps a crew id to the CrewConfig its fence was last
	// installed with, so the exec guard can re-install after a restart the
	// provider did not perform (the orchestrator reuses a cached container id
	// and does not always pass through EnsureCrewRuntime).
	fenceTeams sync.Map
	// fenceLocks serialises fence installs per container id.
	fenceLocks sync.Map
	// fenceDests maps a fenced container id to the service endpoint set its
	// fence was installed with (serviceTargets.key).
	fenceDests sync.Map
	// fencedCrew maps a container id this provider has fenced to its crew
	// id, so the exec guard keeps treating it as fenced when its labels are
	// missing or stale.
	fencedCrew sync.Map
	// fenceTestHook, when set, runs at each fenceExecStage. Tests only.
	fenceTestHook func(fenceExecStage)

	// networkDisconnectHook, when set, can fail a service network detach.
	// Tests only.
	networkDisconnectHook func(netName string) error

	// stopSettle replaces stopSettleLimit. Tests only.
	stopSettle time.Duration

	// agentCLILimit replaces agentCLICheckLimit. Tests only.
	agentCLILimit time.Duration

	serviceOperation serviceOperationGate
	client           *client.Client
	inspectTransport *http.Transport
	cfg              Config
	logger           *slog.Logger
	detected         DetectResult

	// captureRefused holds the containers whose refusal of protected capture
	// the log has already explained, by ID and start.
	captureRefused sync.Map

	// bindProbeMu serialises the readiness probe; bindVerdict is its last result.
	bindProbeMu sync.Mutex
	bindVerdict atomic.Pointer[bindVerdict]
	// inContainerFn replaces the container detection in tests.
	inContainerFn  func() bool
	selinuxEnabled bool

	// digestResolver short-circuits repeated HEAD requests to the registry
	// for the runtime image. Shared helper (see internal/dockerutil) so the
	// provisioner uses identical semantics — one source of truth for
	// "is my local copy stale?".
	digestResolver *dockerutil.DigestResolver

	// crewLocks serializes concurrent EnsureCrewRuntime calls per crew_id.
	// Without this, a burst of N assignments to the same crew (e.g. 8
	// issues dispatched at once) races between "list containers → not
	// found" and "container create" — N-1 of them fail with
	// `Conflict: container name already in use`. Different crews still
	// run in parallel.
	crewLocks sync.Map // crew_id (string) → crewOperationLock

	// Runtime users outlive EnsureCrewRuntime; image activation requires their
	// exclusive counterpart. The idle verifier covers recovered/external work.
	runtimeUses         sync.Map // crew id -> *provider.RuntimeUseGate
	runtimeIdleMu       sync.RWMutex
	runtimeIdleVerifier func(context.Context, string, string) error
	runtimeNetwork      func(context.Context, string) (provider.CrewRuntimeNetwork, error)
	crewPruneVerifier   func(context.Context, []string) error
	stopOptionalUses    func(context.Context, string)

	// MCP gateway audit drain (D8, gateway_audit_drain.go): the sink that
	// stores spool records read out of a crew runtime before it stops, and
	// how often a drain could not be completed.
	gatewayAuditMu            sync.RWMutex
	gatewayAuditSink          provider.GatewayAuditSink
	gatewayAuditStateDir      string
	gatewayAuditDrainFailures atomic.Int64

	// Outdated-sidecar recreation (#3964, sidecar_refresh.go): the observer
	// told about each replacement, and the replacement noted under the crew
	// lock while its successor is being created.
	sidecarHookMu        sync.RWMutex
	sidecarRecreatedHook func(context.Context, provider.SidecarRecreatedEvent)
	sidecarRecreates     sync.Map // crew id -> provider.SidecarRecreatedEvent

	// migrationLocks serializes the pre-C1 legacy-resource migration by
	// *legacy slug*, not crew id. The legacy resources reconciled in
	// migrateLegacyCrewResources ("<prefix>-{team,home,tools}-<slug>") are
	// keyed by slug alone, so two crews that share a slug but have distinct
	// ids would each take their own crewLocks entry yet still observe and
	// race for the same legacy volumes — both copying/claiming the same
	// ambiguous data. A slug-scoped lock makes the "first crew to provision
	// claims it" policy actually atomic. Held only around the migration; the
	// id-scoped runtime setup keeps using crewLocks.
	migrationLocks sync.Map // legacy slug (string) → *sync.Mutex

	// checkVolumeMountpoint gates the host-side volume self-heal in
	// ensureVolume. The check os.Stat's the daemon-reported Mountpoint
	// (/var/lib/docker/volumes/<name>/_data), which is only reachable from
	// this process when the daemon shares the host filesystem (native Linux
	// daemon). On a VM-backed runtime (Docker Desktop / Colima / OrbStack on
	// macOS or Windows) that path never exists on the host, so the check
	// would false-positive on EVERY volume and destructively recreate it —
	// which recreates the crew container and trips the entrypoint perms bug.
	// Set by daemonSharesHostFS (daemon-locality probe) in New(); tests set it
	// explicitly.
	checkVolumeMountpoint bool

	// cgroupVersion is the daemon's reported host cgroup generation ("1", "2",
	// or "" when the daemon could not be asked). Read once at construction —
	// a host does not change cgroup generation without a reboot, and a
	// per-create Info() call would add a daemon round-trip to every wake.
	//
	// It exists because MemorySwappiness has no cgroup v2 equivalent and the
	// runtimes disagree violently about what to do with it: docker discards it
	// with a warning, podman/crun refuses to START the container. See
	// buildCrewContainerConfig.
	cgroupVersion string

	// warmCrew caches "crew <id>'s container <cid> was confirmed running at
	// <t>" so a burst of same-crew EnsureCrewRuntime calls — a DAG wave, or a
	// prewarm immediately followed by the first step — skips the host-wide
	// container lookup entirely within warmCrewTTL. Keyed by crew id, value
	// warmCrewEntry. Best-effort: a stale hit at most returns a container that
	// died inside the TTL window, which the step's exec then surfaces as a
	// normal failure — never a silent wrong result.
	warmCrew sync.Map // crew_id (string) → warmCrewEntry

	// contractDigest is this build's crew-container contract, computed once
	// (see runtime_contract.go). Once, not per call, because it is consulted
	// on every cold reconcile and every container-status request and is a pure
	// function of the binary plus this provider's configuration — neither of
	// which changes while the process runs.
	contractOnce   sync.Once
	contractDigest string
}

// warmCrewTTL bounds how long a "container running" fact is trusted without
// re-checking the daemon. Short enough that a crashed container is noticed
// within a couple of steps, long enough to cover a whole DAG wave.
const warmCrewTTL = 3 * time.Second

type warmCrewEntry struct {
	image   string
	id      string
	expires time.Time
}

// warmHit returns the cached running container id for a crew when the entry
// is still fresh and any explicit image selection matches. Expired or
// differently selected entries are evicted.
func (p *Provider) warmHit(crewID, requestedImage string) (string, bool) {
	v, ok := p.warmCrew.Load(crewID)
	if !ok {
		return "", false
	}
	e := v.(warmCrewEntry)
	if time.Now().After(e.expires) || (requestedImage != "" && e.image != requestedImage) {
		p.warmCrew.Delete(crewID)
		return "", false
	}
	return e.id, true
}

// setWarm records that crewID's container is running (extends the TTL).
func (p *Provider) setWarm(crewID, containerID, image string) {
	p.warmCrew.Store(crewID, warmCrewEntry{id: containerID, image: image, expires: time.Now().Add(warmCrewTTL)})
}

// evictWarm drops any cached fact for a crew — called whenever we tear a
// container down so a follow-up call re-reconciles instead of trusting a
// dead id.
func (p *Provider) evictWarm(crewID string) { p.warmCrew.Delete(crewID) }

// evictWarmContainer drops any warm entry pointing at containerID. Stop and
// remove know only the container: without this, an EnsureCrewRuntime inside
// the warm TTL after a stop handed back the stopped container unchecked.
func (p *Provider) evictWarmContainer(containerID string) {
	p.warmCrew.Range(func(k, v any) bool {
		if e, ok := v.(warmCrewEntry); ok && (e.id == containerID || strings.HasPrefix(e.id, containerID)) {
			p.warmCrew.Delete(k)
		}
		return true
	})
}

// lockForCrew serializes setup and service reconciliation independently of
// the runtime-use gate. A cancelled operation can leave without waking other
// waiters or holding a live-execution reservation.
func (p *Provider) lockForCrew(crewID string) crewOperationLock {
	if lock, ok := p.crewLocks.Load(crewID); ok {
		return lock.(crewOperationLock)
	}
	actual, _ := p.crewLocks.LoadOrStore(crewID, make(crewOperationLock, 1))
	return actual.(crewOperationLock)
}

type crewOperationLock chan struct{}

func (l crewOperationLock) lock(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		if err := ctx.Err(); err != nil {
			l.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l crewOperationLock) tryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l crewOperationLock) unlock() { <-l }

// lockForMigration returns the mutex guarding the legacy-resource migration
// for a given legacy slug, creating it on first use. See the migrationLocks
// field for why migration is serialized by slug rather than crew id.
func (p *Provider) lockForMigration(slug string) *sync.Mutex {
	if mu, ok := p.migrationLocks.Load(slug); ok {
		return mu.(*sync.Mutex)
	}
	actual, _ := p.migrationLocks.LoadOrStore(slug, &sync.Mutex{})
	return actual.(*sync.Mutex)
}

// socketCandidate is a probe-able endpoint for auto-detection: path is what
// os.Stat checks for existence, host is the Docker-client URL to dial it.
type socketCandidate struct {
	path    string
	host    string
	runtime string
}

// candidateSockets returns Docker-API-compatible endpoints to try, in
// priority order for this host OS.
func candidateSockets() []socketCandidate {
	home, _ := os.UserHomeDir()
	return candidateSocketsFor(goruntime.GOOS, home, os.Getuid())
}

// candidateSocketsFor is the OS-injectable core of candidateSockets. Unix
// covers Docker Desktop, Colima, OrbStack, Rancher Desktop (in its dockerd
// mode) and Podman (rootless/root); Windows (#946) covers Docker Desktop's
// named pipe (every unix path is meaningless there, and os.Getuid()
// returns -1). The rootless-podman candidate is only offered for a real
// (non-negative) uid so a junk /run/user/-1/... path never enters the
// probe list.
func candidateSocketsFor(goos, home string, uid int) []socketCandidate {
	if goos == "windows" {
		return []socketCandidate{
			// Docker Desktop / Podman Desktop expose this pipe name.
			{`\\.\pipe\docker_engine`, "npipe:////./pipe/docker_engine", "docker"},
		}
	}

	unixSock := func(path, rt string) socketCandidate {
		return socketCandidate{path, "unix://" + path, rt}
	}
	candidates := []socketCandidate{
		// Docker Desktop / Engine defaults
		unixSock("/var/run/docker.sock", "docker"),
		// Colima (macOS)
		unixSock(filepath.Join(home, ".colima", "default", "docker.sock"), "colima"),
		// OrbStack (macOS)
		unixSock(filepath.Join(home, ".orbstack", "run", "docker.sock"), "orbstack"),
		// Rancher Desktop (macOS/Linux)
		unixSock(filepath.Join(home, ".rd", "docker.sock"), "rancher"),
		// Docker Desktop (macOS new path)
		unixSock(filepath.Join(home, ".docker", "run", "docker.sock"), "docker"),
	}
	if uid >= 0 {
		// Podman rootless
		candidates = append(candidates,
			unixSock(filepath.Join("/run/user", strconv.Itoa(uid), "podman", "podman.sock"), "podman"))
	}
	candidates = append(candidates,
		// Podman machine (macOS)
		unixSock(filepath.Join(home, ".local", "share", "containers", "podman", "machine", "podman.sock"), "podman"),
		// Podman root
		unixSock("/run/podman/podman.sock", "podman"),
	)
	// containerd's own socket is deliberately absent — see containerdSocketPaths.
	// It speaks gRPC, not the Docker REST API, so probing it can only ever burn
	// a dial and produce a misleading "tried everything" failure.
	return candidates
}

// RuntimeLabels returns every runtime label auto-detection can attach to a
// socket, on any host OS, sorted. It is the vocabulary of
// DetectResult.Runtime for the Docker path. "apple" is not in here: Apple
// Containers is not a Docker-API daemon and comes from
// internal/provider/apple on its own path.
//
// It exists so the surfaces that NAME runtimes in prose — `crewship system
// info`'s "nothing answered" hint, `crewship doctor`'s no-runtime detail, the
// preflight installed-runtime scan — can be pinned to the list the detector
// actually probes rather than to each other's wording. containerd/nerdctl
// survived its removal from that list in three separate strings (#1687,
// #1689) precisely because nothing tied them to it, and a user on a
// containerd host was told to start a daemon that was already running.
//
// Derived from candidateSocketsFor rather than written out again — a second
// copy of the list is exactly what drifted.
func RuntimeLabels() []string {
	seen := map[string]bool{}
	// Both uids are needed: the rootless-podman candidate is offered only for
	// a non-negative uid, and Windows reports -1.
	for _, goos := range []string{"darwin", "linux", "windows"} {
		for _, uid := range []int{-1, 1000} {
			for _, c := range candidateSocketsFor(goos, "/home/u", uid) {
				if c.runtime != "" {
					seen[c.runtime] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for label := range seen {
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

// socketPingTimeout is the per-socket timeout for the Docker Ping call.
// Short enough that multiple failing sockets don't block the overall detection.
const socketPingTimeout = 1500 * time.Millisecond

// resolveRuntimeLabel names the runtime actually answering at c, following the
// socket through a symlink first.
//
// Every runtime that offers to "set up the Docker socket for you" does the same
// thing: it points /var/run/docker.sock at its own. OrbStack does it from its
// privileged helper, Rancher Desktop does it when administrative access is on,
// Docker Desktop does it for ~/.docker/run/docker.sock. That path is candidate
// #1 and matches on path alone, so whichever of them did it is reported as a
// plain "docker" — the same product landing under two different labels
// depending only on whether its helper is installed.
//
// It is worth the twenty lines because DetectResult.Runtime is not decoration:
// knownRuntimeGaps switches on it, so a gap recorded against a runtime silently
// stops applying the moment that runtime takes the generic socket, and the
// startup warning an operator does get names the wrong product.
//
// resolve is os.Realpath-shaped and injected for testing. A resolution failure,
// a link to somewhere unrecognised, and a plain non-symlink socket all keep the
// candidate's own label — this only ever replaces a label with a more specific
// one that is already in the candidate list, never invents one.
func resolveRuntimeLabel(c socketCandidate, all []socketCandidate, resolve func(string) (string, error)) string {
	target, err := resolve(c.path)
	if err != nil || target == c.path {
		return c.runtime
	}
	for _, other := range all {
		if other.path == target {
			return other.runtime
		}
	}
	return c.runtime
}

// containerdSocketPaths are the endpoints containerd itself listens on. They
// are deliberately NOT in candidateSocketsFor: containerd serves its own gRPC
// API over HTTP/2, while the moby client this provider is built on issues
// HTTP/1.1 requests against the Docker REST API. No version of containerd, and
// no version of nerdctl — which is a client for that gRPC API rather than a
// Docker-API server — can ever answer a GET /_ping here.
//
// Measured against containerd v2.3.3 running alone in a Linux container: the
// moby client's ping comes back as
// `malformed HTTP response "\x00\x00\x06\x04\x00\x00\x00\x00\x00\x00\x05\x00\x00@\x00"`,
// which is an HTTP/2 SETTINGS frame — containerd starting a gRPC handshake in
// reply to a REST request.
//
// They are kept only so a failed detection can name what it found and say why
// it is useless. A host that plainly has a container runtime installed deserves
// better than "nothing found".
var containerdSocketPaths = []string{
	"/run/containerd/containerd.sock",
	"/var/run/containerd/containerd.sock",
}

// existingContainerdSockets returns those of paths that exist on this host, one
// entry per actual socket. The de-duplication is load-bearing rather than
// tidiness: on Debian-family images /var/run is a symlink to /run, so both
// entries of containerdSocketPaths stat the same inode and an operator would be
// told two containerd endpoints are present when there is one.
func existingContainerdSockets(paths []string) []string {
	var found []string
	seen := map[string]bool{}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		key := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			key = resolved
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		found = append(found, p)
	}
	return found
}

// noRuntimeError is what Detect returns when no candidate answered. When a
// containerd socket is sitting right there it says so, because the alternative
// — a bare "no Docker-compatible runtime found" on a machine running containerd
// and nerdctl perfectly well — sends the reader off to restart a daemon that is
// already up and can never help.
func noRuntimeError(containerdPresent []string) error {
	const base = "no Docker-compatible runtime found (tried Docker, Podman, Colima, OrbStack, Rancher Desktop)"
	if len(containerdPresent) == 0 {
		return errors.New(base)
	}
	verb := "is"
	if len(containerdPresent) > 1 {
		verb = "are"
	}
	return fmt.Errorf("%s; %s %s present but containerd serves its own gRPC API rather than the Docker REST API, "+
		"so Crewship cannot drive containerd or nerdctl through it — run Docker Engine, `podman system service`, "+
		"or switch Rancher Desktop's container engine to dockerd (moby)",
		base, strings.Join(containerdPresent, ", "), verb)
}

// containerdHostHint explains a DOCKER_HOST that points at containerd.
//
// Detect short-circuits on DOCKER_HOST, so the candidate-list diagnostic above
// never runs on that path — and DOCKER_HOST is precisely how somebody following
// a nerdctl guide will try to force the issue. Without this they get the moby
// client's raw complaint about a `malformed HTTP response "\x00\x00\x06\x04…"`,
// which is the truth and is useless.
//
// Keyed on the endpoint's own name rather than on the error text: the socket is
// called containerd.sock by universal convention, whereas the error string
// belongs to net/http and has no stability guarantee across moby releases.
// Returns "" for anything else, so an ordinary connection failure is never
// decorated with a claim about a runtime that is not involved.
func containerdHostHint(host string) string {
	if !strings.Contains(host, "containerd.sock") && !strings.Contains(host, "/containerd/") {
		return ""
	}
	return " — this endpoint looks like containerd, which serves its own gRPC API rather than the Docker REST API; " +
		"Crewship cannot drive containerd or nerdctl through it, so point DOCKER_HOST at Docker Engine, " +
		"`podman system service`, or Rancher Desktop in dockerd (moby) mode"
}

// Detect probes for a Docker-API-compatible socket and returns info about
// the detected runtime. It checks DOCKER_HOST first, then iterates candidate
// sockets (Docker, Colima, OrbStack, Rancher, Podman). The ctx parameter is
// used as an outer deadline; each socket gets its own short timeout.
func Detect(ctx context.Context) (*DetectResult, error) {
	// If DOCKER_HOST is set, use that directly.
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		cli, err := client.New(client.FromEnv)
		if err != nil {
			return nil, fmt.Errorf("docker client (DOCKER_HOST=%s): %w", host, err)
		}
		defer cli.Close()
		info, err := cli.Ping(ctx, client.PingOptions{})
		if err != nil {
			return nil, fmt.Errorf("docker ping (DOCKER_HOST=%s): %w%s", host, err, containerdHostHint(host))
		}
		// Not a hardcoded "docker": a DOCKER_HOST aimed at a specific runtime's
		// own socket names that runtime, the same way the candidate path does.
		// Without this, Detect and DetectAll disagree about the same endpoint,
		// and the API's top-level `runtime` contradicts its own `runtimes[]`
		// entry marked in_use.
		rt := labelForHost(host, candidateSockets(), filepath.EvalSymlinks)
		if strings.Contains(info.APIVersion, "libpod") {
			rt = "podman"
		}
		sv, _ := cli.ServerVersion(ctx, client.ServerVersionOptions{})
		ver := sv.Version
		// Podman masquerades as Docker -- check server components
		for _, comp := range sv.Components {
			if strings.EqualFold(comp.Name, "Podman Engine") {
				rt = "podman"
				ver = comp.Version
			}
		}
		return &DetectResult{Runtime: rt, Socket: host, Host: host, Version: ver}, nil
	}

	// Try candidate sockets in order, using a short per-socket timeout so a
	// hung daemon (socket file exists but daemon unresponsive) doesn't block
	// the entire detection for the full outer context deadline.
	all := candidateSockets()
	for _, c := range all {
		if _, err := os.Stat(c.path); err != nil {
			continue
		}
		cli, err := client.New(client.WithHost(c.host))
		if err != nil {
			continue
		}

		// Per-socket timeout: bail quickly if daemon is unresponsive.
		pingCtx, cancel := context.WithTimeout(ctx, socketPingTimeout)
		_, pingErr := cli.Ping(pingCtx, client.PingOptions{})
		cancel()
		if pingErr != nil {
			cli.Close()
			continue
		}

		sv, _ := cli.ServerVersion(ctx, client.ServerVersionOptions{})
		ver := sv.Version
		// Not c.runtime: a runtime that installed its "set up the Docker socket
		// for you" helper is answering on /var/run/docker.sock under its own
		// name, and reporting it as plain "docker" both misnames it and stops
		// its knownRuntimeGaps entry from ever applying.
		rt := resolveRuntimeLabel(c, all, filepath.EvalSymlinks)
		// Podman masquerades as Docker -- check server components
		for _, comp := range sv.Components {
			if strings.EqualFold(comp.Name, "Podman Engine") {
				rt = "podman"
				ver = comp.Version
			}
		}
		cli.Close()
		return &DetectResult{Runtime: rt, Socket: c.path, Host: c.host, Version: ver}, nil
	}

	return nil, noRuntimeError(existingContainerdSockets(containerdSocketPaths))
}

// Use the same endpoint, proxy policy and TLS material for Moby and the
// raw exec status reader. WithHTTPClient clones the transport. Configure
// both copies with the socket settings used by Moby's WithHost.
func providerClient(host string) (*client.Client, *http.Transport, error) {
	return providerClientWith(host, nil)
}

// providerClientWith wraps the transport when paths is set (#5418). Moby
// configures only an *http.Transport for the host, so the host goes first and
// the wrapped client replaces the default one. Moby then dials hijacked
// streams (attach, exec) itself, to the same unix or tcp endpoint, without
// the dial context and without TLS: so only a server in a container on a
// plain daemon endpoint is ever wrapped (see translateDaemonPaths). The
// returned transport is the wrapper's base; Provider.Close closes its idle
// connections.
func providerClientWith(host string, paths *daemonPathMap) (*client.Client, *http.Transport, error) {
	endpoint, err := client.ParseHostURL(host)
	if err != nil {
		return nil, nil, err
	}
	tr := &http.Transport{}
	var opts []client.Opt
	if os.Getenv(client.EnvOverrideHost) != "" {
		// Mirror client.FromEnv, loading the certificate pair only once.
		if dir := os.Getenv(client.EnvOverrideCertPath); dir != "" {
			tr.TLSClientConfig, err = tlsconfig.Client(tlsconfig.Options{
				CAFile:             filepath.Join(dir, "ca.pem"),
				CertFile:           filepath.Join(dir, "cert.pem"),
				KeyFile:            filepath.Join(dir, "key.pem"),
				InsecureSkipVerify: os.Getenv(client.EnvTLSVerify) == "",
				MinVersion:         tls.VersionTLS12,
			})
			if err != nil {
				return nil, nil, err
			}
		}
		opts = append(opts, client.WithAPIVersionFromEnv())
	}
	if err := sockets.ConfigureTransport(tr, endpoint.Scheme, endpoint.Host); err != nil {
		return nil, nil, err
	}
	if paths != nil {
		opts = append(opts, client.WithHost(host), client.WithHTTPClient(&http.Client{
			Transport: &daemonPathTransport{base: tr, m: paths}, CheckRedirect: client.CheckRedirect,
		}))
	} else {
		opts = append(opts, client.WithHTTPClient(&http.Client{Transport: tr, CheckRedirect: client.CheckRedirect}), client.WithHost(host))
	}
	cli, err := client.New(opts...)
	return cli, tr, err
}

// translateDaemonPaths returns the client to use for a server whose storage
// the daemon sees under other paths (#5418), and the map it applies. It never
// fails: whenever the mapping is uncertain (no container ID, an inspection
// that fails, a container that does not mount the storage root, a TLS
// daemon, a wrapped client that cannot be built), the original client is kept
// and paths go out as today; the readiness probe still reports binds the
// daemon cannot see.
func translateDaemonPaths(ctx context.Context, cli *client.Client, tr *http.Transport, host string, inContainer bool, roots []string, logger *slog.Logger) (*client.Client, *http.Transport, *daemonPathMap) {
	paths, err := discoverDaemonPaths(ctx, cli, inContainer, roots, osReadFile, os.Hostname)
	if err != nil {
		logger.Warn("container daemon path translation is off; crew containers may not see the server's storage", "error", err)
		return cli, tr, nil
	}
	if paths.identity() {
		return cli, tr, nil
	}
	if tr.TLSClientConfig != nil {
		logger.Warn("container daemon path translation is off for a TLS daemon; crew containers may not see the server's storage")
		return cli, tr, nil
	}
	wrapped, wrappedTr, err := providerClientWith(host, paths)
	if err != nil {
		logger.Warn("container daemon path translation is off", "error", err)
		return cli, tr, nil
	}
	for _, p := range paths.pairs {
		if paths.underRoot(p.server) || paths.coversPath(p.server) {
			logger.Info("container daemon sees server storage under another path", "server", p.server, "daemon", p.daemon)
		}
	}
	_ = cli.Close()
	return wrapped, wrappedTr, paths
}

// New creates a Provider by auto-detecting the container runtime and
// establishing a Docker API client connection. Returns an error if no
// compatible runtime is found.
func New(ctx context.Context, cfg Config, logger *slog.Logger) (*Provider, error) {
	if logger == nil {
		logger = slog.Default()
	}

	detected, detectErr := Detect(ctx)
	if detectErr != nil {
		return nil, fmt.Errorf("container runtime: %w", detectErr)
	}

	cli, inspectTransport, err := providerClient(detected.Host)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}

	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		cli.Close()
		return nil, fmt.Errorf("docker ping: %w", err)
	}
	cli, inspectTransport, daemonPaths := translateDaemonPaths(ctx, cli, inspectTransport, detected.Host,
		serverInContainer(), []string{cfg.OutputBasePath}, logger)

	// Repoint the mandatory sidecar/entrypoint binds at copies under the crew
	// data dir, so the daemon only has to be able to see ONE host subtree
	// instead of two (#1706). See runtime_binds.go.
	cfg = stageRuntimeArtifacts(cfg, logger)

	p := &Provider{
		client:           cli,
		inspectTransport: inspectTransport,
		cfg:              cfg,
		logger:           logger,
		detected:         *detected,
		digestResolver:   dockerutil.NewDigestResolver(0, 0), // package defaults
		// The host-side volume self-heal only makes sense when the daemon
		// shares this process's filesystem. Detect that by probing the
		// daemon's reported storage root rather than guessing from GOOS —
		// Docker Desktop on Linux is VM-backed too, so a host-OS check would
		// false-positive there.
		checkVolumeMountpoint: daemonSharesHostFS(ctx, cli),
	}
	p.cgroupVersion, p.selinuxEnabled, err = detectMountEnvironment(ctx, cli, detected.Runtime)
	if err != nil {
		_ = cli.Close()
		return nil, err
	}
	if daemonPaths != nil && p.relabelCrewBinds() {
		// Relabelled crew binds go through dockerutil.NewLocalPodmanClient,
		// which dials the socket itself and is not translated (#5418).
		logger.Warn("a containerized server on Podman with SELinux is not supported: relabelled crew binds are sent with the server's own paths")
	}

	logger.Info("container runtime detected",
		"runtime", detected.Runtime,
		"version", detected.Version,
		"socket", detected.Socket,
	)

	// Say what this runtime will not do before anything relies on it having
	// done it (#1672). Startup rather than per-create: it is a property of the
	// daemon, not of a crew, and repeating it per container would bury it.
	logRuntimeGaps(logger, *detected)

	if cfg.Network != "" {
		if err := p.ensureNetwork(ctx, cfg.Network); err != nil {
			logger.Warn("failed to create docker network", "network", cfg.Network, "error", err)
		}
	}
	p.settleAutoCrewNetworks(ctx)

	// One-time scrub of legacy host-side secrets dirs left behind by the
	// pre-tmpfs bind-mount era — deleted/dormant crews never reach the
	// per-crew removal in EnsureCrewRuntime (see secrets_sweep.go).
	p.sweepLegacySecretsDirs(ctx)

	// Surface a stale bind-mounted sidecar loudly at boot rather than leaving
	// it silent until the first agent exec (#1390). os.Executable() failure
	// fails the assertion open (no warning), never startup.
	if self, err := os.Executable(); err == nil {
		p.assertSidecarFreshAtStartup(self)
	}

	// Say at boot — not on the user's first prompt — when the daemon cannot
	// reach a mandatory bind source (#1706).
	p.preflightMandatoryBinds(ctx)

	// A runtime switch leaves the previous daemon's crew containers running,
	// still bind-mounted to the same live host crew directories (#1704).
	p.reconcileStrandedCrews(ctx)

	return p, nil
}

// Detected returns info about the detected container runtime.
func (p *Provider) Detected() DetectResult {
	return p.detected
}

// DockerClient returns the underlying Docker SDK client. Used for low-level
// operations (image commits, container create/start/commit/remove during
// provisioning) that aren't part of the ContainerProvider interface.
func (p *Provider) DockerClient() *client.Client {
	return p.client
}

// ensureNetwork creates the Docker bridge network if it doesn't already exist.
func (p *Provider) ensureNetwork(ctx context.Context, name string) error {
	networks, err := p.client.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return fmt.Errorf("list networks: %w", err)
	}
	for _, n := range networks.Items {
		if n.Name == name {
			return nil
		}
	}
	_, err = p.client.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver: "bridge",
	})
	if err != nil {
		return fmt.Errorf("create network: %w", err)
	}
	p.logger.Info("created docker network", "network", name)
	return nil
}

// localCacheImagePrefix tags devcontainer cache images the provisioner
// commits locally (e.g. "crewship-cache:0d08da4b8ac3"). These images exist
// ONLY in the local Docker daemon — they are never pushed to any registry —
// so a missing one can never be recovered by ImagePull.
const localCacheImagePrefix = "crewship-cache:"

// ErrCachedImageMissing signals that a crew's recorded local-cache image
// (crewship-cache:*) is absent from the local Docker daemon. Because that tag
// lives in no registry, pulling it is impossible; the crew must be
// re-provisioned (`crewship crew provision <slug>`) to rebuild it. Callers can
// detect this with errors.Is so they route to reprovisioning / a clear
// "rebuild your environment" message instead of surfacing the opaque registry
// error "pull access denied for crewship-cache, repository does not exist".
var ErrCachedImageMissing = errors.New("cached devcontainer image missing locally; crew needs reprovisioning")

// localImageInspectTimeout bounds one local inspect during a container start. A
// busy engine has needed more than eight seconds for such a query.
const localImageInspectTimeout = 20 * time.Second

// ImagePresentLocally reports whether ref exists in the local image store,
// distinguishing "definitely absent" (false, nil) from "couldn't tell"
// (false, err). Exported so higher layers — notably the chatbridge
// auto-provision gate — can detect a pruned cached image and re-provision
// rather than letting the run path hit the dead crewship-cache:* tag.
func (p *Provider) ImagePresentLocally(ctx context.Context, ref string) (bool, error) {
	inspectCtx, cancel := context.WithTimeout(ctx, dockerutil.DefaultHeadTimeout)
	defer cancel()
	return p.imagePresent(inspectCtx, ref)
}

func (p *Provider) imagePresent(ctx context.Context, ref string) (bool, error) {
	if _, err := p.client.ImageInspect(ctx, ref); err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// staleImageEscapeHatchEnv opts an operator OUT of the fail-closed decision
// documented at the pull-failure branch of ensureImage below. Set to a truthy
// value ("1", "true", "yes") to run a known-stale local image anyway.
//
// It gates BOTH routes into that state — a failed pull over a stale local copy
// (#1825) and a failed re-tag that leaves the stale copy holding the name
// (#2019) — because they are the same state and an operator cannot be asked to
// know which internal path their host took. See resolveStaleImageDrift, which
// is the one place either route is answered.
//
// It exists because the fail-closed default trades availability for integrity
// in exactly one scenario — a registry that answers a manifest HEAD but refuses
// the blob pull — and that scenario has a boring, extremely common cause:
// Docker Hub's anonymous pull rate limit (HTTP 429). An operator whose fleet
// is being throttled needs a way to keep running that does not involve editing
// Go code, and "the whole crew fleet stops until the rate limit window rolls
// over" is not an acceptable failure mode to force on a self-hosted product.
//
// It is an env var and not a per-crew setting on purpose: this is a
// host/registry property, not a property of any one crew, and a per-crew knob
// would let a single manifest quietly downgrade the integrity guarantee for
// its own runs. The opt-out is a deliberate, host-wide, operator statement.
const staleImageEscapeHatchEnv = "CREWSHIP_ALLOW_STALE_RUNTIME_IMAGE"

// imageProvenance is what ensureImage learned about the image a container is
// about to run. It exists so the two facts cannot drift apart: a digest with
// no idea how it was obtained is not an audit record, it is a number.
type imageProvenance struct {
	// Digest is the OCI manifest digest of the image that will execute.
	// Empty ONLY when the image genuinely has none — a locally-built
	// crewship-cache:* derivative, or a daemon reporting no RepoDigests.
	Digest string

	// Verified reports whether Digest was established against the REGISTRY on
	// this start: either the pull was addressed by digest, or the local copy's
	// RepoDigests matched the digest the registry had just reported.
	//
	// False means the digest is a read-back of local disk state that nothing
	// confirmed this start — an air-gapped host, a wedged credential helper, a
	// tag pull that never had a digest to pin to, or an operator-accepted
	// stale copy. The digest is still worth recording (it says what ran); it
	// just is not a supply-chain assurance, and the audit trail has to be able
	// to tell those apart. Deriving it from `Digest != ""` — the shortcut this
	// struct exists to prevent — would silently promote every one of those
	// cases to "verified".
	Verified bool
}

// ensureImage makes sure the agent runtime image is present locally and, when
// reachable, matches the current remote manifest digest. Mirrors the
// provisioner's ensureImage (internal/devcontainer/provisioner.go): a purely
// tag-based match would silently reuse a stale `:latest` tag across hosts
// with identical configs, breaking reproducibility for shared base images.
//
// It returns the provenance of the image the container will actually execute
// under. That return value is the whole point of #1825's second half: the
// digest was already being resolved and compared here, then thrown away, so
// nothing downstream could record WHICH image produced a run. The caller
// surfaces it as a ProvisionEvent, which the API layer journals — no schema
// change, and the tamper-evident hash chain (#1369, migration v152) covers the
// payload for free.
//
// Resolution order:
//  1. HEAD manifest on remote registry (best-effort, ≤runtimeImageHeadTimeout,
//     cached for runtimeDigestTTL).
//  2. ImageInspect locally for RepoDigests.
//  3. Local present AND RepoDigests contain the remote digest → done.
//  4. Otherwise → pull, PINNED to the resolved digest where one exists.
//     Offline with a local image is accepted (warn + reuse).
func (p *Provider) ensureImage(ctx context.Context, ref string) (imageProvenance, error) {
	// Local-only cache images (crewship-cache:<hash>) are built and committed
	// by the devcontainer provisioner and exist in NO registry. If such a tag
	// is missing locally (pruned), an ImagePull can never succeed — it fails
	// with the opaque "pull access denied for crewship-cache, repository does
	// not exist", leaving the crew permanently broken. Short-circuit BEFORE
	// any registry interaction: present → done; absent → typed sentinel so the
	// caller can re-provision instead of attempting an impossible pull.
	//
	// These have no registry digest to report, and that is correct rather than
	// a gap: the audit answer for a cache image is its provenance chain
	// (provisioning.step rows naming the base image it was built FROM), not a
	// manifest digest that does not exist.
	if strings.HasPrefix(ref, localCacheImagePrefix) || dockerutil.IsLocalImageID(ref) {
		// Distinguish "definitely absent" from "couldn't tell". The
		// best-effort helper collapses both to absent, and ErrCachedImageMissing
		// reaches the user as "the crew's container image is missing locally —
		// reprovision the crew". On a wedged or slow daemon that sends someone
		// to rebuild an image that was never gone.
		//
		// Same rule the sidecar health check had to learn: a check that could
		// not run must not be reported as a check that failed.
		//
		// The start depends on this answer, so a slow daemon is asked again.
		// Callers of ImagePresentLocally carry on without one instead.
		var present bool
		err := dockerutil.QueryEngine(ctx, "inspect local image", func(ctx context.Context) (err error) {
			present, err = p.imagePresent(ctx, ref)
			return err
		})
		if err != nil {
			return imageProvenance{}, fmt.Errorf("could not determine whether %s is present locally: %w", ref, err)
		}
		if present {
			return imageProvenance{}, nil
		}
		return imageProvenance{}, fmt.Errorf("%w: %s", ErrCachedImageMissing, ref)
	}

	remoteDigest := p.digestResolver.Remote(ctx, ref)

	// Cap ImageInspect with a timeout. Older Docker Desktop versions
	// could block indefinitely on remote registry references — the timeout
	// treats that as "unknown local state" and lets the pull path decide.
	// Offline, that pull fails although the image is here, so the cap must
	// outlast a busy daemon.
	inspectCtx, cancel := context.WithTimeout(ctx, localImageInspectTimeout)
	defer cancel()
	inspect, inspectErr := p.client.ImageInspect(inspectCtx, ref)
	localPresent := inspectErr == nil
	if localPresent && remoteDigest != "" && dockerutil.RepoDigestsContain(inspect.RepoDigests, remoteDigest) {
		// Verified WITHOUT a pull: the registry just told us the digest and the
		// local copy carries it. That is the same guarantee a digest-addressed
		// pull would give, so it is reported as verified rather than downgraded
		// for not having transferred any bytes.
		return imageProvenance{Digest: remoteDigest, Verified: true}, nil
	}
	if localPresent && remoteDigest == "" {
		// Offline or auth-gated registry; trust local presence. This is a
		// fail-open: if the digest lookup is *permanently* broken (wedged
		// credential helper, blocked egress) the user stays pinned to whatever
		// they pulled last, forever, with no other signal. Warn, don't Debug.
		//
		// This is ALSO the branch every air-gapped install takes, which is
		// what makes the fail-closed decision further down affordable — see
		// the long comment there.
		localDigest := dockerutil.LocalRepoDigest(inspect.RepoDigests, ref)
		p.logger.Warn("runtime image freshness unknown; keeping the local copy without pulling — it may be stale. Check registry reachability and your Docker credential helper (~/.docker/config.json credsStore)",
			"ref", ref, "local_digest", localDigest)
		// Digest known, but read off local disk rather than confirmed against
		// the registry this start — Verified stays false.
		return imageProvenance{Digest: localDigest}, nil
	}

	// Pin the pull to the digest we just resolved. The tag is what FINDS the
	// image; the digest is what we fetch. Between the HEAD above and this
	// pull, `docker push :latest` — by an attacker who reached the registry,
	// or by a teammate who did not know a fleet was mid-start — silently
	// changes which binary every agent in the fleet executes. Pinning makes
	// that window unexploitable: the daemon either gets the manifest we
	// verified or fails.
	//
	// PinnedRef degrades to the original ref (ok=false) rather than erroring,
	// because "we could not pin" must not become "the run does not start".
	// The caller records `pinned` alongside the digest so an unpinned pull is
	// visible in the audit trail rather than indistinguishable from a pinned
	// one.
	pullRef, pinned := dockerutil.PinnedRef(ref, remoteDigest)

	action := "pulling agent runtime image"
	if localPresent {
		action = "local runtime image stale, re-pulling"
	}
	p.logger.Info(action, "image", ref, "pull_ref", pullRef, "pinned", pinned, "remote_digest", remoteDigest)
	reader, err := p.client.ImagePull(ctx, pullRef, client.ImagePullOptions{})
	if err != nil {
		if localPresent {
			// THE DECISION (#1825). Until this change this whole branch was a
			// Warn and a `return nil`: a failed pull silently ran whatever was
			// on disk, for the image that executes agent code with the user's
			// credentials mounted. Three options were on the table.
			//
			// (a) Keep failing open. Rejected. Note WHICH state this branch
			//     represents: we only get here with localPresent==true after
			//     the two early returns above have already excluded both
			//     "local matches remote" and "remote digest unknown". So
			//     reaching this line means the HEAD SUCCEEDED and the local
			//     RepoDigests did NOT contain the answer. That is not "the
			//     copy might be stale" — it is proof that the local image is a
			//     different manifest than the tag now names. Running it is
			//     knowingly executing the wrong image, and (now that we
			//     journal the digest) writing an audit row for a run that
			//     silently disagrees with the fleet's other hosts.
			//
			// (b) Fail closed, no escape hatch. Rejected on availability. A
			//     registry can answer a HEAD and still refuse the blob pull:
			//     Docker Hub's anonymous rate limit (429) is the everyday
			//     case, a transient 5xx or a mid-pull TLS reset are the
			//     others. Hard-stopping every agent run in a fleet because a
			//     public registry is throttling is a worse outage than the
			//     risk it removes, and self-hosters cannot page us about it.
			//
			// (c) Fail closed by default, with a documented host-wide opt-out.
			//     Chosen. The default is the secure one and the operator who
			//     needs availability more than integrity says so explicitly,
			//     once, in their environment — a decision that is visible in
			//     their deployment config instead of buried in our source.
			//
			// The air-gap objection does not survive contact with the control
			// flow: an air-gapped host cannot reach the registry at all, so
			// its HEAD returns "" and it exits at the `remoteDigest == ""`
			// branch above, never reaching this line. Failing closed here
			// costs offline installs nothing.
			return p.resolveStaleImageDrift(staleImageDrift{
				ref:            ref,
				localDigest:    dockerutil.LocalRepoDigest(inspect.RepoDigests, ref),
				expectedDigest: remoteDigest,
				happened:       "the registry pull failed",
				remedy:         "re-run once the registry accepts the pull again (a rate limit clears on its own)",
				cause:          err,
			})
		}
		return imageProvenance{}, fmt.Errorf("pull image %s: %w", pullRef, err)
	}
	defer reader.Close()
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return imageProvenance{}, fmt.Errorf("drain pull stream for %s: %w", pullRef, err)
	}
	p.logger.Info("agent runtime image pulled", "image", ref, "digest", remoteDigest, "pinned", pinned)

	// Restore the local tag. `docker pull repo@sha256:…` fetches the manifest
	// but does NOT create a `repo:tag` entry in the local image store, and
	// EVERYTHING downstream of here still addresses the image by tag:
	// fixBindMountOwnership's init container, buildCrewContainerConfig,
	// ContainerCreate, and the drift check in reconcileExistingContainer that
	// compares inspect.Config.Image against the desired tag. Pinning the pull
	// without this left the image on disk but unnamed, and the next daemon call
	// failed with "No such image: alpine:latest".
	//
	// This does NOT reopen the window pinning closed. The bytes were fetched by
	// digest, from the manifest we verified; the tag we create afterwards is a
	// LOCAL alias, written by us, pointing at those exact bytes. A registry that
	// repoints the remote tag a millisecond later cannot affect it. What we have
	// bought is the guarantee that `ref` on this host now means the manifest we
	// checked — which is strictly stronger than what a tag pull gave us.
	//
	// Skipped when `ref` was ALREADY digest-addressed (an operator who wrote
	// `image: repo@sha256:…` into a crew manifest): there is no tag to restore,
	// and Docker refuses to create one from a digest reference. Checked with
	// IsDigestRef rather than `pullRef != ref`, because normalization makes
	// those differ as strings — "alpine@sha256:…" pins to
	// "index.docker.io/library/alpine@sha256:…" — and the string comparison
	// would warn on every start for the users doing the most correct thing.
	//
	// Best-effort ONLY in the case it was written for: `ref` was absent locally,
	// so a tagging failure leaves the image present but unnamed, and the
	// caller's own ImageInspect is the honest place for that to surface — with
	// the real daemon error rather than one invented here.
	//
	// That rationale does not survive a stale copy of the tag already being on
	// disk. Then the failed re-tag leaves it pointing at the OLD manifest,
	// nothing downstream errors, and the run is journalled under a digest it did
	// not execute (#2006) and starts an image the registry contradicts (#2019).
	// So the outcome below is never taken on trust when the re-tag failed: the
	// tag is read back off disk, and the stale answer is refused rather than
	// merely recorded.
	var retagErr error
	if pinned && !dockerutil.IsDigestRef(ref) {
		if _, tagErr := p.client.ImageTag(ctx, client.ImageTagOptions{Source: pullRef, Target: ref}); tagErr != nil {
			retagErr = tagErr
			p.logger.Warn("pulled by digest but could not restore the local tag; downstream lookups by tag may fail",
				"image", ref, "pull_ref", pullRef, "error", tagErr)
		}
	}

	if remoteDigest != "" {
		if retagErr == nil {
			return imageProvenance{Digest: remoteDigest, Verified: pinned}, nil
		}
		// The re-tag failed, so we no longer know that `ref` names the manifest
		// we just fetched. Ask the daemon instead of assuming, on a FRESH
		// timeout — inspectCtx above was bounded before the pull and is long
		// expired by now.
		postCtx, postCancel := context.WithTimeout(ctx, localImageInspectTimeout)
		defer postCancel()
		post, postErr := p.client.ImageInspect(postCtx, ref)
		if postErr != nil {
			// A 404 is an ANSWER: nothing on this host answers to the tag, so
			// there is no stale image to run and the pulled one is merely
			// unnamed — the case the best-effort comment above describes.
			// Record nothing and let the caller's own daemon call fail with the
			// real error; this path does not get to stop a fleet.
			//
			// Any other error is not an answer, it is a failure to look, and
			// reading it as "absent" would wave through the very state the
			// branch below refuses. So fall back on what was already proved
			// BEFORE the pull: reaching the pull with localPresent means the
			// registry HEAD succeeded and the local copy did not carry its
			// answer, and the re-tag that would have fixed that just failed.
			// The pre-pull inspect is therefore still the best evidence of what
			// `ref` names, and it says stale. Refusing here rests on that proof,
			// not on the unknown — an unreadable daemon is not a licence to
			// start a container we cannot vouch for.
			if !cerrdefs.IsNotFound(postErr) && localPresent {
				return p.resolveStaleImageDrift(staleImageDrift{
					ref:            ref,
					localDigest:    dockerutil.LocalRepoDigest(inspect.RepoDigests, ref),
					expectedDigest: remoteDigest,
					happened:       "the local tag could not be moved onto the pulled manifest, and re-reading the tag afterwards failed too",
					remedy:         "the pulled manifest is already on disk, name it with `docker tag " + pullRef + " " + ref + "` once the daemon answers again",
					cause:          fmt.Errorf("re-tag: %w; read-back: %w", retagErr, postErr),
				})
			}
			return imageProvenance{}, nil
		}
		if dockerutil.RepoDigestsContain(post.RepoDigests, remoteDigest) {
			// The tag already resolved to the pulled manifest (the daemon named
			// it for us, or a concurrent start won the race). Same guarantee the
			// re-tag was there to create.
			return imageProvenance{Digest: remoteDigest, Verified: true}, nil
		}
		// The tag resolves to a DIFFERENT manifest than we pulled — the stale
		// local copy survived, and every downstream caller addresses the image
		// by tag, so ContainerCreate would start the old one.
		//
		// That is bit-for-bit the state the pull-failure branch above refuses
		// to run: the registry answered, and what `ref` resolves to is provably
		// not what it names. Until #2019 these two routes disagreed — one
		// stopped the fleet, the other logged an Error and started the wrong
		// image anyway — which made the guarantee depend on which internal path
		// a host happened to take. Both now go through the one decision below.
		//
		// This route is the more recoverable of the two: the manifest we wanted
		// is already on disk, it merely has no name, so the remedy names it.
		return p.resolveStaleImageDrift(staleImageDrift{
			ref:            ref,
			localDigest:    dockerutil.LocalRepoDigest(post.RepoDigests, ref),
			expectedDigest: remoteDigest,
			happened:       "the pull succeeded but the local tag could not be moved onto the pulled manifest",
			remedy:         "the pulled manifest is already on disk, name it with `docker tag " + pullRef + " " + ref + "`, or re-run once the daemon accepts the re-tag",
			cause:          retagErr,
		})
	}
	// Unpinned pull (registry digest was never resolvable but the image was
	// also absent locally). Read back what the daemon actually landed so the
	// audit record is derived from disk rather than from an assumption.
	postCtx, postCancel := context.WithTimeout(ctx, dockerutil.DefaultHeadTimeout)
	defer postCancel()
	post, postErr := p.client.ImageInspect(postCtx, ref)
	if postErr != nil {
		return imageProvenance{}, nil
	}
	return imageProvenance{Digest: dockerutil.LocalRepoDigest(post.RepoDigests, ref)}, nil
}

// staleImageDrift describes a host that holds PROOF the runtime image it is
// about to start is not the one its tag names: the registry answered with
// expectedDigest, and `ref` resolves locally to localDigest instead.
//
// It exists so the two routes into that state cannot answer it differently.
// Only the two site-specific strings vary — how the host got here, and what
// fixes it properly — because those are the two things an operator reading the
// error actually needs and they genuinely differ between the routes.
type staleImageDrift struct {
	ref            string // the tag the crew is configured to run
	localDigest    string // what `ref` resolves to on this host — what would execute
	expectedDigest string // what the registry says `ref` names
	happened       string // lowercase clause: how the host reached this state
	remedy         string // lowercase clause: what fixes it PROPERLY, i.e. not the opt-out
	cause          error  // the daemon error behind `happened`; wrapped, may be nil
}

// resolveStaleImageDrift applies the fail-closed decision documented at the
// pull-failure branch of ensureImage to whichever route reached it.
//
// #1825 introduced it for a failed pull. #2006 established that a failed re-tag
// over a surviving stale tag reaches the identical end state, and #2019 made
// that route refuse too — through this function rather than a second copy of
// the same policy, so a third route cannot quietly grow a third answer.
//
// Two invariants a future caller must not break:
//
//   - The refusal is the DEFAULT and the opt-out is host-wide and explicit; see
//     staleImageEscapeHatchEnv for why it exists at all.
//   - The escape hatch relaxes EXECUTION, never the audit record. Opting out
//     still journals the local digest with Verified false, because that is what
//     runs. Reporting expectedDigest to buy a tidier audit row would put a
//     falsehood into a tamper-evident log — strictly worse than recording
//     nothing.
func (p *Provider) resolveStaleImageDrift(d staleImageDrift) (imageProvenance, error) {
	logArgs := []any{"image", d.ref, "local_digest", d.localDigest, "expected_digest", d.expectedDigest, "reason", d.happened}
	if d.cause != nil {
		logArgs = append(logArgs, "error", d.cause)
	}
	if staleRuntimeImageAllowed() {
		p.logger.Warn("proceeding with the local copy because "+staleImageEscapeHatchEnv+" is set — this crew is running a KNOWN-STALE image", logArgs...)
		return imageProvenance{Digest: d.localDigest}, nil
	}
	p.logger.Error("the local runtime image is provably stale; refusing to start the container", logArgs...)

	// One %w so the daemon error stays in the chain for callers that unwrap it,
	// and so `happened` reads as the cause it is.
	reason := errors.New(d.happened)
	if d.cause != nil {
		reason = fmt.Errorf("%s: %w", d.happened, d.cause)
	}
	return imageProvenance{}, fmt.Errorf(
		"runtime image %s is known-stale: %w; %s resolves to %s on this host while the registry names %s; refusing to start a crew on an image the registry contradicts — %s, or set %s=1 to accept the stale copy host-wide",
		d.ref, reason, d.ref, orNone(d.localDigest), d.expectedDigest, d.remedy, staleImageEscapeHatchEnv)
}

// staleRuntimeImageAllowed reports whether the operator has opted out of the
// fail-closed stale-image decision. Read per call rather than cached at
// construction so an operator being rate-limited right now can set it and
// restart the daemon without a rebuild — and so tests can flip it with
// t.Setenv.
func staleRuntimeImageAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(staleImageEscapeHatchEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// orNone renders an empty digest as a readable token inside an error message.
// A locally-built or squashed image legitimately has no RepoDigests, and
// "local copy is  but the tag" reads like a formatting bug.
func orNone(s string) string {
	if s == "" {
		return "(no registry digest)"
	}
	return s
}

// crewResourceName builds a globally-unique, Docker-safe name for a crew's
// container or named volumes.
//
// Audit finding C1 (CRITICAL): a single crewshipd daemon serves many
// workspaces, but crew slug is unique only per workspace
// (crews UNIQUE(workspace_id, slug)). Keying container + home/tools volume
// names on the slug alone made two tenants with an identically-named crew
// (e.g. "backend") resolve to the SAME container and the SAME persistent
// home/tools volumes — cross-tenant read of ~/.ssh, /secrets and /workspace,
// or cross-tenant DoS. The crew id is a globally-unique CUID (the same value
// used to scope the per-crew bind mounts under OutputBasePath), so folding it
// into the name disambiguates tenants. The slug is kept as a human-readable
// segment for operators; the id is the part that guarantees uniqueness.
//
// Components are validated upstream (EnsureCrewRuntime runs both id and slug
// through safepath.ValidateComponent before any name is built), so the result
// only ever contains DNS/Docker-safe characters. Empty segments are dropped so
// callers that pass only an id (slug unset) still get a stable name.
func (p *Provider) crewResourceName(kind, id, slug string) string {
	parts := []string{p.namePrefix(), kind}
	if slug != "" {
		parts = append(parts, slug)
	}
	if id != "" {
		parts = append(parts, id)
	}
	return strings.Join(parts, "-")
}

// namePrefix returns the configured container/volume name prefix
// (Config.ContainerPrefix), falling back to the "crewship" default when
// unset.
func (p *Provider) namePrefix() string {
	if p.cfg.ContainerPrefix != "" {
		return p.cfg.ContainerPrefix
	}
	return "crewship"
}

// CrewContainerName returns the container name for a crew. It incorporates the
// globally-unique crew id (not the per-workspace slug alone) to prevent
// cross-tenant container collisions — see crewResourceName / audit C1.
func (p *Provider) CrewContainerName(id, slug string) string {
	return p.crewResourceName("team", id, slug)
}

// homeVolumeName returns the Docker named volume name for a crew's persistent
// home directory, namespaced by crew id (audit C1).
func (p *Provider) homeVolumeName(id, slug string) string {
	return p.crewResourceName("home", id, slug)
}

// toolsVolumeName returns the Docker named volume name for a crew's persistent
// tools directory, namespaced by crew id (audit C1).
func (p *Provider) toolsVolumeName(id, slug string) string {
	return p.crewResourceName("tools", id, slug)
}

// secretsTmpfsSpec is the HostConfig.Tmpfs option string for /secrets.
// The size=16m cap: credential files are a handful of tokens/keys/certs
// per agent — 16 MiB is orders of magnitude more than any legitimate crew
// needs while still bounding a runaway writer (tmpfs pages count against
// container memory).
//
// Deliberately NOT a host bind: the orchestrator writes cleartext SSH keys,
// passwords and tokens under /secrets/<agent-slug>/ at every run setup
// (internal/orchestrator/exec_sidecar.go writeCredentialFiles), and a bind
// mount persisted those bytes on the host disk — surviving reboots and
// leaking into anything that archives OutputBasePath. Nothing reads /secrets
// across container recreation (files are unconditionally rewritten each run),
// so an in-memory mount loses nothing and guarantees secrets die with the
// container.
//
// Ownership: tmpfs defaults to root:root, but the container runs as UID 1001
// with CapDrop=ALL — root-without-CAP_DAC_OVERRIDE can't fix perms up later
// and the per-run `mkdir -p /secrets/<slug>` execs as 1001. uid/gid mount
// options hand the mount root to the agent UID at mount time.
//
// This MUST ride HostConfig.Tmpfs (the --tmpfs path), NOT the Mounts API:
// the daemon rejects uid/gid inside mount.TmpfsOptions.Options with
// `invalid mount config for type "tmpfs": invalid option: uid` (reproduced
// live on Engine 29.3.0 — container create failed for every crew), while
// the option-string path accepts and applies them. Should a daemon ever
// drop the options and leave the mount root-owned, the orchestrator ABORTS
// any run carrying file-mounted credentials (orchestrator_run.go
// mkdir-preflight / writeCredentialFiles failure paths) instead of starting
// the agent with zero credentials or persisting secrets anywhere.
const secretsTmpfsSpec = "rw,noexec,nosuid,size=16m,mode=0700,uid=1001,gid=1001"

// secretsTmpfsSpecPodman is the same mount for Podman, which rejects the uid
// and gid directives outright — in BOTH the option-string path and the Mounts
// API, i.e. everywhere Docker offers a way to express them:
//
//	container create: unknown mount option "uid=1001": invalid mount option
//
// Measured, not inferred: podman 4.9.3 on ubuntu-latest (rootful and rootless)
// and podman 6.0.2 on applehv/macOS 26 refuse identically. Two majors apart,
// two hosts, two privilege modes. Every crew container failed at CREATE, so
// Crewship did not work on Podman at all — on a runtime the README, PRIVACY.md
// and `crewship doctor` all advertise (#1672).
//
// Dropping the two directives is not on its own a fix. A tmpfs is mounted by
// the kernel as root:root, the crew container runs as uid 1001, and CapDrop:
// ALL leaves no exec — not even one asking for user 0 — with CAP_CHOWN to
// correct it afterwards. Measured on podman 6.0.2, same container, three specs:
//
//	mode=0700,uid=1001,gid=1001 → create refused
//	mode=0700                   → mounts root:root, agent write DENIED
//	mode=1777                   → mounts root:root, agent write OK, size honoured
//
// So the mount root is either agent-writable at 1777 or it is useless, and the
// 0700 variant is the worst of the three: it creates cleanly and then fails
// every credential-bearing run one layer later, at the mkdir preflight, where
// the cause is far harder to see.
//
// The Apple provider reached this exact conclusion independently for the same
// underlying reason — its CLI has no uid/gid mount directive either — and its
// secretsMountSpec has carried mode=1777 since it shipped
// (apple_create_args.go). Docker is the outlier that can do better, and keeps
// doing better; it is not the baseline the other two failed to meet.
//
// What 1777 costs, precisely. With one shared agent uid the practical delta is
// small: every agent already runs as 1001 and could already read a 0700 mount
// root owned by 1001. What changes is that the sidecar uid (1002) can now LIST
// /secrets and see agent slugs. It still cannot read a credential —
// writeCredentialFiles chmods each per-agent directory to 0700 and each file to
// 0400/0600 as uid 1001, so the secrets themselves keep Docker's protection —
// and the sticky bit stops one uid unlinking another's directory. Closing the
// remainder needs a directive Podman's compat API does not have.
const secretsTmpfsSpecPodman = "rw,noexec,nosuid,size=16m,mode=1777"

// secretsTmpfsSpecFor picks the /secrets mount spec for the detected runtime.
//
// Unknown runtimes get Docker's spec deliberately. It is the stronger of the
// two, everything reaching this code answered a Docker-API socket, and a
// runtime that turns out to share Podman's restriction fails loudly at create
// with the message quoted above — a far better outcome than quietly handing
// every runtime the weaker mount root on the chance that one of them needs it.
func secretsTmpfsSpecFor(runtime string) string {
	if strings.EqualFold(strings.TrimSpace(runtime), "podman") {
		return secretsTmpfsSpecPodman
	}
	return secretsTmpfsSpec
}

// tmpfsOption returns the value of one directive in a HostConfig.Tmpfs option
// string ("mode" out of "rw,noexec,size=16m,mode=1777"), or "" when absent.
func tmpfsOption(spec, name string) string {
	for _, part := range strings.Split(spec, ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), name+"="); ok {
			return v
		}
	}
	return ""
}

// parseOctalMode parses a mount mode directive as octal, with or without a
// leading zero, so callers can assert what a mode MEANS (world-writable, sticky)
// rather than string-matching a value a wrong-but-similar one could imitate.
func parseOctalMode(mode string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(mode), 8, 32)
}

// Supplementary groups handed to the crew container via HostConfig.GroupAdd.
//
// Why this is the only lever that works: the crew container runs as
// `User: "1001:1001"`, and moby's GetExecUser only populates Sgids when the
// group half of that string is absent — so the colon form we use (and cannot
// change here without a much wider blast radius) delivers ZERO supplementary
// groups. Verified live on dev1, 2026-08-01:
//
//	$ id
//	uid=1001(agent) gid=1001(agent) groups=1001(agent)
//
// HostConfig.GroupAdd sidesteps that entirely: moby's execSetPlatformOpt →
// getUser() appends GetAdditionalGroupsPath(HostConfig.GroupAdd, …) to
// AdditionalGids, so groups set at container create apply to every subsequent
// `docker exec` — which is how every agent actually runs. Bare numeric GIDs
// are accepted and need no /etc/group entry in the image.
const (
	// crewGroupGID is the group that owns the crew's bind mounts
	// (buildChownInitCmd does `chown -R 1001:1001`). It is also the exec
	// user's primary gid today, so listing it here is belt-and-braces —
	// it keeps crew-group access if the primary gid ever moves (e.g. the
	// per-agent uid work). There is no per-crew gid allocation in the
	// product yet; when there is, this is the constant it replaces.
	crewGroupGID = "1001"
	// sidecarGroupGID is the sidecar's group. The .memory subtrees are
	// chgrp'd to it and made setgid 2775 (buildChownInitCmd), so the agent
	// needs it as a supplementary group to participate in crew-shared
	// memory at all.
	sidecarGroupGID = "1002"
)

// crewStopTimeoutSeconds is the grace period baked into the container so a
// plain `docker stop`, a daemon shutdown, or a restart-policy stop all give
// PID 1 the same window StopCrewRuntime passes explicitly. Docker's default is
// 10 s, which is short for a container that may be flushing an agent run.
const crewStopTimeoutSeconds = 30

// idleCrewStopTimeoutSeconds is the grace period for a runtime the controller
// has just confirmed idle while holding the crew's gate exclusively: no agent
// run is in flight and none can start, so there is no run to flush. It stays
// at Docker's own default rather than zero so background processes still get
// a normal SIGTERM window. Where the runtime cannot deliver SIGTERM at all
// (rootful Podman under Debian's AppArmor profile denies podman-init's
// forwarding), every stop runs to the full timeout, and the 30 s window held a
// chat behind a rebuild for half a minute.
const idleCrewStopTimeoutSeconds = 10

// crewShmSizeBytes is the CEILING for /dev/shm. Docker's default is 64 MB
// (verified live on dev1), which is below what Chromium needs for its renderer
// shared memory — headless Chrome/Playwright aborts with "Target closed"/bus
// errors on it, and this repo ships Playwright. 1 GiB is the widely used
// remediation. See crewTmpfsSizes for when a crew actually gets it.
const crewShmSizeBytes int64 = 1024 * 1024 * 1024

// crewTmpTmpfsBytes is the CEILING for the /tmp tmpfs — enough for build
// artefacts and unpacked archives, which is what agent toolchains put there.
// Anything larger belongs on /workspace or /output, which are disk-backed
// binds and cost no RAM at all.
const crewTmpTmpfsBytes int64 = 500 * 1024 * 1024

// crewTmpfsMemoryDivisor caps the COMBINED /dev/shm + /tmp allowance at 1/4 of
// the crew's memory limit. See crewTmpfsSizes.
const crewTmpfsMemoryDivisor int64 = 4

// crewTmpfsShmShareNum / crewTmpfsShmShareDen split that allowance: /dev/shm
// takes two thirds, /tmp the remainder. /dev/shm gets the larger share because
// it is the one Docker's default gets wrong for our workloads (64 MB vs
// Chromium's needs) and because a process cannot spill out of it, whereas a
// toolchain that outgrows /tmp can be pointed at the disk-backed binds.
const (
	crewTmpfsShmShareNum int64 = 2
	crewTmpfsShmShareDen int64 = 3
)

// crewTmpfsFloorBytes stops the derivation from emitting 0 for an absurdly
// small crew. Zero is not "no tmpfs": HostConfig.ShmSize 0 means "use the
// daemon default" (64 MB) and `size=0` on a tmpfs mount means "unlimited, up
// to half of RAM" — both the opposite of what a 6 MiB crew should get.
const crewTmpfsFloorBytes int64 = 1024 * 1024

// crewTmpfsSizes derives the /dev/shm and /tmp tmpfs sizes for a crew with the
// given memory limit, returning bytes.
//
// Why these are derived rather than constant (#1636). /dev/shm and /tmp are
// both tmpfs, i.e. shmem, and shmem pages are charged to the container's
// memory cgroup as they are touched. Swap is off for crew containers
// (MemorySwap == Memory, MemorySwappiness 0 — see buildCrewContainerConfig),
// and unlike ordinary page cache, shmem cannot be reclaimed without swap. So
// every byte written into /dev/shm or /tmp is permanently subtracted from the
// crew's usable memory until something deletes it.
//
// The three settings previously did not know about each other, and the
// arithmetic was bad on the default crew: 4096 MiB limit, 1024 MiB of
// /dev/shm and 500 MiB of /tmp left 2572 MiB for the workload, and the
// workload the shm ceiling was raised FOR — Playwright — routinely fills
// several hundred MiB of /dev/shm plus build output in /tmp. Before swap was
// disabled the same container had an equal amount of swap behind it, so the
// identical run completed; afterwards it OOM-kills and the operator sees only
// state="error".
//
// The rule: the two caps together may claim at most a quarter of the memory
// limit, leaving three quarters to the processes. Within that quarter
// /dev/shm takes two thirds and /tmp the rest, and neither exceeds its own
// ceiling. Worked through:
//
//	  6 MiB   shm   1 MiB   tmp   1 MiB    (both at the floor)
//	1024 MiB  shm 170 MiB   tmp  85 MiB
//	4096 MiB  shm 682 MiB   tmp 341 MiB    (the product default)
//	8192 MiB  shm   1 GiB   tmp 500 MiB    (both ceilings bind)
//
// So a crew reaches the full 1 GiB /dev/shm at ~6 GiB of memory and above,
// and the default 4 GiB crew gets 682 MiB — still an order of magnitude over
// Docker's 64 MB default and comfortably over the ~256 MiB where Chromium
// starts failing, while returning 342 MiB of headroom to the workload.
//
// /secrets is deliberately outside this budget: it is a fixed 16 MiB
// (secretsTmpfsSpec), holds a handful of credential files, and shrinking it
// would trade a security-critical mount against a memory concern it does not
// meaningfully contribute to. Note the floors mean a crew configured near the
// 6 MiB API minimum (crews_create.go) is over-committed by /secrets alone —
// such a crew cannot run an agent regardless, and the floors keep the
// derivation honest rather than silently handing it the daemon defaults.
func crewTmpfsSizes(memoryBytes int64) (shm, tmp int64) {
	budget := memoryBytes / crewTmpfsMemoryDivisor
	shm = clampInt64(budget*crewTmpfsShmShareNum/crewTmpfsShmShareDen, crewTmpfsFloorBytes, crewShmSizeBytes)
	// The remainder, not a second fraction: when /dev/shm is held at its
	// ceiling the leftover budget goes to /tmp rather than being lost.
	tmp = clampInt64(budget-shm, crewTmpfsFloorBytes, crewTmpTmpfsBytes)
	return shm, tmp
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// crewInitAlways is the addressable `true` behind HostConfig.Init. Taking its
// address is safe because nothing writes it.
var crewInitAlways = true

// crewUlimits returns the per-process rlimits for everything in the crew
// container. Without them the container inherits containerd's service limits:
// LimitNOFILE=1048576, LimitNPROC=infinity and — the dangerous one —
// LimitCORE=infinity.
//
//	core   0/0     The exec CWD is /output/<slug>, a HOST-PERSISTENT bind. An
//	               unlimited core dump from a crashing agent lands there and
//	               contains every credential in the exec environment, which
//	               defeats the whole point of /secrets being a tmpfs
//	               (secretsTmpfsSpec above). Hard 0 so nothing inside the
//	               container can raise it back. This is the one that matters.
//	nofile 8192/65536
//	               Generous for a Node/Python toolchain plus watchers (a busy
//	               dev server sits in the low thousands) while still bounding
//	               a descriptor leak. Also avoids the well-known pathology
//	               where a 1M soft limit makes anything that loops to
//	               RLIMIT_NOFILE on fork (older shells, some Python libs)
//	               burn seconds per exec.
//	nproc  4096/4096
//	               A backstop, not the real cap: RLIMIT_NPROC is enforced per
//	               real uid and is NOT namespaced, so every crew container
//	               running as uid 1001 shares one budget on the host. The
//	               binding per-container limit is PidsLimit (200). Kept high
//	               enough that N co-resident crews cannot starve each other,
//	               low enough to stop a fork bomb from reaching the host's
//	               global thread-max.
//	fsize  4 GiB   A single file bigger than this on /output or /crew is a
//	               runaway log or a stuck writer filling the host disk, not
//	               legitimate agent output. Exceeding it raises SIGXFSZ in the
//	               writer rather than taking the host's filesystem down.
//
// Returned as a fresh slice per call: the elements are pointers that end up on
// a HostConfig, and a shared backing array would let any future mutation of one
// container's limits reach every other crew's.
func crewUlimits() []*container.Ulimit {
	return []*container.Ulimit{
		{Name: "core", Soft: 0, Hard: 0},
		{Name: "nofile", Soft: 8192, Hard: 65536},
		{Name: "nproc", Soft: 4096, Hard: 4096},
		{Name: "fsize", Soft: 4 << 30, Hard: 4 << 30},
	}
}

// crewDefaultEnv are environment defaults applied to the crew container only
// when the image / devcontainer containerEnv has not already set the key.
//
// LANG: without a UTF-8 locale the container runs under POSIX/C, where
// non-ASCII filenames and agent output get mangled on the way through tools
// that respect the locale. C.UTF-8 is present on every glibc base we support
// and needs no locale generation.
//
// TZ: unset leaves the container on whatever the base image shipped, so agent
// timestamps disagree with the server's. UTC matches how crewshipd stores
// time; a crew that wants local time sets TZ in its devcontainer containerEnv
// and that wins (see applyDefaultEnv).
var crewDefaultEnv = [][2]string{
	{"LANG", "C.UTF-8"},
	{"TZ", "UTC"},
}

// applyDefaultEnv appends KEY=VALUE for each default whose KEY is set neither
// on env (the crew's own vars plus devcontainer containerEnv) nor in imageEnv
// (the image's baked-in ENV). Checking imageEnv matters: a base image that
// declares its own LANG has made a deliberate choice, and a container-level
// entry would silently override it — imageEnv may be nil when the image
// inspect failed, in which case the defaults simply apply.
//
// Append-if-absent rather than prepend-and-let-Docker-dedupe: the daemon's
// last-wins behaviour for duplicate keys is an implementation detail, and a
// container carrying two conflicting LANG entries is confusing in
// `docker inspect` even when it resolves correctly.
func applyDefaultEnv(env []string, imageEnv map[string]string, defaults [][2]string) []string {
	present := make(map[string]bool, len(env)+len(imageEnv))
	for k := range imageEnv {
		present[k] = true
	}
	for _, e := range env {
		if eq := strings.IndexByte(e, '='); eq > 0 {
			present[e[:eq]] = true
		}
	}
	for _, d := range defaults {
		if !present[d[0]] {
			env = append(env, d[0]+"="+d[1])
		}
	}
	return env
}

// agentWritableNoexecTargets are the container paths whose mounts must be
// noexec (see noexecBindMount / #1400). Used both to build the mounts and to
// detect legacy exec-capable binds on reused containers.
var agentWritableNoexecTargets = map[string]bool{
	"/workspace": true,
	"/output":    true,
	"/crew":      true,
}

// legacyWritableBindNeedsNoexec reports whether an existing container mount is
// an agent-writable data path still carried as a plain (exec-allowed) host
// bind — i.e. created before #1400. Such containers must be recreated so the
// bind-backed noexec volume takes over. The current shape mounts these as
// TypeVolume (bind-backed), so only a TypeBind on one of these destinations
// is legacy.
func legacyWritableBindNeedsNoexec(destination string, mountType mount.Type) bool {
	return agentWritableNoexecTargets[destination] && mountType == mount.TypeBind
}

// noexecBindMountOpts is the local-driver "o=" option string applied to the
// agent-writable, host-persistent crew data mounts (/workspace, /output,
// /crew). "bind" is what makes the local driver bind-mount the host `device`
// path (rather than a managed volume dir); noexec blocks execve()-ing any
// payload an agent stages on these volumes and nosuid strips setuid/setgid
// bits.
//
// Why not a plain TypeBind mount: #1400 — /crew is a host directory that
// SURVIVES container removal and is SHARED across every agent in the crew, so
// writable+executable there is a durable, cross-agent code-execution foothold
// (proven live: a marker + probe script staged under /crew/shared reappeared
// on host disk and re-executed after container rebuild). Docker's Mounts-API
// BindOptions has no noexec field, and the local volume driver only honours
// mount options ("o=") when paired with type=none + device=<path> (see
// moby/volume/local mandatoryOpts). A bind-backed local volume is therefore
// the only supported way to get noexec onto a persistent host path here — the
// mount still binds the exact host dir (data persists, still crew-shared),
// just with exec denied.
//
// NOT applied to /opt/crew-tools (agent binaries execute from there — noexec
// would break the runtime), nor to the read-only sidecar/entrypoint binds.
const noexecBindMountOpts = "bind,noexec,nosuid"

// noexecBindMount builds a bind-backed local volume mount that binds hostPath
// at target with noexec,nosuid (see noexecBindMountOpts). Source is left empty
// so Docker provisions an anonymous volume record pointing at the host path;
// removing that record never touches the host data (it's the bind device, not
// managed storage). Ownership labels let cleanup reap unused records even
// when the container was removed with volumes preserved. NoCopy prevents
// copy up — the mount fully replaces the target with the host directory, just
// like the plain bind mount it replaces.
func noexecBindMount(hostPath, target, crewID, instanceID string) mount.Mount {
	return mount.Mount{
		Type:   mount.TypeVolume,
		Target: target,
		VolumeOptions: &mount.VolumeOptions{
			NoCopy: true,
			Labels: map[string]string{
				resourcelifecycle.InstanceLabel: instanceID,
				crewCrewIDLabel:                 crewID,
				crewKindLabel:                   noexecBindVolumeKind,
			},
			DriverConfig: &mount.Driver{
				Name: "local",
				Options: map[string]string{
					"type":   "none",
					"device": hostPath,
					"o":      noexecBindMountOpts,
				},
			},
		},
	}
}

// buildMounts returns the full list of mounts for a crew container, including
// persistent bind mounts and named volumes for home/tools directories.
// /secrets is an in-memory tmpfs (see secretsTmpfsSpec) mounted via
// HostConfig.Tmpfs — never host-backed and never in this list.
//
// Sidecar + entrypoint bind mounts are mandatory: the legacy agent-runtime
// image (which baked them in) was retired, so any user-provided base image
// needs them injected from the host. Returns an error if the config is
// missing either path — the operator should run 'make build:sidecar' or
// set CREWSHIP_SIDECAR_PATH / CREWSHIP_ENTRYPOINT_PATH.
func (p *Provider) buildMounts(id, slug, workspacePath, outputPath, crewPath string) ([]mount.Mount, error) {
	if p.cfg.SidecarBinaryPath == "" {
		return nil, fmt.Errorf("docker provider: SidecarBinaryPath is required (run 'make build:sidecar' or set CREWSHIP_SIDECAR_PATH)")
	}
	if p.cfg.EntrypointPath == "" {
		return nil, fmt.Errorf("docker provider: EntrypointPath is required (run 'make build:sidecar' or set CREWSHIP_ENTRYPOINT_PATH)")
	}
	if p.cfg.agentCLIError != nil {
		return nil, fmt.Errorf("docker provider: native agent CLI staging failed: %w", p.cfg.agentCLIError)
	}
	if p.cfg.RequireAgentCLI && p.cfg.AgentCLIBinaryPath == "" {
		return nil, errors.New("docker provider: packaged crewship-agent-cli is required; reinstall the complete Crewship distribution or build make build:agent-cli")
	}
	if p.cfg.AgentCLIBinaryPath != "" && (p.cfg.agentCLIArtifact == nil || p.cfg.agentCLIArtifact.Path != p.cfg.AgentCLIBinaryPath) {
		return nil, errors.New("docker provider: agent CLI must use a qualified immutable runtime generation")
	}
	if err := verifySidecarIsLinuxELF(p.cfg.SidecarBinaryPath); err != nil {
		return nil, err
	}
	mounts := []mount.Mount{
		noexecBindMount(workspacePath, "/workspace", id, p.cfg.InstanceID),
		noexecBindMount(outputPath, "/output", id, p.cfg.InstanceID),
		noexecBindMount(crewPath, "/crew", id, p.cfg.InstanceID),
	}
	if slug != "" {
		mounts = append(mounts,
			mount.Mount{Type: mount.TypeVolume, Source: p.homeVolumeName(id, slug), Target: "/home/agent"},
			mount.Mount{Type: mount.TypeVolume, Source: p.toolsVolumeName(id, slug), Target: "/opt/crew-tools"},
		)
	}
	mounts = append(mounts,
		mount.Mount{
			Type:     mount.TypeBind,
			Source:   p.cfg.SidecarBinaryPath,
			Target:   "/usr/local/bin/crewship-sidecar",
			ReadOnly: true,
		},
		mount.Mount{
			Type:     mount.TypeBind,
			Source:   p.cfg.EntrypointPath,
			Target:   "/usr/local/bin/entrypoint.sh",
			ReadOnly: true,
		},
	)
	if p.cfg.agentCLIArtifact != nil {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: p.cfg.agentCLIArtifact.Path, Target: agentCLIExecutable, ReadOnly: true})
	}
	if err := p.validateAgentCLIBindSources(mounts); err != nil {
		return nil, err
	}
	return mounts, nil
}

// verifySidecarIsLinuxELF guards against a host sidecar binary that cannot
// exec inside a Linux agent container (#953). Agent containers are always
// Linux, so the bind-mounted sidecar must be an ELF binary regardless of the
// host OS — a darwin (Mach-O) sidecar fails in-container with exit 255, which
// the BYOI sanity check then misdiagnoses as a glibc/musl mismatch. Detect the
// mismatch host-side and say exactly what is wrong.
//
// Unreadable paths are deliberately NOT this guard's problem: existence
// failures keep their existing error paths (Docker's own bind-mount error),
// and turning a transient read error into "wrong format" would mislead.
func verifySidecarIsLinuxELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return nil //nolint:nilerr // existence/permission problems surface via Docker's bind-mount error
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return nil //nolint:nilerr // too short / unreadable — let the container-start path report it
	}
	if magic == [4]byte{0x7f, 'E', 'L', 'F'} {
		return nil
	}
	detected := "an unrecognized binary format"
	switch magic {
	case [4]byte{0xcf, 0xfa, 0xed, 0xfe}, [4]byte{0xce, 0xfa, 0xed, 0xfe},
		[4]byte{0xfe, 0xed, 0xfa, 0xcf}, [4]byte{0xfe, 0xed, 0xfa, 0xce},
		[4]byte{0xca, 0xfe, 0xba, 0xbe}, [4]byte{0xbe, 0xba, 0xfe, 0xca}:
		detected = "a macOS Mach-O binary"
	}
	return fmt.Errorf(
		"docker provider: sidecar at %s is %s, but agent containers are Linux — the sidecar must be a Linux ELF build (#953); reinstall crewship (the release archive bundles the correct Linux sidecar) or point CREWSHIP_SIDECAR_PATH at a GOOS=linux build",
		path, detected,
	)
}

// daemonSharesHostFS reports whether the Docker daemon's storage lives on THIS
// process's filesystem (a native daemon) rather than inside a VM or on a remote
// host. Only then can ensureVolume's self-heal meaningfully os.Stat a volume's
// reported Mountpoint. Detected by probing the daemon's own DockerRootDir:
// reachable (exists, or EACCES = exists-but-root-owned) ⇒ local; ENOENT or an
// Info() failure ⇒ VM-backed/remote, where we must trust VolumeInspect instead.
// This is more reliable than a GOOS check (Docker Desktop on Linux is VM-backed
// too).
// DaemonStorageInfo describes storage reported by the daemon. DockerRootDir
// does not identify the containerd content/snapshot filesystem.
type DaemonStorageInfo struct {
	PodmanSocket    string `json:"-"`
	RootDir         string
	OperatingSystem string
	Driver          string
	DriverStatus    [][2]string
}

// ClassicImageStore identifies file-backed graph drivers for which probing
// DockerRootDir is meaningful. Pool/quota drivers, unknown drivers and containerd
// snapshotters need independent storage measurement and return false.
func (s DaemonStorageInfo) ClassicImageStore() bool {
	for _, status := range s.DriverStatus {
		if status[0] == "driver-type" && status[1] != "" {
			return false
		}
	}
	switch s.Driver {
	// Podman's containers/storage reports its file-backed overlay driver as
	// "overlay", with DockerRootDir set to the store's graph root.
	case "overlay2", "overlay", "aufs", "vfs", "fuse-overlayfs", "windowsfilter":
		return true
	default:
		return false
	}
}

// DaemonStorage keeps daemon API access in the provider package.
func DaemonStorage(ctx context.Context, cli *client.Client) (DaemonStorageInfo, error) {
	if cli == nil {
		return DaemonStorageInfo{}, fmt.Errorf("docker: no client")
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return DaemonStorageInfo{}, err
	}
	var socket string
	if info.Info.Driver == "overlay" && dockerutil.LocalPodmanSocket(cli.DaemonHost()) {
		socket = cli.DaemonHost()
	}
	return DaemonStorageInfo{PodmanSocket: socket, RootDir: info.Info.DockerRootDir, OperatingSystem: info.Info.OperatingSystem,
		Driver: info.Info.Driver, DriverStatus: info.Info.DriverStatus}, nil
}

// DaemonStorageAt asks the daemon at host, a DetectResult's Host, where it
// keeps its storage.
func DaemonStorageAt(ctx context.Context, host string) (DaemonStorageInfo, error) {
	cli, err := client.New(client.WithHost(host))
	if err != nil {
		return DaemonStorageInfo{}, err
	}
	defer cli.Close()
	return DaemonStorage(ctx, cli)
}

func daemonSharesHostFS(ctx context.Context, cli *client.Client) bool {
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil || info.Info.DockerRootDir == "" {
		return false
	}
	if _, statErr := os.Stat(info.Info.DockerRootDir); statErr == nil || !os.IsNotExist(statErr) {
		return true
	}
	return false
}

// detectMountEnvironment reads the daemon's cgroup generation and SELinux
// status. A remote engine may differ from the machine running Crewship.
// Returns "1", "2", or "" — and "" specifically means "could not be
// determined", never a guess. Callers must treat the empty case as "do not send
// cgroup-v1-only fields": a field that is merely useless on v2 costs nothing to
// omit, while sending one that is fatal on v2 (MemorySwappiness, under
// podman/crun) kills every crew on a host we failed to identify.
func detectMountEnvironment(ctx context.Context, cli *client.Client, runtimeName string) (string, bool, error) {
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		if runtimeName == "podman" {
			return "", false, fmt.Errorf("determine Podman SELinux status: %w", err)
		}
		return "", false, nil
	}
	if runtimeName == "podman" && info.Info.SecurityOptions == nil {
		return "", false, errors.New("Podman info did not report security options")
	}
	return strings.TrimSpace(info.Info.CgroupVersion), slices.Contains(info.Info.SecurityOptions, "name=selinux"), nil
}

// ensureVolume creates a Docker named volume if it doesn't already
// exist. If Docker's metadata claims the volume exists but its on-disk
// Mountpoint is missing (e.g. operator wiped /var/lib/docker/volumes/X
// while the daemon kept the metadata, or a partial-cleanup race),
// ContainerCreate later fails with "failed to populate volume: error
// evaluating symlinks from mount source …: no such file or directory"
// and VolumeCreate is a no-op because Docker thinks it's fine. Detect
// that state by inspecting the Mountpoint, force-remove, then recreate.
// (Issue #536.)
func (p *Provider) ensureVolume(ctx context.Context, name string) error {
	return p.ensureVolumeLabeled(ctx, name, nil)
}

// ensureVolumeLabeled is ensureVolume with extra labels stamped on the volume
// at CREATE time. Docker has no API to add labels to an existing volume, so
// these land only on first creation — every code path that needs a volume to
// be findable by label must therefore create it through here, not through a
// bare VolumeCreate.
//
// Labels are how sidecar volumes are matched for teardown (#1732). Matching
// them by name prefix instead is unsafe: crew slugs are DNS-label-shaped and
// may contain hyphens, so a prefix built from one crew's slug can prefix
// another crew's volume name. An exact label match cannot.
func (p *Provider) ensureVolumeLabeled(ctx context.Context, name string, labels map[string]string) error {
	if inspectResult, err := p.client.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); err == nil {
		existing := inspectResult.Volume
		// Docker tracks the volume. Confirm the backing directory
		// actually exists before trusting the metadata — on a healthy
		// host Mountpoint is e.g. /var/lib/docker/volumes/<name>/_data
		// and points at a real directory. If it's gone, this volume
		// will misbehave at next mount; rebuild it before continuing.
		//
		// `os.Stat` from a non-root daemon can return EACCES because
		// /var/lib/docker/volumes is typically root-owned 0700. EACCES
		// means "I can't see inside, but the directory exists" — that's
		// fine, Docker itself can still mount it, so we treat it as
		// healthy. Only ENOENT means the backing _data is genuinely
		// gone and we need to rebuild.
		// On a VM-backed daemon (macOS/Windows; always when not host-local) the
		// daemon-reported Mountpoint is not reachable from this process, so the
		// host-side self-heal can't run — trust the daemon's "exists" and skip
		// it. Without this, every provision would false-positive and recreate.
		if !p.checkVolumeMountpoint {
			return nil
		}
		if existing.Mountpoint != "" {
			if _, statErr := os.Stat(existing.Mountpoint); statErr == nil {
				return nil
			} else if !os.IsNotExist(statErr) {
				// Other stat errors (EACCES, EIO) — assume volume is
				// healthy because we lack the perms to disprove it.
				// Misclassifying a corrupt volume as healthy is the
				// safer error mode here; ContainerCreate will surface
				// the real symptom when the mount actually fails.
				return nil
			}
			p.logger.Warn("docker volume mountpoint missing on disk; recreating",
				"volume", name, "mountpoint", existing.Mountpoint)
			if _, rmErr := p.client.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true}); rmErr != nil {
				return fmt.Errorf("volume remove (mountpoint vanished) %s: %w", name, rmErr)
			}
		}
	}
	_, err := p.client.VolumeCreate(ctx, client.VolumeCreateOptions{
		Name:   name,
		Labels: volumeLabels(labels),
	})
	if err != nil {
		return fmt.Errorf("volume create %s: %w", name, err)
	}
	return nil
}

// volumeLabels merges caller-supplied labels over the mandatory
// managed-by=crewship marker every crewship volume carries.
func volumeLabels(extra map[string]string) map[string]string {
	out := map[string]string{"managed-by": "crewship"}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// ensureCrewPersistentVolumes creates the crew's /home/agent and
// /opt/crew-tools volumes if they are missing and returns their names.
func (p *Provider) ensureCrewPersistentVolumes(ctx context.Context, id, slug string) ([]string, error) {
	if slug == "" {
		return nil, nil
	}
	var names []string
	for _, v := range []struct{ name, kind string }{
		{p.homeVolumeName(id, slug), crewHomeVolumeKind},
		{p.toolsVolumeName(id, slug), crewToolsVolumeKind},
	} {
		if err := p.ensureVolumeLabeled(ctx, v.name, crewPersistentVolumeLabels(id, slug, v.kind, p.cfg.InstanceID)); err != nil {
			return nil, err
		}
		names = append(names, v.name)
	}
	return names, nil
}

// crewPersistentVolumeLabels names the owner of a crew's home or tools volume:
// the installation, the crew id and slug, and which of the two it is.
//
// These are the largest things a crew leaves on disk: a fresh home volume is
// initialised from the image's /home/agent, about 850 MB with the agent CLI.
// Carrying only managed-by=crewship, they could be matched by name alone.
// Every cleanup in this package works from labels (installation reset, the
// bind-volume reaper, sidecar teardown) or from live crews rows, so a volume
// whose crew row was gone, after a database restore or a reset, stayed on
// disk for good: about 150 of them, 54 GB, filled dev1 in nine days. With the
// installation label, an installation reset removes them with the rest of
// its resources, and the crew id lets a reconciler prove which crew one
// belonged to. Docker cannot relabel a volume, so this applies to volumes
// created from now on.
func crewPersistentVolumeLabels(id, slug, kind, instance string) map[string]string {
	return resourcelifecycle.WithInstanceLabel(map[string]string{
		crewKindLabel:   kind,
		crewCrewIDLabel: id,
		crewCrewLabel:   slug,
	}, instance)
}

// RemoveCrewVolumes removes persistent named volumes for a crew (home + tools).
// Names are namespaced by the globally-unique crew id (audit C1) so a tenant
// can only ever target its own volumes.
func (p *Provider) RemoveCrewVolumes(ctx context.Context, id, slug string) error {
	p.clearCarry(id)
	for _, name := range []string{p.homeVolumeName(id, slug), p.toolsVolumeName(id, slug)} {
		if _, err := p.client.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true}); err != nil {
			p.logger.Warn("volume remove failed", "volume", name, "error", err)
		}
	}
	return nil
}

// Exec runs a command inside a container via Docker exec. Returns a reader
// for the combined stdout/stderr stream.
//
// A failure either proves that nothing was started (provider.ErrExecNotStarted)
// or names the exec whose start is unknown (provider.ExecStartUnknownError).
func (p *Provider) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	execID, fence, err := p.createExec(ctx, cfg)
	if err == nil {
		// The last moment at which giving up costs nothing.
		err = ctx.Err()
	}
	if err == nil && cfg.BeforeStart != nil {
		err = cfg.BeforeStart(execID)
	}
	if err != nil {
		// Also when the runtime created the exec and only its answer was lost:
		// nobody else knows that exec, so nobody will ever start it.
		return nil, errors.Join(provider.ErrExecNotStarted, err)
	}

	startCtx, started := finishStart(ctx)
	resp, err := p.client.ExecAttach(startCtx, execID, client.ExecAttachOptions{})
	started()
	if err != nil {
		return nil, &provider.ExecStartUnknownError{ExecID: execID, Err: fmt.Errorf("exec attach: %w", err)}
	}
	if err := p.fenceAfterStart(ctx, fence); err != nil {
		resp.Close()
		return nil, &provider.ExecStartUnknownError{ExecID: execID, Err: err}
	}

	// Stream stdin into the hijacked connection, then half-close so the process
	// sees EOF. Runs in its own goroutine so a large reader cannot block the
	// stdout pump below, and ignores copy errors (a process that exits before
	// draining stdin yields a broken pipe we do not care about).
	if cfg.Stdin != nil {
		go func() {
			_, _ = io.Copy(resp.Conn, cfg.Stdin)
			_ = resp.CloseWrite()
		}()
	}

	pr, pw := io.Pipe()
	go func() {
		defer resp.Close()
		_, err := stdcopy.StdCopy(pw, pw, resp.Reader)
		_ = pw.CloseWithError(err)
	}()

	return &provider.ExecResult{
		ExecID: execID,
		Reader: execReader{PipeReader: pr, conn: resp.Conn},
	}, nil
}

// execStartGrace is how long a start already asked for may still take after its
// caller gave up.
const execStartGrace = 5 * time.Second

// finishStart lets a start that is under way finish when the caller gives up.
// Cutting it off would not take it back, only lose track of the process; a
// process that is known can be stopped. The connection itself outlives ctx.
func finishStart(ctx context.Context) (context.Context, func()) {
	startCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(execStartGrace, cancel) })
	return startCtx, func() {
		stop()
		cancel()
	}
}

// createExec does everything up to the start. It starts nothing.
func (p *Provider) createExec(ctx context.Context, cfg provider.ExecConfig) (string, fencedExec, error) {
	fence, err := p.guardFencedExec(ctx, cfg.ContainerID)
	if err != nil {
		return "", fence, err
	}
	execCfg := client.ExecCreateOptions{
		Cmd:          cfg.Cmd,
		Env:          cfg.Env,
		WorkingDir:   cfg.WorkingDir,
		AttachStdout: true,
		AttachStderr: true,
		User:         cfg.User,
	}
	// Attach stdin only when the caller supplies a reader. Keeping AttachStdin
	// off for the nil case preserves the historic exec behaviour byte-for-byte
	// (the agent prompt path uses this to deliver messages too large to pass as
	// an argv element without tripping the kernel's MAX_ARG_STRLEN limit).
	if cfg.Stdin != nil {
		execCfg.AttachStdin = true
	}
	if execCfg.User == "" {
		// #1158: this used to default straight to a hardcoded "1001:1001",
		// silently running as that constant even for a container whose actual
		// agent user differs (a custom base image, a future uid bump,
		// userns-remap) — contradicting the fail-closed philosophy keeper's
		// /execute path adopted in #1060/PR #1135. Resolve the container's
		// REAL configured user instead, and fail closed (no exec) if it can't
		// be determined or is privileged, rather than defaulting.
		resolvedUser, err := p.ContainerUser(ctx, cfg.ContainerID)
		if err != nil {
			return "", fence, fmt.Errorf("exec: resolve run-as user for container %s: %w", cfg.ContainerID, err)
		}
		if resolvedUser == "" || provider.IsPrivilegedExecUser(resolvedUser) {
			return "", fence, fmt.Errorf("exec: container %s has no safe non-root user configured (resolved %q); refusing to exec without an explicit user", cfg.ContainerID, resolvedUser)
		}
		execCfg.User = resolvedUser
	}

	// #1158: fail closed on empty OR root regardless of how the user arrives.
	// The resolve branch above already validated a *resolved* user; this also
	// catches a caller that passes a privileged user explicitly ("0", "root",
	// "0:0", …), so the "or root" half of the guarantee holds on every path.
	// The narrow exception is cfg.AllowPrivileged — an explicit, auditable
	// opt-in the orchestrator's root-requiring preflight steps set (sidecar
	// kill, dual-writer file pre-create); it is never a default and never
	// reachable from agent/request input.
	if !cfg.AllowPrivileged && provider.IsPrivilegedExecUser(execCfg.User) {
		return "", fence, fmt.Errorf("exec: refusing to run as privileged user %q in container %s", execCfg.User, cfg.ContainerID)
	}
	if err := p.confineExplicitExecUser(ctx, cfg.ContainerID, cfg.User, &execCfg); err != nil {
		return "", fence, fmt.Errorf("exec: %w", err)
	}

	exec, err := p.client.ExecCreate(ctx, cfg.ContainerID, execCfg)
	if err != nil {
		return "", fence, fmt.Errorf("exec create: %w", err)
	}
	return exec.ID, fence, p.fenceBeforeStart(ctx, fence)
}

// execReader is the output of an attached exec. Closing it also closes the
// connection: otherwise the copy above keeps both until the process writes
// again or exits, which a hung process never does. The process itself is not
// stopped by this.
type execReader struct {
	*io.PipeReader
	conn io.Closer
}

func (r execReader) Close() error {
	_ = r.conn.Close()
	return r.PipeReader.Close()
}

// confineExplicitExecUser pins PATH and an absolute command for an exec whose
// caller named a user other than the agent (the sidecar UID, root). An empty
// caller user was resolved to the container's own configured user above,
// which is the agent and keeps the container PATH. See
// dockerutil.ConfineExec for why.
//
// A confined exec into a container whose own environment sets a
// presence-only loader variable is refused: it would exit 0 without running
// (dockerutil.CheckConfinedExecContainerEnv).
func (p *Provider) confineExplicitExecUser(ctx context.Context, containerID, callerUser string, execCfg *client.ExecCreateOptions) error {
	if callerUser == "" {
		return nil
	}
	if !dockerutil.IsAgentExecUser(execCfg.User) {
		if err := p.checkConfinedExecContainerEnv(ctx, containerID); err != nil {
			return err
		}
	}
	cmd, env, err := dockerutil.ConfineExec(execCfg.User, execCfg.Cmd, execCfg.Env)
	if err != nil {
		return err
	}
	execCfg.Cmd, execCfg.Env = cmd, env
	return nil
}

// checkConfinedExecContainerEnv reads the container's configured Env and
// refuses a confined exec into it when a presence-only loader variable is set.
func (p *Provider) checkConfinedExecContainerEnv(ctx context.Context, containerID string) error {
	insp, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container %s before a privileged exec: %w", containerID, err)
	}
	if insp.Container.Config == nil {
		return nil
	}
	return dockerutil.CheckConfinedExecContainerEnv(insp.Container.Config.Env)
}

// Inspect and create by the same immutable identity. A failed inspect leaves
// both the image environment and the intended helper image unverified.
func (p *Provider) privilegedHelperImage(ctx context.Context, image string) (string, []string, error) {
	insp, err := p.client.ImageInspect(ctx, image)
	if err != nil {
		return "", nil, fmt.Errorf("inspect helper image %q: %w", image, err)
	}
	if insp.ID == "" {
		return "", nil, fmt.Errorf("inspect helper image %q: missing image ID", image)
	}
	if insp.Config == nil {
		return "", nil, fmt.Errorf("inspect helper image %q: missing image configuration", image)
	}
	env, err := dockerutil.PrivilegedHelperEnv(insp.Config.Env)
	return insp.ID, env, err
}

// ExecInspect checks if an exec process is still running and returns its exit code.
func (p *Provider) ExecInspect(ctx context.Context, execID string) (bool, int, error) {
	// Moby v0.6.3 flattens an absent or null ExitCode to zero. Read the
	// wire response once, before that distinction is lost. Keep the client's
	// negotiated version, endpoint and socket/TLS dialer.
	host, err := client.ParseHostURL(p.client.DaemonHost())
	if err != nil || execID == "" || execID == "." || execID == ".." || strings.Contains(execID, "/") {
		return false, -1, errors.New("exec inspect: invalid endpoint or id")
	}
	tr := p.inspectTransport
	if tr == nil {
		// Providers built around an explicit WithHost client (host capture
		// and fixtures) do not inherit TLS settings from the environment.
		tr = &http.Transport{DisableKeepAlives: true}
		if err := sockets.ConfigureTransport(tr, host.Scheme, host.Host); err != nil {
			return false, -1, fmt.Errorf("exec inspect: %w", err)
		}
	}
	endpoint := url.URL{Scheme: "http", Host: host.Host, Path: path.Join("/", host.Path, "v"+strings.TrimPrefix(p.client.ClientVersion(), "v"), "exec", execID, "json")}
	if host.Scheme == "unix" || host.Scheme == "npipe" {
		endpoint.Host = client.DummyHost
	}
	if tr.TLSClientConfig != nil || host.Scheme == "https" {
		endpoint.Scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false, -1, fmt.Errorf("exec inspect: %w", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return false, -1, fmt.Errorf("exec inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, -1, fmt.Errorf("exec inspect: %w", cerrdefs.ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return false, -1, fmt.Errorf("exec inspect: HTTP %d", resp.StatusCode)
	}
	var state struct {
		Running  *bool
		ExitCode *int
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return false, -1, fmt.Errorf("exec inspect: %w", err)
	}
	if len(raw) > limit || json.Unmarshal(raw, &state) != nil || state.Running == nil {
		return false, -1, errors.New("exec inspect: invalid process state")
	}
	if *state.Running {
		return true, execRunningExitCode, nil
	}
	if state.ExitCode == nil {
		return false, -1, errors.New("exec inspect: missing terminal exit code")
	}
	return false, *state.ExitCode, nil
}

// ExecPID implements provider.ExecPIDProvider. The moby client already
// decodes the daemon's `GET /exec/{id}/json` Pid field into
// ExecInspectResult.PID (see container_exec.go) — ExecInspect above just
// never surfaced it because none of its callers needed it before B7. dockerd
// reports Pid == 0 once the exec has finished (its process is gone), which
// happens to match this method's own "nothing to signal" contract, so no
// extra branch is needed here.
//
// #2365: this Pid is in the HOST pid namespace — the container's own pid 1
// sees a different, unrelated number for the same process — so it is not
// safe to `kill` from a NEW exec run inside the container (that is the bug
// B7b fixed). Tier 2 hard termination no longer calls this method; see
// provider.ExecPIDProvider's doc for why it is still implemented.
func (p *Provider) ExecPID(ctx context.Context, execID string) (int, error) {
	resp, err := p.client.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return 0, fmt.Errorf("exec inspect (pid): %w", err)
	}
	return resp.PID, nil
}

// execRunningExitCode is reported for an exec that has not finished. It is not
// a real status: it exists so a caller that ignores the running flag cannot
// mistake "still going" for "exited 0".
const execRunningExitCode = -1

// ExecInteractive creates an interactive TTY exec session with bidirectional I/O.
// Unlike Exec(), this supports stdin and returns a raw connection for terminal use.
func (p *Provider) ExecInteractive(ctx context.Context, cfg provider.InteractiveExecConfig) (*provider.InteractiveExecResult, error) {
	fence, err := p.guardFencedExec(ctx, cfg.ContainerID)
	if err != nil {
		return nil, err
	}
	execCfg := client.ExecCreateOptions{
		Cmd:          cfg.Cmd,
		Env:          cfg.Env,
		WorkingDir:   cfg.WorkingDir,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		TTY:          true,
		User:         cfg.User,
	}
	if execCfg.User == "" {
		// #1158: same fail-closed resolution as Exec above — see its comment.
		resolvedUser, err := p.ContainerUser(ctx, cfg.ContainerID)
		if err != nil {
			return nil, fmt.Errorf("exec interactive: resolve run-as user for container %s: %w", cfg.ContainerID, err)
		}
		if resolvedUser == "" || provider.IsPrivilegedExecUser(resolvedUser) {
			return nil, fmt.Errorf("exec interactive: container %s has no safe non-root user configured (resolved %q); refusing to exec without an explicit user", cfg.ContainerID, resolvedUser)
		}
		execCfg.User = resolvedUser
	}

	// #1158: fail closed on empty OR root regardless of how the user arrives —
	// also catches an explicitly-supplied privileged user (see Exec's comment).
	if provider.IsPrivilegedExecUser(execCfg.User) {
		return nil, fmt.Errorf("exec interactive: refusing to run as privileged user %q in container %s", execCfg.User, cfg.ContainerID)
	}
	if err := p.confineExplicitExecUser(ctx, cfg.ContainerID, cfg.User, &execCfg); err != nil {
		return nil, fmt.Errorf("exec interactive: %w", err)
	}

	exec, err := p.client.ExecCreate(ctx, cfg.ContainerID, execCfg)
	if err != nil {
		return nil, fmt.Errorf("exec interactive create: %w", err)
	}

	if err := p.fenceBeforeStart(ctx, fence); err != nil {
		return nil, err
	}
	resp, err := p.client.ExecAttach(ctx, exec.ID, client.ExecAttachOptions{TTY: true})
	if err != nil {
		return nil, fmt.Errorf("exec interactive attach: %w", err)
	}
	if err := p.fenceAfterStart(ctx, fence); err != nil {
		resp.Close()
		return nil, err
	}

	// Set initial terminal size.
	if cfg.Rows > 0 && cfg.Cols > 0 {
		_, _ = p.client.ExecResize(ctx, exec.ID, client.ExecResizeOptions{
			Height: uint(cfg.Rows),
			Width:  uint(cfg.Cols),
		})
	}

	return &provider.InteractiveExecResult{
		ExecID: exec.ID,
		Conn:   resp.Conn,
	}, nil
}

// ExecResize changes the terminal dimensions of a running interactive exec session.
func (p *Provider) ExecResize(ctx context.Context, execID string, rows, cols uint16) error {
	_, err := p.client.ExecResize(ctx, execID, client.ExecResizeOptions{
		Height: uint(rows),
		Width:  uint(cols),
	})
	return err
}

// HostAddress returns the hostname that containers should use to reach the host.
// Docker injects "host.docker.internal" via ExtraHosts in container creation.
func (p *Provider) HostAddress() string {
	return "host.docker.internal"
}

// ContainerIP returns the IPv4 address a container has on the given Docker
// network. Used by the port-expose reverse proxy to reach into a crew
// container. Returns an error if the container is not attached to that
// network, which doubles as an anti-spoof check: an agent can't ask us to
// expose a container sitting on some unrelated bridge.
func (p *Provider) ContainerIP(ctx context.Context, containerID, network string) (string, error) {
	inspectResult, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect container %s on network %q: %w", containerID, network, err)
	}
	inspect := inspectResult.Container
	if inspect.NetworkSettings == nil {
		return "", fmt.Errorf("container %s has no network settings", containerID)
	}
	net, ok := inspect.NetworkSettings.Networks[network]
	if !ok || net == nil || !net.IPAddress.IsValid() {
		return "", fmt.Errorf("container %s not attached to network %q", containerID, network)
	}
	return net.IPAddress.String(), nil
}

// ContainerPath returns only PATH from immutable container configuration.
func (p *Provider) ContainerPath(ctx context.Context, id string) (string, error) {
	inspected, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect container PATH: %w", err)
	}
	if inspected.Container.Config == nil {
		return "", fmt.Errorf("inspect container PATH: missing config")
	}
	return envValue(inspected.Container.Config.Env, "PATH"), nil
}

// ContainerUser returns the container's configured run-as user — the
// Config.User set when the container was created (e.g. "1001:1001", the agent
// user). Keeper uses this to run a credential-injected command as the same
// user the agent process runs as instead of a hardcoded constant, and to fail
// closed if it can't be determined (#1060). An empty string means the image
// default / root, which keeper treats as undeterminable.
func (p *Provider) ContainerUser(ctx context.Context, containerID string) (string, error) {
	inspectResult, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect container %s for run-as user: %w", containerID, err)
	}
	if inspectResult.Container.Config == nil {
		return "", fmt.Errorf("container %s has no config", containerID)
	}
	return inspectResult.Container.Config.User, nil
}

// CopyToContainer copies a tar archive into the container filesystem at dstPath.
func (p *Provider) CopyToContainer(ctx context.Context, containerID string, dstPath string, content io.Reader) error {
	_, err := p.client.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: dstPath,
		Content:         content,
	})
	return err
}

// Close releases the Docker API client connection.
func (p *Provider) Close() error {
	if p.inspectTransport != nil {
		p.inspectTransport.CloseIdleConnections()
	}
	return p.client.Close()
}

// boolPtrIf returns a pointer to true if b is true, else nil. Used for
// HostConfig.Init which accepts *bool (nil = default, true = force init).
func boolPtrIf(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}
