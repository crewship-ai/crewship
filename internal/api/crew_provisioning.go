package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/provider"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/ws"
	"github.com/moby/moby/client"
)

type ProvisioningHandler struct {
	gcClock                    func() time.Time // nil uses the system clock
	lastCompleteReferenceSweep time.Time        // protected by mu
	gcWake                     chan struct{}
	storageWarning             sync.Once
	reclaimMu                  sync.Mutex // one reclaim pass at a time (crew_image_reclaim.go)
	// imageStorageUsage measures the image store for reclaim; nil uses
	// the runtime storage probe. Tests substitute it.
	imageStorageUsage   func(ctx context.Context) (diskusage.Stats, error)
	legacyImageEviction bool   // deprecated opt-in alias; protected by mu
	instanceID          string // image ownership; read/written under mu
	runtimeRestarter    provider.CrewRuntimeRestarter
	sandboxRuntime      provider.SandboxRuntime // optional qualification backend; set before serving

	db             *sql.DB
	logger         *slog.Logger
	catalogFetcher *devcontainer.CatalogFetcher
	runtimeFetcher *devcontainer.RuntimeFetcher

	// Provisioner pipeline. May be nil in tests or when no Docker client is
	// available -- in that case the trigger endpoint returns 503.
	docker          *client.Client
	imageReferences *dockerprovider.ImageReferences
	gcClient        orphanGCClient // narrowed view for sweepers + CacheList; usually == docker
	provisioner     *devcontainer.Provisioner

	// In-memory provisioning job state, keyed by crewID. MVP only.
	mu                 sync.RWMutex
	jobs               map[string]*ProvisionJob
	waitingByWorkspace map[string]int // guarded by mu, counts jobs waiting for a slot

	// Preparation ahead of the first message (crew_prepare_ahead.go).
	prepareAhead       bool                // set while routes are wired
	lastBuildDemand    time.Time           // last time a crew was started or built for someone; guarded by mu
	refreshQuiet       time.Duration       // test override of the refreshQuiet constant
	preparedAhead      map[string]struct{} // crews already tried; guarded by mu
	defaultPreparation *defaultPreparation // guarded by mu
	buildStorage       *buildStorageCheck  // set while routes are wired
	// provisionOverride replaces the image build in tests.
	provisionOverride func(context.Context, crewBuildInput) (*devcontainer.ProvisionResult, error)

	// rateLimiter caps concurrent and recent provisions per workspace. Guards
	// against runaway triggers (e.g. a buggy loop) exhausting Docker resources.
	rateLimiter *provisionRateLimiter

	// wsHub is the WebSocket broadcaster used to push live `provision.progress`,
	// `provision.completed` and `provision.failed` events on the
	// `workspace:{id}` channel. May be nil — broadcasts are no-ops in that
	// case, which is the path tests take.
	wsHub *ws.Hub

	// imgListMu guards imgListCache. CacheList + sweepOrphanCacheImages both
	// page through all local images; memoizing that O(n) Docker call trims
	// the UI poll cost and the background sweep. Workspace-scoped
	// `referenced_by` data is still queried fresh per request (cheap index
	// lookup) so tenants never see cross-workspace state.
	//
	// RWMutex (not Mutex): cache hits are the steady-state case and only
	// need RLock, so concurrent admin-UI polls don't serialize on each
	// other. Misses take the write Lock and re-check the cache to dedupe
	// concurrent refreshes down to a single Docker.ImageList call.
	imgListMu    sync.RWMutex
	imgListCache cachedImageList

	// bgCtx scopes the lifetime of the cleanup + GC goroutines. Stop()
	// cancels it so test helpers don't leak workers across the suite —
	// each NewProvisioningHandler call previously spawned an immortal
	// goroutine bound to context.Background().
	bgCtx    context.Context
	bgCancel context.CancelFunc

	// journal mirrors provisioning lifecycle (queued → building →
	// complete/failed) into the unified Crew Journal. nil maps to
	// noopEmitter so tests + early bring-up keep working without
	// requiring journal wiring. Set via SetJournal at router setup.
	journal journal.Emitter

	// chatResumer runs a chat message that chatbridge.Bridge.HandleChatMessage
	// deferred because its crew needed a devcontainer build (see
	// AttachPendingMessage). Set via SetChatResumer once the bridge exists in
	// the server boot sequence — nil until then, and a nil resumer just means
	// a completed/failed build can't replay its attached message (logged, not
	// panicked). In production this is always the same *chatbridge.Bridge
	// wired as the WS hub's ChatHandler, so a resumed message runs through the
	// identical path — persistence, cross-run exclusivity, error
	// classification — as a live send.
	chatResumer ws.ChatHandler
	// resumeWaits holds the resumed messages that wait for their turn, which the
	// hub knows nothing about, for a stop to find them. Guarded by mu.
	resumeWaits map[*ws.RunStop]chatbridge.PendingChatMessage

	// deferredResumes counts, per chat id, how many CONSECUTIVE completed
	// builds resumed a deferred message only for HandleChatMessage to defer
	// it to yet another build. Guarded by mu. Cleared the moment the message
	// runs, is failed by its build, or the bound is reported; see
	// resumeMessage and #2431 for the loop this bounds.
	deferredResumes map[string]int

	// resumeSleep waits for the back-off between two consecutive re-deferred
	// resumes and reports false when ctx ended first. nil means a real timer;
	// tests install a recorder so they never sleep for real.
	resumeSleep func(ctx context.Context, d time.Duration) bool
}

