package server

// Server runtime: Start / Shutdown drive the process lifecycle, plus
// the side helpers they call (IPC listener, conversation-store adapter
// for the goapi router, orphaned-run recovery, devcontainer catalog
// refresh). Extracted from server.go so the constructor wiring stays
// readable in one file and the runtime path in another.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/ephemeral"
	"github.com/crewship-ai/crewship/internal/episodic"
	"github.com/crewship-ai/crewship/internal/harbormaster"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/jitter"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/presence"
	"github.com/crewship-ai/crewship/internal/provider"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/scrubber"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Stuck-QUEUED assignment sweeper boot defaults. The sweeper
// (goapi.AssignmentHandler.StartStuckQueueSweeper) is the crash-recovery
// net for the assignment queue: QUEUED rows are normally drained by the
// completion-path pump, but a crash between "row set QUEUED" and "next
// completion fires" strands them forever — nothing re-pumps after a
// restart. The boot-time sweeper catches exactly that.
//
//   - stuckQueueSweepInterval (60s): how often the sweeper scans. Cheap
//     query (partial index on assignments(status, queued_at)), so a
//     minute-grain scan costs nothing on idle systems while keeping
//     post-crash recovery latency operator-friendly.
//   - stuckQueueStaleAfter (10min): how long a row must sit QUEUED
//     before it counts as stuck. Generously above any healthy pump
//     cadence (completions fire every few seconds under load), so the
//     sweeper never races a live pump — it only ever sees rows whose
//     pump path is genuinely gone.
//
// Declared as vars (not consts) so the boot-wiring integration test can
// shrink them to milliseconds; production code never mutates them.
var (
	stuckQueueSweepInterval = 60 * time.Second
	stuckQueueStaleAfter    = 10 * time.Minute
)

// Stuck-RUNNING assignment sweeper boot defaults — the in-process
// companion of the boot-time RecoverInterruptedRunning call below.
// RUNNING rows are backed by real agent executions, so the staleness
// value here is a deliberately generous FLOOR: the sweeper's actual
// per-row bound is max(the target agent's configured timeout_seconds
// plus a grace margin, this floor) — see goapi's
// defaultRunningStaleAfter for the full rationale. It only exists to
// reclaim crew concurrency slots leaked without a restart (e.g. a
// dispatch goroutine that died between claiming the slot and running
// the agent).
//
// Same var-not-const convention as the queued sweeper, for tests.
var (
	stuckRunningSweepInterval = 5 * time.Minute
	stuckRunningStaleAfter    = 2 * time.Hour
)

// B4 lease sweeper boot default (PRD-ISSUES-AND-ROUTINES-2026 §9.4/§17,
// #2343, F8). Short relative to stuckRunningSweepInterval on purpose: a
// lease gives owner-aware, fast recovery — a dead process's runs are
// reclaimed within roughly one lease TTL plus this interval, not the
// stuck-RUNNING sweeper's multi-hour floor. Var, not const, so a boot-
// wiring integration test can shrink it; production never mutates it.
var leaseSweepInterval = 15 * time.Second

// Server is the main crewship process, wiring together the HTTP server, IPC

