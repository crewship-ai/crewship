package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/backupplan"
	"github.com/crewship-ai/crewship/internal/buildinfo"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/episodic"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keepercfg"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/llm"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/ws"
	dockerclient "github.com/moby/moby/client"
)

// errPortExposeNoNetwork is returned by the router's DockerInspector adapter
// when the target container is not attached to the crew bridge network, so
// the handler turns it into a 502 instead of a misleading 500.

var errPortExposeNoNetwork = errors.New("container not attached to crew network")

// keeperWSBroadcaster adapts ws.Hub to the KeeperBroadcaster interface.
type keeperWSBroadcaster struct {
	hub *ws.Hub
}

// BroadcastKeeperEvent sends a Keeper event to all WebSocket clients subscribed to the workspace.
func (b *keeperWSBroadcaster) BroadcastKeeperEvent(workspaceID string, event map[string]any) {
	broadcastChannelEvent(b.hub, "keeper", workspaceID, "keeper_event", event)
}

// BroadcastInboxUpdated invalidates the workspace inbox queries in realtime
// after a Keeper inbox write — the same `inbox.updated` event every other
// inbox producer emits (payload is advisory; the client refetches on any).
func (b *keeperWSBroadcaster) BroadcastInboxUpdated(workspaceID string, source string) {
	broadcastWorkspaceEvent(b.hub, workspaceID, "inbox.updated", map[string]string{"source": source})
}

