package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/apidocs"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/editororigin"
	"github.com/crewship-ai/crewship/internal/episodic"
	"github.com/crewship-ai/crewship/internal/fileserver"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keepercfg"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/llm"
	"github.com/crewship-ai/crewship/internal/llmproxy"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/managedipc"
	"github.com/crewship-ai/crewship/internal/pages"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/appengine"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/mooringassets"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	appleprovider "github.com/crewship-ai/crewship/internal/provider/apple"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/scheduler"
	"github.com/crewship-ai/crewship/internal/sidecar"
	"github.com/crewship-ai/crewship/internal/telemetry"
	"github.com/crewship-ai/crewship/internal/terminal"
	"github.com/crewship-ai/crewship/internal/usermodel"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Server is the main crewship process, wiring together the HTTP server, IPC
// listener, WebSocket hub, orchestrator, scheduler, and all supporting services.

type Server struct {
	// networkWaitPoker wakes the chat queue once a network policy change has
	// made requested sites available (SetNetworkWaitPoker).
	networkWaitPoker atomic.Pointer[func()]
	// craft is the startup view of the Word and Sheet applications (#5315).
	craft               *craftApps
	sheetSessions       *sheetSessions
	documentsStartupErr error
	mooringStartupErr   error
	mooringMissing      bool // enabled, but this build has no runtime: off for this process
	mooringAssets       *mooringassets.Prepared
	containerCleanup    *resourcelifecycle.Controller

	networkRevocations   sync.Map // crew ID -> channel closed when its stop completes
	recoveredStopsMu     sync.Mutex
	recoveredStopsCursor string
	// deletedOrphanCursor resumes the deleted-agent orphan scan after the
	// last trace it visited, so blocked candidates cannot starve the rest.
	deletedOrphanCursor     string
	survivorsMu             sync.Mutex
	survivors               map[string]survivor // by run id, see noteSurvivor
	recoveredRuntimesMu     sync.Mutex
	recoveredRuntimes       map[string]orchestrator.RunState
	inheritedChats          sync.Map             // run ids of the turns an earlier process left open
	interruptedAssignments  map[string]time.Time // parked runs first seen; only the recovery loop uses it
	interruptedHeld         repeatedError        // why some of them stay held, told once
	heldChats               []error              // of the pass under way, guarded by retainedOutputMu
	chatHeld                repeatedError
	announcedParked         map[string]bool // parked turns told to open pages; only the recovery loop uses it
	unreadableReplies       sync.Map        // run id -> since when the chat of its finished run cannot be read
	unclosedTurnCursor      string          // the turn closeUnclosedTurns looked at last; only boot and then that loop use it
	recoveredRuntimesCursor string
	retainedOutputMu        sync.Mutex
	retainedOutputCursor    string
	lostCaptures            map[string]time.Time // first seen ended without a result; guarded by retainedOutputMu

	httpServer    *http.Server
	managedServer *http.Server
	// managedIPCWarning is reported by /readyz (see Deps.ManagedIPCWarning).
	managedIPCWarning string
	ipcServer         *http.Server
	mux               *http.ServeMux
	ipcMux            *http.ServeMux
	spaHandler        http.Handler
	cfg               *config.Config
	logger            *slog.Logger
	wsHub             *ws.Hub
	orchestrator      *orchestrator.Orchestrator
	missionEngine     *orchestrator.MissionEngine
	container         provider.ContainerProvider
	storage           provider.StorageProvider
	state             provider.StateProvider
	logWriter         *logcollector.Writer
	logReader         *logcollector.Reader
	convStore         *conversation.Store
	tokenPool         *llmproxy.TokenPool
	tokenSyncer       *llmproxy.TokenSyncer
	credMonitor       *llmproxy.CredentialMonitor
	// loginRefresher runs standalone ONLY when there is no credMonitor to
	// tick it (LLM proxy off); otherwise the monitor's tick calls it.
	loginRefresher   *goapi.ProviderLoginRefresher
	debugLogs        *logging.RingBuffer
	db               *sql.DB
	writerOwnerCheck func() error
	apiRouter        *goapi.Router
	// auditResealPending counts workspaces whose audit chain refuses appends
	// until an OWNER reseals them; /readyz warns while it is non-zero.
	auditResealPending func() int
	fileWatcher        *fileserver.Watcher
	watchedCrews       sync.Map
	statsCollector     *StatsCollector
	terminalHandler    *terminal.Handler
	journalWriter      *journal.Writer
	consolidator       *consolidate.Consolidator
	episodicEmbedder   episodic.Embedder
	telemetryShutdown  func()
	pprofShutdown      func()
	pyroscopeShutdown  func()
	startedAt          time.Time
	editor             *editororigin.Handler
	runCtx             context.Context
	runCancel          context.CancelFunc

	// domainMetrics caches the DB-derived block of /metrics (W10) for
	// domainMetricsTTL so scrape frequency never multiplies query load.
	domainMetrics      domainMetricsCache
	hostResourceLatest atomic.Pointer[hostResourceSample]

	// bgCtx / bgCancel scope the lifetime of goroutines launched by New()
	// itself (rather than Start()) — currently the devcontainer catalog
	// and mise runtime refresh tickers. Cancelled by Shutdown() and by
	// StopBackground() so tests that build a Server without running the
	// full Start/Shutdown lifecycle can still tear down its async writers
	// before t.TempDir() cleanup walks the storage path. Without this the
	// initial catalog HTTP fetch lands on disk under the test's TempDir
	// AFTER cleanup walked the children but BEFORE the final unlinkat —
	// surfaces as "directory not empty" under -race -count=3.
	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgWg      sync.WaitGroup
	bgStopsMu sync.Mutex
	bgStops   []func()

	// workDispatcher is the dispatcher of agent work, see OwnWorkDispatcher.
	workDispatcher *workDispatcher

	// fileJournalPtr is the pointer the file-watcher closure dereferences
	// to emit file.written entries. Stored on the struct (instead of a
	// local in New()) so Shutdown can clear it BEFORE journalWriter.Close
	// — otherwise a late filesystem event could try to emit through a
	// draining/closed writer.
	fileJournalPtr atomic.Pointer[journal.Writer]

	// keeperPhase2 holds the four PR-C F4 evaluators after server bootstrap.
	// Stashed on Server so the scheduler bootstrap in cmd_start.go can wire
	// the daily SkillReview + MemoryHealthCheck sweeps via
	// Server.RegisterKeeperRoutines(sched). Fields are private — callers
	// should always go through RegisterKeeperRoutines so the evaluator
	// nil-checks stay in one place.
	keeperPhase2 phase2Evaluators

	// broadcastSessionEvent fans a chat_event onto a chat's
	// "session:{chatID}" WebSocket channel. Indirected through a func
	// field so boot-time recovery (recoverOrphanedRuns) can notify chat
	// subscribers about interrupted replies while tests capture the
	// frames without standing up a real WebSocket client. Set in New();
	// nil-guarded at call sites for bare test Servers.
	broadcastSessionEvent func(chatID string, event ws.ChatEvent)
}

// Deps holds the external dependencies injected into the server at startup.

type Deps struct {
	ManagedIPC *managedipc.Identity
	// ManagedIPCWarning is why CREWSHIP_MANAGED_IPC was requested but not
	// served; /readyz reports it without failing readiness.
	ManagedIPCWarning string
	ContainerCleanup  *resourcelifecycle.Controller

	Container        provider.ContainerProvider
	Storage          provider.StorageProvider
	State            provider.StateProvider
	DebugLogs        *logging.RingBuffer
	DB               *sql.DB
	WriterOwnerCheck func() error
	WebFS            fs.FS
	License          *license.License

	// Admission is the host-admission controller (#1668). Read-only here:
	// the server exposes its status through GET /api/v1/runtime/capacity, and
	// the providers — which hold it at construction — are what actually
	// acquire slots. nil leaves the endpoint answering enabled:false.
	Admission goapi.AdmissionSnapshotter

	// EpisodicEmbedder overrides the embedder used for episodic recall
	// and the boot-time indexer sweeper. Production leaves it nil — the
	// server then builds an Ollama embedder from cfg.Keeper when one is
	// configured. Tests inject a fake here so embedder-present wiring is
	// exercised without an Ollama server (W2, release-1.0 hardening).
	EpisodicEmbedder episodic.Embedder
}

// Close releases resources held by the dependencies (e.g. state provider).

func (d *Deps) Close() {
	if d == nil {
		return
	}
	if c, ok := d.State.(interface{ Close() error }); ok {
		c.Close()
	}
}

// New creates and configures a Server with all subsystems (HTTP, IPC, WebSocket,
// orchestrator, scheduler, stats collector, etc.) wired together.