// stats collector, and all background goroutines. It blocks until ctx is done.
func (s *Server) Start(ctx context.Context) error {
	if s.cfg != nil && s.cfg.Audit.Keys != nil {
		ctx = journal.WithSigningKeys(ctx, s.cfg.Audit.Keys)
	}
	if s.mooringStartupErr != nil {
		return fmt.Errorf("Mooring runtime startup: %w", s.mooringStartupErr)
	}
	if s.documentsStartupErr != nil {
		return fmt.Errorf("Docs authority startup: %w", s.documentsStartupErr)
	}
	port := 0
	if s.cfg != nil {
		port = s.cfg.Server.Port
	}
	if err := startGridCraftTestBarrier(s.logger, port); err != nil {
		return err
	}
	s.startedAt = time.Now()
	errCh := make(chan error, 3)
	if s.managedServer != nil {
		ln, err := net.Listen("tcp4", s.managedServer.Addr)
		if err != nil {
			return fmt.Errorf("bind managed IPC listener: %w", err)
		}
		defer s.managedServer.Close()
		go func() {
			if err := s.managedServer.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("managed IPC server: %w", err)
			}
		}()
	}

	// Recover orphaned RUNNING runs from previous crashes/restarts.
	// Without this, agents whose runs were interrupted stay RUNNING forever.
	if s.db != nil {
		if err := s.flushRecoveredStops(ctx); err != nil {
			s.logger.Warn("recover confirmed stop history", "error", err)
		}
		if err := chatbridge.RecoverRuntimePreparations(ctx, s.state, s.convStore, s.db); err != nil {
			s.logger.Error("recover interrupted runtime preparation", "error", err)
		}
		s.recoverOrphanedRuns(ctx)
	}

	ctx, cancel := s.runContext(ctx)
	s.runCtx, s.runCancel = ctx, cancel
	defer cancel()

	go func() {
		s.logger.Info("starting HTTP server", "addr", s.httpServer.Addr)
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("http server: %w", err)
		}
	}()

	go func() {
		if err := s.startIPC(); err != nil {
			errCh <- fmt.Errorf("ipc server: %w", err)
		}
	}()

	go s.wsHub.Run(ctx)
	s.startConversationNotifications(ctx)
	go s.orchestrator.Start(ctx)
	if s.db != nil {
		s.resumeRequestedStops(ctx)
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			for ctx.Err() == nil {
				s.endOverdueRuns(ctx)
				select {
				case <-ctx.Done():
				case <-time.After(overdueRunInterval):
				}
			}
		}()
		s.bgWg.Add(1)
		go func() { defer s.bgWg.Done(); s.reconcileNetworkPolicies(ctx) }()
	}

	// Stuck-QUEUED assignment sweeper: crash-recovery net for the
	// assignment queue (see the stuckQueueSweep* vars above for the
	// cadence rationale). Runs on the same AssignmentHandler instance
	// the HTTP routes use; the goroutine exits when ctx is cancelled
	// at shutdown. nil-guarded because the API router (and with it the
	// handler) only exists when a DB was wired — headless/dry-run
	// boots have no queue to sweep.
	if s.apiRouter != nil {
		if assign := s.apiRouter.Assignments(); assign != nil {
			s.bgWg.Add(1)
			go func() { defer s.bgWg.Done(); assign.RunConversationJobs(ctx) }()
			// Boot-time recovery for RUNNING assignments orphaned by a
			// previous crash/restart. Dispatch goroutines are process-
			// local, so a RUNNING row stamped before s.startedAt cannot
			// have a live driver — without this it would hold its crew
			// concurrency slot forever (claimCrewSlot counts RUNNING
			// rows against the budget) and the delegating lead's chat
			// would never resolve. Companion of recoverOrphanedRuns
			// (which cleans the journal/agents side); this one owns the
			// assignments table + the completion signals. Runs after
			// wsHub.Run so the assignment_failed broadcasts recovery
			// emits are drained instead of piling into the hub buffer,
			// and before ReattachInProgressMissions so the mission
			// engine re-attaches against settled assignment state.
			if n, err := assign.RecoverInterruptedRunning(ctx, s.startedAt); err != nil {
				s.logger.Error("recover interrupted RUNNING assignments", "error", err)
			} else if n > 0 {
				s.logger.Info("recovered interrupted RUNNING assignments", "count", n)
			}

			assign.StartStuckQueueSweeper(ctx, stuckQueueSweepInterval, stuckQueueStaleAfter)
			s.logger.Info("stuck-queue sweeper started",
				"interval", stuckQueueSweepInterval.String(),
				"stale_after", stuckQueueStaleAfter.String())

			// Belt-and-braces ticker for RUNNING slots leaked while the
			// process stays up (no restart to trigger the recovery
			// above). Generous staleness bound — see the vars' comment.
			assign.StartStuckRunningSweeper(ctx, stuckRunningSweepInterval, stuckRunningStaleAfter)
			s.logger.Info("stuck-running sweeper started",
				"interval", stuckRunningSweepInterval.String(),
				"stale_after", stuckRunningStaleAfter.String())

			// B4 lease sweeper (§9.4/§17, #2343, F8): reaps RUNNING rows
			// whose lease has expired — the fast, owner-aware path this
			// process's own runs also use to recover a dead REPLICA's
			// runs, not just this process's own restarts. Also
			// reconciles issue_agent_sessions for any agent the
			// ephemeral sweeper below has since ghosted (F41). Same
			// AssignmentHandler instance, same ctx-cancel-on-shutdown
			// contract as the sweepers above.
			assign.StartLeaseSweeper(ctx, leaseSweepInterval)
			s.logger.Info("lease sweeper started", "interval", leaseSweepInterval.String())
		}
		// Mutation/audit delivery survives a client disconnect or server restart.
		// Recover assignments first, then resume committed outbox work using
		// the same server lifetime as the dispatchers it calls.
		s.apiRouter.StartIssueMutationOutbox(ctx)
		// Credentials v2: classify the value-shape marker of credentials
		// stored before it existed, off any delivery path.
		go s.apiRouter.ClassifyCredentialValueShapes(ctx)
		// Workbook revisions whose live push was lost to a crash are pushed
		// by this sweeper; a no-op when the workbook API is not installed.
		s.apiRouter.StartGridCraftOutbox(ctx)
		// Sheets without usable formula results: one at a time, in its own process.
		s.apiRouter.StartSheetRecalculations(ctx)
		// Card previews: one job at a time; CREWSHIP_CONTENT_PREVIEWS=0 turns it off.
		s.apiRouter.StartContentPreviews(ctx)
		// Attached DXF drawings as PDF: one at a time, when somebody asks.
		s.apiRouter.StartArtifactDrawings(ctx)
		// Escalation expiry sweeper: the net for questions whose agent is no
		// longer waiting. The long poll expires its own escalation at the
		// deadline (internal/api/escalation_lifecycle.go), so this only ever
		// catches rows whose sidecar died mid-wait — but without it those rows
		// stay PENDING forever, which is the exact defect the deadline exists
		// to close. Same handler instance as the HTTP routes, so an expiry it
		// writes wakes any waiter that is still registered.
		if queries := s.apiRouter.Queries(); queries != nil {
			queries.StartEscalationExpirySweeper(ctx, 0) // 0 → package default
			s.logger.Info("escalation expiry sweeper started")
		}
		// Async webhook dispatches (FireWebhook 202-then-run) derive
		// their run context from the server lifecycle, not the HTTP
		// request — a sender hanging up must not cancel an in-flight
		// run, but shutdown (runCancel) must still stop it.
		if pipes := s.apiRouter.PipelinesHandler; pipes != nil {
			pipes.SetLifecycleContext(ctx)
		}
	}

	// Re-attach mission orchestration loops lost in a previous crewshipd
	// run. runMissionLoop is in-memory and only ever spawned by API
	// handlers, so after a restart every IN_PROGRESS mission would sit
	// driverless forever without this scan. Runs after orphaned-run
	// recovery (above) so stale RUNNING state is already cleaned, and on
	// the cancellable run ctx so Shutdown stops the re-attached loops the
	// same way it stops handler-started ones.
	if s.db != nil && s.missionEngine != nil {
		// A recovered instance keeps its queue hold until an administrator
		// resumes it: the scan then waits for the resume instead of
		// dispatching the source's missions at boot.
		if n, deferred := s.missionEngine.ReattachInProgressMissionsAfterHold(ctx); n > 0 {
			s.logger.Info("re-attached in-progress missions after restart", "count", n)
		} else if deferred {
			s.logger.Info("in-progress missions wait for the instance queue hold to be resumed")
		}
	}

	// Rehydrate stats + file-watcher tracking for crew containers that
	// survived a previous crewshipd run. Without this, the stats
	// collector and listening-port scanner stay blind to existing
	// containers until each crew's next dispatch (which calls
	// EnsureCrewRuntime + the registration callback). Synchronous so
	// the bookkeeping is in place before the collectors start polling.
	if s.statsCollector != nil && s.db != nil {
		s.rehydrateContainers(ctx)
	}

	// Idle retention (P0c): opt-in, Docker provider only, and only with a
	// settled installation identity — it must recognise its own containers.
	if docker, ok := s.container.(*dockerprovider.Provider); ok && s.db != nil && s.cfg != nil &&
		s.cfg.Container.InstanceID != "" && s.cfg.Container.IdleRuntimeRetentionDays > 0 {
		retention := &resourcelifecycle.Retention{
			DB: s.db, InstanceID: s.cfg.Container.InstanceID, Runtime: docker, Logger: s.logger,
			RuntimeAfter: time.Duration(s.cfg.Container.IdleRuntimeRetentionDays) * 24 * time.Hour,
		}
		s.logger.Info("idle retention enabled", "runtime_after_days", s.cfg.Container.IdleRuntimeRetentionDays)
		s.bgWg.Add(1)
		go func() { defer s.bgWg.Done(); retention.Run(ctx) }()
	}

	// Runs of deleted agents survive a server restart inside the crew
	// container; the agent DELETE stops what it can at once, this pass keeps
	// retrying whatever it could not confirm.
	if s.orchestrator != nil && s.db != nil {
		s.bgWg.Add(1)
		go func() {
			defer s.bgWg.Done()
			lookup := deletedAgentLookup(s.db)
			var stopWarnings stopRetryWarnings
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			var pending, interrupted repeatedError
			for tick := 0; ; tick++ {
				if res := s.orchestrator.StopDeletedAgentRuns(ctx, "", lookup); res.Stopped > 0 || res.Pending > 0 {
					s.logger.Info("deleted agent runs", "stopped", res.Stopped, "pending", res.Pending, "error", errors.Join(res.Errors...))
				}
				if err := s.closeUnclosedTurns(ctx); err != nil {
					s.logger.Warn("close chat turns that were left open", "error", err)
				}
				s.reconcileRecoveredRuntimes(ctx)
				if text := pending.changed(s.flushRetainedOutput(ctx)); text != "" {
					s.logger.Warn("retained output pending projection", "error", text)
				}
				if text := interrupted.changed(s.closeInterruptedWork(ctx)); text != "" {
					s.logger.Warn("close interrupted assignments", "error", text)
				}
				s.retryRecoveredStops(ctx, &stopWarnings, tick)
				if err := s.announceParkedChats(ctx); err != nil {
					s.logger.Warn("tell open chats about a parked turn", "error", err)
				}
				// Scan-heavy: every tenth tick (5 min).
				if tick%10 == 0 {
					if n, err := s.orchestrator.SweepDeadRunHomes(ctx); n > 0 || err != nil {
						s.logger.Info("files of earlier runs removed", "runs", n, "error", err)
					}
					if n, err := s.reapDeletedAgentOrphanRuns(ctx); n > 0 || err != nil {
						s.logger.Info("deleted agent orphan runs ended", "count", n, "error", err)
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}

	if s.containerCleanup != nil {
		s.bgWg.Add(1)
		go func() { defer s.bgWg.Done(); s.containerCleanup.Run(ctx) }()
	}

	if runtime, ok := s.container.(servicelifecycle.Runtime); ok && s.db != nil {
		controller := &servicelifecycle.Controller{DB: s.db, Runtime: runtime, Resolve: func(ctx context.Context, crew, ws, name string) (provider.CrewConfig, error) {
			return goapi.ResolveManagedService(ctx, s.db, crew, ws, name)
		}}
		s.bgWg.Add(1)
		go func() { defer s.bgWg.Done(); controller.Run(ctx) }()
	}
	if s.statsCollector != nil {
		go s.statsCollector.Run(ctx)
	}
	s.bgWg.Add(1)
	go func() { defer s.bgWg.Done(); s.runHostResourceSampler(ctx) }()

	if s.tokenSyncer != nil {
		go s.tokenSyncer.Run(ctx)
	}
	if s.credMonitor != nil {
		go s.credMonitor.Run(ctx)
	}
	if s.loginRefresher != nil {
		go s.loginRefresher.Run(ctx)
	}

	// Episodic indexer sweeper (W2, release-1.0 hardening): embeds
	// high-value journal entries into journal_embeddings so HybridRecall
	// has a vector index to query. Needs only the DB + an embedder; when
	// no embedder is configured the helper logs the sparse-only WARN and
	// /healthz reports the degraded mode instead of recall silently
	// returning "".
	if s.db != nil {
		s.startEpisodicIndexer(ctx)
	}

	// Attachment blob collector (#1768 item 7): every hour, unlink blobs
	// under <storage>/attachments/ that no row names. It is the ONLY
	// caller of the sweep, and the only thing that ever collects blobs
	// whose rows SQLite removed by FK cascade — a crew wipe, a workspace
	// wipe, a comment cascade — none of which run any Go. Without it
	// those bytes are permanent: unreachable, unaccounted for, and not
	// removable through any API. See internal/api/attachments_gc.go for
	// what it collects and what it deliberately does not.
	if s.db != nil {
		goapi.StartAttachmentBlobGC(ctx, s.db, s.logger, s.cfg.Storage.BasePath, 0)
		// First-send keys of new chats expire after a week; an abandoned,
		// never-sent chat goes with its key (internal/api/chat_start_retention.go).
		goapi.StartChatStartRetention(ctx, s.db, s.logger, s.cfg.Storage.BasePath, 0)
	}

	// Crew Journal background workers. Each is a small goroutine that
	// only runs when s.db and the journal writer are live — early init
	// paths that come up without DB (tests, --dry-run) skip silently.
	if s.db != nil && s.journalWriter != nil {
		// Harbor Master timeout sweeper: every 30s, flip past-due pending
		// approvals to 'timeout' status so blocked agents unstick
		// deterministically even if the UI is down.
		go harbormaster.StartTimeoutSweeper(ctx, s.db, s.journalWriter, 30*time.Second)

		// B10 digest scheduler (PRD-ISSUES-AND-ROUTINES-2026 §12/F30,
		// #2364): every few hours, summarize each workspace's SUCCEEDED/
		// NO_CHANGE runs into one refreshed inbox card, since neither
		// outcome ever raises a card of its own (§9.6 — "history only").
		// Without this the digest setting has been dead since it shipped:
		// nothing ever wrote it.
		inbox.StartDigestScheduler(ctx, s.db, s.logger, inbox.DefaultDigestSweepInterval)

		// One inbox card per workspace while an enabled schedule or webhook
		// waits for somebody to approve a routine version.
		go pipeline.KeepApprovalCards(ctx, s.db, s.logger, time.Minute)

		// PR-D F5 ephemeral-agent expiry sweeper: every 5 min, flip
		// expired_at on rows whose TTL has elapsed so they enter
		// "ghost" state. DB row stays — only runtime is recycled by
		// the container provider's own GC. Broadcaster surfaces
		// agent.expired over the WS hub so the UI grays the card
		// immediately instead of waiting for the next list poll.
		ephemeralBcast := ephemeralHubAdapter{hub: s.wsHub}
		ephemeral.StartExpirySweeper(ctx, s.db, s.journalWriter, ephemeralBcast, ephemeral.DefaultSweepInterval, s.logger)

		// Crow's Nest port scanner: every 10s, diff the ACTIVE set of
		// port_exposures rows and emit network.port_opened /
		// network.port_closed journal entries for each change. See
		// port_exposure_scanner.go for why we poll instead of subscribing
		// to Docker events.
		go runPortExposureScanner(ctx, s.db, s.journalWriter, s.logger)

		// Crow's Nest listening-port scanner: every 15s, exec into each
		// tracked crew container and read /proc/net/tcp{,6} to discover
		// LISTEN sockets that the agent didn't go through /expose-port
		// to register (python -m http.server, dev servers, etc.). Emits
		// the same network.port_* journal types so the Network panel
		// renders both sources uniformly.
		if s.container != nil && s.statsCollector != nil {
			go runListeningPortScanner(ctx, s.container, s.statsCollector, s.journalWriter, s.logger)
		}

		// Watch Roster offline sweeper: every 60s, flip agents idle >5min
		// to offline. The transition itself emits agent.status_change so
		// the journal records the timeout rather than silent disappearance.
		go func() {
			// Spread this loop's phase from the other sweepers started at boot (#1891).
			if !jitter.Startup(ctx, 60*time.Second) {
				return
			}
			t := time.NewTicker(60 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := presence.SweepOffline(ctx, s.db, s.journalWriter, 5*time.Minute); err != nil {
						s.logger.Warn("presence sweep failed", "err", err)
					}
				}
			}
		}()

		// Memory consolidation + compaction workers run on their own
		// schedules (6h consolidation, daily 03:00 UTC compaction).
		// Reuse the summarizer already built for the shared
		// consolidator (router path), so the background + manual runs
		// resolve the same curator aux slot through one cached client
		// with one set of middleware (#1695).
		//
		// No log line for which model here on purpose: the summariser
		// resolves the slot per consolidation, so any model named at boot
		// would be a guess about what the next tick will call. mountAPIRouter
		// logs the enabled/disabled decision once, where it is made.
		var summarizer consolidate.SummarizerClient
		if s.consolidator != nil {
			summarizer = s.consolidator.Summarizer
		}
		// Versioning blob root: feeds consolidate's RecordVersion call
		// on every successful appendRules / snapshotPins. Empty when
		// no MemoryRoot is configured — versioning silently disables.
		var blobRoot string
		if s.cfg.Storage.MemoryRoot != "" {
			blobRoot = filepath.Join(s.cfg.Storage.MemoryRoot, "versions")
		}
		// StorageBasePath is the host root the container provider
		// bind-mounts per crew; the runner resolves each crew's
		// learned-*.md / pins.md directory under it. Leaving it unset
		// used to fall back to the container-absolute
		// "/crew/shared/.memory", so this host process wrote the crew's
		// consolidated memory at the host filesystem root where no
		// container could read it (#1663).
		consolidate.StartBackground(ctx, s.db, s.journalWriter, summarizer, consolidate.RunnerOptions{
			BlobRoot:        blobRoot,
			StorageBasePath: s.cfg.Storage.BasePath,
		})

		// Memory audit watcher: catches direct filesystem writes by
		// agents that bypass the sidecar /memory/write IPC (e.g.
		// Claude Code's Write tool writes to ~/.memory/daily/*.md
		// without curl-ing the sidecar). Without this, the journal,
		// memory_versions, and downstream HITL flow see zero events
		// for ~75% of real-world writes observed on dev1. The
		// watcher reads each changed file, runs the scrubber for
		// PII surfacing, dedups against recent sidecar-recorded
		// rows, and emits memory.updated so the audit trail holds
		// regardless of which path the agent took.
		//
		// fsnotify init can fail on hosts where the kernel doesn't
		// support inotify (Docker-for-Mac bind-mounts, exotic FS)
		// — the helper logs at warn and the server boots normally;
		// the audit is best-effort observability, not a hard gate.
		// Scrubber instance dedicated to the audit watcher — a
		// fresh one rather than sharing with the sidecar because
		// the sidecar runs in-container and we're on the host.
		// Cheap to construct; one per server is the right grain.
		memory.StartAuditWatcher(ctx, s.db, s.journalWriter, memory.AuditWatcherConfig{
			BasePath: s.cfg.Storage.BasePath,
			BlobRoot: blobRoot,
			Scrubber: scrubber.New(),
		}, s.logger)
	}

	select {
	case err := <-errCh:
		cancel()
		_ = s.Shutdown()
		return err
	case <-ctx.Done():
		return s.Shutdown()
	}
}

// episodicIndexerPoll is the sleep between indexer sweeps for new
// embeddable journal entries. 30s matches the episodic package default:
// shorter hammers the Ollama embedder during active missions, longer
// widens the recall blind window between an event happening and the
// entry becoming vector-searchable. Each sweep processes up to 64
// entries, so a backlog drains at ~2 entries/second worst case.
//
// var (not const) so the boot-wiring test can shrink it: the initial
// sweep can lose a SQLite busy race against the other boot goroutines,
// and a test waiting out the full production interval for the retry
// would be either flaky or 30s slow. Production never mutates it.
var episodicIndexerPoll = 30 * time.Second

// episodicProbeTimeout bounds the one boot-time embed probe. Short on
// purpose: it must not hold up anything, and "did not answer in 10s" is
// itself the degraded answer.
var episodicProbeTimeout = 10 * time.Second

// startEpisodicIndexer launches the episodic indexer sweeper when an
// embedder is configured, or logs the degraded-mode WARN when it isn't.
// Called from Start() with the run context so the sweeper goroutine
// stops on server shutdown. Requires s.db (caller guards).
//
// The sparse-only branch is deliberately loud: before W2 the indexer was
// never constructed in production, HybridRecall queried an empty index,
// and recall silently returned "" with no operator-visible signal. The
// same vector/sparse-only state is exposed on /healthz (see
// handleHealthz) and surfaced by `crewship doctor`.
func (s *Server) startEpisodicIndexer(ctx context.Context) {
	s.bgWg.Add(1)
	go func() { defer s.bgWg.Done(); episodic.ForgetClosedVectors(ctx, s.db, s.logger) }()
	if s.episodicEmbedder == nil {
		s.logger.Warn("episodic recall running in sparse-only mode — no embedder configured; " +
			"set KEEPER_OLLAMA_URL to an Ollama host serving nomic-embed-text to enable vector recall")
		return
	}
	idx := episodic.NewIndexer(s.db, s.episodicEmbedder, s.logger, episodicIndexerPoll)
	go idx.Start(ctx)
	s.logger.Info("episodic indexer started",
		"model", s.episodicEmbedder.Model(),
		"poll", episodicIndexerPoll.String())

	// Probe once, off the boot path. Without this, a misconfigured
	// embedder is only discovered when something real needs embedding —
	// and if the journal has nothing embeddable yet, /healthz reports
	// vector recall on an embedder nobody has ever called. One cheap call
	// makes the stage failure (Ollama up, model absent) visible at boot
	// instead of silently at the first sweep that finds work.
	go s.probeEpisodicEmbedder(ctx)
}

// probeEpisodicEmbedder makes one embed call so episodicMode() has
// evidence to report. It changes nothing on failure beyond the health
// surfaces and one WARN: a probe failure is not fatal, recall degrades to
// BM25 and the server is still useful.
func (s *Server) probeEpisodicEmbedder(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, episodicProbeTimeout)
	defer cancel()

	if _, err := s.episodicEmbedder.Embed(ctx, "crewship episodic embedder probe"); err != nil {
		s.logger.Warn("episodic: embedder is configured but not working — "+
			"vector recall is DEGRADED and the index will not grow; "+
			"check the Ollama host is serving this model",
			"model", s.episodicEmbedder.Model(),
			"err", err)
		return
	}
	s.logger.Info("episodic: embedder probe ok", "model", s.episodicEmbedder.Model())
}

// episodicMode reports the recall mode for health surfaces:
//
//	vector           embedder wired and its calls are working — indexer
//	                 running, HybridRecall serves vec+BM25
//	vector-degraded  embedder wired but its last call FAILED — the index
//	                 is not growing and recall is silently BM25-only
//	sparse-only      no embedder configured at all
//
// The middle state used to be indistinguishable from the first. This
// answered "vector" on `episodicEmbedder != nil`, which server.go sets as
// soon as Keeper's Ollama URL is present, without ever calling it. On the
// stage slot on 2026-08-07 that Ollama was up but had no nomic-embed-text
// model: 4032 consecutive index failures in a day, an empty vector index,
// and this reporting healthy vector recall throughout. `crewship doctor`
// reads the same field, so it repeated the claim.
//
// An embedder that has not been called yet still reads "vector" — a fresh
// boot with an empty journal never calls Embed, and flagging a fault on no
// evidence is its own false alarm. startEpisodicIndexer probes once at
// boot so the missing-model case does not have to wait for real traffic.
func (s *Server) episodicMode() string {
	if s.episodicEmbedder == nil {
		return "sparse-only"
	}
	if obs, ok := s.episodicEmbedder.(*episodic.ObservedEmbedder); ok && obs.Degraded() {
		return "vector-degraded"
	}
	return "vector"
}

// episodicDetail returns the error behind a "vector-degraded" mode, or ""
// when there is nothing wrong. A bare mode string sends the operator
// looking in the wrong place: a missing model, an unreachable host and a
// timeout all present identically without it.
func (s *Server) episodicDetail() string {
	obs, ok := s.episodicEmbedder.(*episodic.ObservedEmbedder)
	if !ok {
		return ""
	}
	if err := obs.LastError(); err != nil {
		return scrubURLs(err.Error())
	}
	return ""
}

// embedderURLPattern matches a scheme://... token up to the first quote,
// whitespace or comma. Go's http.Client returns a *url.Error whose text
// embeds the FULL request URL, so an unreachable Ollama stringifies as
// `Post "http://user:pass@10.0.5.12:11434/api/embeddings": dial tcp …`.
var embedderURLPattern = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^"\s,]+`)

// embedderHostPortPattern catches the address a SECOND time. A dial
// failure repeats it outside the URL — `Post "http://10.0.5.12:11434/…":
// dial tcp 10.0.5.12:11434: connect: connection refused` — so scrubbing
// only the URL still publishes the host.
//
// Two forms, both of which a first cut at this missed: a bracketed IPv6
// literal (`[fd00::1]:11434`) does not look like a hostname at all, and a
// one-digit port (`10.0.5.12:9`) is a perfectly valid endpoint that a
// 2-5 digit bound waved through. Ports are 1-5 digits and must follow the
// colon immediately, which is what keeps `http 404: {…}` intact — there
// the colon is followed by a space.
var embedderHostPortPattern = regexp.MustCompile(
	`(\[[0-9a-fA-F:]+\]|\b[a-zA-Z0-9][a-zA-Z0-9.-]*):\d{1,5}\b`)

// scrubURLs removes URLs from text bound for /healthz.
//
// /healthz is registered on s.mux with NO auth middleware (routes.go), so
// anything episodicDetail() returns is readable by anyone who can reach
// the port. Publishing the raw error would hand out the internal host and
// port from KEEPER_OLLAMA_URL — and its userinfo, if it carries any.
//
// telemetry.RedactURL is the wrong tool here: it strips credentials but
// keeps host:port, which is exactly what an unauthenticated endpoint must
// not advertise. Everything around the URL is kept, because that is the
// half an operator acts on: "connection refused" says reachability,
// `model "nomic-embed-text" not found` says pull the model, and neither
// needs an address to be useful.
func scrubURLs(s string) string {
	s = embedderURLPattern.ReplaceAllString(s, "<redacted-url>")
	return embedderHostPortPattern.ReplaceAllString(s, "<redacted-addr>")
}

// runContext is the context of everything at work. It ends with parent, but the
// agents and routines learn first that the server leaves: the end of their
// context would read as a cancellation otherwise.
func (s *Server) runContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, end := context.WithCancel(context.WithoutCancel(parent))
	cancel := func() { s.LeaveRoutines(); end() }
	release := context.AfterFunc(parent, cancel)
	return ctx, func() { release(); cancel() }
}