type Router struct {
	agentInboxFlags       featureflags.AgentInboxState
	craftNativeHTTPConfig CraftNativeHTTPConfig
	craftNativeStartupErr error
	craftNativeHTTP       *craftNativeHTTP
	craftNativeDocuments  *craftNativeDocumentsHTTP
	// craftComponentsMu guards craftNativeHTTPConfig.Components and
	// craftInstalling while Admin installs an application (#5315).
	craftComponentsMu sync.Mutex
	craftInstalling   map[string]bool
	// craftInstallFailed names the applications whose last finished
	// installation failed; see craftEditorState.
	craftInstallFailed map[string]bool
	// craftEarlierWordFailed holds the earlier Word versions documents need
	// and the last attempt could not add, with the reason last logged; see
	// craftEditorState.
	craftEarlierWordFailed map[craftNativeDocumentPin]string
	// craftInstallCtx ends background installations at Shutdown.
	craftInstallCtx    context.Context
	craftInstallCancel context.CancelFunc
	// craftInstallLoop joins the StartCraftInstalls loop at Shutdown.
	craftInstallLoop       sync.WaitGroup
	mooringStartupErr      error
	mooringHTTPConfig      MooringHTTPConfig
	mooringUnavailable     craftapps.Reason
	mooringHTTP            *collaborationHTTPManager
	skillGitImportPolicy   skills.GitImportPolicy
	diffLimits             config.DiffConfig
	diffs                  *diffComputeBudget
	documentsServiceSocket string
	documentsClient        *http.Client
	documentsSocket        string
	documentsSecretFile    string
	documentsServiceSecret string
	documentStoreOptions   documents.Options
	documentsStop          func(context.Context) error
	documentsStopOnce      sync.Once

	issueMutationHandler   *IssueHandler
	issueMutationWorker    *issueMutationWorker
	gridcraftOutbox        *gridcraftOutboxWorker
	transcriptLock         func(context.Context) (func(), error)
	transcriptSnapshotLock func(context.Context) (func(), error)
	restrictedWorkflow     *restrictedworkflow.Service
	restrictedText         RestrictedTextExecutor
	// restrictedRuns tracks restricted runs that outlive their viewer, for the
	// explicit Stop and the restricted history's run state.
	restrictedRuns restrictedRunRegistry
	// mux is a recording wrapper around http.ServeMux (router_mux.go).
	// Same Handle/HandleFunc surface, plus the registered route table —
	// which the method guards and the spec-drift test both need.
	mux *routeMux
	db  *sql.DB
	// Docs presence (#5166): in-memory only, never persisted.
	documentPresenceHub *documentPresenceHub
	entityCursorOnce    sync.Once
	entityCursorKey     []byte
	logger              *slog.Logger
	// webhookHandler is kept so the server can build the dispatcher that
	// EXECUTES what the webhook route accepts. Acceptance and execution are
	// separate objects on purpose — this reference is the only thing that
	// joins them, and it is read once at boot rather than used to dispatch.
	webhookHandler *WebhookHandler
	// webhookAuthorizer is the dispatcher's authorizer, kept for the same
	// reason: it is the other half of the join, and the end-to-end tests need
	// to hold it open mid-decision.
	webhookAuthorizer *WebhookAuthorizer
	authMw            *AuthMiddleware
	// mutationRoutes records the {method, pattern, role} of every mutation
	// route registered through authedMut / authedSelfMut. It is the walkable
	// route table http.ServeMux refuses to expose — the enumeration test
	// (route_authz_invariant_test.go) iterates it to assert complete
	// mediation: every state-changing endpoint declares a role at
	// registration, so a new mutation route that forgets its gate fails the
	// build instead of shipping silently open (Saltzer & Schroeder). See
	// rbac_routes.go for the recording wrappers.
	mutationRoutes []mutRoute
	// adminRoutes records the {method, pattern} of every admin-console READ
	// route registered through authedAdmin — the GET surface behind the
	// ADMIN+ floor (#865). Mutations already carry roleManage via authedMut;
	// this is the read half. The floor invariant walks it (and source-scans
	// router_admin.go) so an admin read that forgets its gate fails the build.
	adminRoutes []adminRoute

	// instanceRoutes records every route behind the instance gate
	// (authedInstance / authedInstanceMut, instance_admin.go), so the
	// invariants can enumerate what only an instance admin may call.
	instanceRoutes []instanceRoute
	demoWorkspace  string
	demoScenarioMu sync.Mutex

	// e2eFixtures registers the browser-test seed surface under
	// /api/v1/e2e/ (e2e_fixtures.go). Set only by WithE2EFixtures, which the
	// server passes only when E2EFixturesEnabled says so; a router built
	// without it has no such routes at all.
	e2eFixtures   bool
	sessionsStore sessions.Store
	// revokeNotifiers are extra transports (beyond r.hub) that get an
	// immediate in-process signal on session revocation — see
	// WithSessionRevocationNotifiers and newNotifyingSessionStore.
	revokeNotifiers []SessionRevocationNotifier
	socketPath      string
	internalToken   string
	internalBaseURL string
	// internalLoopbackURL is for in-daemon HTTP calls (e.g. the webhook
	// secret resolver) that hit our own internal API. internalBaseURL is
	// designed for containers (host.docker.internal:<port>) and dialing
	// it from the daemon depends on the host's /etc/hosts mapping —
	// fragile on multi-host lab networks. Use the loopback variant
	// (typically 127.0.0.1:<port>) instead when set. (Issue #535.)
	internalLoopbackURL string
	hub                 *ws.Hub
	orch                *orchestrator.Orchestrator
	// admission is the read side of host admission control (#1668). nil =
	// not wired; GET /api/v1/runtime/capacity then reports enabled:false.
	admission     AdmissionSnapshotter
	keeperGK      gatekeeper.Evaluator
	keeperSecrets SecretGetter
	// keeperContainer is the process's ONE container provider — server.go
	// passes deps.Container here, and leaves it nil when the server has none
	// (--no-docker, or a provider that failed to build). The name records its
	// first consumer, not an exclusive owner; read it through activeContainer.
	keeperContainer  provider.ContainerProvider
	containerCleanup *resourcelifecycle.Controller
	agentRunStopper  AgentRunStopper
	// loginRefresher renews provider logins (docs/prd/provider-logins.md
	// §5.3). Built in registerCrewRoutes; the server reads it through
	// LoginRefresher to run it from the credential monitor's tick.
	loginRefresher *ProviderLoginRefresher
	keeperConfig   *config.KeeperConfig
	keeperSettings *keepercfg.Store // runtime instance judge config layered over keeperConfig; nil → env values only
	// keeperHandler is kept so the credential path's wiring is assertable. It is
	// the seam the judge profile crosses, and a constructor call that is simply
	// absent is invisible to any test that builds the handler itself.
	keeperHandler  *KeeperHandler
	govModelStatus GovModelStatusProvider
	// govModelJudge is the same resolver as govModelStatus, concretely typed so
	// the admin judge routes can build a candidate hosted judge. nil → those
	// routes 503.
	govModelJudge       *GovModelResolver
	composioConfig      *config.ComposioConfig
	credentialsConfig   *config.CredentialsConfig
	keeperConvReader    ConversationReader
	convSearcher        ConversationSearcher
	missionCallback     MissionCallback
	scheduleUpdater     ScheduleUpdater
	logWriter           *logcollector.Writer
	publicPagePasswords config.PublicPagePasswordsConfig
	pagePublicHandler   *PagePublicHandler
	allowSignup         bool
	googleClientID      string
	googleSecret        string
	authBaseURL         string
	license             *license.License
	agentHandler        *AgentHandler
	// credentialHandler and skillGenHandler are stashed at
	// registerCrewsRoutes time so the registerInternalRoutes step
	// can wire the matching /api/v1/internal/credentials and
	// /api/v1/internal/skills/generate adapters without re-
	// constructing a parallel instance (matters for state-bearing
	// fields like the SkillGenerateHandler's per-workspace LLM
	// credential cache). nil-safe — adapters skip registration when
	// the parent handler isn't wired (test routers, early init).
	credentialHandler   *CredentialHandler
	skillGenHandler     *SkillGenerateHandler
	skillPropHandler    *SkillProposedHandler
	hybridSearchHandler *MemoryHybridSearchHandler
	// attachmentHandler is retained so the internal (agent) attachment routes
	// registered in router_internal.go wrap the SAME instance the public routes
	// use. Both doors share one write path on purpose — see
	// issue_attachments_internal.go. nil when registerOrchestrationRoutes has
	// not run (test routers); the internal routes then skip registration.
	attachmentHandler                *AttachmentHandler
	pageProjectsPath                 string
	pageBuildImage                   string
	stopBuildResults                 context.CancelFunc
	pageBuildImageLookup             func(context.Context) ([]string, error)
	pageRuntimeOrigin                string
	pageRuntimeDerived               bool
	pageRuntimeDevelopmentSameOrigin bool
	// workbookEditorDetail answers GET /api/v1/admin/instance/workbook-editor;
	// nil while the embedded workbook editor is off.
	workbookEditorDetail func() any
	// workbookEditorBundle names the editor bundle new workbook editor
	// sessions frame; nil while the embedded workbook editor is off.
	workbookEditorBundle func(*http.Request) (digest, url string)
	pageStudioOrigin     string
	storagePath          string // base path for crew file storage
	catalogFetcher       *devcontainer.CatalogFetcher
	runtimeFetcher       *devcontainer.RuntimeFetcher
	dockerClient         *dockerclient.Client
	// instanceBackups is Admin › Backups across the instance, kept so tests
	// can point its instance backup at a temp directory.
	instanceBackups      *InstanceBackupsHandler
	imageBuilder         devcontainer.ImageBuilder
	featureCacheDir      string
	provisionBuildLimits devcontainer.BuildLimits
	prepareCrewsAhead    bool
	legacyImageEviction  bool
	installationID       string
	portExposeRegistry   *PortExposeRegistry // closed via Shutdown() on server stop
	// providerLogins owns the device-code sign-in pollers (#2428); stopped
	// via Shutdown() so a pending sign-in is left for the next process to
	// resume rather than polled by a goroutine outliving the listener.
	providerLogins         *ProviderLoginHandler
	portExposePublicURL    string       // e.g. http://crewship.example.com:8080, used to build capability URLs
	portExposeNetwork      string       // Docker bridge name; falls back to handler default when empty
	authRateLimitedMux     http.Handler // mux wrapped with auth rate limiter
	apiRateLimitedMux      http.Handler // mux wrapped with general API rate limiter
	credTestRateLimitedMux http.Handler // mux wrapped with /credentials/test limiter (defence against credential-validation oracle abuse)

	// credRevealRateLimitedMux wraps the ONE route that returns a stored
	// secret in plaintext (PRD-CREDENTIALS-V2-2026 §2.6 L6). Far tighter
	// than every other bucket, and it must be selected BEFORE the general
	// branch below: authenticated CLI tokens are exempt from the general
	// per-IP bucket (#1333), so a reveal that fell through to it would be
	// unthrottled for exactly the caller shape we care most about.
	credRevealRateLimitedMux http.Handler
	// authRL/apiRL/credTestRL/credRevealRL are the underlying limiters behind
	// the wrapped muxes above, retained so a runtime override from the admin
	// Rate Limiters console (ratelimitStore.OnChange) can retune them in place
	// — SetReqPerMin — without rebuilding the handler chain.
	sharedSearch   *sharedSearchLimiter
	authRL         *RateLimiter
	apiRL          *RateLimiter
	credTestRL     *RateLimiter
	credRevealRL   *RateLimiter
	ratelimitStore *ratelimitcfg.Store // runtime-tunable limiter values; nil → shipped defaults
	cappedMux      http.Handler        // body-capped mux, NOT rate-limited — the #1333 authenticated-CLI exemption routes here directly
	cliExemptNeg   *cliExemptNegCache  // bounded negative cache of failed exemption lookups — stops spoofed CLI-prefix bearers from forcing an unthrottled DB lookup per request
	auditAlerts    *auditChainAlerter  // audit chain break/reseal alerts (audit_chain_alerts.go)
	journal        journal.Emitter     // Crew Journal emitter; nil → emits become no-ops so dev builds without the server-level wiring still work
	consolidator   *consolidate.Consolidator
	// outputBasePath is the host-side root that the container
	// provider bind-mounts. PR-E F6 uses this to resolve per-agent
	// and per-crew PERSONA + peers/ paths without going through the
	// container. Empty → persona / peers endpoints respond 503
	// "storage not configured" rather than 404.
	//
	// It is also the root the consolidator surfaces resolve their
	// per-crew memory output from: there used to be a second field
	// holding a supposed "crew memory root", but a host process has no
	// such thing — /crew/shared/.memory is per-crew bind of
	// {outputBasePath}/crews/{crewID} (#1663).
	outputBasePath string
	// memoryVersionsBlobRoot is the v90 content-addressed blob
	// directory ApproveProposal records under. Empty disables
	// versioning on approve (the approve still succeeds; the
	// canonical merge just doesn't record an audit row).
	memoryVersionsBlobRoot string
	memoryInventoryRoot    string
	// hybridSearchEmbedder + hybridSearchProvider feed the
	// MemoryHybridSearchHandler. Either may be nil; the underlying
	// memory.HybridSearch degrades gracefully (FTS-only when
	// embedder is nil, episodic-only when provider is nil).
	hybridSearchEmbedder episodic.Embedder
	hybridSearchProvider WorkspaceMemoryProvider
	provisioning         *ProvisioningHandler // exposed via Provisioning() so chatbridge can auto-trigger builds
	// automations is exposed via Automations() so cmd_start can hand the
	// handler a refresh hook into the in-memory automation.Registry. Without
	// it a newly created rule would not fire until the 60s tick, which reads
	// as "the automation is broken" to whoever just saved it.
	automations *AutomationHandler
	// pages is the PageHandler behind the page routes, exposed via Pages() so
	// the boot path can give it the automation registry-refresh hook and start
	// its freshness sweeper on the same instance.
	pages *PageHandler
	// backupPlans is the backup scheduler and run executor behind Admin ›
	// Backups (plans, runs, overview), exposed via BackupPlans() so the boot
	// path starts its loop on the same instance the routes queue runs into.
	backupPlans *backupplan.Service
	// PipelinesHandler is exposed (capitalised) so the orchestrator
	// boot path can hand it the AgentRunner adapter post-construction.
	// The router builds handlers before the orchestrator is fully
	// initialised, so two-phase wiring is the cheapest fix.
	PipelinesHandler *PipelineHandler

	// steerer delivers mid-turn steering messages (POST
	// /api/v1/chats/{chatId}/steer). The chatbridge.Bridge satisfies it.
	// Wired post-construction from cmd_start (same boot-order reason as
	// the scheduler / provisioning enqueuer); nil → the steer route
	// returns 503. The SteerHandler holds this pointer indirectly via
	// the Router so SetSteerer can rewire it after the bridge is built.
	steerer      Steerer
	steerHandler *SteerHandler

	// credentialWaitPoker (Chat v5 B9, chat_credential_wait_poke.go) is
	// called after a successful credential mutation so a chat message
	// waiting for a model credential runs without waiting for the sweep.
	credentialWaitPoker atomic.Pointer[func()]

	// authHandler is the live AuthHandler created during route
	// registration. Stored on the Router so server.New can call
	// ArmDeployRaceWindow on the same instance that
	// /api/v1/bootstrap actually dispatches to — otherwise the armed
	// token lives on a handler the dispatcher never reaches.
	authHandler *AuthHandler
	// recoveryHandler is the live password-recovery handler, kept so
	// Shutdown can let its in-flight reset mails finish.
	recoveryHandler *RecoveryHandler

	// assignmentHandler is the live AssignmentHandler created during
	// route registration. Stored on the Router so the server boot path
	// can start the stuck-QUEUED sweeper (StartStuckQueueSweeper) on
	// the same instance the HTTP dispatch routes use — a second
	// instance would work (the sweeper is stateless over the DB) but
	// would split journal/log wiring across two handlers for no gain.
	assignmentHandler *AssignmentHandler

	// queryHandler is the live QueryHandler created during route
	// registration. Stored for the same reason as assignmentHandler above:
	// the boot path starts the escalation expiry sweeper
	// (StartEscalationExpirySweeper) on the instance the HTTP routes use, so
	// the sweeper's journal emitter and its in-memory waiter map are the ones
	// a resolving request would touch. A second instance would expire rows
	// correctly and then fail to wake anybody waiting on them, which is the
	// half-fix this field exists to prevent.
	queryHandler *QueryHandler

	// version is the ldflags-injected binary version (e.g. "v0.1.0-beta.1"
	// or "dev" for local builds). Surfaced on GET /api/v1/system/version
	// so the web UI can render an "update available" banner.
	version string

	// build is the resolved build identity — commit, build time, dirty flag
	// (#1645). Set alongside version by SetBuild; zero until then, which is
	// why the version handler re-resolves rather than trusting a zero value.
	build buildinfo.Info

	// policyResolver is the shared per-crew autonomy + behavior_mode
	// resolver introduced by PR-B F2. Carried on Router so PATCH
	// handlers can invalidate the cache (otherwise subsystems would
	// see stale values for up to the 10s TTL after an operator flip).
	// PR-C / PR-D / PR-E consumers will read through this same
	// instance. policyResolverOnce serialises lazy init — concurrent
	// HTTP handlers calling PolicyResolver() at startup would
	// otherwise race on the field and risk constructing two resolvers
	// (and Invalidate hitting the wrong cache).
	policyResolver     *policy.Resolver
	policyResolverOnce sync.Once

	// auxModels carries the PR-B F3 auxiliary-model assignment per
	// slot. Read by the system aux-status endpoint (and future PR-C
	// evaluators) to look up the resolved provider/model/timeout for
	// each subsystem. Unset → AuxModels() falls back to
	// llm.DefaultAuxiliaryModels so the diagnostic surface stays
	// useful in dev / test builds that haven't wired explicit config.
	auxModels    llm.AuxiliaryModels
	auxModelsSet bool

	// keeperAuxSettings layers the runtime per-slot overrides over auxModels.
	// nil → boot-time values only (CLI processes, most tests).
	keeperAuxSettings *keepercfg.AuxStore

	// Keeper Phase 2 (PR-C / PRD §6 F4) evaluators. Optional — the
	// router_internal route registration passes whichever are non-nil
	// to NewKeeperPhase2Handler; the handler returns 503 for nil
	// evaluators so partial rollouts have a deterministic surface.
	// Wired via SetKeeperPhase2Evaluators from the server bootstrap
	// where the aux-LLM providers (PR-B F3) get resolved.
	skillReviewEval *gatekeeper.SkillReviewEvaluator
	behaviorEval    *gatekeeper.BehaviorEvaluator
	memHealthEval   *gatekeeper.MemoryHealthEvaluator
	negativeEval    *gatekeeper.NegativeLearningEvaluator

	// keeperPhase2 is the single Phase 2 handler instance, shared by the
	// sidecar IPC routes and the operator-facing manual-run route (#1555).
	// Both registrars ask for it through keeperPhase2Handler(); the admin
	// registrar runs first, so constructing it there and again in the
	// internal one would give the two surfaces different handlers — and the
	// evaluators are captured by value, so the second copy could silently
	// hold a different set.
	keeperPhase2     *KeeperPhase2Handler
	keeperPhase2Once sync.Once

	// runVerdict* back the post-run outcome verdict (#1403). Every
	// production call site — the internal-runs terminal handler (ad-hoc
	// agent runs) and every pipeline.NewWiredExecutor (routine runs:
	// HTTP, boot-resume, cron scheduler) — holds the RunVerdict method
	// rather than its result, so they all share one built provider
	// without any of them capturing it. nil provider (after resolution)
	// means the slot is unconfigured/unbuildable; callers treat that as
	// "feature off".
	//
	// Cached on the wiring it was built from rather than behind a
	// sync.Once (#1556): the run_summary and fallback aux slots are
	// runtime-settable, and a once-built provider made those two the only
	// slots whose override needed a server restart. Keyed on
	// provider|model|ollama-endpoint so an edit is live on the next
	// verdict and an unchanged wiring still reuses one HTTP client.
	runVerdictCache auxProviderCache

	// curatorCache backs every consumer of the curator slot — the
	// operator-model extractor's daily sweep (#1669) and memory
	// consolidation (#1695) — on the same terms: resolved per use so an
	// aux-slot edit is live on the next one, cached on the wiring so an
	// unchanged slot reuses one HTTP client.
	//
	// One cache for one slot rather than one per caller: they resolve the
	// same provider, model and endpoint, so a cache each would mean two
	// keep-alive'd clients (and for Ollama two model loads) for a wiring
	// that is by construction identical.
	curatorCache auxProviderCache

	// internalHandler is retained (it is otherwise local to
	// registerInternalRoutes) so shutdown can drain its in-flight
	// post-run verdict goroutines before the journal writer closes.
	internalHandler *InternalHandler
}