func New(cfg *config.Config, logger *slog.Logger, deps *Deps) *Server {
	// Refuse to start with rate limiting disabled in a production env.
	// Catches the deployment-drift mode where CREWSHIP_RATELIMIT_DISABLED=true
	// (or the legacy CREWSHIP_DISABLE_RATELIMIT) leaks from a dev shell into
	// a prod deploy and silently exposes /api/auth/* to credential stuffing.
	goapi.MustNotDisableRateLimitInProd()
	mooringMissing := turnOffMissingMooring(cfg, logger)

	mux := http.NewServeMux()
	ipcMux := http.NewServeMux()

	var ctr provider.ContainerProvider
	var sto provider.StorageProvider
	var sta provider.StateProvider

	var debugLogs *logging.RingBuffer
	if deps != nil {
		ctr = deps.Container
		sto = deps.Storage
		sta = deps.State
		debugLogs = deps.DebugLogs
	}

	orch, ipcBase := buildOrchestrator(cfg, logger, ctr, sta)
	if deps != nil && deps.ManagedIPC != nil {
		ipcBase = deps.ManagedIPC.Endpoint().Origin()
		orch.SetManagedIPCAt(deps.ManagedIPC.Trust(), cfg.Auth.InternalToken, ipcBase)
	}
	logW := logcollector.NewWriter(cfg.Storage.LogPath, logger)
	logR := logcollector.NewReader(cfg.Storage.LogPath)
	// WithDB enables the conversation_messages search mirror (v111): every
	// Append dual-writes a searchable row backing POST
	// /api/v1/conversations/search. deps.DB is guaranteed non-nil by the
	// panic guard further down, but construct defensively in case the
	// ordering ever changes — WithDB(nil) just leaves the mirror disabled.
	var convOpts []conversation.Option
	if deps != nil && deps.DB != nil {
		convOpts = append(convOpts, conversation.WithDB(deps.DB))
	}
	convStore := conversation.NewStore(cfg.Storage.BasePath, logger, convOpts...)

	orch.SetConversationStore(convStore)

	jwtValidator, wsHub := newWSHub(cfg, logger, deps)

	// Make every agent run watchable, not just the ones a WebSocket started
	// (#1823). With the hub wired as the orchestrator's session publisher, a
	// run dispatched by the scheduler, a webhook, a routine's agent_run step
	// or the agent-start IPC publishes its events on `session:{chatID}` — the
	// same seq'd, replayable channel `crewship chat stream` and the browser
	// read. Without this call the orchestrator silently skips publication, so
	// a CLI-only build behaves exactly as it did before.
	orch.SetSessionPublisher(wsHub)

	// File watcher broadcasts real-time file events to WebSocket clients on
	// the crew:{crewID} channel AND emits file.written journal entries so
	// Crow's Nest's Filesystem panel actually fills. The journal pointer
	// lives on the Server struct (initialized below) because the journal
	// writer is constructed later (it depends on deps.DB), and Shutdown
	// needs to be able to clear the pointer before journalWriter.Close so
	// a late filesystem event doesn't try to emit through a draining
	// writer.
	//
	// We declare a sentinel here that closures over `serverPtr` (set
	// below after the Server is constructed) so the closure dereferences
	// the per-Server atomic instead of a local.
	var serverPtr *Server
	fileWatcher := fileserver.NewWatcher(cfg.Storage.BasePath, logger, crewFileEventHandler(
		func(crewID string, event fileserver.FileEvent) {
			wsHub.BroadcastChannel("crew", crewID, "file.event", event)
		},
		func(crewID string, event fileserver.FileEvent) {
			if serverPtr == nil {
				return
			}
			if j := serverPtr.fileJournalPtr.Load(); j != nil {
				emitFileWrittenEntry(j, crewID, event, logger)
			}
		}))

	var statsCollector *StatsCollector
	if ctr != nil {
		statsCollector = NewStatsCollector(ctr, wsHub, logger, 5*time.Second)
		// The orchestrator's stats-register callback is wired AFTER the
		// Server struct is constructed (further down in this function)
		// because the callback also needs to start the file watcher,
		// which is a method on Server. See the SetStatsRegisterCallback
		// call after `s := &Server{...}` below.
	}

	tokenPool, tokenSyncer, credMonitor := newLLMProxy(cfg, logger, wsHub)

	// Create MissionEngine for orchestrating multi-task missions.
	// deps + deps.DB are guaranteed non-nil by the panic guard above (the
	// sessions store needs them too); the redundant nil check that was
	// here confused staticcheck SA5011 into flagging deps.DB usage at
	// the sessions.NewDBStore call.
	missionEngine := orchestrator.NewMissionEngine(deps.DB, orch, wsHub, logger)

	// Create terminal handler for interactive container shells.
	var termHandler *terminal.Handler
	if ctr != nil && jwtValidator != nil {
		var termDB *sql.DB
		if deps != nil {
			termDB = deps.DB
		}
		// Give the terminal handler a DB-backed sessions store so it
		// enforces revocation on /ws/terminal exactly like the chat hub
		// (newWSHub builds sessions.NewDBStore(deps.DB) for wsHub). We
		// build a fresh store from the same *sql.DB rather than plumbing
		// the hub's private instance out — a DBStore is a thin, stateless
		// wrapper over the shared *sql.DB, so both read/write the same
		// user_sessions rows. termDB is non-nil in production (newWSHub
		// panics earlier if deps.DB is nil); when it is nil (isolated
		// dev/test paths) we pass a nil store and the handler skips the
		// checks, matching its existing nil-db slug fallback.
		var termSessions sessions.Store
		if termDB != nil {
			termSessions = sessions.NewDBStore(termDB)
		}
		termHandler = terminal.New(ctr, jwtValidator, termDB, logger, termSessions)
		// #1662: an attached terminal is one of the four occupants that must
		// hold the crew container open against the idle reaper.
		termHandler.SetContainerHolder(func(crewID string) func() {
			return orch.RetainCrewContainer(crewID, "")
		})
		logger.Info("terminal handler configured")
	}

	s := &Server{
		mux:             mux,
		ipcMux:          ipcMux,
		cfg:             cfg,
		logger:          logger,
		wsHub:           wsHub,
		orchestrator:    orch,
		missionEngine:   missionEngine,
		container:       ctr,
		storage:         sto,
		state:           sta,
		logWriter:       logW,
		logReader:       logR,
		convStore:       convStore,
		tokenPool:       tokenPool,
		tokenSyncer:     tokenSyncer,
		credMonitor:     credMonitor,
		debugLogs:       debugLogs,
		fileWatcher:     fileWatcher,
		statsCollector:  statsCollector,
		terminalHandler: termHandler,
		mooringMissing:  mooringMissing,
	}
	if deps != nil {
		s.db = deps.DB
		s.writerOwnerCheck = deps.WriterOwnerCheck
	}
	// Session-channel broadcaster for boot recovery. Dispatched on a
	// goroutine because recoverOrphanedRuns runs BEFORE wsHub.Run starts
	// draining the (buffered) broadcast channel — a synchronous send
	// could block boot if enough orphaned chat runs piled up.
	s.broadcastSessionEvent = func(chatID string, event ws.ChatEvent) {
		channel := "session:" + chatID
		go wsHub.Broadcast(channel, ws.ServerMessage{
			Type:    "chat_event",
			Channel: channel,
			Payload: event,
		})
	}
	// Every authorized WebSocket resume is answered with the chat's run state
	// and transcript revision (chat recovery, chat_run_state.go).
	wsHub.SetRunStateProvider(s)
	// A chat stop that no run of this process answers can still end a turn
	// that a server restart left holding the chat.
	wsHub.SetDetachedChatStopper(s.stopDetachedChat)
	// Promote the closure's view of the server now that it exists.
	// The file-watcher closure declared above reads via this pointer.
	serverPtr = s
	if deps != nil && deps.ContainerCleanup != nil {
		s.containerCleanup = deps.ContainerCleanup
		s.containerCleanup.DB = deps.DB
		s.containerCleanup.BootAt = time.Now().UTC()
	}
	// D8: a provider reads the MCP gateway audit spool out of a running crew
	// runtime before stopping it; the records land in the same store, with
	// the same validation, as the sidecar's own delivery.
	if drainer, ok := ctr.(provider.GatewayAuditDrainer); ok && deps != nil && deps.DB != nil {
		drainer.SetGatewayAuditSink(goapi.NewMCPGatewayAuditSpoolSink(deps.DB, logger), sidecar.DefaultRunStateDir)
	}
	if docker, ok := ctr.(*dockerprovider.Provider); ok && deps != nil && deps.DB != nil {
		docker.SetCrewOwnerCheck(func(ctx context.Context, id string) error {
			var deleted sql.NullString
			if err := deps.DB.QueryRowContext(ctx, "SELECT deleted_at FROM crews WHERE id=?", id).Scan(&deleted); err != nil {
				return fmt.Errorf("crew owner unavailable: %w", err)
			}
			if deleted.Valid {
				return fmt.Errorf("crew is deleted")
			}
			return nil
		})
	}

	// Wire the orchestrator's container-ready callback now that `s` is
	// constructed. The callback fans out to two concerns: (1) register
	// the container with the stats poller so container.metrics journal
	// entries flow, (2) ensure the file watcher is running for the crew
	// so file.written entries flow. Both are idempotent — repeated
	// calls for the same container/crew are no-ops.
	if statsCollector != nil {
		sc := statsCollector
		orch.SetStatsRegisterCallback(func(containerID, crewID, workspaceID string) {
			sc.Register(containerID, crewID, workspaceID)
			s.ensureFileWatcher(crewID)
		})
	}

	// #1662: the crews table, not process memory, is the authority on every
	// crew's TTL. refreshActivity used to take it from whatever run arrived,
	// and routes_agent.go reads ttl_hours straight off the HTTP body with a
	// default of 0 — so one run that didn't mention a TTL disabled the TTL for
	// the crew. One SELECT per five-minute sweep removes the clobber and makes
	// an operator's edit land on the next tick instead of the next restart.
	if deps != nil && deps.DB != nil {
		db := deps.DB
		if managed, ok := ctr.(interface {
			SetRuntimeNetworkResolver(func(context.Context, string) (provider.CrewRuntimeNetwork, error))
		}); ok {
			managed.SetRuntimeNetworkResolver(s.loadCrewRuntimeNetwork)
		}
		orch.SetCrewTTLResolver(func(ctx context.Context) map[string]int {
			return loadCrewTTLHours(ctx, db, logger)
		})
		// #1708/#1717: the same crews table is also the authority on which
		// image a crew runs and which sidecars it declares. Without this the
		// orchestrator's own starts (mission dispatch's minimal {id, slug}
		// config) fall back to the default runtime image and no sidecars.
		orch.SetCrewCompleter(goapi.NewCrewConfigCompleter(db))
	}

	s.registerRoutes()
	s.registerIPCRoutes()

	// The embedded workbook editor (nil while off). Built before the API so
	// the API can report it to administrators and, in same-host mode, show
	// it the public origin of signed-in browser requests.
	// Word and Sheet: operator profiles or the components built into this
	// binary. Resolved once; the administrator's setting applies per request.
	s.craft = resolveCraftApps(cfg, logger)
	editor := newEditorOrigin(cfg, s.craft, logger)
	if (cfg.GridCraft.Enabled && cfg.GridCraft.EditorEnabled) || cfg.Mooring.Enabled || s.craft.enabled() {
		s.editor = editor
	}

	// Mount Go API routes when database is available
	if deps != nil && deps.DB != nil && cfg.Auth.JWTSecret != "" {
		s.mountAPIRouter(cfg, logger, deps, orch, ctr, wsHub, logW, missionEngine, convStore, mux, ipcBase)
	}

	var mainHandler http.Handler = mux
	if s.spaHandler != nil {
		mainHandler = s.combinedHandler()
	}
	// Audit M11: reject `..` path segments before they reach ServeMux,
	// which would otherwise 301-redirect with the resolved Location and
	// leak the actual API surface to a probing attacker.
	mainHandler = pathTraversalRejectMiddleware(mainHandler)
	// V-10: Wrap with security headers middleware
	if s.editor != nil {
		// Reported on /healthz; in same-host mode the server also checks the
		// public URL browsers use for a proxy that would defeat the
		// path-scoped isolation.
		if s.bgCtx == nil {
			s.bgCtx, s.bgCancel = context.WithCancel(journal.WithSigningKeys(context.Background(), cfg.Audit.Keys))
		}
		startEditorProxyCheck(s.bgCtx, &s.bgWg, s.editor, logger, newEditorProxyCheckClient(s.editor.AllowsLoopbackProbes()), editorProxyCheckSchedule)
	}
	mainHandler = securityHeadersMiddlewareWith(mainHandler, editorHeaderOptions(cfg, s.craft, editor))
	// The editor (its host, or its path prefix on the Studio origin) serves
	// only allowlisted bundles under its own headers; it never reaches the
	// API, the SPA, path cleaning or the Studio security headers.
	mainHandler = nativeCraftCredentialGate(cfg, s.craft, editor, editororigin.Gate(editor, mainHandler))
	// Panic recovery is the OUTERMOST wrapper so it also catches panics
	// inside securityHeadersMiddleware itself (rare but possible if a
	// future header derivation path-traverses a nil request).
	mainHandler = panicRecoveryMiddleware(logger, mainHandler)

	if deps != nil {
		s.managedIPCWarning = deps.ManagedIPCWarning
	}
	if deps != nil && deps.ManagedIPC != nil {
		var relay http.Handler
		var policyStore *relayPolicyStore
		if root, err := database.ResolveDataDirRoot(""); err == nil {
			policyStore = newRelayPolicyStore(root, logger)
			orch.SetSidecarEgressObserver(policyStore.put)
		} else {
			logger.Warn("egress relay: no data directory for settled sidecar policies", "error", err)
		}
		if r := newEgressRelay(deps.DB, cfg.Auth.InternalToken, logger, settledSidecarPolicy(orch.SidecarEgressPolicy, policyStore)); r != nil {
			relay = r
		}
		s.managedServer = &http.Server{Addr: deps.ManagedIPC.Endpoint().Address(), Handler: managedIPCHandlerWithRelay(mainHandler, relay), TLSConfig: deps.ManagedIPC.ServerTLS(), ReadTimeout: 15 * time.Second, IdleTimeout: 120 * time.Second}
		mainHandler = managedPublicHandler(mainHandler)
	}
	s.httpServer = &http.Server{
		Addr:        fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port),
		Handler:     mainHandler,
		ReadTimeout: 15 * time.Second,
		// WriteTimeout is deliberately unset (0 = no timeout) because
		// x/net/websocket does not hijack the connection, so Go's HTTP
		// server applies WriteTimeout to the entire WebSocket lifetime,
		// killing long-lived connections after the deadline. The WS hub
		// handles keep-alive via its own ping/pong mechanism.
		IdleTimeout: 120 * time.Second,
	}

	s.ipcServer = &http.Server{
		Handler:      ipcMux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	return s
}