// LeaveRoutines ends the routines at work without cancelling them: the next
// server goes on with them. It must run before the context they live in ends,
// which reads as a cancel otherwise.
func (s *Server) LeaveRoutines() {
	if s.orchestrator != nil {
		s.orchestrator.LeaveRuns() // also the agents that no routine started
	}
	if s.apiRouter == nil || s.apiRouter.PipelinesHandler == nil {
		return
	}
	if runs := s.apiRouter.PipelinesHandler.RunRegistry(); runs != nil {
		runs.ServerLeaves()
	}
}

// awaitEndedRoutines starts to wait for the routines the shutdown has just
// ended: each step kills its script, and nobody else would do it later. The
// wait runs beside the rest of the shutdown, so that it adds nothing to it. The
// result blocks until it is over.
func (s *Server) awaitEndedRoutines() func() {
	if s.apiRouter == nil || s.apiRouter.PipelinesHandler == nil {
		return func() {}
	}
	pipes := s.apiRouter.PipelinesHandler
	runs := pipes.RunRegistry()
	until := time.Now().Add(routineStopTimeout)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		if runs == nil {
			return
		}
		ending, done := context.WithTimeout(context.Background(), routineStopTimeout)
		defer done()
		if left := runs.WaitIdle(ending); left > 0 {
			s.logger.Warn("routines did not stop before the server; their scripts may still finish", "count", left)
		}
	}()
	return func() {
		<-ended
		// Asked only now, when no request can start another one. A start that
		// takes longer has its row, and the next server goes on with it.
		if !endsWithin(pipes.WaitWebhookDispatches, max(time.Until(until), time.Second)) {
			s.logger.Warn("webhook starts did not end before the server; their runs continue after the next start")
		}
	}
}