// SetChatResumer wires the chat handler used to resume a deferred message once
// its crew's provisioning job completes. Done as a setter (not a constructor
// argument) for the same reason as SetJournal: the chatbridge.Bridge is built
// after this handler in the server boot sequence (cmd/crewship/cmd_start.go).
func (h *ProvisioningHandler) SetChatResumer(resumer ws.ChatHandler) {
	h.chatResumer = resumer
}

// InvalidateImageCache drops the provisioner's memoised image list. The
// bridge calls it when a crew container fails to start because the daemon
// has no such image — the list said the tag existed and the daemon disagrees
// — so the next Provision relists and rebuilds instead of reporting a cache
// hit against nothing (#2431). Satisfies chatbridge's optional
// imageCacheInvalidator capability; safe with no provisioner wired.
func (h *ProvisioningHandler) InvalidateImageCache() {
	if h == nil || h.provisioner == nil {
		return
	}
	h.provisioner.InvalidateImageListCache()
}

// SetInstallationID binds the provisioner to this installation, so the images
// it builds are tagged inside the installation's namespace and labelled with
// their origin (#5375). Called once while routes are wired, before any
// provision can run. Safe with no provisioner.
func (h *ProvisioningHandler) SetInstallationID(id string) {
	if h == nil || h.provisioner == nil {
		return
	}
	h.provisioner.SetInstanceID(id)
	id = devcontainer.ImageNamespace(id)
	if id == "" {
		return
	}
	var references *dockerprovider.ImageReferences
	if h.docker != nil {
		references = dockerprovider.NewImageReferences(h.docker, id)
	}
	if references != nil {
		resourcelifecycle.Images(h.db).SetReferenceProtector(references)
	}
	h.mu.Lock()
	h.instanceID = id
	h.imageReferences = references
	h.mu.Unlock()
	select {
	case h.gcWake <- struct{}{}:
	default:
	}
	// Constructor-owned lifecycle performs inventory asynchronously. Never make
	// route wiring wait for Docker or mutate selected artifacts on identity change.

}