// mountAPIRouter wires the DB-backed API surface onto the server: the Go
// API router with all its options, the journal writer and its orchestrator
// and stats adapters, telemetry (OTel, pprof, Pyroscope), the keeper
// gatekeeper, consolidator, Phase-2 evaluators, and the embedded static UI
// handler. Pure code motion out of New(); called only when deps.DB and
// cfg.Auth.JWTSecret are present.
func (s *Server) mountAPIRouter(
	cfg *config.Config,
	logger *slog.Logger,
	deps *Deps,
	orch *orchestrator.Orchestrator,
	ctr provider.ContainerProvider,
	wsHub *ws.Hub,
	logW *logcollector.Writer,
	missionEngine *orchestrator.MissionEngine,
	convStore *conversation.Store,
	mux *http.ServeMux,
	ipcBase string,
) {
	var opts []goapi.RouterOption
	if deps.License != nil {
		opts = append(opts, goapi.WithLicense(deps.License))
	}
	// Crew Journal emitter lives for the lifetime of the server; the
	// batched writer owns a goroutine and a buffered channel, so we
	// stash it on Server so Shutdown can Close it and flush pending
	// entries before the process exits.
	s.journalWriter = journal.NewWriter(deps.DB, logger, journal.WriterOptions{SigningKeys: cfg.Audit.Keys})
	opts = append(opts, goapi.WithJournal(s.journalWriter))

	// Bridge the journal onto the WebSocket hub: every feed-relevant entry that
	// durably commits is pushed as a `journal.entry` event on the OPT-IN
	// `journal:{workspaceId}` channel (NOT the workspace channel every tab
	// auto-subscribes to), so only a client that explicitly subscribes pays for
	// it and high-frequency telemetry is filtered out at the source. This is
	// realtime PLUMBING with no dashboard consumer yet — the SSE stream
	// (GET /api/v1/journal/stream) remains the authoritative, gap-free feed;
	// migrating consumers onto this channel and retiring SSE is a deliberate
	// follow-up (it needs Last-Event-ID-equivalent resume before it can safely
	// replace the SSE delivery guarantee). The bridge owns a buffered channel
	// and a drain goroutine so the journal WRITE path never blocks on a
	// slow/full hub (best-effort: it drops under sustained backpressure;
	// subscribers reconcile via the SSE replay / a /api/v1/journal refetch).
	journalBridge := newJournalWSBridgeForSources(deps.DB, wsHub, logger)
	// The live feed is read-only: audit-only recovered stops must remain
	// visible without reaching automation or external notification observers.
	s.journalWriter.AddReadObserver(journalBridge.observe)

	// Wire the journal into the orchestrator so Docker exec, network,
	// and filesystem hook points inside the orchestrator can emit
	// Crow's Nest entries with full scope (workspace / crew / agent /
	// mission). The adapter bridges the orchestrator's narrow
	// JournalEmitter interface to the full journal.Emitter so the
	// orchestrator package stays independent of internal/journal.
	orch.SetJournal(newOrchestratorJournalAdapter(s.journalWriter))
	// A crew runtime the provider replaced because it served an outdated
	// sidecar (#3964) is journaled as sidecar.recreated.
	if reporter, ok := ctr.(provider.SidecarRecreatedReporter); ok {
		reporter.SetSidecarRecreatedHook(sidecarRecreatedJournal(deps.DB, s.journalWriter, logger))
	}
	orch.SetSubscriptionUsageRecorder(newSubscriptionUsageRecorder(deps.DB, s.journalWriter))

	// Wire the audit-log recorder into the orchestrator so a run that
	// reaches a terminal state (completed/error/cancelled) writes an
	// agent.run.* row to audit_logs (#1207) — previously agent-run
	// activity was entirely invisible to `crewship audit`. The adapter
	// bridges the orchestrator's narrow AuditEmitter interface to
	// api.WriteAuditLog so the orchestrator package stays independent
	// of internal/api.
	orch.SetAuditLog(newOrchestratorAuditAdapter(deps.DB, s.journalWriter))

	// Wire the journal into the stats collector so Crow's Nest's
	// resource sparklines and replay view get container.metrics rows
	// every 30s (or sooner on >10pp CPU/RAM swings). Live WebSocket
	// broadcast is unaffected — this is purely the persistence layer.
	if s.statsCollector != nil {
		s.statsCollector.SetJournal(s.journalWriter)
	}

	// Wire the journal into the file watcher's lazy pointer so file
	// events emitted by the fsnotify goroutine produce file.written
	// journal entries. The closure above reads s.fileJournalPtr so
	// this Store wakes up in-flight handlers without re-construction.
	s.fileJournalPtr.Store(s.journalWriter)

	// Wire the three orchestrator integration points (hooks dispatch,
	// approval gate, episodic recall) now that the journal is
	// available. Each adapter is small and lives in
	// orchestrator_adapters.go. Episodic recall needs an Ollama
	// embedder; if Keeper Ollama isn't configured we pass nil so
	// recall returns empty silently rather than blocking every run
	// on an unreachable service.
	orch.SetHooksDispatcher(newHooksAdapter(deps.DB, s.journalWriter))
	orch.SetApprovalGate(newApprovalGateAdapter(deps.DB, s.journalWriter))
	orch.SetPresenceTracker(newPresenceAdapter(deps.DB, s.journalWriter, logger))
	orch.SetMemoryMetrics(newMemoryMetricsAdapter(deps.DB))
	orch.SetPersonalizationAllowed(func(ctx context.Context, workspaceID, userID string) (bool, error) {
		return memory.PersonalizationAllowed(ctx, deps.DB, workspaceID, userID)
	})
	orch.SetChatWithArtifacts(func(ctx context.Context, runID string) (bool, error) {
		return goapi.ArtifactLearningBlocked(ctx, deps.DB, runID)
	})
	orch.SetFeedbackPreferenceReader(func(ctx context.Context, workspaceID, agentID, userID string) (string, error) {
		return usermodel.ReadFeedbackPreferences(ctx, deps.DB, workspaceID, agentID, userID)
	})
	orch.SetUserModelReader(func(ctx context.Context, workspaceID, userID string) (string, error) {
		return memory.ReadIndexedUserModel(ctx, deps.DB, cfg.Storage.BasePath, workspaceID, userID)
	})
	// Every entry point checks the agent when it accepts work, but a run can
	// spend minutes in provisioning; an agent deleted meanwhile must not start.
	orch.SetAgentLiveness(func(ctx context.Context, agentID string) error {
		return agentMayRun(ctx, deps.DB, agentID)
	})
	// A run reads its credentials when it is accepted and writes them at
	// preflight; one deleted or revoked in between must not be written.
	orch.SetCredentialLiveness(credentialsLive(deps.DB))
	orch.SetRunEndRecorder(func(ctx context.Context, end orchestrator.RunEnd) error {
		return goapi.RecordAgentRunEnd(ctx, deps.DB, end.WorkspaceID, end.AgentID, end.RunID, end.EndsAt)
	})
	orch.SetManagedLaunchResolver(managedLaunchResolver(deps.DB))
	// Episodic embedder resolution. Injection (tests/fakes) wins;
	// otherwise build an Ollama embedder when Keeper Ollama is
	// actually configured. Gating on Keeper.Enabled — not just a
	// non-empty URL — matters because config.Default() ships a
	// localhost:11434 placeholder URL: without the Enabled check
	// every deployment would construct an embedder pointing at an
	// Ollama that usually isn't there, and the boot-time indexer
	// would hammer a dead endpoint every sweep. Enabled flips true
	// automatically when KEEPER_OLLAMA_URL is set (see
	// config.applyEnvOverrides), so "Ollama URL present" is still
	// the operator-facing contract.
	//
	// nomic-embed-text is the expected model on the Ollama host per
	// episodic/embedder.go defaults. Workspaces can override via
	// future config; for now use the same base URL as Keeper.
	embedder := deps.EpisodicEmbedder
	if embedder == nil && cfg.Keeper.Enabled && cfg.Keeper.OllamaURL != "" {
		embedder = episodic.NewOllamaEmbedder(cfg.Keeper.OllamaURL)
	}
	// Wrap so the health surfaces can answer from what the embedder
	// actually did rather than from the fact that we built one. Being
	// constructible proves only that a URL was set — see episodicMode().
	// NewObservedEmbedder(nil) is nil, so "no embedder" stays no embedder
	// and sparse-only recall is unaffected.
	if obs := episodic.NewObservedEmbedder(embedder); obs != nil {
		embedder = obs
	}
	// Stashed on Server so Start() can launch the indexer sweeper
	// and /healthz can report vector vs sparse-only recall mode.
	s.episodicEmbedder = embedder
	orch.SetEpisodicRecall(newEpisodicRecallAdapter(deps.DB, embedder))

	// OTel GenAI telemetry. Endpoint defaults to OTEL_EXPORTER_OTLP_ENDPOINT
	// and silently degrades to a noop tracer when unset so local dev
	// runs without an observability stack keep working.
	// Service name resolves via CREWSHIP_SERVICE_NAME env (falls back to
	// "crewshipd" for backwards compatibility with existing dashboards;
	// new deployments should set the env explicitly to differentiate
	// main API, sidecar, and EE per-tenant traces).
	// Resolved, not configured: this is the full URL spans are POSTed to,
	// signal path included. Logging the configured value instead is how a
	// misrouted exporter reads as healthy (#1868, #1870).
	otelEndpoint, otelConfigured := telemetry.ResolveTracesEndpoint("")
	serviceName := telemetry.ServiceNameFromEnv("crewshipd")
	if otelShutdown, err := telemetry.Init(context.Background(), "", serviceName); err != nil {
		logger.Warn("telemetry init failed, falling back to noop tracer", "err", err)
	} else {
		s.telemetryShutdown = otelShutdown
		// Wire the current span's trace+span ID into every journal
		// entry emit. No-op when the tracer is noop, so entries just
		// get empty trace IDs (backwards compatible).
		telemetry.RegisterJournalResolver()
		if otelConfigured {
			logger.Info("OTel GenAI telemetry enabled", "traces_url", otelEndpoint)
		}
	}

	// Optional pprof endpoint on a private bind. Disabled unless
	// CREWSHIP_PPROF_ADDR is set; recommended value 127.0.0.1:6060
	// (loopback only). See internal/telemetry/pprof.go for the
	// security rationale — pprof on the public surface is both an
	// info leak and a DoS vector (a 30s CPU profile blocks the GC).
	if pprofAddr := os.Getenv("CREWSHIP_PPROF_ADDR"); pprofAddr != "" {
		if pprofShutdown, err := telemetry.StartPProfServer(pprofAddr, logger); err != nil {
			logger.Warn("pprof endpoint failed to start", "addr", pprofAddr, "err", err)
		} else {
			s.pprofShutdown = pprofShutdown
		}
	}

	// Optional Pyroscope continuous profiling push. Disabled unless
	// CREWSHIP_PYROSCOPE_URL is set. When set, the binary ships
	// CPU/heap/goroutine/alloc profiles to Pyroscope every 10 s
	// tagged with slot=$CREWSHIP_PYROSCOPE_TAG_SLOT, so the Grafana
	// flame-graph view can filter per dev slot.
	//
	// Distinction from pprof endpoint above: pprof is a PULL surface
	// (operator samples on demand), Pyroscope is PUSH (continuous
	// timeline). Both can run together — they share the same
	// underlying runtime profilers, so the cost is one set of
	// samplers regardless of which surface(s) are enabled.
	if pyroscopeURL := os.Getenv("CREWSHIP_PYROSCOPE_URL"); pyroscopeURL != "" {
		if stop, err := telemetry.StartPyroscopePush(context.Background(), pyroscopeURL, logger); err != nil {
			logger.Warn("pyroscope push profiler failed to start", "url", telemetry.RedactURL(pyroscopeURL), "err", err)
		} else {
			s.pyroscopeShutdown = stop
		}
	}
	opts = append(opts, goapi.WithSocketPath(cfg.IPC.SocketPath))
	opts = append(opts, goapi.WithInternalToken(cfg.Auth.InternalToken))
	opts = append(opts, goapi.WithInternalBaseURL(ipcBase))
	// Loopback URL is the variant the daemon dials when calling
	// its own internal API (webhook resolver). Always 127.0.0.1
	// regardless of which host name the container needs to reach
	// us at — issue #535 was caused by the webhook resolver
	// dialing the container-facing host.docker.internal value and
	// landing on the wrong machine via /etc/hosts.
	opts = append(opts, goapi.WithInternalLoopbackURL(fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)))
	// Port-expose capability URLs hand an externally reachable origin
	// back to the agent. CREWSHIP_PUBLIC_URL must be set to the host a
	// user's browser can actually reach (e.g. http://crewship.example.com:8080).
	// Left unset, the port-expose endpoint returns 503 with a message
	// pointing at this env var — better to fail loudly than to hand out
	// localhost URLs that silently 404 for anyone not on the host.
	publicURL := os.Getenv("CREWSHIP_PUBLIC_URL")
	if publicURL == "" {
		logger.Warn("CREWSHIP_PUBLIC_URL not set — /expose-port will return 503 until configured",
			"fix", "export CREWSHIP_PUBLIC_URL=http://<reachable-host>:8080")
	}
	opts = append(opts, goapi.WithPortExposePublicURL(publicURL))
	// Browser-test fixtures (#2403): a seed door the Playwright PR gate uses
	// to plant a run_needs_human card without a live agent run. Registered
	// only when CREWSHIP_E2E_FIXTURES asks for it, and never in production —
	// goapi.E2EFixturesEnabled owns both halves of that decision.
	opts = append(opts, goapi.WithDemoScenarioEnvironment(os.Getenv))
	if goapi.E2EFixturesEnabled(os.Getenv) {
		opts = append(opts, goapi.WithE2EFixtures())
	}
	// Pages' embed.v1 allow-list (docs/specs/pages.md §3.1). Installed once, here,
	// because internal/pages deliberately reads no environment of its own — a
	// validator whose answer depends on an ambient variable cannot be tested at
	// its boundary.
	//
	// A malformed list refuses the WHOLE policy rather than skipping the bad
	// entry, and we keep going with embeds disabled instead of failing the boot:
	// a typo in one URL must not take an instance down, and the closed policy is
	// the safe end of that trade. An embed panel then cannot even be declared,
	// so nobody gets a page that silently draws nothing.
	if embedPolicy, err := pages.EmbedPolicyFromEnv(); err != nil {
		logger.Error("CREWSHIP_PAGES_EMBED_SOURCES is invalid — embed panels stay disabled",
			"error", err)
	} else {
		pages.SetEmbedPolicy(embedPolicy)
		if embedPolicy.Enabled() {
			logger.Info("pages: embed sources configured", "count", embedPolicy.Len())
		}
	}
	// Crew container Docker network — must match what the orchestrator
	// attaches containers to. Without this, multi-instance dev.sh
	// deployments (crewship-1-agents, crewship-2-agents, ...) would
	// silently 502 every /expose-port call because the handler defaults
	// to "crewship-agents" and the container is on a different bridge.
	if cfg.Container.Network != "" {
		opts = append(opts, goapi.WithPortExposeNetwork(cfg.Container.Network))
	}
	opts = append(opts, goapi.WithHub(wsHub))
	opts = append(opts, goapi.WithDiffLimits(cfg.Diff))
	// The terminal handler joins the hub as a session-revocation
	// notifier: a Revoke/RevokeAllForUser through the API immediately
	// tears down any open container shell for that session/user, instead
	// of waiting for the terminal's 30s backstop poll (#1255 item 3).
	if s.terminalHandler != nil {
		opts = append(opts, goapi.WithSessionRevocationNotifiers(s.terminalHandler))
	}
	opts = append(opts, goapi.WithOrchestrator(orch))
	opts = append(opts, goapi.WithLogWriter(logW))
	if missionEngine != nil {
		opts = append(opts, goapi.WithMissionCallback(missionEngine))
	}
	opts = append(opts, goapi.WithAllowSignup(cfg.Auth.AllowSignup), goapi.WithPublicPagePasswords(cfg.Auth.PublicPagePasswords))
	if cfg.Auth.GoogleClientID != "" {
		opts = append(opts, goapi.WithGoogleOAuth(cfg.Auth.GoogleClientID, cfg.Auth.GoogleSecret, cfg.Auth.NextjsURL))
	}
	// A localhost Studio gets a derived 127.0.0.1 runtime origin (#3108);
	// say so once, since nothing in the configuration shows it.
	pageRuntimeOrigin := cfg.PageRuntimeOrigin()
	if pageRuntimeOrigin != "" && cfg.Storage.PageRuntimeOrigin == "" {
		logger.Info("pages: runtime origin derived for a localhost Studio; set CREWSHIP_PAGE_RUNTIME_ORIGIN to override", "origin", pageRuntimeOrigin)
	}
	opts = append(opts, goapi.WithStoragePath(cfg.Storage.BasePath), goapi.WithPageProjectsPath(cfg.Storage.PageProjectsPath), goapi.WithPageBuildImage(cfg.Storage.PageBuildImage), goapi.WithPageRuntime(pageRuntimeOrigin, cfg.PageStudioOrigin(), cfg.Storage.PageRuntimeDevelopmentSameOrigin), goapi.WithDerivedPageRuntime(pageRuntimeOrigin != "" && cfg.Storage.PageRuntimeOrigin == ""))
	if s.editor != nil {
		editor := s.editor
		opts = append(opts, goapi.WithWorkbookEditor(editor.LearnOrigin, func() any { return editor.Detail() }))
		opts = append(opts, goapi.WithWorkbookEditorBundle(editor.SessionBundle))
	}

	// Dynamic catalog fetchers (devcontainer features + mise runtimes).
	// They default to cached / embedded data; a background goroutine
	// refreshes them at startup and every 6h.
	catalogCacheDir := ""
	if cfg.Storage.BasePath != "" {
		catalogCacheDir = cfg.Storage.BasePath + "/catalog-cache"
	}
	catalogFetcher := devcontainer.NewCatalogFetcher(catalogCacheDir, logger)
	runtimeFetcher := devcontainer.NewRuntimeFetcher(catalogCacheDir, logger)
	opts = append(opts, goapi.WithCatalogFetcher(catalogFetcher))
	opts = append(opts, goapi.WithRuntimeFetcher(runtimeFetcher))

	// Wire Docker SDK client into the provisioning handler so the
	// /api/v1/crews/{id}/provision trigger endpoint can actually run
	// the devcontainer provisioner (download features, exec installs,
	// docker commit). If the container provider isn't Docker (or
	// doesn't expose its client), provisioning returns 503 at runtime.
	featureCacheDir := ""
	if cfg.Storage.BasePath != "" {
		featureCacheDir = cfg.Storage.BasePath + "/feature-cache"
	}
	opts = append(opts, goapi.WithInstallationID(cfg.Container.InstanceID), goapi.WithLegacyImageEviction(cfg.Container.CacheEviction),
		goapi.WithProvisionBuildLimits(cfg.Container.Build), goapi.WithPrepareCrewsAhead(cfg.Container.PrepareCrewsAhead))
	if dp, ok := ctr.(*dockerprovider.Provider); ok {
		if dc := dp.DockerClient(); dc != nil {
			opts = append(opts, goapi.WithDockerClient(dc))
			opts = append(opts, goapi.WithFeatureCacheDir(featureCacheDir))
		}
	}

	// Apple Containers has no `commit`, so the container-commit provisioner it
	// would otherwise inherit has nothing to end with and provisioning was
	// unavailable on every Mac (#1779). `container build` is real BuildKit —
	// the `# syntax` frontend and `RUN --mount=type=cache` both work — so the
	// provisioner builds the image instead. Wired unconditionally for the Apple
	// provider so a clean macOS install provisions with no flag to discover.
	if _, ok := ctr.(*appleprovider.Provider); ok {
		if b := devcontainer.NewAppleContainerBuilder(logger); b.Available() {
			opts = append(opts, goapi.WithImageBuilder(b))
			opts = append(opts, goapi.WithFeatureCacheDir(featureCacheDir))
			logger.Info("apple containers: provisioning via image build (no commit on this runtime)")
		} else {
			logger.Warn("apple containers: `container` CLI not on PATH — crews cannot be provisioned",
				"fix", "install Apple's container CLI, or set container.provider=docker")
		}
	}

	// Kick off initial + periodic refresh without blocking startup.
	// Bind to bgCtx so Shutdown / StopBackground can stop the ticker
	// goroutine and cancel the in-flight HTTP fetch instead of
	// leaking past process teardown (and past t.TempDir() cleanup
	// in tests).
	if s.bgCtx == nil {
		s.bgCtx, s.bgCancel = context.WithCancel(journal.WithSigningKeys(context.Background(), cfg.Audit.Keys))
	}
	startCatalogRefresh(s.bgCtx, &s.bgWg, catalogFetcher, runtimeFetcher, logger)

	// Wire Keeper gatekeeper (Ollama-based credential access control)
	opts = append(opts, goapi.WithKeeperConfig(&cfg.Keeper))

	// Instance judge configuration (internal/keepercfg). The
	// store layers keeper_runtime_settings over cfg.Keeper, which is what turns
	// "restart the server to change the judge" into "change it from the console".
	// cfg.Keeper stays the inherited layer, so an instance nobody has configured
	// behaves exactly as it did before this table existed.
	keeperSettings := keepercfg.New(deps.DB, keepercfg.Defaults{
		Enabled:     cfg.Keeper.Enabled,
		EndpointURL: cfg.Keeper.OllamaURL,
		Model:       cfg.Keeper.Model,
	})
	// Budgeted like the bootstrap probe further down: a wedged SQLite must not
	// block boot on a load this code has already decided is non-fatal.
	keeperLoadCtx, keeperLoadCancel := context.WithTimeout(context.Background(), 5*time.Second)
	keeperLoadErr := keeperSettings.Load(keeperLoadCtx)
	keeperLoadCancel()
	if keeperLoadErr != nil {
		// Non-fatal (New has no error return, and refusing to boot over one
		// unreadable row is worse), but loud and specific: the instance is now
		// running on env values, so an override an operator is relying on —
		// including one that turned Keeper ON — is not in force.
		logger.Error("keeper runtime settings failed to load; running on KEEPER_* env values only, any instance override is NOT in force",
			"error", keeperLoadErr)
	}
	opts = append(opts, goapi.WithKeeperSettings(keeperSettings))

	// The orchestrator's credential gate follows the same setting: with Keeper
	// on, SECRET credentials are withheld from agents and must be requested;
	// with it off they are injected directly. A runtime flip applies to runs
	// started afterwards — a container already running keeps the environment it
	// was handed, which is why the log line below says so.
	//
	// Applied once here as well as on change: buildOrchestrator set the gate
	// from cfg.Keeper before this store existed, so an instance that was turned
	// on (or off) through the API would otherwise run with the env's answer
	// until somebody edited the setting again.
	orch.SetGridCraftEnabled(cfg.GridCraft.Enabled)
	orch.SetKeeperEnabled(keeperSettings.Effective().Enabled.Value)
	keeperSettings.OnChange(func(eff keepercfg.Effective) {
		if orch.KeeperEnabled() == eff.Enabled.Value {
			return // the edit changed the judge, not whether Keeper runs
		}
		orch.SetKeeperEnabled(eff.Enabled.Value)
		logger.Warn("keeper enablement changed at runtime; applies to runs started from now on",
			"enabled", eff.Enabled.Value, "source", string(eff.Enabled.Source))
	})

	// Wire Composio managed-integration provider (API key from env/yaml)
	opts = append(opts, goapi.WithComposioConfig(&cfg.Composio), goapi.WithCredentialsConfig(&cfg.Credentials), goapi.WithSkillGitImportPolicy(cfg.Skills))

	// M2a/M2b (#1001): ONE gov-model resolver shared by the access
	// gatekeeper AND the Phase-2 aux evaluators, so a workspace's
	// vault-backed governance model governs BOTH the credential-access
	// judge and the behavior/F4 evaluators at request time (and its build
	// cache is shared across both surfaces). Constructed unconditionally —
	// the aux evaluators below build even when the access gatekeeper is
	// disabled — with cfg.Keeper.* as the local default/degrade judge.
	govResolver := goapi.NewGovModelResolver(deps.DB, s.journalWriter, logger, cfg.Keeper.OllamaURL, cfg.Keeper.Model)
	// The §4.4 degrade fallback follows the instance setting too: once the judge
	// endpoint is settable at runtime, degrading a revoked workspace credential
	// back to the URL this process happened to boot with would send verdicts to
	// a host the operator has since moved away from.
	govResolver.SetDefaultJudgeResolver(func() (string, string) {
		eff := keeperSettings.Effective()
		return eff.EndpointURL.Value, eff.Model.Value
	})

	// The access gatekeeper is now always attached and builds itself on demand
	// from the effective configuration (keeper_lazy.go). It used to be
	// constructed here, inside `if cfg.Keeper.Enabled`, from values captured at
	// boot — which is what made Keeper impossible to turn on, or repoint,
	// without a restart. "Disabled" is expressed as a decision by the lazy
	// evaluator rather than as an absent dependency.
	gk := newLazyGatekeeper(keeperSettings, logger, func(eff keepercfg.Effective) (gatekeeper.Evaluator, error) {
		// Wrap the Ollama provider with the full middleware stack so
		// gatekeeper LLM calls are cost-tracked, guardrail-scanned,
		// and trace-instrumented. Local Ollama has zero dollar cost
		// but the paymaster ledger still records token counts, which
		// feeds the cache-hit metric and per-agent usage visibility.
		base := llm.NewOllamaWithClient(eff.EndpointURL.Value, eff.Model.Value, keeperJudgeHTTPClient())
		wrapped := llm.Middleware(base, s.journalWriter, deps.DB)
		// M2a (#1001): the per-workspace vault-backed governance model
		// overrides this default at request time when configured, degrading
		// a revoked credential back to this same OLLAMA judge (§4.4). The
		// resolver is built above so the aux evaluators share it.
		return gatekeeper.New(wrapped, eff.Model.Value, logger,
			gatekeeper.WithWatchSpecResolver(watchSpecResolver(deps.DB, logger)),
			gatekeeper.WithGovModelResolver(govResolver.Resolve),
			// The operator's budget, not a constant. A judge slower than the
			// constant made every credential request a fail-closed DENY while the
			// judge test reported that it worked; the fingerprint includes the
			// timeout, so changing it rebuilds on the next evaluation.
			gatekeeper.WithCallTimeout(time.Duration(eff.TimeoutMS.Value)*time.Millisecond)), nil
	})
	opts = append(opts, goapi.WithContainerCleanup(s.containerCleanup))
	if s.orchestrator != nil && s.db != nil {
		orch, lookup := s.orchestrator, deletedAgentLookup(s.db)
		opts = append(opts, goapi.WithAgentRunStopper(func(ctx context.Context, agentID string) (int, int, error) {
			res := orch.StopDeletedAgentRuns(ctx, agentID, lookup)
			return res.Stopped, res.Pending, errors.Join(res.Errors...)
		}))
	}
	opts = append(opts, goapi.WithKeeperGatekeeper(gk))
	opts = append(opts, goapi.WithGovModelStatus(govResolver))
	// Same object, concretely typed, so the admin judge routes can probe a hosted
	// judge configuration (provider + model + vault key) before it is saved.
	opts = append(opts, goapi.WithGovModelJudge(govResolver))
	if eff := keeperSettings.Effective(); eff.Enabled.Value {
		logger.Info("keeper gatekeeper enabled",
			"endpoint", eff.EndpointURL.Value, "model", eff.Model.Value,
			"endpoint_source", string(eff.EndpointURL.Source), "enabled_source", string(eff.Enabled.Source))
	} else {
		logger.Info("keeper gatekeeper disabled (enable it with `crewship keeper config set --enabled on`, or KEEPER_ENABLED=true / KEEPER_OLLAMA_URL at boot)")
	}

	// Wire keeper execute: load secrets store and pass container provider
	if ctr != nil {
		opts = append(opts, goapi.WithKeeperContainer(ctr))
		secretsStore := newSecretsAdapter(context.Background(), deps.DB, logger)
		if secretsStore != nil {
			opts = append(opts, goapi.WithKeeperSecrets(secretsStore))
		}
	}

	// Wire conversation history so Keeper can verify agent intent against actual chat
	if convStore != nil {
		convAdapter := &convStoreAdapter{store: convStore}
		opts = append(opts, goapi.WithKeeperConversations(convAdapter), goapi.WithTranscriptLock(convStore.LockTranscripts), goapi.WithTranscriptSnapshotLock(convStore.SnapshotTranscripts))
		// Same adapter backs cross-session search; the searchable
		// mirror is only populated when convStore was built WithDB.
		opts = append(opts, goapi.WithConversationSearch(convAdapter))
	}

	// Build the shared Consolidator so the router-backed manual
	// trigger (/api/v1/consolidate/run) and the 6-hourly background
	// runner use the same instance.
	//
	// Its Summarizer is wired below, once the Router exists, because the
	// model it calls comes from the CURATOR aux slot and the Router is what
	// resolves that slot per use (#1695). This value is only the FALLBACK:
	// the boot-time KEEPER_OLLAMA_URL + KEEPER_MODEL client, kept so an
	// install running a local judge with no API key does not lose
	// consolidation to a slot it cannot build — the same degradation
	// buildAuxGatekeeper gives the four evaluators.
	//
	// A nil Summarizer at the end of that wiring means this instance cannot
	// summarise at all; the handler surfaces it as 202 + "no summarizer
	// configured, skipping" so operators see the feature is off without the
	// request failing outright.
	var keeperSummarizer consolidate.SummarizerClient
	if s.cfg.Keeper.OllamaURL != "" && s.cfg.Keeper.Model != "" {
		summBase := llm.NewOllama(s.cfg.Keeper.OllamaURL, s.cfg.Keeper.Model)
		summWrapped := llm.Middleware(summBase, s.journalWriter, s.db)
		keeperSummarizer = newLLMSummarizer(summWrapped, s.cfg.Keeper.Model)
	}
	s.consolidator = &consolidate.Consolidator{
		DB:      deps.DB,
		Journal: s.journalWriter,
		Logger:  logger,
	}
	opts = append(opts, goapi.WithConsolidator(s.consolidator))
	// PR-E F6: persona + peer card endpoints resolve host paths
	// using cfg.Storage.BasePath, which mirrors what the docker
	// provider hands to buildMounts as outputPath/crewPath. The
	// consolidate + skills-proposed surfaces resolve their per-crew
	// memory output from the same value — they used to be handed the
	// container-absolute "/crew/shared/.memory", which this host process
	// then created at the host filesystem root (#1663).
	opts = append(opts, goapi.WithOutputBasePath(cfg.Storage.BasePath))
	if cfg.Storage.MemoryRoot != "" {
		// Same {MemoryRoot}/versions path the consolidator's
		// runner uses for its own RecordVersion calls — sharing
		// one blob root means an approve-merge and a cron-merge
		// of the same content dedupe to the same blob.
		opts = append(opts, goapi.WithMemoryVersionsBlobRoot(filepath.Join(cfg.Storage.MemoryRoot, "versions")), goapi.WithMemoryInventoryRoot(cfg.Storage.MemoryRoot))
	}
	// Hybrid search wiring — reuse the same embedder instance the
	// episodic recall adapter already uses (single Ollama client
	// for both surfaces), and a registry adapter for the FTS half.
	if embedder != nil {
		opts = append(opts, goapi.WithHybridSearchEmbedder(embedder))
	}
	if cfg.Storage.MemoryRoot != "" {
		hybridRegistry := memory.NewWorkspaceMemoryRegistry(cfg.Storage.MemoryRoot, logger)
		opts = append(opts, goapi.WithHybridSearchProvider(apiWorkspaceProvider{reg: hybridRegistry}))
	}

	// PR-B F3 / PR-C F4: carry the auxiliary-model config into the
	// router so (a) the /api/v1/system/aux-status diagnostic surface
	// reports the resolved provider/model per slot, and (b) the
	// Phase 2 evaluator construction below uses the same source of
	// truth the operator sees in the UI. LoadAuxiliaryModels first points
	// every slot at the first registered provider whose API-key env is
	// actually set (the shipped default, anthropic/claude-haiku-4-5, when
	// none is), then applies any CREWSHIP_AUX_<SLOT>_{PROVIDER,MODEL,TIMEOUT}
	// env overrides so an operator can repoint an aux slot at a
	// cheaper/local model without a redeploy.
	//
	// keepercfg.AuxStore then layers keeper_aux_settings on top, which is what
	// makes those five paid evaluators settable from the console instead of only
	// from the process environment. Same shape as the judge store: env stays the
	// inherited layer, a slot with no row resolves exactly as before, and a
	// failed load is loud but non-fatal.
	auxSettings := keepercfg.NewAuxStore(deps.DB, llm.LoadAuxiliaryModels())
	auxLoadCtx, auxLoadCancel := context.WithTimeout(context.Background(), 5*time.Second)
	auxLoadErr := auxSettings.Load(auxLoadCtx)
	auxLoadCancel()
	if auxLoadErr != nil {
		logger.Error("keeper evaluator overrides failed to load; running on CREWSHIP_AUX_* env values only",
			"error", auxLoadErr)
	}
	auxModels := auxSettings.Resolved()
	opts = append(opts, goapi.WithAuxiliaryModels(auxModels))
	opts = append(opts, goapi.WithKeeperAuxSettings(auxSettings))

	// PR-C F4 wire-up: construct the four Keeper Phase 2 evaluators
	// (skill_review / behavior / memory_health / negative_learning)
	// from the aux-model config and pass them to NewRouter as an
	// option BEFORE registerInternalRoutes runs. The handler
	// constructor captures evaluator pointers by value at route
	// registration time — calling SetKeeperPhase2Evaluators AFTER
	// NewRouter would leave the live handler holding nil, with the
	// endpoints permanently 503-ing.
	//
	// Each evaluator is built independently; per-slot init failures
	// (e.g. missing ANTHROPIC_API_KEY) surface as warn lines + a nil
	// evaluator — the matching endpoint then returns 503 so partial
	// rollouts have a deterministic shape (graceful degradation, not
	// crash on boot). See internal/server/keeper_phase2.go.
	evals := buildPhase2Evaluators(auxModels, govResolver.Resolve,
		cfg.Keeper.OllamaURL, cfg.Keeper.Model,
		auxSettings, func() (string, string) {
			eff := keeperSettings.Effective()
			return eff.EndpointURL.Value, eff.Model.Value
		},
		// Which vault key a hosted evaluator spends (#1554). Without this the
		// slots pick a provider and a model and then bill whatever
		// ANTHROPIC_API_KEY this process booted with — the reason an instance
		// with a stale env key had five dead evaluators and said nothing.
		goapi.NewAuxCredentialLookup(deps.DB),
		s.journalWriter, deps.DB, logger)
	opts = append(opts, goapi.WithKeeperPhase2Evaluators(
		evals.skillReview,
		evals.behavior,
		evals.memoryHealth,
		evals.negative,
	))

	// Runtime-tunable rate limiters (#1505 follow-up). One store, loaded from
	// the rate_limit_overrides table, feeds the router's per-IP buckets AND —
	// via ratelimitcfg.SetGlobal — the ambient readers in lockout / notify /
	// provisioning / agent-webhook. A load failure is non-fatal: the store
	// starts empty (all shipped defaults) so a transient DB hiccup at boot
	// degrades to shipped behaviour rather than blocking startup.
	if deps.Admission != nil {
		opts = append(opts, goapi.WithAdmissionController(deps.Admission))
	}

	rateLimitStore := ratelimitcfg.New(deps.DB)
	if err := rateLimitStore.Load(context.Background()); err != nil {
		logger.Warn("rate limit overrides failed to load; using shipped defaults", "error", err)
	}
	ratelimitcfg.SetGlobal(rateLimitStore)
	opts = append(opts, goapi.WithRateLimitStore(rateLimitStore))

	if cfg.Documents.Enabled {
		opts = append(opts, goapi.WithDocumentAuthority(cfg.Documents.AuthoritySocket, cfg.Documents.ServiceTokenFile), goapi.WithDocumentService(cfg.Documents.ServiceSocket), goapi.WithDocumentLimits(cfg.Documents))
	}
	s.sheetSessions = &sheetSessions{}
	nativeConfig, nativeErr := nativeCraftHTTPConfigWith(cfg, s.craft, s.editor, s.sheetSessions)
	if nativeErr != nil {
		logger.Error("native document release unavailable", "error", nativeErr)
		return
	}
	if nativeConfig.GridCraftMCPReader != nil {
		nativeConfig.GridCraftMCPPilot = gridCraftMCPPilot(s.db, nativeConfig.Policy)
		nativeConfig.GridCraftMCPWritePilot = gridCraftMCPWritePilot(s.db, nativeConfig.Policy)
	}
	if nativeConfig.AgentsEnabled {
		nativeConfig.CraftAgents = craftAgentRegistry(nativeConfig, logger)
	}
	opts = append(opts, goapi.WithCraftNativeHTTP(nativeConfig))
	// The tools are listed only where native documents and agents are on; each
	// call is still refused by the host unless a Sheet is attached to its run.
	s.orchestrator.SetCraftSheetEnabled(nativeConfig.Enabled && nativeConfig.AgentsEnabled)
	s.orchestrator.SetGridCraftMCPPilot(nativeConfig.GridCraftMCPPilot)
	opts = s.configureMooringHTTP(opts)
	apiRouter, err := goapi.NewRouter(deps.DB, cfg.Auth.JWTSecret, logger, opts...)
	if err != nil {
		logger.Error("failed to create API router", "error", err)
		if cfg.Mooring.Enabled {
			s.mooringStartupErr = err
			s.closeMooringAssets()
		}
		if cfg.Documents.Enabled {
			s.documentsStartupErr = err
		}
	} else {
		s.apiRouter = apiRouter
		s.auditResealPending = apiRouter.AuditResealPending
		// Applications that are on but not installed download in the background.
		apiRouter.StartCraftInstalls()
		apiRouter.RegisterSlidesHuman(cfg.Slides.Enabled)
		if cfg.GridCraft.Enabled {
			runner, err := appengine.NewWorkerClient(cfg.GridCraft.ServiceSocket, cfg.GridCraft.ServiceTokenFile)
			if err == nil {
				apiRouter.RegisterGridCraft(appengine.Options{Enabled: true, Editor: cfg.GridCraft.EditorEnabled, MaxWorkers: cfg.GridCraft.MaxWorkers, MaxWorkspaceWorkers: cfg.GridCraft.MaxWorkspaceWorkers}, appengine.GridCraft{Runner: runner})
			}
		}
		// Provider-login refresh (docs/prd/provider-logins.md §5.3) rides the
		// credential monitor's tick when there is one, and runs on its own
		// ticker otherwise — a ChatGPT login must be renewed whether or not
		// the LLM proxy is on.
		if rf := apiRouter.LoginRefresher(); rf != nil {
			if s.credMonitor != nil {
				s.credMonitor.SetRefreshHook(rf.RefreshDue)
			} else {
				s.loginRefresher = rf
			}
		}
		mux.Handle("/api/", apiRouter)
		// /exposed/{token}/... needs two things: (a) combinedHandler has
		// to pick s.mux over spaHandler for this prefix (done there),
		// and (b) s.mux needs a route entry so the request actually
		// reaches apiRouter. Both.
		mux.Handle("/exposed/", apiRouter)
		logger.Info("Go API routes mounted")

		// Behavior evaluator additionally drives the sampled
		// EventPostToolCall hook (PRD §6 F4.2). Install it as the
		// process-wide singleton AFTER the router is up so the
		// orchestrator's tappedHandler can pick it up via
		// behaviorhook.Get() on the hot path. nil evaluator → hook
		// no-ops (Hook.MaybeEvaluate guards), so absence is safe.
		registerBehaviorHook(evals.behavior, apiRouter.PolicyResolver(), deps.DB, logger)
		// Stash the evaluators so cmd_start.go can register the daily
		// SkillReview + MemoryHealthCheck cron routines via
		// Server.RegisterKeeperRoutines once the scheduler is up.
		s.keeperPhase2 = evals

		// PR-C F4.2 hot-path: wire the orchestrator's
		// PostToolCallObserver to behaviorhook.Get() so every tool
		// call event flows through the sampling gate. The adapter
		// itself is nil-safe (no-op when behaviorhook isn't
		// installed) but skipping the wire when the evaluator was
		// dropped during bootstrap keeps the boot logs honest.
		//
		// #2575: the recorder routes every fired sample through the
		// Phase-2 persistence (keeper_requests row + inbox per the
		// verdict's PolicyDecision) — the same half the synchronous
		// /api/v1/keeper/behavior endpoint uses, so sampled WARN and
		// ESCALATE verdicts stop being computed-and-dropped.
		if evals.behavior != nil {
			orch.SetPostToolCallObserver(
				newPostToolCallObserver(logger, s.journalWriter, deps.DB).
					withRecorder(apiRouter.BehaviorRecorder()))
			logger.Info("keeper: orchestrator tool-call observer wired to behaviorhook")
		}

		// PR #7 skill-invocation telemetry: wire the orchestrator's
		// SkillInvocationObserver to the trusted-tier consumer that
		// records skill_invocations + denormalises the skills
		// lifecycle counters + emits skill.invoked. Independent of the
		// behavior evaluator — it only needs the DB + journal writer,
		// both of which are local to the server. The observer itself
		// no-ops on a nil DB, but skipping the wire when either
		// dependency is absent keeps the boot logs honest.
		if s.db != nil && s.journalWriter != nil {
			orch.SetSkillInvocationObserver(
				newSkillInvocationObserver(logger, s.db, s.journalWriter))
			logger.Info("keeper: orchestrator skill-invocation telemetry observer wired")
		}

		// Pipeline AgentRunner is wired in cmd_start.go after
		// the chatbridge.ChatResolver is built — the runner
		// needs the resolver + IPC base URL to look up agent
		// configs the same way the chat handler does. Until
		// the runner is wired, /pipelines/.../run returns 503.
		//
		// We attach the journal emitter here because that
		// dependency is local to the server, not the start
		// command. Runner attach happens in cmd_start.go.
		if apiRouter.PipelinesHandler != nil && s.journalWriter != nil {
			apiRouter.PipelinesHandler.SetJournal(s.journalWriter)
		}

		// Generate a one-use code before serving requests on a fresh install.
		// If setup is unavailable, the rest of the server can still start.
		if authH := apiRouter.AuthHandler(); authH != nil {
			armCtx, armCancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := authH.ArmDeployRaceWindow(armCtx, cfg.Auth.BootstrapDataDir, cfg.Auth.BootstrapWindow)
			armCancel()
			if err != nil {
				logger.Error("first-admin setup unavailable, correct the installation and restart", "error", err)
			}
		}
	}

	// Memory consolidation's model (#1695). The curator aux slot has always
	// been described as "Skill review + memory consolidation" — on the Judge
	// models card, in keepercfg.AuxLabels and in /api/v1/system/aux-status —
	// while the consolidator read KEEPER_OLLAMA_URL + KEEPER_MODEL directly
	// and never consulted the slot at all. Resolving it through the Router
	// here is what makes the second half of that description true, and makes
	// an edit apply on the next consolidation rather than the next restart
	// (#1556's shape, which this wiring had all along).
	//
	// Wired after the Router exists and before anything serves. When the
	// Router failed to build there is no resolver, and the KEEPER_* fallback
	// alone is what consolidation runs on — exactly the pre-#1695 behaviour.
	var curatorAux auxResolver
	if s.apiRouter != nil {
		curatorAux = s.apiRouter.ConsolidatorAux
	}
	summarizer := newAuxSummarizer(
		curatorAux,
		// The middleware stack the boot-time summariser was built with — cost
		// ledger, lookout, telemetry. The Router hands back a bare provider
		// (its callers wrap it themselves), so consolidation must keep doing
		// so or it stops appearing in the cost ledger.
		func(p llm.Provider) llm.Provider { return llm.Middleware(p, s.journalWriter, s.db) },
		keeperSummarizer,
		logger,
	)
	if summarizer != nil {
		s.consolidator.Summarizer = summarizer
		// The same summariser backs mid-conversation compaction: when older
		// turns overflow the budget, buildConversationContext compacts the
		// overflow slice into a summary block instead of dropping it. Nil (no
		// curator slot and no KEEPER_* model) leaves the orchestrator on its
		// plain newest-first truncation fallback.
		orch.SetConversationSummarizer(summarizer)
	} else {
		logger.Info("memory consolidation disabled: the curator aux slot has no buildable provider and no KEEPER_OLLAMA_URL + KEEPER_MODEL is set",
			"impact", "consolidation runs the pin-snapshot path only; conversation compaction falls back to truncation")
	}

	// Static UI: wrap mux with SPA handler to avoid ServeMux redirect issues
	if deps.WebFS != nil {
		s.spaHandler = goapi.StaticFileHandler(deps.WebFS)
		logger.Info("serving embedded static UI")
	}
}