// endsWithin reports whether wait returned in time. It is left alone otherwise.
func endsWithin(wait func(), limit time.Duration) bool {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		wait()
	}()
	select {
	case <-ended:
		return true
	case <-time.After(limit):
		return false
	}
}

// routineStopTimeout covers the five seconds a step takes at most to end its
// script and to see it gone.
const routineStopTimeout = 6 * time.Second

// Shutdown gracefully stops all server subsystems, draining connections and
// flushing logs before returning.
func (s *Server) Shutdown() error {
	s.logger.Info("shutting down servers")

	if s.workDispatcher != nil {
		s.workDispatcher.begin() // it must not start other work, and it needs time
	}
	s.orchestrator.StopAccepting()
	if s.missionEngine != nil {
		s.missionEngine.Shutdown()
	}
	s.LeaveRoutines()
	if s.runCancel != nil {
		s.runCancel()
	}
	routinesEnded := s.awaitEndedRoutines()
	// Stop background goroutines launched by New() itself (catalog
	// refresh, etc.) and wait for them to exit so any disk writes they
	// were mid-stream have settled before the process exits.
	s.StopBackground()

	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Server.ShutdownTimeout)
	defer cancel()
	// Engine workers of persistent Sheet sessions end here: each is asked to
	// stop and killed after two seconds, and the whole step is bounded.
	if s.sheetSessions != nil && !s.sheetSessions.closeWithin(s.cfg.Server.ShutdownTimeout) {
		s.logger.Warn("Sheet engine sessions did not close in time")
	}

	if s.apiRouter != nil {
		if assign := s.apiRouter.Assignments(); assign != nil {
			assign.StopWaiting()
		}
	}
	var firstErr error
	if s.managedServer != nil {
		firstErr = s.managedServer.Shutdown(ctx)
	}
	if err := s.httpServer.Shutdown(ctx); err != nil {
		s.logger.Error("http server shutdown error", "error", err)
		firstErr = err
	}
	if err := s.ipcServer.Shutdown(ctx); err != nil {
		s.logger.Error("ipc server shutdown error", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}

	// Drain async webhook run goroutines BEFORE the journal writer
	// closes so their terminal run entries still land. runCancel()
	// above already ended their run context, so this returns as soon as
	// in-flight executors observe it, and never waits longer than
	// routineStopTimeout for them.
	if s.apiRouter != nil {
		routinesEnded()
		// Drain in-flight post-run outcome-verdict goroutines (#1403) —
		// both ad-hoc agent runs (InternalHandler) and routine runs
		// (PipelineHandler) — while the journal writer is still open, so a
		// verdict caught mid-generation still records its entry. Bounded so
		// a wedged LLM call can't hang shutdown past the configured timeout.
		s.apiRouter.DrainVerdicts(s.cfg.Server.ShutdownTimeout)
	}
	// Write queued CLI token last_used_at breadcrumbs (#4847) while the
	// database is still open; HTTP shutdown above has stopped new ones.
	if !goapi.FlushCLITokenTouches(ctx) {
		s.logger.Warn("cli token last_used_at flush did not finish before the shutdown timeout")
	}
	if !sessions.FlushDeferredTouches(ctx) {
		s.logger.Warn("session last_used_at flush did not finish before the shutdown timeout")
	}

	// It writes into everything that is closed from here on.
	s.StopWorkDispatcher()

	s.logWriter.Close()
	s.convStore.Close()
	// Detach the file-watcher's journal pointer BEFORE closing the
	// writer. Otherwise a late fsnotify event firing in the gap between
	// "Close starts draining" and "goroutine actually exits" would
	// dereference a draining/closed writer and either lose the entry or
	// (worse) panic on a closed channel.
	s.fileJournalPtr.Store(nil)
	// Close the journal writer after HTTP shutdown so any handlers still
	// draining requests have flushed their emits. Close drains the
	// buffered channel synchronously, so entries that made it in before
	// shutdown hit the DB.
	if s.journalWriter != nil {
		if err := s.journalWriter.Close(); err != nil {
			s.logger.Error("journal writer close error", "error", err)
		}
	}
	// Flush any OTel spans still buffered in the exporter before process
	// exit. Noop tracer's shutdown is a no-op so this is always safe.
	if s.telemetryShutdown != nil {
		s.telemetryShutdown()
	}
	// Drain pprof in-flight requests (a curl pulling /debug/pprof/profile
	// can be blocking for 30s by default). Noop when CREWSHIP_PPROF_ADDR
	// was unset at startup.
	if s.pprofShutdown != nil {
		s.pprofShutdown()
	}
	// Flush any pyroscope-go push batches still in flight. Noop when
	// CREWSHIP_PYROSCOPE_URL was unset.
	if s.pyroscopeShutdown != nil {
		s.pyroscopeShutdown()
	}
	// fileWatcher goroutines exit on context cancellation (runCancel above),
	// and Close() blocks until they have — so it has to come after runCancel
	// or it just burns its 5s timeout. Draining matters because the crew
	// output tree may be deleted right after shutdown, and fsnotify must be
	// done releasing its descriptors first (#1286). Close is terminal: no new
	// watches are accepted afterwards.
	if s.fileWatcher != nil {
		s.fileWatcher.Close()
	}
	// Stop background goroutines owned by the API router (e.g. port-expose
	// registry's TTL purger). Done after the HTTP listener is drained so
	// no handler is still touching the registry.
	if s.apiRouter != nil {
		s.apiRouter.Shutdown()
	}
	// The router has stopped and joined all private Rust/WS workers.
	// Only then may the exact extracted executable be removed.
	s.closeMooringAssets()

	if s.state != nil {
		if err := s.state.Close(); err != nil {
			s.logger.Error("state provider close error", "error", err)
		}
	}

	return firstErr
}