// DrainVerdicts drains in-flight post-run verdict goroutines across both
// call sites — ad-hoc agent runs (InternalHandler) and routine runs
// (PipelineHandler) — bounded by timeout so a wedged LLM call can't hang
// shutdown. Invoked from the server's shutdown sequence AFTER the HTTP
// listener stops but BEFORE the journal writer closes, so a verdict that
// was mid-generation still records its journal entry (#1403).
func (r *Router) DrainVerdicts(timeout time.Duration) {
	if r.internalHandler != nil {
		r.internalHandler.DrainVerdicts(timeout)
	}
	if r.PipelinesHandler != nil {
		r.PipelinesHandler.DrainVerdicts(timeout)
	}
}

// activeContainer returns the container provider this process is holding, or
// nil when it has none. One field, one object: server.go wires deps.Container
// into keeperContainer, and that is the provider every crew container is
// created through — reading it under this name keeps the "which runtime is
// actually in use" question from looking like a keeper concern.
func (r *Router) activeContainer() provider.ContainerProvider { return r.keeperContainer }

// RunVerdict resolves the run_summary aux slot to the LLM provider, model and
// per-call budget in force RIGHT NOW, for the post-run outcome verdict
// (#1403). It matches runverdict.Resolver, so call sites pass the method
// rather than its result.
//
// Resolved per verdict, not once at boot (#1556). run_summary and the fallback
// slot behind it are runtime-settable from the console; a provider built once
// and handed to the executors made those the only two of the seven aux slots
// whose override took effect on the next server start rather than the next
// evaluation. The provider is still built at most once per distinct wiring —
// it carries a keep-alive'd HTTP client, and for Ollama a rebuild can mean a
// cold model load — the same cache shape the four Keeper Reviews slots use in
// internal/server/keeper_aux_live.go.
//
// The budget is the third return, applied by runverdict.GenerateAndEmit
// (#1615). It used to be dropped here, which made run_summary the one aux
// budget nothing read: both production call sites hand the verdict a
// background context, so the operator's number bounded nothing at all while
// sitting on the Judge models card beside four that #1601 had made live. It
// is deliberately NOT part of the provider's identity — lowering a timeout
// must not rebuild a client — so it is re-read from the slot on every call,
// cache hit included.
//
// A nil provider means the slot is unconfigured or unbuildable (e.g. no
// ANTHROPIC_API_KEY). Callers must read that as "verdict generation is off",
// not as an error; a later fix to the wiring is picked up on the next call.
func (r *Router) RunVerdict() (llm.Provider, string, time.Duration) {
	return r.auxProvider(llm.SlotRunSummary, &r.runVerdictCache,
		"run verdict: run_summary", "outcome verdicts disabled")
}