// buildOrchestrator constructs the orchestrator and applies its config-driven
// wiring (sidecar proxy, workspace memory tier, keeper flag, local model
// endpoint, IPC config). Pure code motion out of New(). Returns the
// orchestrator and the IPC base URL containers use to reach this server.
func buildOrchestrator(cfg *config.Config, logger *slog.Logger, ctr provider.ContainerProvider, sta provider.StateProvider) (*orchestrator.Orchestrator, string) {
	orch := orchestrator.New(ctr, sta, logger, orchestrator.WithMaxConcurrentRuns(cfg.Orchestrator.MaxConcurrentRuns))
	// One source of truth for the server run cap: the work ledger admits
	// against the same resolved value the orchestrator's runSem enforces.
	work.ConfigureServerTotal(orch.MaxConcurrentRuns())
	orch.SetHostOutputRoot(cfg.Storage.RunOutputPath)
	orch.SetCredentialDeliveryFlags(cfg.Credentials.DeliveryV2, cfg.Credentials.MCPGatewayV1)
	orch.SetGitHubBroker(cfg.Credentials.GitHubBroker)
	orch.SetHostOutputCapacity(cfg.Storage.RunOutputMaxBytes, cfg.Storage.RunOutputMaxRuns)
	if managed, ok := ctr.(interface {
		SetRuntimeIdleVerifier(func(context.Context, string, string) error)
	}); ok {
		managed.SetRuntimeIdleVerifier(orch.VerifyRuntimeIdle)
	}
	if managed, ok := ctr.(interface {
		SetCrewPruneVerifier(func(context.Context, []string) error)
	}); ok {
		managed.SetCrewPruneVerifier(orch.VerifyCrewPruneIdle)
	}
	if cfg.Container.SidecarEnabled {
		orch.SetSidecarEnabled(true)
		logger.Info("sidecar proxy enabled for credential injection")
	}
	// Workspace-tier memory: when MemoryRoot is configured (production
	// wires this from DataDir.Root/memory in cmd_start), spin up the
	// lazy registry and adapt it to the orchestrator's interface. The
	// adapter is a one-liner because *memory.WorkspaceMemory already
	// satisfies orchestrator.WorkspaceMemoryReader by structural match
	// (GetContext(ctx, int) (string, int, bool)). The typed-nil-interface gotcha
	// is handled here: if the registry returns a nil concrete pointer
	// we return a nil interface, not a non-nil interface wrapping nil.
	if cfg.Storage.MemoryRoot != "" {
		workspaceRegistry := memory.NewWorkspaceMemoryRegistry(cfg.Storage.MemoryRoot, logger)
		orch.SetWorkspaceMemoryProvider(orchestratorWorkspaceProvider{reg: workspaceRegistry})
		logger.Info("workspace memory tier wired", "root", cfg.Storage.MemoryRoot)
	}
	// Boot-time value only. mountAPIRouter re-applies the EFFECTIVE setting once
	// the keepercfg store has loaded (and on every later change), so an instance
	// override wins over this; leaving it here keeps the gate correct on the
	// paths that build an orchestrator without mounting the API router.
	if cfg.Keeper.Enabled {
		orch.SetKeeperEnabled(true)
	}
	if cfg.LocalModels.BaseURL != "" {
		orch.SetLocalModelBaseURL(cfg.LocalModels.BaseURL)
		logger.Info("local model endpoint enabled for coding agents", "base_url", cfg.LocalModels.BaseURL)
	}

	// Calculate IPC base URL for containers to reach this server.
	hostAddr := "host.docker.internal" // default for Docker
	if ctr != nil {
		if hap, ok := ctr.(provider.HostAddressProvider); ok {
			if addr := hap.HostAddress(); addr != "" {
				hostAddr = addr
			}
		}
	}
	if strings.Contains(hostAddr, ":") {
		hostAddr = "[" + hostAddr + "]"
	}
	ipcBase := fmt.Sprintf("http://%s:%d", hostAddr, cfg.Server.Port)

	// Wire IPC config so lead agents can reach crewshipd for assignment routing.
	// The host address depends on the container provider:
	//   Docker: host.docker.internal (injected via ExtraHosts)
	//   Apple:  actual host IP (containers run in their own VMs)
	if cfg.Auth.InternalToken != "" {
		orch.SetIPCConfig(ipcBase, cfg.Auth.InternalToken)
		logger.Info("orchestrator IPC config set", "base_url", ipcBase)
	}
	return orch, ipcBase
}