// RegisterBackgroundStop attaches an idempotent stop-and-join function to
// server shutdown, before verdict/journal teardown. Register before Start;
// late registrations after cancellation stop immediately.
func (s *Server) RegisterBackgroundStop(stop func()) {
	if stop == nil {
		return
	}
	s.bgStopsMu.Lock()
	if s.bgCtx != nil && s.bgCtx.Err() != nil {
		s.bgStopsMu.Unlock()
		stop()
		return
	}
	s.bgStops = append(s.bgStops, stop)
	s.bgStopsMu.Unlock()
}

// StopBackground cancels server-owned background goroutines that were
// launched by New() (rather than Start()) — currently the devcontainer
// catalog refresh and mise runtime refresh tickers — and waits for them
// to exit. Safe to call multiple times and from any state.
//
// Production callers should prefer Shutdown(), which calls this as part
// of its sequence. Direct use is for handler-only unit tests that build
// a Server with New() but never run the full Start/Shutdown lifecycle —
// without this their async catalog HTTP fetch keeps writing to the
// test's t.TempDir() after the test returns, racing with TempDir
// cleanup and surfacing as "directory not empty" under -race -count=3.
func (s *Server) StopBackground() {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.bgStopsMu.Lock()
	stops := append([]func(){}, s.bgStops...)
	s.bgStopsMu.Unlock()
	for _, stop := range stops {
		stop()
	}
	s.bgWg.Wait()
}

// socketProbeTimeout bounds the "is anybody home?" dial in
// ensureSocketPathFree. It sits on the boot path of every start, so it is kept
// short: connecting to an AF_UNIX socket on the same host is a kernel-local
// operation that either completes immediately or is not going to complete at
// all. The only case that actually consumes the budget is a live daemon whose
// accept backlog is full (connect() parks instead of refusing) — and burning a
// quarter second before refusing to trample that daemon is the right trade.
const socketProbeTimeout = 250 * time.Millisecond

// ensureSocketPathFree decides whether the IPC socket path may be unlinked and
// re-bound, or whether doing so would evict a healthy peer.
//
// The unlink-then-listen dance startIPC performs is legitimate: net.Listen on
// a unix socket fails with EADDRINUSE when the path exists, so a daemon killed
// with SIGKILL (which never gets to run its listener's unlink-on-close) would
// otherwise wedge every subsequent start until an operator ran `rm` by hand.
// What the bare unlink could not do was tell that corpse apart from a running
// process: a second crewshipd — one started with its own CREWSHIP_DATA_DIR but
// whose socket path still resolved to the shared default — unlinked the file
// the first, healthy daemon was accepting on and listened there itself. The
// first daemon kept running against an inode no client could name any more, so
// its sidecar IPC was dead while every health check stayed green, and neither
// process logged anything. The damage landed entirely on the instance that had
// done nothing wrong (B-04 follow-up, #1922).
//
// The discriminator is simply whether anything answers. Errors are read
// conservatively: only a positive proof that the unlink destroys nothing —
// "connection refused", the file vanishing under us, or a zero-length file —
// licenses it. "I could not check" — EACCES on a socket owned by another user,
// a hung connect, an unreadable parent directory, a regular file whose contents
// we cannot identify, a directory or device node standing where the socket
// should be — is reported as a refusal, never silently downgraded to
// "stale", because treating an unverifiable path as disposable is precisely the
// bug.
func ensureSocketPathFree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			// First boot, or a clean previous shutdown. The overwhelmingly
			// common case: one stat, no dial, no log line.
			return nil
		}
		// Typically EACCES on a parent directory. We cannot see what is there,
		// so we must not delete it.
		return fmt.Errorf("cannot inspect IPC socket path %s: %w (refusing to unlink a path this process cannot verify)", path, err)
	}

	// A regular file at the socket path cannot have a listener behind it — no
	// kernel object is attached to it — so there is no *peer* to protect. That
	// is not the same as there being nothing to protect. The path is operator
	// input (ipc.socket_path, CREWSHIP_SOCKET_PATH), and this branch is
	// everything the operator could have typed by mistake: since the databases
	// moved into the same derived data dir as the socket, state.db and
	// crewship.db are one tab-completion away from it. Unlinking on the theory
	// that "not a socket means junk" deleted that file at boot and then brought
	// the daemon up green on top of where it used to be, with no way back.
	//
	// So the split is by what is at stake, not by what is plausible:
	//
	//   - Zero length: nothing can be lost by removing it, whatever it was
	//     meant to be. This keeps the recovery cases working — a half-created
	//     socket, a `> ipc.sock` redirect, a filesystem that materialised the
	//     path without an inode behind it — without having to guess intent.
	//   - Non-empty: refuse. We cannot tell a scratch file from a database
	//     from a key, and "I cannot tell" is the case this whole function
	//     exists to answer with a refusal rather than a delete. The cost of
	//     being wrong is asymmetric: a needless refusal costs one `rm` by an
	//     operator who can see the file, a needless delete costs the file.
	//
	// The regular-file check must come *before* the dial: Linux answers
	// connect() on a non-socket inode with ECONNREFUSED, which the staleness
	// test below would otherwise read as proof of a dead daemon.
	if info.Mode().IsRegular() {
		if info.Size() == 0 {
			return nil
		}
		return fmt.Errorf("IPC socket path %s is a regular file with %d bytes of content, not a socket: "+
			"refusing to delete it (check ipc.socket_path / CREWSHIP_SOCKET_PATH; "+
			"if the file really is disposable, remove it manually)", path, info.Size())
	}

	// A regular file is not the only non-socket inode, and the ECONNREFUSED
	// reasoning above applies to every one of them. A *directory* at the socket
	// path is the case that got missed: it is not IsRegular(), so it fell
	// through to the dial, connect() refused, the path was declared stale, and
	// startIPC's removeSocketFile rmdir'd it — silently, if it happened to be
	// empty, leaving a healthy daemon listening where the operator's directory
	// used to be. A non-empty one survived only by accident, failing at
	// os.Remove with "remove socket file: directory not empty", which names
	// neither the mistake nor the knob that caused it.
	//
	// So every answer Lstat can give gets a deliberate disposition:
	//
	//   - regular file        handled above: empty is reclaimable, non-empty is
	//                         refused (we cannot tell a scratch file from a
	//                         database).
	//   - directory           refused. Cannot carry a listener, and the plausible
	//                         accidents (ipc.socket_path aimed at the data dir,
	//                         or one component short of the socket) are exactly
	//                         the directories that hold everything.
	//   - named pipe (FIFO)   refused. Cannot carry a listener; if one exists at
	//                         this path something else made it deliberately, and
	//                         a writer may be blocked on it.
	//   - device (char/block) refused. Cannot carry a listener, and the accident
	//                         here is a path like /dev/null, where the unlink
	//                         removes a device node the rest of the system needs.
	//   - symlink             dialed, NOT resolved here: a link aimed at the live
	//                         daemon's socket must still be refused, and connect()
	//                         is what proves that. Following it to classify the
	//                         target instead would also open a TOCTOU window.
	//   - socket              dialed. The case this whole function is about.
	//   - irregular           dialed. This is Lstat saying "I cannot name this",
	//                         which on windows is an unrecognised reparse point —
	//                         and a live AF_UNIX socket can land there. Refusing
	//                         unclassifiable inodes outright would wedge stale-
	//                         socket recovery permanently on such a platform,
	//                         which is strictly worse than the transient wedge
	//                         this guard replaced. The dial still answers safely:
	//                         a listener refuses the unlink, its absence licenses
	//                         it.
	//
	// Note the zero-length escape hatch is deliberately NOT extended past
	// regular files: directories, FIFOs and device nodes all report a size that
	// says nothing about what removing them costs.
	if kind := nonListenerInodeKind(info.Mode()); kind != "" {
		return fmt.Errorf("IPC socket path %s is %s, not a socket: "+
			"refusing to delete it (check ipc.socket_path / CREWSHIP_SOCKET_PATH; "+
			"if it really is disposable, remove it manually)", path, kind)
	}

	conn, err := net.DialTimeout("unix", path, socketProbeTimeout)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("IPC socket %s is already accepting connections: another crewship instance appears to be running on this host; "+
			"give this instance its own socket via ipc.socket_path or CREWSHIP_DATA_DIR", path)
	}
	// "Connection refused" is the kernel saying "this socket file has no
	// listener bound to it" — the exact signature of the crashed-daemon corpse
	// this cleanup exists for. It is asked via isConnRefused rather than
	// errors.Is because windows spells it differently (see wsaeconnrefused).
	// ErrNotExist covers the narrow race where the owner shut down cleanly
	// between the Lstat above and the dial.
	if isConnRefused(err) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("cannot determine whether IPC socket %s is in use: %w (refusing to unlink it; "+
		"if no crewship instance is running, remove the socket file manually)", path, err)
}