// UserModelAux resolves the curator aux slot for the operator-model
// extractor (#1669), on the same per-call terms as RunVerdict and for the
// same reason: the slot is runtime-settable and the sweep that uses it
// runs daily in a long-lived process, so a pair captured at boot is a
// pair the operator's edit cannot reach.
//
// The curator slot is the right one by its own documented purpose —
// "memory consolidation, skill review" (internal/llm/aux.go) — and since
// #1695 the consolidator resolves it through ConsolidatorAux, so the two
// memory consumers of the slot no longer disagree about where their model
// comes from.
//
// The third return is the slot's per-call budget, which the extractor
// applies. #1601 was that field reaching no evaluator; here an unbounded
// call would not fail one extraction but stall the whole daily sweep,
// whose context lives until server shutdown.
//
// A nil provider means "extraction is off", not an error.
func (r *Router) UserModelAux() (llm.Provider, string, time.Duration) {
	return r.auxProvider(llm.SlotCurator, &r.curatorCache,
		"user model: curator", "operator-model extraction disabled")
}

// ConsolidatorAux resolves the curator aux slot for memory consolidation
// (#1695) — the subsystem the slot's own description has always named
// ("Skill review + memory consolidation" on the Judge models card, in
// keepercfg.AuxLabels and in the aux-status endpoint).
//
// It did not read it. The summariser was built in server bootstrap straight
// from KEEPER_OLLAMA_URL + KEEPER_MODEL, once, and bypassed
// AuxiliaryModels / ResolveAux / the override store entirely — so an
// operator repointing curator changed only skill review, consolidation was
// Ollama-only whatever the slot said, and the same instance backed the
// orchestrator's conversation compaction on that unadvertised wiring.
//
// Same per-use terms as RunVerdict and UserModelAux: resolved on each
// consolidation rather than captured, because the consolidator is built at
// boot and lives for the process. internal/server's auxSummarizer is the
// consumer, and it keeps cfg.Keeper.* as the fallback for the
// no-API-key install the way buildAuxGatekeeper does.
//
// A nil provider means "this slot has nothing buildable behind it", which
// the caller reads as "use the local fallback", not as an error.
func (r *Router) ConsolidatorAux() (llm.Provider, string, time.Duration) {
	return r.auxProvider(llm.SlotCurator, &r.curatorCache,
		"memory consolidation: curator", "consolidation falls back to KEEPER_OLLAMA_URL")
}

// auxProviderCache memoises one slot's built (provider, model) pair
// against the wiring it was built from.
//
// Cached on a fingerprint rather than behind a sync.Once (#1556): every
// aux slot and the fallback behind it are runtime-settable, and a
// once-built provider makes a slot one whose override needs a server
// restart. Keyed on provider|model|ollama-endpoint|credential so an edit
// is live on the next call and an unchanged wiring still reuses one
// keep-alive'd HTTP client (for Ollama, a rebuild can mean a cold model
// load).
type auxProviderCache struct {
	mu       sync.Mutex
	fpr      string
	provider llm.Provider
	model    string
	// warned is the last failure already reported, so a slot that cannot
	// be built logs once per distinct problem rather than once per call.
	warned string
}

// auxProvider is the shared body of RunVerdict / UserModelAux. what names
// the caller and slot for the log line ("run verdict: run_summary");
// consequence says what stops working ("outcome verdicts disabled").
// The third return is the slot's per-call budget; callers that bound the
// call themselves may ignore it.
func (r *Router) auxProvider(slot llm.Slot, cache *auxProviderCache, what, consequence string) (llm.Provider, string, time.Duration) {
	aux, err := llm.ResolveAux(r.AuxModels(), slot)
	if err != nil {
		r.dropAuxProvider(cache, what+" aux slot resolve failed; "+consequence, err)
		return nil, "", 0
	}
	// An "ollama" slot must dial the endpoint the instance is configured with —
	// the judge endpoint is itself runtime-settable — rather than whatever
	// KEEPER_OLLAMA_URL the process started with.
	var ollamaBase string
	if aux.Provider == keepercfg.ProviderOllama && r.keeperSettings != nil {
		ollamaBase = r.keeperSettings.Effective().EndpointURL.Value
	}
	// The pinned vault key is part of the built provider's identity (#1554), so
	// it belongs in the fingerprint: repointing a slot at a different
	// subscription has to rebuild, not reuse a client authenticated with the
	// key the operator just moved away from.
	//
	// Bounded: this resolves the key on the first call rather than at boot,
	// and a wedged database must not hang a run's teardown — nor hold this lock
	// for longer than the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	credID := r.keeperAuxSettings.CredentialFor(string(slot))
	// Checked on every call: a cache hit must not keep spending a key that has
	// since been bound to approved hosts. Dropping the id changes the
	// fingerprint, so the slot rebuilds on the server's own key.
	withheld := !auxCredentialUsable(ctx, r.db, credID)
	if withheld {
		credID = ""
	}
	fpr := aux.Provider + "|" + aux.Model + "|" + ollamaBase + "|" + credID

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.provider != nil && cache.fpr == fpr {
		// The budget comes from the freshly resolved slot, not the cache:
		// it is not part of the provider's identity (changing a timeout
		// must not force an HTTP client rebuild) and it must still be live
		// on the next call after an operator lowers it.
		return cache.provider, cache.model, aux.Timeout
	}

	if withheld {
		r.logger.Warn("keeper: evaluator credential is bound to approved hosts; the slot falls back to the server's own key",
			"provider", aux.Provider, "model", aux.Model)
	}
	provider, err := buildAuxWithCredential(ctx, aux, ollamaBase, credID, NewAuxCredentialLookup(r.db), r.logger)
	if err != nil {
		r.dropAuxProviderLocked(cache, what+" provider build failed; "+consequence, err)
		return nil, "", 0
	}
	cache.provider, cache.model, cache.fpr = provider, aux.Model, fpr
	cache.warned = ""
	return provider, aux.Model, aux.Timeout
}

// dropAuxProvider forgets any cached provider and logs why. Forgetting
// matters: the operator moved the slot to a wiring that does not resolve,
// and quietly billing the model they moved away from would be worse than
// the feature being off.
func (r *Router) dropAuxProvider(cache *auxProviderCache, msg string, err error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	r.dropAuxProviderLocked(cache, msg, err)
}

// dropAuxProviderLocked is dropAuxProvider for callers already holding
// the cache mutex.
func (r *Router) dropAuxProviderLocked(cache *auxProviderCache, msg string, err error) {
	cache.provider, cache.model, cache.fpr = nil, "", ""
	key := msg + ": " + err.Error()
	if cache.warned == key {
		return
	}
	cache.warned = key
	if r.logger != nil {
		r.logger.Warn(msg, "error", err)
	}
}

