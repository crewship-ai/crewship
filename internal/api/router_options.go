package api

// RouterOption helpers extracted from router.go for readability —
// the 30+ functional-options form a self-contained chunk that grows
// every time a new dependency is wired in. Keeping them here means
// `router.go` stays focused on Router lifecycle + dispatch.

import (
	"context"
	"net/http"
	"time"

	dockerclient "github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/episodic"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keepercfg"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/llm"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/ws"
)

type RouterOption func(*Router)

// WithDocumentAuthority enables only the private persistence socket, never a
// public document editor or API. Empty paths leave the foundation disabled.
func WithDocumentAuthority(socket, secretFile string) RouterOption {
	return func(r *Router) { r.documentsSocket = socket; r.documentsSecretFile = secretFile }
}

// WithSocketPath sets the Unix socket path used for IPC with the sidecar.
func WithSocketPath(path string) RouterOption {
	return func(r *Router) {
		r.socketPath = path
	}
}

// WithRateLimitStore installs the runtime-tunable rate-limiter store. The
// router reads the per-IP bucket sizes from it at construction and registers
// a live-apply callback so an admin override retunes the running limiters
// without a restart. When unset the router uses the shipped defaults.
func WithRateLimitStore(store *ratelimitcfg.Store) RouterOption {
	return func(r *Router) {
		r.ratelimitStore = store
	}
}

// WithInternalToken sets the shared secret used to authenticate internal API calls from the sidecar.
func WithInternalToken(token string) RouterOption {
	return func(r *Router) {
		r.internalToken = token
	}
}

// WithInternalBaseURL sets the base URL for internal API calls from the backend to itself.
func WithInternalBaseURL(url string) RouterOption {
	return func(r *Router) {
		r.internalBaseURL = url
	}
}

// WithInternalLoopbackURL sets the URL the daemon dials when making
// HTTP calls to its own internal-auth API (e.g. the webhook secret
// resolver). It MUST be loopback-style (127.0.0.1:<port> or
// localhost:<port>) rather than the container-facing
// host.docker.internal value used for sidecar→daemon IPC — dialing
// host.docker.internal from inside the daemon process depends on host
// /etc/hosts and breaks on multi-host lab networks (issue #535).
func WithInternalLoopbackURL(url string) RouterOption {
	return func(r *Router) {
		r.internalLoopbackURL = url
	}
}

// WithPortExposePublicURL sets the base URL used when handing capability URLs
// back to agents for exposed container ports. Should be the externally
// reachable origin of this crewshipd (e.g. "http://crewship.example.com:8080").
// If unset, the handler falls back to "http://localhost:8080" which is fine
// for unit tests but not reachable from a user's browser.
func WithPortExposePublicURL(u string) RouterOption {
	return func(r *Router) {
		r.portExposePublicURL = u
	}
}

// WithPortExposeNetwork overrides the Docker bridge name the port-expose
// handler probes for the agent container's IP. The default
// ("crewship-agents") only matches single-instance dev deployments;
// multi-instance setups (dev.sh) suffix the network with the instance
// number ("crewship-1-agents"), and a misconfigured deployment otherwise
// silently 502s every /expose-port call with "container not reachable
// on crew network". Should match cfg.Container.Network.
func WithPortExposeNetwork(name string) RouterOption {
	return func(r *Router) {
		r.portExposeNetwork = name
	}
}

// WithHub attaches a WebSocket hub for real-time event broadcasting to connected clients.
func WithHub(hub *ws.Hub) RouterOption {
	return func(r *Router) {
		r.hub = hub
	}
}

// WithSessionRevocationNotifiers registers additional transports (beyond
// the hub attached via WithHub, which is always included) that must be
// told immediately when a session is revoked — e.g. the terminal handler,
// so a force-logout tears down an open container shell without waiting
// for its 30s poll. Nil entries are ignored.
func WithSessionRevocationNotifiers(notifiers ...SessionRevocationNotifier) RouterOption {
	return func(r *Router) {
		r.revokeNotifiers = append(r.revokeNotifiers, notifiers...)
	}
}

// WithOrchestrator attaches the container orchestrator used to run agent assignments.
func WithOrchestrator(orch *orchestrator.Orchestrator) RouterOption {
	return func(r *Router) {
		r.orch = orch
	}
}

// WithAdmissionController attaches the host-admission controller (#1668) so
// GET /api/v1/runtime/capacity can report what is being held and why. Read
// only — the router never acquires a slot; the providers do that. nil (any
// deployment that has not wired one) leaves the endpoint answering
// enabled:false rather than 503, because "no admission control" is a real
// answer an operator needs.
func WithAdmissionController(s AdmissionSnapshotter) RouterOption {
	return func(r *Router) {
		r.admission = s
	}
}