// nonListenerInodeKind names the file type at the socket path when that type
// provably cannot have an AF_UNIX listener bound to it *and* is not something
// this process may delete on that basis. It returns "" for the types
// ensureSocketPathFree still has to probe (socket, symlink, irregular) and for
// regular files, which carry their own size-based rule.
//
// The string is used in the refusal, so it reads as a noun phrase: the operator
// gets "is a directory, not a socket" rather than a mode bitmask.
func nonListenerInodeKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeDir != 0:
		return "a directory"
	case mode&fs.ModeNamedPipe != 0:
		return "a named pipe (FIFO)"
	// ModeCharDevice is only meaningful alongside ModeDevice, so it is tested
	// first; a block device is ModeDevice on its own.
	case mode&fs.ModeCharDevice != 0:
		return "a character device"
	case mode&fs.ModeDevice != 0:
		return "a block device"
	}
	return ""
}

// wsaeconnrefused is Winsock's WSAECONNREFUSED, spelled numerically because Go
// does not export it: syscall's windows types name only WSAEACCES,
// WSAENOPROTOOPT, WSAECONNABORTED and WSAECONNRESET, so there is no symbol to
// reference and referencing one would not compile on unix anyway.
//
// It has to be matched separately from syscall.ECONNREFUSED because on windows
// those are two unrelated numbers. syscall.ECONNREFUSED there is an *invented*
// value (APPLICATION_ERROR + 22 = 536870934) that exists only so package os
// compiles; nothing in the kernel ever produces it. A refused AF_UNIX connect()
// goes through syscall.Connect — net's ConnectEx path is tcp-only — and comes
// back as the raw Winsock code 10061. syscall.Errno.Is bridges only the four
// oserror sentinels (ErrPermission, ErrExist, ErrNotExist, ErrUnsupported),
// never one Errno to another, so errors.Is(err, syscall.ECONNREFUSED) is dead
// code on windows.
//
// Left unmatched, the failure inverts this guard's purpose: a crewshipd killed
// by power loss leaves a socket file, the next start cannot classify it as
// stale, and every subsequent start refuses — a permanent wedge, where the old
// unconditional unlink was at worst a transient one.
//
// Comparing the number on unix is harmless: errno values there run to roughly
// 150, so nothing can collide with 10061 (asserted by
// TestWSAECONNREFUSEDIsNotAPosixErrno).
const wsaeconnrefused = syscall.Errno(10061)

// isConnRefused reports whether err is the OS saying "that address exists but
// nothing is bound to it" — the corpse signature ensureSocketPathFree treats as
// a licence to unlink. Matching is by errno on purpose: the error *strings*
// agree across platforms ("connection refused") but string matching would also
// accept an unrelated wrapped message, and this decision deletes a file.
func isConnRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == wsaeconnrefused
}

func (s *Server) startIPC() error {
	socketPath := s.cfg.IPC.SocketPath

	// Refuse to evict a live peer before touching the path (see
	// ensureSocketPathFree); only genuinely stale files get past here.
	if err := ensureSocketPathFree(socketPath); err != nil {
		return err
	}
	// Remove the stale socket file so net.Listen does not hit EADDRINUSE. The
	// error is propagated rather than dropped: its only causes are an
	// un-creatable socket directory or an undeletable path, both of which make
	// the Listen below fail anyway — with a far less specific message.
	if err := removeSocketFile(socketPath); err != nil {
		return fmt.Errorf("prepare IPC socket %s: %w", socketPath, err)
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", socketPath, err)
	}
	// V-12: Restrict socket permissions to owner only
	if err := os.Chmod(socketPath, 0600); err != nil {
		s.logger.Warn("failed to set socket permissions", "error", err)
	}

	s.logger.Info("starting IPC server", "socket", socketPath)
	if err := s.ipcServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("ipc serve: %w", err)
	}
	return nil
}

// convStoreAdapter bridges conversation.Store → api.ConversationReader.

type convStoreAdapter struct {
	store *conversation.Store
}

// Read adapts conversation.Store.Read to the api.ConversationReader interface.
func (a *convStoreAdapter) Read(ctx context.Context, sessionID string, offset, limit int) ([]goapi.ConversationMessage, error) {
	msgs, err := a.store.Read(ctx, sessionID, offset, limit)
	if err != nil {
		return nil, err
	}
	out := make([]goapi.ConversationMessage, len(msgs))
	for i, m := range msgs {
		out[i] = goapi.ConversationMessage{
			Role:    string(m.Role),
			Content: m.Content,
		}
	}
	return out, nil
}

// ReadTail adapts conversation.Store.ReadTail to the api.ConversationReader
// interface (#1041 — keeper reads only the recent window, not the whole file).
func (a *convStoreAdapter) ReadTail(ctx context.Context, sessionID string, maxMessages int) ([]goapi.ConversationMessage, error) {
	msgs, err := a.store.ReadTail(ctx, sessionID, maxMessages)
	if err != nil {
		return nil, err
	}
	out := make([]goapi.ConversationMessage, len(msgs))
	for i, m := range msgs {
		out[i] = goapi.ConversationMessage{
			Role:    string(m.Role),
			Content: m.Content,
		}
	}
	return out, nil
}

// SearchConversations adapts conversation.Store.Search to the
// api.ConversationSearcher interface so POST /api/v1/conversations/search
// can run the agent-scoped BM25 query against the v111 FTS5 mirror.
func (a *convStoreAdapter) SearchConversations(ctx context.Context, agentID, userID, query string, limit int) ([]goapi.ConversationSearchHit, error) {
	hits, err := a.store.SearchAgentsForUser(ctx, []string{agentID}, userID, query, limit)
	if err != nil {
		return nil, err
	}
	return convHitsToAPI(hits), nil
}

// recoverOrphanedRuns marks stale RUNNING runs as CANCELLED and resets
// agent statuses. This handles cases where the server crashed or was
// restarted while agent runs were in progress.
//
// Post Phase J of unified-journal: source of truth is the journal —
// orphaned runs are traces with a run.started entry but no terminal
// run.* entry. We emit run.cancelled for each to give them a clean
// terminal state, then reset any agent still flagged RUNNING that
// has no live run anymore.

// interruptedChatMessage is the user-facing copy appended to a chat
// whose in-flight reply was killed by a hard server stop (SIGKILL/OOM/
// power loss). The agent runs in the crew's container and outlives the server,
// so it may have done the work, or part of it, before it was found to be gone.
const interruptedChatMessage = "The agent's reply was interrupted by a server restart, but the agent may have gone on working. Check what it did before you send your message again."