// SetKeeperPhase2Evaluators is the legacy post-construction setter.
//
// DEPRECATED: call WithKeeperPhase2Evaluators as a RouterOption on
// NewRouter instead. registerInternalRoutes constructs
// NewKeeperPhase2Handler captures these evaluator pointers BY VALUE at
// route registration time. Calling this setter AFTER NewRouter has
// returned writes to Router fields the live handler has already
// snapshotted as nil — the endpoint then 503s forever for the rest of
// the process lifetime. Kept on the type for backward compatibility
// with tests that build a Router stepwise; production callers must
// pass the option.
func (r *Router) SetKeeperPhase2Evaluators(
	skillReview *gatekeeper.SkillReviewEvaluator,
	behavior *gatekeeper.BehaviorEvaluator,
	memoryHealth *gatekeeper.MemoryHealthEvaluator,
	negative *gatekeeper.NegativeLearningEvaluator,
) {
	r.skillReviewEval = skillReview
	r.behaviorEval = behavior
	r.memHealthEval = memoryHealth
	r.negativeEval = negative
}

// keeperPhase2Handler returns (lazily constructs) the shared Keeper Phase 2
// handler. Nil evaluators are fine and deliberate: the handler answers 503
// "not configured" per endpoint so a partial rollout has a deterministic
// surface instead of a missing route.
//
// Evaluators are captured by value here, which is why
// SetKeeperPhase2Evaluators is deprecated: calling it after registration
// writes fields this handler has already snapshotted.
func (r *Router) keeperPhase2Handler() *KeeperPhase2Handler {
	r.keeperPhase2Once.Do(func() {
		h := NewKeeperPhase2Handler(
			r.db, r.internalToken, r.PolicyResolver(),
			r.skillReviewEval, r.behaviorEval, r.memHealthEval, r.negativeEval,
			r.logger,
		).WithMemoryBase(r.outputBasePath) // #1037: derive lesson write target server-side, not from the request body
		// Same broadcaster the credential-path KeeperHandler gets — the F4
		// endpoints write to the same inbox and owe the same realtime push
		// (#1001 M0).
		if r.hub != nil {
			h.WithBroadcaster(&keeperWSBroadcaster{hub: r.hub})
		}
		r.keeperPhase2 = h
	})
	return r.keeperPhase2
}

// BehaviorRecorder exposes the shared Phase-2 handler for the sampled
// post-tool-call path (#2575). The observer in internal/server routes every
// sampled behavior verdict through the same persistence the synchronous
// POST /api/v1/keeper/behavior endpoint uses; this is how it reaches that
// half without the router handing out its internals. Returns the lazily
// constructed handler — never nil.
func (r *Router) BehaviorRecorder() *KeeperPhase2Handler { return r.keeperPhase2Handler() }

// PolicyResolver returns (lazily constructs) the shared per-crew
// policy resolver. Callers should always go through this rather
// than constructing their own — sharing the cache is what makes
// Invalidate work end-to-end. sync.Once guarantees a single
// resolver instance even under concurrent first-call races.
func (r *Router) PolicyResolver() *policy.Resolver {
	r.policyResolverOnce.Do(func() {
		r.policyResolver = policy.NewResolver(r.db)
	})
	return r.policyResolver
}

// AuxModels returns the wired PR-B F3 auxiliary-model config, or
// llm.DefaultAuxiliaryModels() when WithAuxiliaryModels was not
// passed. Callers should always go through this rather than reading
// r.auxModels directly — the default fallback keeps the aux-status
// endpoint useful in test/dev builds and prevents PR-C evaluators
// from blowing up on a zero-valued struct (every Provider would be
// "" → ResolveAux would error). Production wires the real config via
// WithAuxiliaryModels.
//
// When the runtime override store is wired it wins: it holds the same boot-time
// values as its inherited layer, so this returns the config in force rather than
// the one captured at construction. Every caller goes through here, which is why
// an admin edit reaches the aux-status surface and the run-verdict provider
// without a restart.
func (r *Router) AuxModels() llm.AuxiliaryModels {
	if r.keeperAuxSettings != nil {
		return r.keeperAuxSettings.Resolved()
	}
	if !r.auxModelsSet {
		return llm.DefaultAuxiliaryModels()
	}
	return r.auxModels
}

// KeeperAuxSettings exposes the runtime evaluator-override store for the admin
// handlers. nil when unwired — callers must surface that as 503 rather than
// silently pretending the write landed.
func (r *Router) KeeperAuxSettings() *keepercfg.AuxStore {
	return r.keeperAuxSettings
}

// SetVersion records the binary version for the version-info endpoint.
// Called from cmd_start.go after construction because the version lives
// in package main as an ldflags-injected var and can't be referenced
// from internal/api.
//
// Prefer SetBuild: version alone cannot identify a build, because every
// binary an ldflags-less `go build` has ever produced reports "dev".
// LoginRefresher is the provider-login refresher the router built, for the
// server to run on the credential monitor's tick (or standalone when there
// is no monitor). nil before the routes are registered.
func (r *Router) LoginRefresher() *ProviderLoginRefresher { return r.loginRefresher }

func (r *Router) SetVersion(v string) {
	r.SetBuild(v, "", "")
}

// SetBuild records the full ldflags-injected build identity (#1645) —
// main.version, main.commit and main.date — for GET /api/v1/system/version.
// Commit and date may be the in-source placeholders; buildinfo.Resolve
// discards those and falls back to the binary's embedded VCS stamps, which
// is the only source a dev-slot build has.
//
// Called from cmd_start.go before the listener starts, for the same reason
// SetVersion is: the vars live in package main.
func (r *Router) SetBuild(version, commit, date string) {
	r.version = version
	r.build = buildinfo.Resolve(version, commit, date)
}

// Provisioning returns the registered ProvisioningHandler so wiring code (e.g.
// cmd_start) can hand it to chatbridge as a ProvisioningEnqueuer. Returns nil
// when registerRoutes hasn't run yet (e.g. tests that build a Router by hand).
func (r *Router) Provisioning() *ProvisioningHandler {
	return r.provisioning
}

// Automations returns the registered AutomationHandler so cmd_start can wire
// its registry-refresh hook. Returns nil when registerRoutes hasn't run yet.
func (r *Router) Automations() *AutomationHandler {
	return r.automations
}

// Pages returns the PageHandler the page routes dispatch to, so the boot path
// can hand it the same registry-refresh hook (a wake gate authored through
// PATCH /pages must fire on the next push, not on the next 60s tick) and start
// its freshness sweeper on the instance whose clock and journal the request
// paths use. Returns nil when registerRoutes hasn't run yet.
//
// Several PageHandlers are constructed — one per route file, each stateless
// over the database — and this is deliberately the one behind create, update,
// delete and the public push path, which is where both hooks belong.
func (r *Router) Pages() *PageHandler {
	return r.pages
}

// BackupPlans returns the backup scheduler service so server startup can
// Start its loop (boot recovery, due plans, the run queue). Nil before the
// admin routes are registered.
func (r *Router) BackupPlans() *backupplan.Service {
	return r.backupPlans
}

// AuthHandler returns the registered AuthHandler so server startup code can
// call ArmDeployRaceWindow on the same instance the /api/v1/bootstrap
// route dispatches to. Returns nil when registerAuthRoutes hasn't run yet
// (handler-only tests that build a Router by hand).
func (r *Router) AuthHandler() *AuthHandler {
	return r.authHandler
}

// Assignments returns the registered AssignmentHandler so server startup
// code can start the stuck-QUEUED sweeper on the same instance the
// dispatch routes use. Returns nil when registerOrchestrationRoutes
// hasn't run yet (handler-only tests that build a Router by hand).
func (r *Router) Assignments() *AssignmentHandler {
	return r.assignmentHandler
}

// Queries returns the live QueryHandler (nil before route registration) so
// the boot path can start the escalation expiry sweeper on it.
func (r *Router) Queries() *QueryHandler {
	return r.queryHandler
}

// Journal returns the journal emitter or a no-op if unset. Handlers should
// use this instead of accessing the field directly so the nil-guard lives

func (r *Router) Journal() journal.Emitter {
	if r.journal == nil {
		return noopEmitter{}
	}
	return r.journal
}

// noopEmitter swallows Emit calls so early-init code paths and tests that
// don't wire a real writer still compile and run. It returns a synthesized
// ID so callers treating the return value as "something happened" stay
// happy.
//
// EXCEPTION: run.* lifecycle entries are the canonical source of truth
// for agent runs after Phase J of unified-journal — silently dropping
// them in production would leave the dashboard, KPIs and recovery loop
// blind to runs that did happen. So when a run.* type is emitted into
// the noop, we log loudly AND return an error. Handlers that check err
// (CreateRun, UpdateRun, runAssignment, peer query) will then 500
// rather than acknowledging a phantom success. Non-run entries pass
// through silently to preserve test ergonomics.