// newWSHub enforces the auth prerequisites (JWT secret, DB-backed sessions
// store) and constructs the WebSocket hub. Panics on a missing prerequisite
// so an unauthenticated server can never start. Pure code motion out of
// New(); the JWT validator is returned too because the terminal handler
// needs it.
func newWSHub(cfg *config.Config, logger *slog.Logger, deps *Deps) (*auth.JWTValidator, *ws.Hub) {
	// Auth is non-optional. Previously a missing NEXTAUTH_SECRET would
	// silently skip JWT validator construction, which then bubbled up
	// as a Hub running without auth (revoke checks no-op'd, every
	// upgrade accepted). The NEXTAUTH_SECRET-MUST-be-set rule is
	// already documented in CLAUDE.md after the prod misfire — make
	// it enforced at startup instead of leaving it for the user to
	// notice via 404'd routes. ws.NewHub panics on nil validator, so
	// missing secret takes the process down at startup with a clear
	// "jwtValidator required" message.
	if cfg.Auth.JWTSecret == "" {
		logger.Error("NEXTAUTH_SECRET is required: cannot start server without JWT validator")
		panic("NEXTAUTH_SECRET not set — refusing to start an unauthenticated server")
	}
	jwtValidator, err := auth.NewJWTValidator(cfg.Auth.JWTSecret)
	if err != nil {
		logger.Error("create JWT validator", "error", err)
		panic(fmt.Sprintf("create JWT validator: %v", err))
	}
	logger.Info("JWT validator configured for WebSocket auth")

	// Production startup MUST have a real DB-backed sessions store so
	// the WS hub enforces revocation on upgrade. The previous code
	// silently fell back to ws.NopSessionsForTests when deps.DB was
	// nil, which let CodeRabbit notice that an unconfigured server
	// would still happily upgrade WS connections without revocation
	// checks — the inverse of what the session-lifecycle work is for.
	//
	// Tests that exercise Server.New() without a real DB (handlers in
	// isolation, etc.) can either pass deps with an in-memory SQLite
	// or replace the resulting hub themselves; baking the bypass into
	// production startup wasn't worth saving them three lines.
	if deps == nil || deps.DB == nil {
		logger.Error("server.New: deps.DB is required (sessions store backing the WS hub)")
		panic("deps.DB not set — refusing to start a server without revocable sessions")
	}
	sessionsStore := sessions.NewDBStore(deps.DB)
	wsHub := ws.NewHub(logger, nil, jwtValidator, sessionsStore)
	return jwtValidator, wsHub
}