func (s *Server) recoverOrphanedRuns(ctx context.Context) {
	// The server losing a stream does not kill the container's process. Keep
	// durable running identities visible and stoppable; journal recovery must
	// not invent cancellation or IDLE for a runtime it has not stopped.
	protectedAgents := map[string]bool{}
	protectedRuns := map[string]bool{}
	legacyAgents := map[string]bool{}
	// Bound all boot probes together, not two seconds per persisted run.
	probeCtx, probeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer probeCancel()
	if s.db != nil {
		if err := s.boundUnlimitedSurvivors(ctx); err != nil {
			s.logger.Error("bound runs without a time limit of an earlier server", "error", err)
		}
		if err := s.inheritOpenChats(ctx); err != nil {
			s.logger.Error("find chat turns left open", "error", err)
		}
		if err := s.closeUnclosedTurns(probeCtx); err != nil {
			s.logger.Warn("close chat turns that were left open", "error", err)
		}
	}
	if s.state != nil {
		states, err := s.state.List(ctx, "agent_runs")
		if err != nil {
			s.logger.Error("recover runtime identities", "error", err)
			return
		}
		for key, raw := range states {
			var run orchestrator.RunState
			if err := json.Unmarshal(raw, &run); err != nil {
				s.logger.Error("decode recovered runtime identity", "error", err)
				if owner := orchestrator.RuntimeRecordAgent(raw); owner != "" {
					protectedAgents[owner] = true
					legacyAgents[owner] = true
					continue
				}
				return
			}
			run = s.reconcileRecoveredRuntimeAtBoot(probeCtx, key, s.adoptWorkCancel(ctx, key, s.reopenUnsettledCancel(ctx, key, run)))
			parked, lookupErr := s.parkedDirectChat(ctx, key, run)
			if lookupErr != nil {
				s.logger.Warn("check interrupted chat", "run_id", run.ID, "error", lookupErr)
			}
			track := run.Status == "running" || parked || lookupErr != nil
			if track && run.ID != "" && run.ID != run.AgentID && key == run.ID {
				s.recoveredRuntimesMu.Lock()
				if s.recoveredRuntimes == nil {
					s.recoveredRuntimes = make(map[string]orchestrator.RunState)
				}
				s.recoveredRuntimes[key] = run
				s.recoveredRuntimesMu.Unlock()
			}
			if track && run.AgentID != "" {
				protectedAgents[run.AgentID] = true
				if run.ID == "" || run.ID == run.AgentID {
					legacyAgents[run.AgentID] = true
				} else {
					protectedRuns[run.ID] = true
				}
			}
			// A confirmed stop protects only its trace from generic recovery,
			// never unrelated runs or the entire agent's status.
			if pendingStopProjection(run) && run.ID != "" {
				protectedRuns[run.ID] = true
			}
			// A retained run settled without projection decided exactly which
			// rows of its trace it may end (#4700). Its status is no longer
			// "running", but generic recovery must still not cancel the trace
			// under an owner that settlement deliberately left untouched (#4798).
			if run.Output != nil && run.Output.Unprojected != "" && run.ID != "" && key == run.ID {
				protectedRuns[run.ID] = true
			}
		}
	}
	// Boot probes can create new outbox entries. Project them before the
	// journal-based idle decision; failures retain their durable retry marker.
	if err := s.flushRecoveredStops(ctx); err != nil {
		s.logger.Warn("project boot runtime absence", "error", err)
	}
	// A rejected or deferred stop projection must not change its agent's
	// status through the generic reset below. Read back the outbox: successful
	// projections acknowledged their markers and already own status updates.
	// This guard leaves unrelated orphan traces eligible for cleanup.
	if s.state != nil {
		states, err := s.state.List(ctx, "agent_runs")
		if err != nil {
			s.logger.Error("inspect pending boot stop projections", "error", err)
			return
		}
		for _, raw := range states {
			var run orchestrator.RunState
			if err := json.Unmarshal(raw, &run); err != nil {
				s.logger.Error("decode pending boot stop ownership", "error", err)
				if owner := orchestrator.RuntimeRecordAgent(raw); owner != "" {
					protectedAgents[owner] = true
					continue
				}
				return
			}
			if pendingStopProjection(run) && run.AgentID != "" {
				protectedAgents[run.AgentID] = true
			}
		}
	}
	if s.journalWriter == nil {
		// Without a journal writer we can't write the cancel entries —
		// but we can still reset agents to IDLE since their status is
		// stored on the agents table.
		s.logger.Debug("recover orphaned runs: no journal writer, skipping cancel entries")
	}

	type orphan struct {
		id, agentID, workspaceID string
		// chatID is the chats row the run was replying into, extracted
		// from the run.started payload. Empty for non-chat runs (routine
		// dispatch, assignments) — those get journal cleanup only.
		chatID string
	}
	// GROUP BY trace_id + workspace_id deduplicates the result set when
	// a retried CreateRun wrote multiple run.started entries for the
	// same logical run. Without it, recovery would emit one
	// run.cancelled per duplicate row and pollute the timeline.
	// MIN(rowid) just picks one canonical row to read agent_id off.
	var orphans []orphan
	rows, err := s.db.QueryContext(ctx, `
		SELECT je1.trace_id, MAX(je1.agent_id), je1.workspace_id,
		       MAX(COALESCE(json_extract(je1.payload, '$.chat_id'), ''))
		FROM journal_entries je1
		WHERE je1.entry_type = 'run.started'
		  -- Durable work owns settlement, including attempts with no runtime
		  -- record yet. Generic startup cleanup must not invent its outcome.
		  AND NOT EXISTS (SELECT 1 FROM work_attempts wa WHERE wa.run_id = je1.trace_id)
		  AND NOT EXISTS (
		    SELECT 1 FROM journal_entries je2
		    WHERE je2.workspace_id = je1.workspace_id
		      AND je2.trace_id = je1.trace_id
		      AND je2.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (je2.entry_type<>'run.recovered_stop' OR je2.agent_id=je1.agent_id)
		  )
		GROUP BY je1.workspace_id, je1.trace_id`)
	if err != nil {
		s.logger.Error("recover orphaned runs: scan", "error", err)
		return
	}
	for rows.Next() {
		var o orphan
		if scanErr := rows.Scan(&o.id, &o.agentID, &o.workspaceID, &o.chatID); scanErr == nil && !protectedRuns[o.id] && !legacyAgents[o.agentID] {
			orphans = append(orphans, o)
		}
	}
	_ = rows.Close()

	s.logger.Info("recovered orphaned runs", "count", len(orphans))

	// Emit run.cancelled per orphan so the Runs view shows them as
	// terminal. Severity 'notice' because this is routine recovery,
	// not an actual failure.
	if s.journalWriter != nil {
		for _, o := range orphans {
			_, _ = s.journalWriter.Emit(ctx, journal.Entry{
				WorkspaceID: o.workspaceID,
				AgentID:     o.agentID,
				Type:        journal.EntryRunCancelled,
				Severity:    journal.SeverityNotice,
				ActorType:   journal.ActorSystem,
				Summary:     "run cancelled — server restart recovery",
				Payload:     map[string]any{"reason": "server_restart"},
				TraceID:     o.id,
			})
		}
		// Flush before the agent reset SELECT so it sees the just-
		// emitted terminal entries — the writer is async and the
		// SELECT counts traces with no terminal entry.
		if err := s.journalWriter.Flush(ctx); err != nil {
			s.logger.Warn("flush journal before agent reset", "error", err)
		}

		// Surface the interruption to the CHAT each run was replying
		// into. Journal/agent cleanup alone leaves the user's message
		// with no assistant turn and no explanation — total silence.
		// Append an explicit system/error turn (same store + parts
		// shape the chatbridge persists, so history reloads render it
		// as an error bubble), bump the chat's message count, and
		// broadcast it on the session channel for anything already
		// subscribed. Scoped inside the journalWriter branch on
		// purpose: the notify must only happen when the trace was
		// actually terminalized above, otherwise the still-open trace
		// would be re-detected — and re-announced — on every boot.
		//
		// Resumable-stream note: this frame goes through Hub.Broadcast,
		// NOT through the per-run replay buffer (streams.begin/record),
		// so it carries no seq and clients apply it immediately — it
		// can't perturb run_begin/resume reassembly for later runs.
		for _, o := range orphans {
			s.announceInterruptedChatReply(ctx, o.chatID, o.agentID, o.id, "recovered_absence", false)
		}
	}

	// Reset agents to IDLE if no live run remains for them. The je2
	// subquery is workspace-scoped so a terminal entry that happens to
	// share a trace_id across workspaces can't suppress this query.
	now := time.Now().UTC().Format(time.RFC3339)
	args := []any{now}
	guard := ""
	for id := range protectedAgents {
		args = append(args, id)
		guard += "?,"
	}
	if guard != "" {
		guard = " AND id NOT IN (" + strings.TrimSuffix(guard, ",") + ")"
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE agents SET status = 'IDLE', updated_at = ?
		WHERE status = 'RUNNING'
		AND id NOT IN (
			SELECT DISTINCT je1.agent_id
			FROM journal_entries je1
			WHERE je1.entry_type = 'run.started'
			  AND je1.agent_id IS NOT NULL
			  AND NOT EXISTS (
			    SELECT 1 FROM journal_entries je2
			    WHERE je2.workspace_id = je1.workspace_id
			      AND je2.trace_id = je1.trace_id
			      AND je2.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (je2.entry_type<>'run.recovered_stop' OR je2.agent_id=je1.agent_id)
			  )
		)`+guard, args...); err != nil {
		s.logger.Error("reset agent statuses after recovery", "error", err)
	}
}

// startCatalogRefresh launches background tasks to refresh the devcontainer
// feature and mise runtime catalogs. The initial refresh is fired immediately
// (but decoupled from startup with a 60s timeout); subsequent refreshes run
// every 6h. Failures are logged, not fatal — the fetchers fall back to the
// disk cache / embedded data.
//
// The lifetime is bounded by parentCtx: cancelling it stops the ticker loop
// and propagates into the in-flight refresh's HTTP requests. wg lets the
// Server wait for both goroutines to exit before returning from Shutdown
// (or StopBackground in tests), so on-disk writes have settled before
// callers reclaim the storage path.

func startCatalogRefresh(parentCtx context.Context, wg *sync.WaitGroup, catalog *devcontainer.CatalogFetcher, runtimes *devcontainer.RuntimeFetcher, logger *slog.Logger) {
	refresh := func() {
		ctx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
		defer cancel()
		if err := catalog.RefreshCatalog(ctx); err != nil {
			logger.Warn("devcontainer catalog refresh failed, using cached/fallback", "error", err)
		}
		if err := runtimes.RefreshRuntimes(ctx); err != nil {
			logger.Warn("mise runtime catalog refresh failed, using cached/fallback", "error", err)
		}
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		refresh()
	}()

	go func() {
		defer wg.Done()
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				refresh()
			case <-parentCtx.Done():
				return
			}
		}
	}()
}

// rehydrateContainers re-registers crew containers that survived a
// previous crewshipd process with the stats collector + file watcher.
// Stats collection and the listening-port scanner only see containers
// that have been registered via the orchestrator callback — without
// this boot-time pass, persisted containers stay invisible until
// their crew is dispatched again.
//
// Best-effort: failures to talk to Docker are logged at debug, never
// propagated. The next dispatch will register through the normal
// callback path anyway.
func (s *Server) rehydrateContainers(ctx context.Context) {
	lookup, ok := s.container.(provider.CrewContainerLookup)
	if !ok {
		// Provider does not expose existing-container lookup (e.g. apple
		// containers). Skip silently — registration will happen on next
		// dispatch via the orchestrator callback.
		return
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workspace_id, slug
		FROM crews
		WHERE deleted_at IS NULL`)
	if err != nil {
		s.logger.Debug("rehydrate: query crews failed", "err", err)
		return
	}
	defer rows.Close()

	type crewRow struct{ id, workspaceID, slug string }
	var crews []crewRow
	for rows.Next() {
		var c crewRow
		if err := rows.Scan(&c.id, &c.workspaceID, &c.slug); err != nil {
			s.logger.Debug("rehydrate: scan crew failed", "err", err)
			continue
		}
		crews = append(crews, c)
	}
	// Catch iterator failures that happen *after* the last successful
	// Scan — without this, a connection drop mid-scan silently truncates
	// the crew list and we'd skip rehydrating the tail.
	if err := rows.Err(); err != nil {
		s.logger.Debug("rehydrate: iterate crews failed", "err", err)
	}

	registered := 0
	for _, c := range crews {
		containerID, running, err := lookup.FindCrewContainer(ctx, c.id, c.slug)
		if err != nil {
			s.logger.Debug("rehydrate: find container failed", "crew_slug", c.slug, "err", err)
			continue
		}
		if containerID == "" {
			continue
		}
		if !running {
			// Stopped container counts as known but not actively
			// streaming metrics. Skip rather than auto-start.
			continue
		}
		s.statsCollector.Register(containerID, c.id, c.workspaceID)
		s.ensureFileWatcher(c.id)
		// #1662: rehydration used to register the stats collector and stop
		// there, so a container that survived a crewshipd restart was known
		// to the metrics tile and invisible to the reaper — if it was never
		// woken again it was never stopped, ever. dev1 had one that had been
		// running five days with zero agent runs.
		//
		// The clock is dated from the container's own StartedAt rather than
		// from now. Seeding it with now would hand every restart a fresh full
		// TTL window, and on a host that redeploys more often than the TTL
		// (dev1 tracks main) nothing would ever be reaped — the bug would
		// survive its own fix.
		s.seedCrewReaperClock(ctx, c.id, c.workspaceID, containerID)
		registered++
	}
	if registered > 0 {
		s.logger.Info("rehydrated existing crew containers", "count", registered)
	}
}