// WithKeeperGatekeeper attaches the Keeper gatekeeper policy evaluator.
func WithKeeperGatekeeper(gk gatekeeper.Evaluator) RouterOption {
	return func(r *Router) {
		r.keeperGK = gk
	}
}

// WithGovModelStatus attaches the per-workspace governance-model status
// provider (M2a, #1001) so the keeper status card can surface a §4.4 degrade.
func WithGovModelStatus(s GovModelStatusProvider) RouterOption {
	return func(r *Router) {
		r.govModelStatus = s
	}
}

// WithGovModelJudge attaches the CONCRETE governance-model resolver, so the
// admin judge routes can build and probe a hosted judge configuration (provider +
// model + vault key) before it is saved. WithGovModelStatus carries the same
// object behind a read-only interface for the status card; this one is the write/
// probe capability and is deliberately a separate option, so a router that only
// wants the status surface does not get the dialling one.
func WithGovModelJudge(g *GovModelResolver) RouterOption {
	return func(r *Router) {
		r.govModelJudge = g
	}
}

// WithKeeperSecrets attaches a SecretGetter to the router for the keeper execute handler.
// If not set, /keeper/execute will return 500 on ALLOW decisions (execute not configured).
func WithKeeperSecrets(sg SecretGetter) RouterOption {
	return func(r *Router) {
		r.keeperSecrets = sg
	}
}

// WithKeeperContainer attaches a ContainerProvider for the keeper execute handler.
// If not set, /keeper/execute will return 500 on ALLOW decisions (execute not configured).
func WithKeeperContainer(cp provider.ContainerProvider) RouterOption {
	return func(r *Router) {
		r.keeperContainer = cp
	}
}

// WithKeeperConfig passes Keeper configuration for the status endpoint.
func WithKeeperConfig(cfg *config.KeeperConfig) RouterOption {
	return func(r *Router) {
		r.keeperConfig = cfg
	}
}

// WithKeeperSettings attaches the runtime-tunable instance judge configuration.
// It supersedes WithKeeperConfig as the source of truth for what the judge is
// wired to: the store layers keeper_runtime_settings over the same
// cfg.KeeperConfig, so the status card reports what is in force rather than
// what the process booted with, and the admin console can change it without a
// restart. Unset (CLI processes, most tests) leaves the status endpoint reading
// cfg.Keeper directly and the config endpoint reporting 503.
func WithKeeperSettings(store *keepercfg.Store) RouterOption {
	return func(r *Router) {
		r.keeperSettings = store
	}
}

// WithKeeperAuxSettings attaches the runtime-tunable per-slot evaluator
// overrides. Like WithKeeperSettings it supersedes the boot-time value as the
// source of truth: AuxModels() reads through it, so the aux-status surface and
// the run-verdict wiring report and use what is in force rather than what the
// process booted with. Unset leaves both reading the WithAuxiliaryModels value,
// and the admin aux endpoints reporting 503.
func WithKeeperAuxSettings(store *keepercfg.AuxStore) RouterOption {
	return func(r *Router) {
		r.keeperAuxSettings = store
	}
}

// WithComposioConfig passes the Composio managed-integration provider config
// (API key + optional base URL) used by the /api/v1/integrations/composio/*
// routes.
func WithComposioConfig(cfg *config.ComposioConfig) RouterOption {
	return func(r *Router) {
		r.composioConfig = cfg
	}
}

// WithCredentialsConfig carries the credentials v2 rollout flags
// (delivery_v2, mcp_gateway_v1) to the handlers that deliver credentials.
func WithCredentialsConfig(cfg *config.CredentialsConfig) RouterOption {
	return func(r *Router) {
		r.credentialsConfig = cfg
	}
}

// WithProvisionBuildLimits configures the installation-wide build gate and
// the independent scratch container limits.
func WithProvisionBuildLimits(limits config.ProvisioningResources) RouterOption {
	return func(r *Router) {
		r.provisionBuildLimits = devcontainer.BuildLimits(limits)
	}
}

// WithPrepareCrewsAhead builds crew environments before their first message.
func WithPrepareCrewsAhead(enabled bool) RouterOption {
	return func(r *Router) { r.prepareCrewsAhead = enabled }
}

// WithKeeperConversations attaches a conversation reader so Keeper can inspect
// the agent's actual chat history before making access decisions.
// WithPublicPagePasswords configures nonblocking password-work admission.
// NewRouter validates and resolves automatic values before serving requests.
func WithPublicPagePasswords(limits config.PublicPagePasswordsConfig) RouterOption {
	return func(r *Router) { r.publicPagePasswords = limits }
}