type noopEmitter struct{}

// errJournalNotWired is returned by noopEmitter for run lifecycle
// entries so callers fail loudly instead of silently dropping the
// canonical run record.
var errJournalNotWired = errors.New("journal emitter not wired (SetJournal not called); run lifecycle event dropped")

func (noopEmitter) Emit(_ context.Context, e journal.Entry) (string, error) {
	if strings.HasPrefix(string(e.Type), "run.") {
		// The trace id is not logged: on the artifact run paths it is decoded
		// from the caller's bearer capability (internaltoken.ValidateAgentRunToken),
		// and a credential's parts do not belong in logs. Whether the entry had
		// one is enough to diagnose a missing SetJournal.
		slog.Default().Error("journal not wired — run lifecycle entry dropped",
			"entry_type", e.Type,
			"workspace_id", e.WorkspaceID,
			"has_trace_id", e.TraceID != "")
		return "", errJournalNotWired
	}
	if e.ID != "" {
		return e.ID, nil
	}
	return "noop", nil
}
func (noopEmitter) Flush(_ context.Context) error { return nil }

func NewRouter(db *sql.DB, jwtSecret string, logger *slog.Logger, opts ...RouterOption) (*Router, error) {
	// db is non-optional. NewAuthMiddleware joins to user_sessions on
	// every authed request, and the workspace-membership middleware
	// runs queries before any handler is reached. The previous code
	// accepted nil here and the failure mode was the first authed
	// request panicking with a nil-pointer dereference — fail at
	// construction so deployment-wiring bugs surface in startup logs
	// instead of production traffic.
	if db == nil {
		return nil, fmt.Errorf("new router: db is required")
	}
	validator, err := auth.NewJWTValidator(jwtSecret)
	if err != nil {
		return nil, fmt.Errorf("new router: create JWT validator: %w", err)
	}

	// Deferred touches keep the last_used_at write off the request path;
	// see internal/auth/sessions/touch_queue.go. Server shutdown flushes them.
	sessionsStore := sessions.NewDBStore(db).WithDeferredTouches()
	authMw := NewAuthMiddleware(validator, sessionsStore, db, logger)

	r := &Router{
		sharedSearch:  newSharedSearchLimiter(),
		mux:           newRouteMux(),
		db:            db,
		logger:        logger,
		authMw:        authMw,
		sessionsStore: sessionsStore,
		// Seed the build identity from this binary's own VCS stamps so a
		// router whose wiring never reaches SetBuild still names the commit
		// it was compiled from (#1645). The ldflags values overwrite it.
		build: buildinfo.Resolve("", "", ""),
	}

	// Apply options before registering routes so that internalToken,
	// socketPath etc. are available during route setup.
	for _, opt := range opts {
		opt(r)
	}
	r.refreshAgentInboxFlags(context.Background())
	if r.orch != nil {
		r.orch.SetAgentInboxEnabled(r.agentInboxFlags.Enabled)
	}
	var passwordLimitsErr error
	r.publicPagePasswords, passwordLimitsErr = r.publicPagePasswords.Resolve()
	if passwordLimitsErr != nil {
		return nil, fmt.Errorf("new router: %w", passwordLimitsErr)
	}
	r.auditAlerts = &auditChainAlerter{db: r.db, logger: r.logger}
	if writer, ok := r.journal.(interface {
		SetChainBreakObserver(func(context.Context, string, error))
	}); ok {
		writer.SetChainBreakObserver(func(ctx context.Context, workspaceID string, err error) {
			// Agent runs in this workspace fail until an OWNER reseals; say how.
			r.auditAlerts.markResealPending(workspaceID, true)
			r.auditAlerts.raise(ctx, auditChainIncident{Kind: "chain_break", Scope: "workspace", WorkspaceID: workspaceID, Reason: err.Error() + "; " + auditResealHint})
		})
	}

	// Now that options have attached the hub and any extra revocation
	// notifiers, wrap the sessions store so every successful Revoke /
	// RevokeAllForUser — from ANY handler, present or future — pushes an
	// immediate disconnect to live WS/terminal connections (#1255 item 3)
	// instead of waiting for their 30s backstop sweeps. The wrap happens
	// BEFORE registerRoutes so every handler constructed there holds the
	// decorated store. authMw keeps the raw store — it only reads
	// (Get/TouchLastUsed) and never revokes.
	// Docs presence (#5166) ends a tab at once when the credential behind it is
	// revoked: every revocation reaches the stream registry.
	r.documentPresenceHub = newDocumentPresenceHub()
	if r.authMw != nil && r.authMw.streams != nil {
		r.authMw.streams.OnRevoke(r.documentPresenceHub.credentialRevoked)
	}
	notifiers := []SessionRevocationNotifier{r.authMw.streams}
	if r.hub != nil {
		r.hub.SetStreamAuthenticator(r.authMw.authenticateStream)
	}
	for _, notifier := range r.revokeNotifiers {
		if consumer, ok := notifier.(interface {
			SetStreamAuthenticator(func(context.Context, *auth.Claims) (context.Context, func(), error))
		}); ok {
			consumer.SetStreamAuthenticator(r.authMw.authenticateStream)
		}
	}
	if r.hub != nil {
		notifiers = append(notifiers, r.hub)
	}
	notifiers = append(notifiers, r.revokeNotifiers...)
	r.sessionsStore = newNotifyingSessionStore(r.sessionsStore, notifiers...)

	limits, err := r.diffLimits.Resolve()
	if err != nil {
		return nil, err
	}
	r.diffs = newDiffComputeBudget(limits)
	r.registerRoutes()
	if r.craftNativeStartupErr != nil {
		r.Shutdown()
		return nil, fmt.Errorf("new router: native Craft initialization failed: %w", r.craftNativeStartupErr)
	}
	if r.mooringStartupErr != nil {
		r.Shutdown()
		return nil, fmt.Errorf("new router: Mooring initialization failed: %w", r.mooringStartupErr)
	}

	// Close the method-routing hole every Go 1.22 ServeMux has: a request
	// whose method is not registered for a literal path falls through to a
	// sibling wildcard pattern instead of answering 405 (#1489). Must run
	// after every registrar and before the first request. See
	// router_mux.go.
	r.mux.sealMethodGuards()

	// Bound the request body on the public API surface (P3). The cap
	// wraps the mux beneath the rate limiters so it applies to every
	// auth/general/cred-test route, while internal sidecar IPC — which
	// routes straight to r.mux in routeWithRateLimiting and may carry
	// larger trusted payloads — is left to its own per-handler caps.
	capped := logRefusedUploads(logger, withUploadLimit(r.ratelimitStore, BodyCap(maxAPIBodyBytes)(r.mux)))
	r.cappedMux = capped

	// Warm the signin timing-equalizer hash (lockout.go) off the
	// request path. Its generation moved out of package init (#967:
	// eager cost-12 bcrypt added ~290 ms to every CLI invocation of
	// the full binary); kicking it here restores the property that
	// even the server's very first unknown-email signin burns a
	// full-cost compare — while CLI processes, which never construct
	// a Router, never pay for it at all.
	go dummyBcryptHash()

	// Pre-wrap mux with rate limiters (once, not per-request). Values come
	// from the runtime store when one is installed, else the shipped defaults
	// (10 auth / 120 api / 60 cred-test req/min per IP — cred-test is tighter
	// to blunt its use as a credential-validation oracle).
	r.cliExemptNeg = newCLIExemptNegCache()
	authPM, apiPM, credPM := ratelimitcfg.DefaultFor(ratelimitcfg.KeyHTTPAuthPerMin),
		ratelimitcfg.DefaultFor(ratelimitcfg.KeyHTTPAPIPerMin),
		ratelimitcfg.DefaultFor(ratelimitcfg.KeyHTTPCredTestPerMin)
	revealPM := ratelimitcfg.DefaultFor(ratelimitcfg.KeyHTTPCredRevealPerMin)
	if r.ratelimitStore != nil {
		authPM = r.ratelimitStore.Value(ratelimitcfg.KeyHTTPAuthPerMin)
		apiPM = r.ratelimitStore.Value(ratelimitcfg.KeyHTTPAPIPerMin)
		credPM = r.ratelimitStore.Value(ratelimitcfg.KeyHTTPCredTestPerMin)
		revealPM = r.ratelimitStore.Value(ratelimitcfg.KeyHTTPCredRevealPerMin)
	}
	r.authRL = NewRateLimiter(authPM)
	r.apiRL = NewRateLimiter(apiPM)
	r.credTestRL = NewRateLimiter(credPM)
	r.credRevealRL = NewRateLimiter(revealPM)
	r.authRateLimitedMux = r.authRL.Middleware(capped)
	r.apiRateLimitedMux = r.apiRL.Middleware(capped)
	r.credTestRateLimitedMux = r.credTestRL.Middleware(capped)
	r.credRevealRateLimitedMux = r.credRevealRL.Middleware(capped)

	// Push runtime overrides onto the live limiters the moment an admin
	// changes one — no restart, no dropped in-flight buckets.
	if r.ratelimitStore != nil {
		r.ratelimitStore.OnChange(func() {
			r.authRL.SetReqPerMin(r.ratelimitStore.Value(ratelimitcfg.KeyHTTPAuthPerMin))
			r.apiRL.SetReqPerMin(r.ratelimitStore.Value(ratelimitcfg.KeyHTTPAPIPerMin))
			r.credTestRL.SetReqPerMin(r.ratelimitStore.Value(ratelimitcfg.KeyHTTPCredTestPerMin))
			r.credRevealRL.SetReqPerMin(r.ratelimitStore.Value(ratelimitcfg.KeyHTTPCredRevealPerMin))
		})
	}

	if r.documentsSocket != "" {
		secret, err := documents.ReadServiceSecret(r.documentsSecretFile)
		if err != nil {
			r.Shutdown()
			return nil, fmt.Errorf("Docs service credential: %w", err)
		}
		r.documentsServiceSecret = secret
		handler, err := r.DocumentAuthority(context.Background(), secret)
		if err != nil {
			r.Shutdown()
			return nil, fmt.Errorf("Docs authority: %w", err)
		}
		r.documentsStop, err = documents.ServePrivateUnix(r.documentsSocket, handler, func() error { return documents.New(r.db, documents.Options{}).InvalidateLeases(context.Background()) })
		if err != nil {
			r.Shutdown()
			return nil, fmt.Errorf("Docs private listener: %w", err)
		}
	}
	return r, nil
}