// newLLMProxy constructs the LLM-proxy token pool and, when the proxy is
// enabled and INTERNAL_TOKEN is set, the token syncer and credential
// monitor (with provider-status broadcasts wired to the hub). Pure code
// motion out of New(); syncer/monitor are nil when the proxy is disabled.
func newLLMProxy(cfg *config.Config, logger *slog.Logger, wsHub *ws.Hub) (*llmproxy.TokenPool, *llmproxy.TokenSyncer, *llmproxy.CredentialMonitor) {
	tokenPool := llmproxy.NewTokenPool(logger)

	var tokenSyncer *llmproxy.TokenSyncer
	var credMonitor *llmproxy.CredentialMonitor
	if cfg.LLMProxy.Enabled && cfg.Auth.InternalToken == "" {
		logger.Warn("LLM proxy enabled but INTERNAL_TOKEN not set, proxy features disabled")
	}
	if cfg.LLMProxy.Enabled && cfg.Auth.InternalToken != "" {
		internalToken := cfg.Auth.InternalToken
		tokenSyncer = llmproxy.NewTokenSyncer(
			tokenPool, cfg.Auth.NextjsURL, internalToken,
			cfg.LLMProxy.TokenSyncInterval, logger,
		)
		credMonitor = llmproxy.NewCredentialMonitor(
			tokenPool, cfg.Auth.NextjsURL, internalToken,
			cfg.LLMProxy.HealthCheckInterval, logger,
		)
		credMonitor.SetOnChange(func(connID string, oldStatus, newStatus llmproxy.ConnectionStatus) {
			wsHub.Broadcast("providers", ws.ServerMessage{
				Type:    "provider_status",
				Channel: "providers",
				Payload: map[string]string{
					"connection_id": connID,
					"old_status":    string(oldStatus),
					"new_status":    string(newStatus),
				},
			})
		})
	}
	return tokenPool, tokenSyncer, credMonitor
}