// seedCrewReaperClock hands a boot-discovered container to the idle reaper
// with its idle clock dated from the container's own start (#1662).
//
// ContainerStatus.Uptime already carries inspect.State.StartedAt verbatim, so
// no provider change is needed for this. A timestamp we cannot parse falls
// back to now — that is the pre-#1662 behaviour for one TTL window, not a
// missed stop forever.
func (s *Server) seedCrewReaperClock(ctx context.Context, crewID, workspaceID, containerID string) {
	if s.orchestrator == nil || crewID == "" || containerID == "" {
		return
	}
	var storedTTL *int
	var col sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT container_ttl_hours FROM crews WHERE id = ? AND workspace_id = ?`,
		crewID, workspaceID).Scan(&col)
	if err != nil {
		s.logger.Debug("rehydrate: read crew ttl failed", "crew_id", crewID, "err", err)
		return
	}
	if col.Valid {
		v := int(col.Int64)
		storedTTL = &v
	}

	startedAt := time.Now()
	if st, err := s.container.ContainerStatus(ctx, containerID); err == nil && st != nil && st.Uptime != "" {
		// The nearby QueryContext belongs to loadCrewTTLHours, which selects an
		// integer hour count and touches no timestamp — this parse feeds the
		// reaper's in-memory idle clock and never reaches SQL.
		if parsed, perr := time.Parse(time.RFC3339Nano, st.Uptime); perr == nil { // tsformat:allow: read-only parse into a time.Time, never compared or ordered in SQL
			startedAt = parsed
		} else {
			s.logger.Debug("rehydrate: unparseable container start time",
				"container_id", containerID, "value", st.Uptime, "err", perr)
		}
	}

	s.orchestrator.SeedCrewActivity(crewID, containerID,
		goapi.ResolveCrewContainerTTLHours(storedTTL), startedAt)
}

// loadCrewTTLHours reads every live crew's effective container TTL, in hours,
// keyed by crew id. This is the reaper's authority (#1662); a crew missing
// from the returned map is never reaped, so a read failure fails safe by
// returning nil rather than an empty-but-authoritative map.
func loadCrewTTLHours(ctx context.Context, db *sql.DB, logger *slog.Logger) map[string]int {
	rows, err := db.QueryContext(ctx,
		`SELECT id, container_ttl_hours FROM crews WHERE deleted_at IS NULL`)
	if err != nil {
		logger.Debug("crew ttl resolver: query failed", "err", err)
		return nil
	}
	defer rows.Close()

	out := make(map[string]int)
	for rows.Next() {
		var id string
		var col sql.NullInt64
		if err := rows.Scan(&id, &col); err != nil {
			logger.Debug("crew ttl resolver: scan failed", "err", err)
			continue
		}
		var stored *int
		if col.Valid {
			v := int(col.Int64)
			stored = &v
		}
		out[id] = goapi.ResolveCrewContainerTTLHours(stored)
	}
	if err := rows.Err(); err != nil {
		// A truncated list would silently exempt the tail from reaping. Say
		// nothing rather than say something wrong.
		logger.Debug("crew ttl resolver: iterate failed", "err", err)
		return nil
	}
	return out
}

// ephemeralHubAdapter satisfies internal/ephemeral.Broadcaster. The
// sweeper depends on a tiny interface so the package doesn't import
// internal/ws (which would drag the WS dependency into a pure DB
// sweeper); the adapter lives in the server package where ws is
// already wired.
type ephemeralHubAdapter struct {
	hub *ws.Hub
}

// BroadcastWorkspaceEvent forwards to ws.Hub.BroadcastWorkspace. Nil
// hub is a no-op so the sweeper still runs in test/headless harnesses
// where the WS layer isn't constructed.
func (e ephemeralHubAdapter) BroadcastWorkspaceEvent(wsID, eventType string, payload map[string]string) {
	if e.hub == nil {
		return
	}
	e.hub.BroadcastWorkspace(wsID, eventType, payload)
}