// SetScheduler attaches a ScheduleUpdater after construction (used by cmd_start).

func (r *Router) SetScheduler(su ScheduleUpdater) {
	r.scheduleUpdater = su
	if r.agentHandler != nil {
		r.agentHandler.SetScheduler(su)
	}
}

// SetSteerer wires the mid-turn steering delivery (chatbridge.Bridge)
// after route registration. The chat bridge is built later in the server
// boot sequence than the router; this flips the POST /chats/{id}/steer
// route from 503 to live.
func (r *Router) SetSteerer(s Steerer) {
	r.steerer = s
	if r.steerHandler != nil {
		r.steerHandler.SetSteerer(s)
	}
}

// RouterOption is a functional option for configuring a Router.

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// The configured writer owns the boot snapshot. Do not reread environment
	// or key files between the instance/journal writes of one request.
	if provider, ok := r.journal.(interface {
		SigningKeySnapshot() (*journal.SigningKeys, error)
	}); ok {
		keys, err := provider.SigningKeySnapshot()
		if err != nil {
			keys = nil
		}
		// The alerter rides the same copy: production always configures the
		// writer, and one request copy keeps the mux's req.Pattern visible.
		req = req.WithContext(withAuditChainAlerter(journal.WithSigningKeys(req.Context(), keys), r.auditAlerts))
	}
	// Order matters: SecurityHeaders runs outermost so headers go on every
	// response (incl. 403s from the origin check); VersionHeader rides the
	// same everything-gets-it slot so even error responses let a skewed CLI
	// self-diagnose; EnforceOrigin runs next so a cross-site state-changing
	// request is rejected before it can even consume a rate-limit token
	// (and before per-handler logic); quiesceGate then holds writes during an
	// instance backup's quiet window and inbound webhooks while held
	// (quiesce_gate.go); rate limiting and routing follow.
	SecurityHeaders(VersionHeader(r.version, EnforceOrigin(quiesceGate(http.HandlerFunc(r.routeWithRateLimiting))))).ServeHTTP(w, req)
}

// craftEnginesShutdownTimeout bounds waiting for engine work still running.
const craftEnginesShutdownTimeout = 5 * time.Second

// Shutdown releases the router's background resources, including its rate
// limiter sweeps. The server calls it after the HTTP listener stops accepting
// connections. It is safe on a partially constructed router and on repeat calls.
func (r *Router) Shutdown() {
	if r.stopBuildResults != nil {
		r.stopBuildResults()
	}
	// Reset links and signup notices are sent after their request has
	// answered. Give the in-flight ones a bounded chance to go out.
	if r.recoveryHandler != nil {
		r.recoveryHandler.StopBackground()
	}
	if !waitWithin(pendingMailShutdownTimeout, func() {
		if r.authHandler != nil {
			r.authHandler.WaitForPendingMail()
		}
		if r.recoveryHandler != nil {
			r.recoveryHandler.WaitForPendingMail()
		}
	}) && r.logger != nil {
		r.logger.Warn("shutdown: pending account mails did not finish in time", "timeout", pendingMailShutdownTimeout)
	}
	for _, limiter := range []*RateLimiter{r.authRL, r.apiRL, r.credTestRL, r.credRevealRL} {
		if limiter != nil {
			limiter.Close()
		}
	}

	r.craftComponentsMu.Lock()
	if r.craftInstallCancel != nil {
		r.craftInstallCancel()
	}
	r.craftComponentsMu.Unlock()
	r.craftInstallLoop.Wait()
	if r.craftNativeHTTP != nil && r.craftNativeHTTP.agents != nil {
		r.craftNativeHTTP.agents.Close()
	}
	r.craftNativeDocuments.forgetEngines()
	if r.mooringHTTP != nil {
		r.mooringHTTP.Close()
	}
	// Everything that starts an engine worker has been told to stop.
	enginesCtx, cancelEngines := context.WithTimeout(context.Background(), craftEnginesShutdownTimeout)
	defer cancelEngines()
	if err := r.craftNativeDocuments.closeEngines(enginesCtx); err != nil && r.logger != nil {
		r.logger.Warn("shutdown: Craft engine files were not all removed; the next start removes them", "error", err)
	}
	if r.documentsClient != nil {
		r.documentsClient.CloseIdleConnections()
	}
	r.documentsStopOnce.Do(func() {
		if r.documentsStop != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = r.documentsStop(ctx)
		}
	})

	r.issueMutationWorker.stop()
	r.gridcraftOutbox.stop()
	if r.provisioning != nil {
		r.provisioning.Stop()
	}
	if r.providerLogins != nil {
		r.providerLogins.Stop()
	}
	if r.portExposeRegistry != nil {
		r.portExposeRegistry.Shutdown()
	}
}

// credTestStoredPathRe matches the per-credential test endpoint
// `/api/v1/credentials/{id}/test` exactly — anchored so a hypothetical
// future `/credentials/{id}/audit/test` doesn't accidentally fall under
// the tighter rate limiter as a forward-compat snag.
var credTestStoredPathRe = regexp.MustCompile(`^/api/v1/credentials/[^/]+/test$`)

// credRevealPathRe matches `/api/v1/credentials/{id}/reveal` exactly.
// Anchored for the same forward-compat reason as credTestStoredPathRe, and
// narrow on purpose: the reveal-policy and sensitivity routes are ordinary
// settings writes and belong on the general bucket.
var credRevealPathRe = regexp.MustCompile(`^/api/v1/credentials/[^/]+/reveal$`)