// combinedHandler routes /api/, /exposed/, /healthz, /readyz, /metrics, /ws,
// /openapi.json to the mux, and everything else to the SPA static file handler.
// /exposed/{token}/... must bypass the SPA handler so the port-expose reverse
// proxy sees the request instead of serving the Next.js fallback.

func (s *Server) combinedHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// Reject sensitive paths up front so the SPA fallback can't
		// double as a 200-on-everything signal that masks them. Pre-fix
		// scanners hitting /.env, /.git/HEAD, /debug/vars, etc. all got
		// `200 text/html` (the SPA shell), which (a) creates noise in
		// pentest reports and (b) hides a real leak if a future reverse
		// proxy ever serves the actual file at the same path. Hard 404
		// keeps the surface honest. F-004.
		if isSensitiveStaticPath(path) {
			http.NotFound(w, r)
			return
		}
		if isMuxRoutedPath(path) {
			s.mux.ServeHTTP(w, r)
			return
		}
		s.spaHandler.ServeHTTP(w, r)
	})
}

// isMuxRoutedPath reports whether path is served by the mux (API, exposed-app
// reverse proxy, health/metrics probes, WebSocket endpoints) rather than the
// SPA static handler. Also consumed by securityHeadersMiddleware so the
// routing split and the UI-vs-API CSP split can't drift apart.
func isMuxRoutedPath(path string) bool {
	return strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/exposed/") ||
		path == "/healthz" || path == "/readyz" ||
		path == "/metrics" || path == "/ws" ||
		path == "/ws/terminal" || path == "/openapi.json" ||
		isOpenAPIDocsPath(path)
}