func WithAllowSignup(allow bool) RouterOption {
	return func(r *Router) {
		r.allowSignup = allow
	}
}

// WithGoogleOAuth configures the Google OAuth client credentials and base URL
// used by the NextAuth-compatible auth routes.
func WithGoogleOAuth(clientID, secret, baseURL string) RouterOption {
	return func(r *Router) {
		r.googleClientID = clientID
		r.googleSecret = secret
		r.authBaseURL = baseURL
	}
}

// WithStoragePath sets the base filesystem path for crew file storage.
func WithStoragePath(path string) RouterOption {
	return func(r *Router) {
		r.storagePath = path
	}
}

// WithCatalogFetcher wires the dynamic devcontainer feature catalog fetcher.
func WithCatalogFetcher(f *devcontainer.CatalogFetcher) RouterOption {
	return func(r *Router) {
		r.catalogFetcher = f
	}
}

// WithRuntimeFetcher wires the dynamic mise runtime catalog fetcher.
func WithRuntimeFetcher(f *devcontainer.RuntimeFetcher) RouterOption {
	return func(r *Router) {
		r.runtimeFetcher = f
	}
}

// WithDockerClient attaches a Docker SDK client used by the devcontainer
// provisioner (image commits, temp containers). If unset, the provision
// trigger endpoint returns 503.
func WithDockerClient(c *dockerclient.Client) RouterOption {
	return func(r *Router) {
		r.dockerClient = c
	}
}

// WithInstallationID passes the settled installation identity to the image
// provisioner, which namespaces and labels the images it builds with it
// (#5375). Empty means no settled identity: images keep the legacy names and
// are never treated as owned.
func WithInstallationID(id string) RouterOption {
	return func(r *Router) {
		r.installationID = id
	}
}

// WithImageBuilder attaches an image builder for container runtimes that
// cannot commit. Apple Containers has no `commit`, so on macOS this is what
// makes provisioning possible at all — the provisioner builds the whole image
// instead of mutating a temp container and committing it (#1779).
func WithImageBuilder(b devcontainer.ImageBuilder) RouterOption {
	return func(r *Router) {
		r.imageBuilder = b
	}
}

// WithFeatureCacheDir sets the on-disk cache directory for downloaded
// devcontainer feature tarballs.
func WithFeatureCacheDir(path string) RouterOption {
	return func(r *Router) {
		r.featureCacheDir = path
	}
}

// WithKeeperConversations attaches a conversation reader so Keeper can inspect agent chat history.
func WithKeeperConversations(cr ConversationReader) RouterOption {
	return func(r *Router) {
		r.keeperConvReader = cr
	}
}

// WithConversationSearch attaches the agent-scoped conversation search
// backend so POST /api/v1/conversations/search becomes usable. When unset
// the route returns 503 (feature not configured).
func WithConversationSearch(s ConversationSearcher) RouterOption {
	return func(r *Router) {
		r.convSearcher = s
	}
}

// WithMissionCallback attaches a callback invoked when assignment results affect missions.
func WithMissionCallback(cb MissionCallback) RouterOption {
	return func(r *Router) {
		r.missionCallback = cb
	}
}

// WithLogWriter attaches a log collector writer for structured log ingestion from agents.
func WithLogWriter(lw *logcollector.Writer) RouterOption {
	return func(r *Router) {
		r.logWriter = lw
	}
}

// WithJournal wires the Crew Journal emitter used by all handlers to log
// structured events. When unset, Router.Journal() returns a no-op so code
// can emit unconditionally without nil-checking.
func WithJournal(j journal.Emitter) RouterOption {
	return func(r *Router) {
		r.journal = j
	}
}

// WithLicense attaches the license for enforcing feature gates and seat limits.
func WithLicense(lic *license.License) RouterOption {
	return func(r *Router) {
		r.license = lic
	}
}

// WithConsolidator wires the shared consolidate.Consolidator so the
// manual /api/v1/consolidate/run endpoint can re-use the same
// summarizer + logger the background runner does. Unset → the endpoint
// returns 503 (feature not configured).
func WithConsolidator(c *consolidate.Consolidator) RouterOption {
	return func(r *Router) {
		r.consolidator = c
	}
}