// changePasswordPath is POST /api/v1/users/me/password — the one route
// outside /api/v1/auth/ that verifies a caller-supplied CURRENT password
// and answers differently when it is wrong (#1513). It lives under
// /api/v1/users/ for URL reasons, not security ones, so it has to be named
// here rather than caught by the prefix. Matched as an exact path so the
// other /users/me/* routes (profile, avatar) stay on the general bucket.
const changePasswordPath = "/api/v1/users/me/password"

// isSelfServiceAuthPath reports whether path is an authenticated caller
// listing or revoking their OWN sessions / CLI tokens, as opposed to the
// credential-guessing surface (login, bootstrap, minting) the strict
// per-IP bucket exists to protect.
//
// Matching is exact-or-subpath, never a bare prefix: "/api/v1/auth/cli-token"
// (mint) and "/api/v1/auth/cli-tokens" (list) differ by one character.
func isSelfServiceAuthPath(path string) bool {
	switch path {
	case "/api/v1/auth/sessions", "/api/v1/auth/cli-tokens":
		return true
	}
	return strings.HasPrefix(path, "/api/v1/auth/sessions/") ||
		strings.HasPrefix(path, "/api/v1/auth/cli-tokens/")
}

// routeWithRateLimiting applies per-IP rate limiting based on the request path.

func (r *Router) routeWithRateLimiting(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path

	// Skip rate limiting for internal routes (sidecar IPC, X-Internal-Token
	// auth). serveInternal — not r.mux directly — is the single door onto that
	// surface; see its doc comment for why (#1501).
	//
	// The prefix is tested against the CLEANED path as well as the raw one.
	// `//api/v1/internal/credentials` does not literally start with
	// "/api/v1/internal/", so a raw-path-only test drops it out of this branch
	// and into the mux, which answers a non-canonical path with a 307 to the
	// cleaned one — handing back the very path the fence exists to keep quiet,
	// and reaching the internal surface by a door that is not serveInternal.
	// Cleaning first puts every spelling of the prefix through the same door.
	if isInternalPath(path) {
		r.serveInternal(w, req)
		return
	}

	// Read-only NextAuth GETs (/api/auth/session, /api/auth/csrf,
	// /api/auth/providers, /api/auth/signin, /api/auth/error) are polled on
	// EVERY dashboard page load — at least /session + /csrf per load. They
	// carry no credentials, so they must NOT share the tight 10/min login
	// brute-force bucket below: a handful of rapid refreshes would drain it,
	// the 429 reads to the frontend session probe as "logged out", and the
	// user gets bounced to /login (the refresh-logout bug). Route these safe
	// reads through the general 120/min API bucket instead. The method gate
	// keeps every credential-SUBMITTING /api/auth/ POST (login callback,
	// token refresh, signout) on the strict bucket, so brute-force protection
	// is untouched.
	if req.Method == http.MethodGet && strings.HasPrefix(path, "/api/auth/") {
		r.apiRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// Managing your OWN sessions and CLI tokens lives under /api/v1/auth/
	// but is not a credential-guessing surface either, so it takes the same
	// exemption for the same reason. Revoking costs two requests (the write
	// plus the list refresh), so tidying up four stale tokens exceeded 10/min
	// and 429'd — and the Settings screen listing sessions 429'd with it,
	// reporting "couldn't load" for what was really a throttle.
	//
	// Everything here requires a valid session downstream and can only
	// REMOVE the caller's own access. Spamming it costs an attacker
	// nothing they could not achieve with one request. Unlike the GET
	// exemption above this one covers writes, which is the whole point —
	// revocation is a write.
	//
	// Note the exact matches: /api/v1/auth/cli-token (singular) MINTS a
	// credential and deliberately stays strict, so a prefix test on
	// "cli-token" would widen exactly the route we mean to keep narrow.
	if isSelfServiceAuthPath(path) {
		r.apiRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// Stricter rate limiting for auth endpoints — plus the password change,
	// which is a credential-verification surface wearing a /users/me/ URL.
	// It has to be matched HERE, above the general branch: that branch
	// exempts authenticated CLI tokens from the per-IP bucket entirely
	// (#1333), and the attacker this limiter is for is holding exactly such
	// a credential. Changing your own password ten times a minute is not a
	// workflow, so nobody legitimate notices.
	if strings.HasPrefix(path, "/api/auth/") || strings.HasPrefix(path, "/api/v1/auth/") ||
		path == "/api/v1/bootstrap" || path == changePasswordPath {
		r.authRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// Tighter limit on credential test endpoints — they hit external
	// provider APIs and could otherwise be used as a free key-validation
	// oracle for stolen secrets.
	if path == "/api/v1/credentials/test" || credTestStoredPathRe.MatchString(path) {
		r.credTestRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// Tightest bucket in the system, for the only route that hands back a
	// stored secret in plaintext (PRD-CREDENTIALS-V2-2026 §2.6 L6). It has
	// to be matched HERE, above the general branch: that branch exempts
	// authenticated CLI tokens from the per-IP bucket entirely (#1333), and
	// an unthrottled reveal for token-bearing callers is precisely the hole
	// this limiter exists to close.
	if credRevealPathRe.MatchString(path) {
		r.credRevealRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// General API rate limiting — except authenticated CLI callers, which
	// are exempt from the per-IP bucket entirely (#1333). A bulk operation
	// (crewship seed, template import) fires far more requests than the
	// 120/min budget in seconds, 429ing mid-run and leaving a half-seeded
	// tenant. The limiter must still cover everyone else: a request must
	// present a token that is REAL — cryptographically hash-matched,
	// non-revoked, non-expired (IsValidCLIToken, not just "shaped like" a
	// CLI token) — before it skips the bucket, so an unauthenticated
	// caller can't spoof the `crewship_cli_`/`crewship_admin_` prefix to
	// dodge throttling. The exempted request still goes through the real
	// RequireAuth validation (with its audit trail) downstream in r.mux —
	// IsValidCLIToken here is a side-effect-free pre-check.
	//
	// The validity check runs BEFORE the limiter on purpose: exempt CLI
	// traffic must not drain the per-IP bucket it shares with a browser
	// behind the same NAT. To keep that ordering from becoming a DoS
	// amplifier (spoofed prefix → unthrottled DB lookup per request),
	// failed lookups land in r.cliExemptNeg — see ratelimit_cli_negcache.go
	// — and a cached failure skips the DB and falls into the normal bucket.
	// Note this branch is dead for auth paths: the stricter auth bucket
	// above matched first, so a valid CLI token cannot exempt login/
	// bootstrap traffic (covered by TestRouteWithRateLimiting_AuthPath_
	// ValidCLIToken_StillAuthRateLimited).
	if strings.HasPrefix(path, "/api/") {
		if token := extractToken(req); token != "" && IsCLIToken(token) {
			key := sha256.Sum256([]byte(token))
			now := time.Now()
			if !r.cliExemptNeg.has(key, now) {
				if cliExemptDBLookupHook != nil {
					cliExemptDBLookupHook()
				}
				if IsValidCLIToken(req.Context(), r.db, token) {
					r.cappedMux.ServeHTTP(w, req)
					return
				}
				r.cliExemptNeg.put(key, now)
			}
		}
		r.apiRateLimitedMux.ServeHTTP(w, req)
		return
	}

	// Static files / other paths — no rate limiting
	r.mux.ServeHTTP(w, req)
}

func (r *Router) refreshAgentInboxFlags(ctx context.Context) {
	if err := r.agentInboxFlags.Refresh(ctx, r.db); err != nil && r.logger != nil {
		r.logger.Warn("refresh agent inbox flag", "error", err)
	}
}

// accountMailSendTimeout bounds one reset-mail send, and
// pendingMailShutdownTimeout how long Shutdown waits for account mails
// already in flight: long enough for a send that has just started, plus
// the lookup and token write before it.
const (
	accountMailSendTimeout     = 10 * time.Second
	pendingMailShutdownTimeout = accountMailSendTimeout + 5*time.Second
)

// waitWithin runs wait and reports whether it returned within d. When it
// does not, wait keeps running in the background and is abandoned.
func waitWithin(d time.Duration, wait func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait()
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}