// isOpenAPIDocsPath reports whether path belongs to the browsable OpenAPI
// rendering (#1846). It is HTML, but it is NOT the SPA: it is served by the
// mux from Go templates, and it runs under the strict CSP below rather than
// the Next.js runtime's 'unsafe-inline' policy. Missing it here
// would hand every one of its pages to the SPA catch-all, which answers 200
// text/html for any path — the exact failure /openapi.json had before #1325.
func isOpenAPIDocsPath(path string) bool {
	return path == apidocs.BasePath || strings.HasPrefix(path, apidocs.BasePath+"/")
}

// sensitiveStaticPathPrefixes lists URL path prefixes that should never be
// served by the SPA fallback. Hitting one of these means either a probe
// or a misrouted request — either way, 404 not 200.
var sensitiveStaticPathPrefixes = []string{
	"/.git/", "/.env", "/.aws/", "/.ssh/",
	"/debug/vars", "/debug/pprof/",
	"/server-status", "/server-info",
}

// sensitiveStaticPathExact lists URL paths that are sensitive only as
// exact matches (so the legitimate SPA route /package-json doesn't
// accidentally match a /package.json denylist).
var sensitiveStaticPathExact = map[string]struct{}{
	"/.env":              {},
	"/.gitignore":        {},
	"/.git":              {},
	"/.htaccess":         {},
	"/composer.lock":     {},
	"/composer.json":     {},
	"/package.json":      {},
	"/package-lock.json": {},
	"/pnpm-lock.yaml":    {},
	"/yarn.lock":         {},
	"/go.mod":            {},
	"/go.sum":            {},
	"/Gemfile":           {},
	"/Gemfile.lock":      {},
	"/next.config.js":    {},
	"/next.config.ts":    {},
	"/next.config.mjs":   {},
	"/wp-config.php":     {},
	"/web.config":        {},
	// Catch /debug/pprof and /debug/vars without a trailing slash too —
	// the prefix denylist only matches "/debug/pprof/", missing the
	// bare-form probes some scanners use first. CodeRabbit's slash-bypass
	// note from the first review pass.
	"/debug/pprof": {},
	"/debug/vars":  {},
}

func isSensitiveStaticPath(path string) bool {
	if _, ok := sensitiveStaticPathExact[path]; ok {
		return true
	}
	for _, p := range sensitiveStaticPathPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// SetChatHandler sets the handler for WebSocket chat messages.

func (s *Server) SetChatHandler(handler ws.ChatHandler) {
	s.wsHub.SetChatHandler(handler)
}

// SetChannelAuthorizer sets the authorizer for WebSocket channel subscriptions.
func (s *Server) SetChannelAuthorizer(auth ws.ChannelAuthorizer) {
	s.wsHub.SetChannelAuthorizer(auth)
}

// Orchestrator returns the server's orchestrator instance.
func (s *Server) Orchestrator() *orchestrator.Orchestrator {
	return s.orchestrator
}

// MissionEngine returns the server's mission engine instance.
func (s *Server) MissionEngine() *orchestrator.MissionEngine {
	return s.missionEngine
}

// TokenPool returns the LLM proxy token pool for credential rotation.
func (s *Server) TokenPool() *llmproxy.TokenPool {
	return s.tokenPool
}

// ConversationStore returns the conversation persistence store.
func (s *Server) ConversationStore() *conversation.Store {
	return s.convStore
}

// LogWriter returns the agent log writer.
func (s *Server) LogWriter() *logcollector.Writer {
	return s.logWriter
}

// APIRouter returns the API router for registering additional routes.
func (s *Server) APIRouter() *goapi.Router {
	return s.apiRouter
}

// WSHub exposes the WebSocket hub for subsystems (e.g. pipeline
// runtime) that need to push live events to subscribed clients.
// Returns nil before the server fully boots; callers must
// nil-check before subscribing.
func (s *Server) WSHub() *ws.Hub {
	return s.wsHub
}

// JournalWriter exposes the production journal writer so out-of-tree
// boot wiring (cmd/crewship) can pass it to subsystems that need to
// emit cost-ledger and run-trace entries through the same buffered
// pipeline as the rest of the server. Notably the LLMRunner needs
// it for llm.Middleware's paymaster + lookout layers.
//
// Returns nil when the server was constructed without a DB
// (test-only path) — callers must nil-check.
func (s *Server) JournalWriter() *journal.Writer {
	return s.journalWriter
}

// RegisterKeeperRoutines wires the daily PR-C F4 sweeps (SkillReview F4.1
// and MemoryHealthCheck F4.3) into the supplied scheduler. Called from
// cmd_start.go AFTER scheduler.Start so the cron engine is already
// running. Per-routine registration is independent: an evaluator that
// failed to build during server bootstrap (e.g. missing ANTHROPIC_API_KEY)
// results in the matching routine being skipped — operators see the skip
// in the boot logs alongside the evaluator-build warning.
//
// No-op (with log) when sched is nil or the DB isn't available.
func (s *Server) RegisterKeeperRoutines(sched *scheduler.Scheduler) {
	if sched == nil || s.db == nil {
		s.logger.Info("keeper: routines NOT registered (scheduler or DB unavailable)")
		return
	}
	skillReg, memReg := registerKeeperPhase2Routines(
		sched,
		s.db,
		s.wsHub,
		s.keeperPhase2.skillReview,
		s.keeperPhase2.memoryHealth,
		s.logger,
	)
	s.logger.Info("keeper: phase 2 routines registered",
		"skill_review", skillReg, "memory_health_check", memReg)
}

// RegisterImageFreshnessRoutine wires #1845's daily crew-image freshness
// sweep onto the same cron engine, from the same call site as the Keeper
// sweeps.
//
// Kept as its own method rather than folded into RegisterKeeperRoutines
// because it shares nothing with them: no evaluator, no LLM budget, no
// paymaster scope — only the scheduler. Registration is independent and
// non-fatal in every branch (see registerImageFreshnessRoutine): a provider
// that cannot report image freshness, or a boot with no journal, skips the
// sweep with an info log rather than deferring the rest of startup.
func (s *Server) RegisterImageFreshnessRoutine(sched *scheduler.Scheduler) {
	var emitter journal.Emitter
	// A typed-nil *journal.Writer stored in the interface would be non-nil to
	// the callee's `emitter == nil` check and panic on first fire, so the
	// conversion happens only when there is really a writer.
	if s.journalWriter != nil {
		emitter = s.journalWriter
	}
	registered := registerImageFreshnessRoutine(sched, s.db, s.container, emitter, s.logger)
	s.logger.Info("image freshness: sweep registration", "registered", registered)
}

// Start launches the HTTP server, IPC listener, WebSocket hub, scheduler,

// errAgentDeleted refuses process creation for a deleted agent.
var errAgentDeleted = errors.New("agent was deleted; no new process may start")

// agentMayRun is the creation-boundary liveness check. A missing row or a
// failed read refuses too: starting a process is the irreversible step.
func agentMayRun(ctx context.Context, db *sql.DB, agentID string) error {
	var deleted sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT deleted_at FROM agents WHERE id = ?`, agentID).Scan(&deleted); err != nil {
		return fmt.Errorf("agent liveness: %w", err)
	}
	if deleted.Valid {
		return errAgentDeleted
	}
	return nil
}

// credentialsLive answers which of ids may still be delivered to agentID:
// neither deleted nor revoked, and not withheld by approved hosts its crew's
// egress policy no longer satisfies (the same credhostgate rule every delivery
// path applies). A transient status (EXPIRED, ERROR, RATE_LIMITED) keeps a
// credential live: the run start already decided on it, and only a withdrawal
// is removed from running containers.
func credentialsLive(db *sql.DB) orchestrator.CredentialLiveness {
	return func(ctx context.Context, agentID string, ids []string) (map[string]bool, error) {
		live := make(map[string]bool, len(ids))
		if len(ids) == 0 {
			return live, nil
		}
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := db.QueryContext(ctx, `SELECT id FROM credentials
			WHERE deleted_at IS NULL AND status != 'REVOKED'
			  AND id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("credential liveness: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("credential liveness: %w", err)
			}
			live[id] = true
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("credential liveness: %w", err)
		}
		rows.Close()
		withheld, err := credhostgate.Withholds(ctx, db, agentID, ids)
		if err != nil {
			return nil, fmt.Errorf("credential approved hosts: %w", err)
		}
		for id := range withheld {
			delete(live, id)
		}
		return live, nil
	}
}

// deletedAgentLookup tells the orchestrator which persisted runs belong to
// agents that may no longer run. A hard-deleted row counts as deleted.
func deletedAgentLookup(db *sql.DB) orchestrator.DeletedAgentLookup {
	return func(ctx context.Context, agentID string) (bool, string, error) {
		var deleted sql.NullString
		var slug string
		err := db.QueryRowContext(ctx, `SELECT deleted_at, slug FROM agents WHERE id = ?`, agentID).Scan(&deleted, &slug)
		if errors.Is(err, sql.ErrNoRows) {
			return true, "", nil
		}
		if err != nil {
			return false, "", err
		}
		return deleted.Valid, slug, nil
	}
}