// WithOutputBasePath sets the host-side output root the container
// provider bind-mounts (i.e. cfg.Storage.BasePath). PR-E F6
// PersonaHandler + PeerHandler use this to resolve per-agent and
// per-crew memory paths without going through the container exec
// path. Should mirror the cfg.Storage.BasePath the docker provider
// is started with.
//
// The manual-consolidation and skills-proposed surfaces resolve their
// per-crew memory output from this too — they used to take a separate
// "crew memory root" that was set to the container-absolute
// /crew/shared/.memory and therefore wrote outside every bind source
// (#1663).
func WithOutputBasePath(path string) RouterOption {
	return func(r *Router) {
		r.outputBasePath = path
	}
}

// WithMemoryVersionsBlobRoot sets the content-addressed blob root the
// v90 memory_versions audit trail writes under. Forwarded to the
// ProposedHandler so ApproveProposal records a row + blob on every
// successful canonical merge. Empty (or unconfigured) disables
// versioning on the approve path silently — the approve itself still
// succeeds, just without the EU AI Act Art. 14 audit row.
func WithMemoryVersionsBlobRoot(path string) RouterOption {
	return func(r *Router) {
		r.memoryVersionsBlobRoot = path
	}
}

// WithHybridSearchEmbedder feeds the dense-vector half of the
// MemoryHybridSearchHandler. nil is fine — the handler degrades to
// FTS-only when this is missing. Production wires the same Ollama
// embedder the episodic recall adapter uses, so a single embedder
// instance covers both surfaces.
func WithHybridSearchEmbedder(e episodic.Embedder) RouterOption {
	return func(r *Router) {
		r.hybridSearchEmbedder = e
	}
}

// WithHybridSearchProvider feeds the FTS half of the hybrid
// search handler. nil is fine — handler degrades to episodic-only.
// Production wires an adapter around *memory.WorkspaceMemoryRegistry.
func WithHybridSearchProvider(p WorkspaceMemoryProvider) RouterOption {
	return func(r *Router) {
		r.hybridSearchProvider = p
	}
}

// WithAuxiliaryModels carries the PR-B F3 per-slot aux-model
// assignment into the Router so the system aux-status endpoint and
// future PR-C evaluators can resolve the right provider/model/timeout
// for each subsystem. The auxModelsSet flag is what AuxModels()
// inspects to decide whether to return the wired config or the
// llm.DefaultAuxiliaryModels MVP fallback — passing a deliberately
// empty AuxiliaryModels{} therefore still counts as "configured" and
// will surface as "unconfigured" rows in the status response (which
// is the loud-error behaviour PR-Z Z.2 calls for).
func WithAuxiliaryModels(cfg llm.AuxiliaryModels) RouterOption {
	return func(r *Router) {
		r.auxModels = cfg
		r.auxModelsSet = true
	}
}

// WithKeeperPhase2Evaluators wires the four PR-C F4 evaluators
// (skill_review / behavior / memory_health / negative_learning) at
// construction time, BEFORE registerInternalRoutes runs. Any of the
// four may be nil — the matching endpoint returns 503 ("not
// configured") so partial rollouts have a deterministic surface.
//
// Why an option (not a post-construction setter): NewKeeperPhase2Handler
// captures the evaluator pointers by value at route-registration time.
// Calling SetKeeperPhase2Evaluators AFTER NewRouter writes to Router
// fields the handler instance has already snapshotted, so the live
// handlers continue to see nil and return 503 forever. The option path
// guarantees the assignments land before the handler's constructor
// reads them.
func WithKeeperPhase2Evaluators(
	skillReview *gatekeeper.SkillReviewEvaluator,
	behavior *gatekeeper.BehaviorEvaluator,
	memoryHealth *gatekeeper.MemoryHealthEvaluator,
	negative *gatekeeper.NegativeLearningEvaluator,
) RouterOption {
	return func(r *Router) {
		r.skillReviewEval = skillReview
		r.behaviorEval = behavior
		r.memHealthEval = memoryHealth
		r.negativeEval = negative
	}
}

// ServeHTTP dispatches incoming requests to the registered route handlers.
// It applies security headers to all responses and per-IP rate limiting:
// stricter limits on auth endpoints, general limits on public API,

// WithPageProjectsPath enables protected local source storage. Empty disables project writes.
func WithPageProjectsPath(path string) RouterOption {
	return func(r *Router) { r.pageProjectsPath = path }
}

// WithPageBuildImage enables the isolated preview compiler using a pinned local image.
func WithPageBuildImage(image string) RouterOption {
	return func(r *Router) { r.pageBuildImage = image }
}

// WithPageBuildImageLookup replaces how the server finds the image recorded by
// `crewship page enable` when no explicit image is set. Tests use it so the
// result does not depend on the images installed on the machine running them;
// nil keeps the record lookup (pagebuild.RecordedCompilerImage).
func WithPageBuildImageLookup(lookup func(context.Context) ([]string, error)) RouterOption {
	return func(r *Router) { r.pageBuildImageLookup = lookup }
}