func NewProvisioningHandler(
	db *sql.DB,
	logger *slog.Logger,
	catalogFetcher *devcontainer.CatalogFetcher,
	runtimeFetcher *devcontainer.RuntimeFetcher,
	docker *client.Client,
	builder devcontainer.ImageBuilder,
	featureCacheDir string,
	wsHub *ws.Hub,
) *ProvisioningHandler {
	var provisioner *devcontainer.Provisioner
	switch {
	case docker != nil:
		featureDL := devcontainer.NewFeatureDownloader(featureCacheDir, logger)
		installer := devcontainer.NewInstaller(docker, logger)
		provisioner = devcontainer.NewProvisioner(docker, installer, featureDL, logger)
	case builder != nil && builder.Available():
		// No Docker client, but a runtime that can build: Apple Containers on
		// macOS. The provisioner builds the whole image rather than committing
		// a mutated temp container, because `container` has no commit (#1779).
		provisioner = devcontainer.NewBuildOnlyProvisioner(
			builder, devcontainer.NewFeatureDownloader(featureCacheDir, logger), logger)
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	h := &ProvisioningHandler{
		db:                 db,
		logger:             logger,
		catalogFetcher:     catalogFetcher,
		runtimeFetcher:     runtimeFetcher,
		docker:             docker,
		provisioner:        provisioner,
		jobs:               make(map[string]*ProvisionJob),
		waitingByWorkspace: make(map[string]int),
		rateLimiter:        newProvisionRateLimiter(),
		wsHub:              wsHub,
		bgCtx:              bgCtx,
		gcWake:             make(chan struct{}, 1),
		bgCancel:           bgCancel,
		journal:            noopEmitter{},
	}
	if wsHub != nil {
		wsHub.SetDeferredChatStopper(h.stopDeferredMessages)
		wsHub.SetEnvironmentWaits(h.environmentWait)
	}
	if docker != nil {
		h.gcClient = docker // *client.Client implements orphanGCClient
	}
	// Launch background cleanup so completed/failed jobs don't accumulate
	// forever. Tied to bgCtx so Stop() can shut both routines down — tests
	// previously leaked one goroutine per NewProvisioningHandler call into
	// the rest of the suite.
	go h.startJobCleanupRoutine(bgCtx)

	// Orphan GC — only runs when Docker is wired in. Does one-shot sweep at
	// startup (best-effort, non-fatal) then periodic sweeps. Both temp
	// containers (leaked if crewshipd SIGKILL'd during provision) and orphan
	// cache-images (leaked if crash between ContainerCommit and DB UPDATE)
	// are handled here.
	if docker != nil {
		go h.runStartupAndPeriodicGC(bgCtx)
	}

	return h
}

// Stop cancels the handler's background cleanup + GC goroutines. Tests must
// register `t.Cleanup(h.Stop)` after constructing a handler to avoid leaking
// workers across the rest of the suite. In production it's a no-op since the
// handler outlives the process.
func (h *ProvisioningHandler) Stop() {
	if h.bgCancel != nil {
		h.bgCancel()
	}
}

// SetJournal wires a journal emitter so provisioning lifecycle events
// (queued, building, complete, failed) surface in the unified Crew
// Journal alongside operational events. Pass nil to keep the existing
// WS-broadcast-only path.
func (h *ProvisioningHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

// Orphan GC tunables. A provisioning run should finish well under tempContainerMaxAge;

func (h *ProvisioningHandler) CatalogList(w http.ResponseWriter, r *http.Request) {
	search := r.URL.Query().Get("search")
	var all []devcontainer.CatalogEntry
	if h.catalogFetcher != nil {
		all = h.catalogFetcher.GetCatalog(r.Context())
	} else {
		all = append(all, devcontainer.FallbackCatalog...)
	}
	entries := devcontainer.FilterCatalog(all, search)

	writeJSON(w, http.StatusOK, map[string]any{
		"features": entries,
	})
}

// RuntimeCatalogList returns the mise runtime/tool catalog, optionally
// filtered by a search query parameter.

func (h *ProvisioningHandler) RuntimeCatalogList(w http.ResponseWriter, r *http.Request) {
	search := r.URL.Query().Get("search")
	var all []devcontainer.RuntimeCatalogEntry
	if h.runtimeFetcher != nil {
		all = h.runtimeFetcher.GetRuntimes(r.Context())
	} else {
		all = append(all, devcontainer.FallbackRuntimeCatalog...)
	}
	entries := devcontainer.FilterRuntimes(all, search)

	writeJSON(w, http.StatusOK, map[string]any{
		"runtimes": entries,
	})
}

// nullStringPtr converts a sql.NullString to a *string (nil when invalid).

func nullStringPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	return &s.String
}

// ProvisionStatus returns the provisioning status for a crew. If an active job
// exists in memory, its status (pending/running/completed/failed) is returned;
// otherwise the status is derived from the persisted cached_image column.

// SetLegacyImageEviction preserves the old explicit opt-in as an alias for the
// owned policy. It no longer starts an independent global image sweeper.
func (h *ProvisioningHandler) SetLegacyImageEviction(enabled bool) {
	h.mu.Lock()
	h.legacyImageEviction = enabled
	h.mu.Unlock()
	if enabled {
		h.logger.Warn("container.cache_eviction is deprecated; use CREWSHIP_IMAGE_GC for owned image collection")
	}
}