// WithPageRuntime configures the separate-site bootstrap and its allowed Studio parent.
func WithPageRuntime(runtime, studio string, developmentSameOrigin ...bool) RouterOption {
	return func(r *Router) {
		r.pageRuntimeOrigin = runtime
		r.pageStudioOrigin = studio
		r.pageRuntimeDevelopmentSameOrigin = len(developmentSameOrigin) > 0 && developmentSameOrigin[0]
	}
}

// WithDerivedPageRuntime marks the runtime origin given to WithPageRuntime as
// derived for a localhost Studio rather than configured (#3108). Handlers then
// use it only for requests that reached the server directly on a loopback
// host (pagebuild.DerivedRuntimeApplies); a remote or proxied browser gets
// page_runtime_origin_missing, as without derivation.
func WithDerivedPageRuntime(derived bool) RouterOption {
	return func(r *Router) { r.pageRuntimeDerived = derived }
}

// WithWorkbookEditor wires the embedded workbook editor's server-side state:
// observe sees every request a sign-in session authenticated, with the
// user's ID and a lookup of whether the user administers the instance (the
// same-host editor learns from it which public origin browsers use), and
// detail answers GET /api/v1/admin/instance/workbook-editor. Either may be
// nil.
func WithWorkbookEditor(observe func(r *http.Request, userID string, isInstanceAdmin func() bool), detail func() any) RouterOption {
	return func(r *Router) {
		r.authMw.observeSession = observe
		r.workbookEditorDetail = detail
	}
}

// WithWorkbookEditorBundle names the editor bundle (digest and frame URL)
// that a new workbook editor session may frame for the request; "" while
// nothing may be framed.
func WithWorkbookEditorBundle(bundle func(*http.Request) (digest, url string)) RouterOption {
	return func(r *Router) { r.workbookEditorBundle = bundle }
}

// WithMemoryInventoryRoot enables read-only workspace knowledge discovery.
func WithMemoryInventoryRoot(path string) RouterOption {
	return func(r *Router) { r.memoryInventoryRoot = path }
}

func WithContainerCleanup(c *resourcelifecycle.Controller) RouterOption {
	return func(r *Router) { r.containerCleanup = c }
}

// AgentRunStopper stops the live runs of one deleted agent and reports how
// many were confirmed gone and how many are still pending.
type AgentRunStopper func(ctx context.Context, agentID string) (stopped, pending int, err error)

// WithAgentRunStopper lets agent DELETE stop that agent's runs at once.
func WithAgentRunStopper(f AgentRunStopper) RouterOption {
	return func(r *Router) { r.agentRunStopper = f }
}

// WithTranscriptLock coordinates the live conversation store with backups.
func WithTranscriptLock(lock func(context.Context) (func(), error)) RouterOption {
	return func(r *Router) { r.transcriptLock = lock }
}

// WithTranscriptSnapshotLock supplies the lightweight create-only file fence.
// WithTranscriptLock remains the restore fence and create compatibility fallback.
func WithTranscriptSnapshotLock(lock func(context.Context) (func(), error)) RouterOption {
	return func(r *Router) { r.transcriptSnapshotLock = lock }
}

// WithDocumentLimits configures workspace capacity and temporary operation admission.
func WithDocumentLimits(c config.DocumentsConfig) RouterOption {
	return func(r *Router) {
		r.documentStoreOptions = documents.Options{MaxDocuments: c.MaxDocumentsPerWorkspace, MaxCommits: c.MaxOperationsPerWindow, ReceiptWindow: time.Duration(c.OperationWindowSeconds) * time.Second}
	}
}

// WithDocumentService connects the public Pages bridge to a private engine.
func WithDocumentService(socket string) RouterOption {
	return func(r *Router) { r.documentsServiceSocket = socket }
}

// WithSkillGitImportPolicy snapshots boot-owned policy; this is not an API
// setting and workspace roles cannot change it.
func WithSkillGitImportPolicy(policy skills.GitImportPolicy) RouterOption {
	copyPolicy := skills.GitImportPolicy{PrivateHosts: append([]string(nil), policy.PrivateHosts...)}
	return func(r *Router) { r.skillGitImportPolicy = copyPolicy }
}

// WithLegacyImageEviction maps the deprecated YAML/ENV opt-in onto the single
// ownership-aware collector. An explicit CREWSHIP_IMAGE_GC value takes priority.
func WithLegacyImageEviction(enabled bool) RouterOption {
	return func(r *Router) { r.legacyImageEviction = enabled }
}
