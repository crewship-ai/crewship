//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/stagedupload"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/managedipc"

	"github.com/crewship-ai/crewship/internal/admission"
	api "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/automation"
	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/buildinfo"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatnotify"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/consolidate"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/crashreport"
	"github.com/crewship-ai/crewship/internal/crewnetworks"
	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/harbormaster"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/leader"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/notifyroute"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/preflight"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/apple"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
	"github.com/crewship-ai/crewship/internal/quartermaster"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/quota"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/retention"
	"github.com/crewship-ai/crewship/internal/scheduler"
	"github.com/crewship-ai/crewship/internal/secrets"
	"github.com/crewship-ai/crewship/internal/server"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
	bundledSkills "github.com/crewship-ai/crewship/internal/skills/bundled"
	"github.com/crewship-ai/crewship/internal/update"
	"github.com/crewship-ai/crewship/internal/usermodel"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
	"github.com/crewship-ai/crewship/web"
	"github.com/spf13/cobra"
)

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the Crewship server",
	Long:  "Start the Crewship server with optional configuration flags.",
	RunE: func(cmd *cobra.Command, args []string) error {
		// Compact one-line brand mark on an interactive terminal (no-ops
		// for pipes / CI, so structured stdout stays clean). The full logo
		// is reserved for the bare `crewship` invocation and first-run,
		// so a busy restart loop isn't flooded with 16 lines each time.
		cli.PrintStartLine(os.Stderr, version)

		configPath, _ := cmd.Flags().GetString("config")
		dbURL, _ := cmd.Flags().GetString("db")
		noDocker, _ := cmd.Flags().GetBool("no-docker")

		detectCtx, detectCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer detectCancel()
		if !noDocker {
			// Print the guidance to stderr, then return a short error.
			// Avoids ST1005 (error strings should not end with punctuation/newlines)
			// while preserving the full user-facing text. The guidance is
			// OS-specific and distinguishes "installed but not running"
			// (start it) from "not installed" (install one) — the two need
			// opposite fixes and conflating them is a classic onboarding trap.
			switch pf := preflight.Check(detectCtx); pf.Status {
			case preflight.RuntimeRunning:
				// good to go
			case preflight.RuntimeInstalledNotRunning:
				fmt.Fprintln(os.Stderr, preflight.Guidance(goruntime.GOOS, pf))
				return fmt.Errorf("container runtime installed but not running")
			case preflight.RuntimeAccessDenied:
				fmt.Fprintln(os.Stderr, preflight.Guidance(goruntime.GOOS, pf))
				return fmt.Errorf("no permission to use the container runtime socket %s", pf.Socket)
			default:
				fmt.Fprintln(os.Stderr, preflight.Guidance(goruntime.GOOS, pf))
				return fmt.Errorf("no container runtime found")
			}
		}

		bootstrapLogger := logging.New("info", "json", os.Stdout)
		slog.SetDefault(bootstrapLogger)

		// Resolve the data dir BEFORE loading config: config.Load reads
		// NEXTAUTH_SECRET / ENCRYPTION_KEY via os.Getenv, and the
		// downstream Server.New panics if NEXTAUTH_SECRET is still
		// empty when it gets called. secrets.LoadOrGenerate seeds those
		// env vars from <dataDir>/secrets.env on first run (generating
		// + persisting them when absent), so the rest of startup keeps
		// using its existing os.Getenv reads with no changes.
		//
		// Bootstrap runs under a 5 s ctx — the only thing it does is
		// small file I/O in the data dir, so a multi-second hang is
		// almost certainly a stuck filesystem and the operator wants a
		// clean error rather than a wedged startup.
		rootFlag, _ := cmd.Flags().GetString("data-dir")
		root, err := database.ResolveDataDirRoot(rootFlag)
		if err != nil {
			return fmt.Errorf("resolve data directory: %w", err)
		}
		if err := database.CheckResetPending(root); err != nil {
			return err
		}
		// A `crewship recover` that stopped part way leaves the source's
		// raw snapshot here; never boot it.
		if err := backup.CheckRecoveryIncomplete(root); err != nil {
			return err
		}
		dataDir := &database.DataDir{Root: root}
		// Validate the layout before creating directories, secrets or stores.
		previewCfg, err := config.Load(configPath)
		if err != nil {
			return fmt.Errorf("failed to load config: %w", err)
		}
		previewPaths, err := config.ResolvePaths(previewCfg, root, dbURL)
		if err != nil {
			return err
		}
		if err := previewCfg.Validate(); err != nil {
			return fmt.Errorf("resolved path configuration: %w", err)
		}
		if err := previewPaths.CheckLegacyData(); err != nil {
			return err
		}
		// Server-side helpers resolve the same root from the process environment.
		// Publish it only after validating the previous layout, and restore the
		// caller's environment when this invocation ends (including test runs).
		for _, name := range []string{"CREWSHIP_HOME", "CREWSHIP_DATA_DIR"} {
			previous, existed := os.LookupEnv(name)
			defer func(name, previous string, existed bool) {
				if existed {
					_ = os.Setenv(name, previous)
				} else {
					_ = os.Unsetenv(name)
				}
			}(name, previous, existed)
			if err := os.Setenv(name, root); err != nil {
				return fmt.Errorf("publish installation root: %w", err)
			}
		}
		dataDir, err = database.NewDataDir(root)
		if err != nil {
			return fmt.Errorf("failed to create data directory: %w", err)
		}
		operationLease, err := database.AcquireInstallationOperation(root)
		if err != nil {
			return err
		}
		defer operationLease.Close()
		if err := database.CheckResetPending(root); err != nil {
			return err
		}
		// Isolate server-created temporary work beneath this installation.
		serverTemp := filepath.Join(root, "run", "tmp")
		if err := os.MkdirAll(serverTemp, 0700); err != nil {
			return err
		}
		// Engine modules an earlier server left (a crash, or a release that
		// never removed them). The installation lock above keeps every other
		// server out, and this one has not started an engine yet, so the list
		// is made here; the removal runs next to the start.
		stopSweep := sweepEngineLeftovers(serverTemp, bootstrapLogger)
		defer stopSweep()
		for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
			previous, existed := os.LookupEnv(name)
			defer func(name, previous string, existed bool) {
				if existed {
					_ = os.Setenv(name, previous)
				} else {
					_ = os.Unsetenv(name)
				}
			}(name, previous, existed)
			if err := os.Setenv(name, serverTemp); err != nil {
				return err
			}
		}
		var managedIdentity *managedipc.Identity
		// composeIPCWarning is why CREWSHIP_MANAGED_IPC could not be served;
		// the server then runs without it and /readyz carries the warning.
		composeIPC, composeIPCWarning := false, ""
		if os.Getenv("CREWSHIP_MANAGED_BIND_CHECK") == "1" {
			if dataDir.Root != "/data" || noDocker || os.Getenv("DATABASE_URL") != "file:/data/crewship.db" {
				return fmt.Errorf("managed Docker requires /data and the dedicated SQLite configuration")
			}
			if err := managedipc.Inspect(cmd.Context()); err != nil {
				return err
			}
			managedIdentity, err = managedipc.Load(dataDir.Root)
			if err != nil {
				return fmt.Errorf("managed IPC: %w", err)
			}
		} else if os.Getenv("CREWSHIP_MANAGED_IPC") == "1" {
			// The production Compose server: crews sit on an internal bridge
			// and reach the server, and through its egress relay the
			// internet, only on its address there (#5420). A mismatch never
			// stops the server.
			composeIPC = true
			if managedIdentity, err = newComposeManagedIPC(bootstrapLogger).prepare(cmd.Context(), dataDir.Root, noDocker); err != nil {
				managedIdentity, composeIPCWarning = nil, err.Error()
			}
		}
		bootCtx, bootCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := secrets.LoadOrGenerate(bootCtx, dataDir.Root, bootstrapLogger); err != nil {
			bootCancel()
			return fmt.Errorf("bootstrap secrets: %w", err)
		}
		bootCancel()

		// Fail fast on a misconfigured master-key rotation: if
		// CREWSHIP_ENCRYPTION_KEY_VERSION names a version whose key env
		// var is missing or malformed, every credential write would 500
		// at request time. One clear startup error beats a trail of
		// mid-request failures.
		if err := encryption.VerifyCurrentKey(); err != nil {
			return fmt.Errorf("encryption key configuration invalid: %w", err)
		}

		cfg, err := config.Load(configPath)
		if err != nil {
			return fmt.Errorf("failed to load config: %w", err)
		}
		auditKeys, auditPath, err := journal.EnsureSigningKeys(dataDir.Root, cfg.Audit.KeyringPath)
		if err != nil {
			return fmt.Errorf("initialize audit keyring: %w", err)
		}
		cfg.Audit.Keys, cfg.Audit.KeyringPath = auditKeys, auditPath
		// Bootstrap exports the app-owned location once, like secrets.env. Normal
		// request/background writers still share the immutable boot snapshot.
		if err := os.Setenv(journal.SigningKeysPathEnv, auditPath); err != nil {
			return err
		}
		debugBuffer := logging.NewRingBuffer(500)
		innerLogger := logging.New(cfg.Logging.Level, "json", os.Stdout)
		ringHandler := logging.NewRingHandler(innerLogger.Handler(), debugBuffer)
		logger := slog.New(ringHandler)
		slog.SetDefault(logger)
		devcontainer.SetPrivilegedCrewsAllowed(cfg.Container.AllowPrivilegedCrews)
		if cfg.Container.AllowPrivilegedCrews {
			logger.Warn("privileged crews are allowed on this server: a privileged crew can reach the host's devices, so workspaces an instance administrator allows may gain host access", "setting", devcontainer.PrivilegedCrewsEnv)
		}

		resolvedPaths, err := config.ResolvePaths(cfg, dataDir.Root, dbURL)
		if err != nil {
			return err
		}
		// Scratch TMPDIR may be longer than sockaddr_un allows. Retain the
		// short fallback selected before changing temporary-work locations.
		if resolvedPaths.Sources["ipc.socket_path"] == "derived" {
			cfg.IPC.SocketPath = previewPaths.Paths["ipc.socket_path"]
			resolvedPaths.Paths["ipc.socket_path"] = cfg.IPC.SocketPath
		}
		// The config file may have changed while secrets were bootstrapped.
		// Recheck the final values before opening or migrating any store.
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("resolved path configuration: %w", err)
		}
		// Retain the legacy baseline from before publishing the root; otherwise
		// changing CREWSHIP_DATA_DIR could hide the old Bolt default.
		previewPaths.Paths = resolvedPaths.Paths
		if err := previewPaths.CheckLegacyData(); err != nil {
			return err
		}
		if err := resolvedPaths.CheckLegacyData(); err != nil {
			return err
		}
		databaseURL := resolvedPaths.DatabaseURL
		if relativeDatabaseURL(databaseURL) {
			logger.Warn("relative SQLite DATABASE_URL depends on the working directory and is deprecated; use an absolute file: path or omit DATABASE_URL to use the installation root")
		}

		// WithManagedWAL turns SQLite's inline autocheckpoint OFF, which is
		// only safe because the checkpointer below takes over the job. The
		// daemon is the one process long-lived enough to run it; every
		// other database.Open caller (telemetry, admin, tests) deliberately
		// keeps the built-in autocheckpoint. See internal/database/
		// checkpoint.go for the measurements — the point is to stop random
		// agent write transactions from paying to fold the WAL back.
		db, err := database.Open(databaseURL, database.WithManagedWAL())
		if err != nil {
			return fmt.Errorf("failed to open database: %w", err)
		}
		defer db.Close()
		if err := quiesce.Default().SetWriterOwner(db.VerifyWriterLease); err != nil {
			return fmt.Errorf("bind backup writer ownership: %w", err)
		}

		// Started before the migrations on purpose: a migration run is the
		// most write-heavy phase of a boot, and with autocheckpoint off it
		// is exactly when an unattended WAL would grow fastest.
		//
		// Deferred here rather than at the ctx created further down so the
		// stop (which performs a final TRUNCATE) is guaranteed to run
		// BEFORE the deferred db.Close() above — defers unwind LIFO.
		defer database.StartCheckpointerAsync(db, logger, database.CheckpointerConfig{})()

		if err := database.SnapshotBeforeMigrate(context.Background(), db, logger); err != nil {
			return fmt.Errorf("failed to snapshot database before migrations: %w", err)
		}
		newInstallation, err := crewnetworks.BeginInstallation(context.Background(), db.DB, crewnetworks.NewInstallations)
		if err != nil {
			return err
		}
		if err := database.Migrate(context.Background(), db.DB, logger); err != nil {
			return fmt.Errorf("failed to run migrations: %w", err)
		}
		// Said at every start until each of these people has been checked.
		if lines, err := database.OpenAccountReviews(context.Background(), db.DB); err != nil {
			logger.Error("read the accounts the upgrade suspended", "error", err)
		} else {
			for _, line := range lines {
				logger.Warn(line)
			}
		}
		// Also after a crash between the last migration and this record.
		if err := database.FinishUpgrade(context.Background(), db, logger); err != nil {
			return err
		}
		if err := chooseCrewNetworks(context.Background(), db.DB, cfg, newInstallation); err != nil {
			return err
		}
		// A rotate-key interrupted between its audit commit and the keyring
		// rename is finished now; anything its audit entry does not vouch
		// for is set aside without stopping the start.
		if auditPath == filepath.Join(dataDir.Root, journal.SigningKeysFile) {
			changed, notes, err := journal.ResolvePendingSigningKeyRotations(dataDir.Root, pendingRotationLookup(context.Background(), db.DB))
			for _, note := range notes {
				logger.Warn("pending audit key rotation", "detail", note)
			}
			if err != nil {
				return fmt.Errorf("settle pending audit key rotation: %w", err)
			}
			if changed {
				if cfg.Audit.Keys, err = journal.LoadSigningKeys(auditPath); err != nil {
					return fmt.Errorf("load rotated audit keyring: %w", err)
				}
			}
		}
		if cfg.Composio.APIKey != "" {
			logger.Warn(config.ComposioServerKeyNotice)
		}
		// Automations an instance restore left held (`crewship recover`):
		// schedulers, inbound webhooks and queued work read this in-memory
		// copy on every tick and request until an admin resumes them. Loaded
		// before anything that fires can start. The quiet window itself is
		// memory-only, so a crash mid-backup comes back with nothing held.
		if err := quiesce.DefaultHolds().Load(context.Background(), db.DB); err != nil {
			return fmt.Errorf("read instance holds: %w", err)
		}
		if held := quiesce.DefaultHolds().List(); len(held) > 0 {
			keys := make([]string, 0, len(held))
			for _, h := range held {
				keys = append(keys, h.Key)
			}
			logger.Warn("automations are held after an instance restore; resume with `crewship admin instance holds resume <key>`",
				"held", strings.Join(keys, ","))
		}
		// Installation identity needs the migrated database: it is keyed by a
		// per-database nonce and the database location, so servers sharing a
		// data directory and copied databases stay distinct. A database without
		// a stable location, or a second live server on the same one, keeps
		// cleanup disabled instead of failing boot; an empty label is never a
		// cleanup candidate.
		var identity *resourcelifecycle.Identity
		dbLocation, err := resourcelifecycle.DatabaseLocation(databaseURL)
		if err == nil {
			identity, err = resourcelifecycle.LoadIdentity(context.Background(), dataDir.Root, db.DB, dbLocation)
		} else {
			logger.Warn("container cleanup disabled: database has no stable location", "error", err)
			err = nil
		}
		switch {
		case identity == nil && err == nil:
		case errors.Is(err, resourcelifecycle.ErrIdentityInUse):
			logger.Warn("container cleanup disabled: another running server holds this database's installation identity")
		case err != nil:
			return fmt.Errorf("load installation identity: %w", err)
		default:
			defer identity.Close()
			cfg.Container.InstanceID = identity.ID
		}
		// Guaranteed memory mutations may have committed an intent just before
		// the previous process stopped. Settle those intents before constructing
		// the server: its routes must not admit another writer over an unresolved
		// file. A failed recovery is a startup error, not a warning.
		if err := recoverMemoryBeforeServe(context.Background(), db.DB, cfg.Storage.MemoryRoot, cfg.Storage.BasePath, logger); err != nil {
			return err
		}
		if err := database.SeedBundledSkills(context.Background(), db.DB, logger); err != nil {
			logger.Warn("failed to seed bundled skills", "error", err)
		}
		seedBuiltinCrewTemplatesAtStart(context.Background(), db.DB, logger)
		if err := bundledSkills.Install(context.Background(), db.DB, logger); err != nil {
			logger.Warn("failed to install bundled anthropic skills", "error", err)
		}

		// First-run welcome: detected as "no users in the DB after
		// migrations completed." Prints a short banner pointing at the
		// browser-side onboarding wizard. Best-effort — a query error is
		// surfaced as a warning, not a startup failure, because a stale or
		// half-migrated DB is the symptom we WANT visible via the regular
		// migration log, not silently retried here.
		printFirstRunWelcome(db.DB, logger)

		if err := crashreport.Init(context.Background(), db.DB, version); err != nil {
			logger.Warn("crashreport init failed", "error", err)
		}
		defer crashreport.Stop()

		lic := license.New()
		if cfg.License.FilePath != "" {
			if err := lic.LoadFromFile(cfg.License.FilePath); err != nil {
				logger.Warn("failed to load license file, using community defaults", "error", err, "path", cfg.License.FilePath)
			} else {
				c := lic.EffectiveClaims()
				logger.Info("license loaded",
					"edition", c.Edition,
					"licensee", c.LicenseeOrg,
					"max_crews", c.MaxCrews,
					"max_agents_per_crew", c.MaxAgents,
					"max_members", c.MaxMembers,
				)
			}
		} else {
			logger.Info("no license file configured, using community defaults",
				"max_crews", lic.MaxCrews(),
				"max_agents_per_crew", lic.MaxAgentsPerCrew(),
				"max_members", lic.MaxMembers(),
			)
		}

		logger.Info("crewship starting",
			"version", version,
			"database", db.Path(),
			"container_provider", cfg.Container.Provider,
			"storage_provider", cfg.Storage.Provider,
			"state_provider", cfg.State.Provider,
			"http_addr", cfg.Server.Host+":"+strconv.Itoa(cfg.Server.Port),
			"ipc_socket", cfg.IPC.SocketPath,
		)

		// Fire-and-forget update check. Result is logged on the next line
		// after the network call returns; never blocks the boot path. The
		// internal/update package caches for 24h so this is at most one
		// GitHub API hit per day per install.
		go func() {
			r, err := update.Check(context.Background(), version)
			if err != nil {
				logger.Debug("update check failed", "error", err)
				return
			}
			if r != nil && r.Newer {
				logger.Info("crewship update available", "current", r.Current, "latest", r.Latest, "url", r.URL)
				fmt.Fprint(os.Stderr, update.FormatBanner(r))
			}
		}()

		ctx, cancelServer := context.WithCancel(context.Background())
		// Set once routines can run. They must know that the server leaves
		// before their context ends, or they would record themselves cancelled.
		var leaveRoutines atomic.Pointer[func()]
		cancel := func() {
			if leave := leaveRoutines.Load(); leave != nil {
				(*leave)()
			}
			cancelServer()
		}
		defer cancel()

		ctx = logging.WithContext(ctx, logger)
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := db.VerifyWriterLease(); err != nil {
						logger.Error("database writer ownership lost; stopping server", "error", err)
						cancel()
						return
					}
				}
			}
		}()

		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

		go func() {
			<-sig
			logger.Info("received shutdown signal")
			cancel()
		}()

		// Host admission control (#1668). Built before the providers because
		// they take it at construction: it is the thing that decides whether
		// this host can afford one more crew container, and the only way to
		// create one is through code that asks it.
		//
		// Its policy is read live from app_settings on every decision, so
		// `crewship instance settings set runtime.host_memory_reserve_mb …`
		// takes effect on the next held start rather than the next restart.
		admissionCtl := admission.New(
			func(c context.Context) admission.Limits { return api.AdmissionLimits(c, db.DB) },
			admission.ReadHostMemory,
			logger,
		)

		deps, err := initProviders(ctx, cfg, admissionCtl, logger, noDocker)
		if err != nil {
			return fmt.Errorf("failed to initialize providers: %w", err)
		}
		defer deps.Close()
		deps.DebugLogs = debugBuffer
		deps.DB = db.DB
		if hostDocker, ok := deps.Container.(*docker.Provider); ok {
			hostDocker.SetServiceOperationGate(servicelifecycle.ServiceOperations(db.DB))
		}
		if err := settleCrewNetworks(ctx, db.DB, cfg, deps.Container); err != nil {
			return err
		}
		deps.License = lic
		deps.Admission = admissionCtl
		deps.WriterOwnerCheck = db.VerifyWriterLease

		webFS, err := web.FS()
		if err != nil {
			logger.Warn("embedded web UI not available", "error", err)
		} else {
			deps.WebFS = webFS
			// The embed resolved, but against the tracked placeholder
			// rather than a real Next.js export (#1567). Say so at boot:
			// the HTTP side already answers 503 on every UI route, and a
			// headless deploy only ever reads the log.
			if !web.IsBuilt(webFS) {
				logger.Warn("embedded web UI is a placeholder, not a real build — this binary was compiled without `pnpm build` + `scripts/embed-web-out.sh sync`; every UI route will answer 503 (API and CLI are unaffected)")
			}
		}

		if managedIdentity != nil {
			if err := managedIPCConfigError(cfg); err != nil {
				if !composeIPC {
					return err
				}
				managedIdentity, composeIPCWarning = nil, err.Error()
			}
			deps.ManagedIPC = managedIdentity
		}
		if composeIPCWarning != "" {
			logger.Error("managed IPC disabled: crews on the internal bridge cannot reach the server or the internet until the configuration is fixed", "reason", composeIPCWarning)
			deps.ManagedIPCWarning = composeIPCWarning
		}
		srv := server.New(cfg, logger, deps)
		closeRestricted, err := startRestrictedTextRuntime(ctx, db.DB, db.Path(), srv.APIRouter(), noDocker, logger)
		if err != nil {
			return fmt.Errorf("initialize restricted text runtime: %w", err)
		}
		defer closeRestricted()

		resolver := chatbridge.NewIPCResolver(cfg.Auth.NextjsURL, cfg.Auth.InternalToken, logger)
		bridge := chatbridge.New(
			srv.Orchestrator(),
			deps.Container,
			srv.ConversationStore(),
			srv.LogWriter(),
			resolver,
			chatbridge.BridgeConfig{
				RuntimePreparationState: deps.State,
				DocumentCreationEnabled: cfg.Documents.Enabled,
				ArtifactProjectsEnabled: true, // authoritative recorder checks the workspace feature flag for every send
				DefaultMemoryMB:         cfg.Container.DefaultMemoryMB,
				DefaultCPUs:             cfg.Container.DefaultCPUs,
			},
			logger,
		)
		srv.SetChatHandler(bridge)
		if apiRouter := srv.APIRouter(); apiRouter != nil {
			bridge.SetPageChatContextResolver(apiRouter.Pages())
			bridge.SetDocumentIterationRecorder(apiRouter.Pages())
			bridge.SetArtifactProjectIntentRecorder(apiRouter.Pages())
			bridge.SetArtifactRefRecorder(apiRouter.Pages())
		}

		// Wire mid-turn steering: the API's POST /chats/{id}/steer route
		// delivers into the bridge's queued-steer path, and the bridge
		// announces steering_queued on the chat's WS session channel.
		if apiRouter := srv.APIRouter(); apiRouter != nil {
			apiRouter.SetSteerer(bridge)
			// Share the per-agent exclusivity lock with AssignmentHandler
			// (F51): a chat send and an /assign or @mention dispatch for
			// the same agent must not both reach the tmux exec path at
			// once. See chatbridge.AgentRunLock's doc comment.
			if assign := apiRouter.Assignments(); assign != nil {
				assign.SetAgentRunLock(bridge.AgentRunLock())
				// Symmetric with the lock share above: a chat send's
				// AgentRunLock release must be able to drain an assignment
				// that queued behind it, not just wait for an unrelated
				// crew completion or the stuck-QUEUED sweeper (#2269
				// follow-up, defect 5). See chatbridge.AssignmentPumper.
				bridge.SetAssignmentPumper(assign)
			}
		}
		bridge.SetSteerBroadcaster(srv.WSHub())

		// Never-miss-a-reply: project persisted assistant replies into
		// the unified inbox for chat users who aren't watching the
		// session live (WS presence check). Needs the DB + hub, so it's
		// wired here rather than at Bridge construction.
		// Chat v5: the per-chat message queue (B4), messages waiting for a
		// model credential (B9) and native turn attachments (B8). A restart
		// pauses ordinary queued messages. Explicit network continuations
		// retain their wake, with authority and policy rechecked at delivery.
		// A credential wait caught "starting"
		// goes back to waiting, and the sweeper sends it once the credential
		// is there (its run ends the wait, so a finished one never returns).
		if deps.DB != nil && deps.Container != nil {
			// Every start path: a credential withdrawn while the crew's
			// container was not running is removed from it before anything
			// executes there, and a removal that does not finish refuses the
			// start.
			crewstart.SetRuntimeGate(api.CrewCredentialRemovalGate(deps.DB, deps.Container, logger))
		}
		if deps.DB != nil {
			bridge.SetChatQueue(chatqueue.NewStore(deps.DB), srv.WSHub())
			// A webhook, schedule or other ledger run can hold an agent
			// without its run lock: chat sends check the ledger before they
			// save, wait in the mailbox when it is full, and are woken when
			// a ledger attempt ends. Background claims yield to them.
			bridge.SetChatLedger(work.NewStore(deps.DB))
			work.SetAgentWaker(bridge.LedgerWaker())
			work.SetChatDemand(bridge)
			bridge.SetAttachmentLookup(chatqueue.NewAttachmentLookup(deps.DB).WithBlobRoot(cfg.Storage.BasePath))
			if deps.Storage != nil && deps.Container != nil {
				staged := &stagedupload.Deliverer{Storage: deps.Storage, Container: deps.Container, Logger: logger}
				bridge.SetStagedUploadDeliverer(staged)
				// Every start path, not only chat: an upload into an idle crew
				// reaches the agent whichever run wakes the crew next.
				crewstart.SetRuntimeReadyHook(staged.RuntimeReady)
			}
			if err := bridge.RecoverQueueAfterRestart(ctx); err != nil {
				logger.Warn("chat queue recovery after restart failed", "error", err)
			}
			bridge.StartCredentialWaitSweeper(ctx)
			srv.SetNetworkWaitPoker(bridge.PokeCredentialWaits)
			if apiRouter := srv.APIRouter(); apiRouter != nil {
				apiRouter.SetCredentialWaitPoker(bridge.PokeCredentialWaits)
				apiRouter.SetAskFollowup(bridge)
			}
		}

		if deps.DB != nil {
			bridge.SetReplyNotifier(chatnotify.New(deps.DB, srv.WSHub(), logger))
		}

		// Native outbound notification system (#1412): wire the
		// preference-routed fan-out at the inbox write-through
		// chokepoint (internal/inbox.Insert/UpsertMessage) — every
		// waitpoint/escalation/failed_run/message/consolidation write
		// already funnels through there, so this single call reaches
		// all of them without touching any call site. Reuses the same
		// WS hub as the chat-reply presence gate above (a user watching
		// the relevant session live doesn't get an external push
		// either).
		//
		// startNotifyRecovery is set here but invoked below once the
		// scheduler leader lease exists, so the outbox recovery sweep can be
		// gated on leadership (single-replica: nil lease → always sweep).
		var startNotifyRecovery func(isLeader func() bool)
		if deps.DB != nil {
			notifyRouterDispatcher := notify.NewDispatcher(
				notify.NewChannelStore(deps.DB), mailer.NewFromEnv(), logger, deps.DB)
			// Runtime-tunable via the admin Rate Limiters console: burst and
			// refill are read live from ratelimitcfg on each Allow (defaults
			// burst 5, refill 1 token / 30s).
			notifyRateLimiter := notifyroute.NewDynamicRateLimiter(
				func() float64 { return float64(ratelimitcfg.Int(ratelimitcfg.KeyNotifyBurst)) },
				func() float64 {
					sec := ratelimitcfg.Int(ratelimitcfg.KeyNotifyRefillSec)
					if sec < 1 {
						sec = ratelimitcfg.DefaultFor(ratelimitcfg.KeyNotifyRefillSec)
					}
					return 1.0 / float64(sec)
				},
			)
			notifyRouter := notifyroute.NewRouter(
				deps.DB, notifyRouterDispatcher, srv.WSHub(), notifyRateLimiter, logger)
			inbox.SetExternalNotifier(notifyRouter)
			// The journal is the router's SECOND producer. The inbox above
			// covers actionable items (approvals, escalations, failed runs);
			// the journal covers observational ones (issue activity, budget
			// limits, container errors, guardrail hits, migrations) that
			// nobody wants as an inbox card but many people want in Slack.
			// Before this, the four categories those feed were switchable
			// rows in the preference matrix that nothing could ever deliver.
			//
			// AddCommitObserver, not SetCommitObserver: internal/server
			// already registers the journal→WebSocket bridge, and replacing
			// it would silently kill the realtime journal feed.
			if jw := srv.JournalWriter(); jw != nil {
				jw.AddCommitObserver(notifyRouter.ObserveJournal)
				// Also lets the router record each outbound delivery on the
				// journal, so "this went to Slack" appears on the Activity
				// timeline next to the event that caused it.
				notifyRouter.SetJournal(jw)
			}
			// Delivery-outbox recovery sweep (#1412): re-attempt rows a crash
			// left 'pending' between InsertPending and the terminal mark, plus
			// transient 'failed' rows — this is what makes the persistent
			// outbox actually survive a restart. Gated on the scheduler leader
			// (wired just below) so only one replica re-delivers.
			startNotifyRecovery = func(isLeader func() bool) {
				go notifyRouter.RunRecoveryLoop(ctx, isLeader)
				go notifyRouter.RunFailureNotices(ctx, isLeader)
			}
			logger.Info("notification preference router wired (#1412: category matrix + anti-storm rate gate + outbox recovery)")
		}

		// Wire the API router's ProvisioningHandler into chatbridge so the
		// "send first message at unprovisioned crew" path can auto-trigger
		// the build instead of erroring out. The result-shape adapter exists
		// purely to avoid an api → chatbridge import (api already depends on
		// chatbridge for ChatHandler, so the dep flows the other way).
		if apiRouter := srv.APIRouter(); apiRouter != nil {
			// Full build identity, not just the version (#1645): every
			// binary an ldflags-less `go build` has produced calls itself
			// "dev", so version alone cannot tell a slot that redeployed
			// from one that silently did not.
			apiRouter.SetBuild(version, commit, date)
			if ph := apiRouter.Provisioning(); ph != nil {
				bridge.SetProvisioningEnqueuer(provisioningAdapter{h: ph})
				// Symmetric wiring for the resume direction: once a
				// provisioning job this bridge kicked off reaches a terminal
				// state, it runs (or fails) the message that was deferred
				// for it by calling straight back into the bridge — the same
				// ws.ChatHandler already wired as the WS hub's chat handler
				// above, so a resumed message takes the identical
				// persist/run/error-classify path a live send does.
				ph.SetChatResumer(bridge)
				// Every crew start waits for a missing or evicted image —
				// not only chat, dispatch and `crew start`, which waited
				// already, but routines, schedules, webhooks and the
				// terminal, which failed on it.
				crewstart.SetImageGate(ph.EnsureCrewImage)
				crewstart.SetImageAcquirer(ph.AcquireCrewImages)
				ph.PrepareNewInstallation()
				ph.RefreshRecentCrews()
			}
		}

		// Automations: the third journal commit observer. It matches committed
		// entries against the workspace's automation rules in memory and parks
		// a debounced run in pending_runs — completing the trigger path
		// journal → observer → pending_runs, whose only missing hop was this
		// one. AddCommitObserver for the same reason the two above use it.
		if deps.DB != nil {
			if jw := srv.JournalWriter(); jw != nil {
				autoReg := automation.NewRegistry(
					automation.NewStore(deps.DB),
					api.NewPagesRefreshEnqueuer(deps.DB, pipeline.NewPendingRunStore(deps.DB), jw, logger),
					automation.Options{Journal: jw, Logger: logger},
				)
				if err := autoReg.Refresh(ctx); err != nil {
					logger.Error("automation: initial registry load failed", "err", err)
				}
				// Without this the registry prices every hop at depth 1 and a
				// composed cycle re-enters the process with a fresh budget —
				// which is exactly how a two-rule loop ran 59 hops past a cap
				// of 8.
				autoReg.SetEventReaders(automation.DBEventReaders(deps.DB))
				autoReg.SetChainSource(pipeline.NewRunChainReader(deps.DB))
				// A4 (PRD-ISSUES-AND-ROUTINES-2026.md §17, F20): without this,
				// a repeated enqueue failure still gets its per-failure
				// journal entry but never pages a human — the same
				// degrade-quietly contract as an unwired IssueOpener.
				autoReg.SetInboxAlerter(automation.NewDBInboxAlerter(deps.DB, logger))
				autoReg.Start(ctx)
				defer autoReg.Stop()
				jw.AddCommitObserver(autoReg.Observer)
				// A rule saved through the API must fire on the NEXT event,
				// not up to a minute later — otherwise the first thing an
				// author sees after saving is nothing happening.
				refresh := func(c context.Context) {
					if err := autoReg.Refresh(c); err != nil {
						logger.Error("automation: registry refresh after write failed", "err", err)
					}
				}
				if apiRouter := srv.APIRouter(); apiRouter != nil {
					if ah := apiRouter.Automations(); ah != nil {
						ah.SetRefresh(refresh)
					}
					// Pages' wake gates (docs/specs/pages.md §5) compile to rows
					// in the SAME table, so a page save has to refresh the
					// same registry — a gate authored a second ago that fires
					// nothing for a minute reads as broken.
					if ph := apiRouter.Pages(); ph != nil {
						ph.SetAutomationRefresh(refresh)
					}
				}
				// The sink for the issue-kind rules those gates compile to.
				// Without it a gate matches, coalesces and then logs that it
				// had nowhere to go — loudly, rather than silently.
				autoReg.SetIssueOpener(api.NewPagesWakeIssueOpener(deps.DB, srv.WSHub(), jw, logger))
				logger.Info("automation registry wired (journal commit → pending_runs)")
			}
		}

		// V-01: Wire up channel authorizer for WebSocket subscription access control
		if deps.DB != nil {
			srv.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(deps.DB))
		}

		// Scheduler leader election (#1376). One lease row (scheduler_leader)
		// gates all three scheduling loops — the agent cron scheduler, the
		// pipeline cron scheduler, and the recurring-issue dispatcher — so a
		// multi-replica deploy fires each due occurrence on exactly one replica
		// instead of every replica double-firing. A lone replica wins the lease
		// immediately (Start does a synchronous acquire), so single-instance
		// behaviour is unchanged. Opt-out via CREWSHIP_SCHEDULER_LEADER_ELECTION=0
		// (leaves every loop always-fire, exactly as before). The stable replica
		// identity comes from CREWSHIP_REPLICA_ID when set, else a random id.
		var schedulerLease leader.Gate
		if deps.DB != nil && schedulerLeaderElectionEnabled() {
			lease := leader.New(deps.DB,
				leader.WithHolderID(strings.TrimSpace(os.Getenv("CREWSHIP_REPLICA_ID"))),
				leader.WithLogger(logger),
			)
			lease.Start(ctx)
			defer lease.Stop()
			schedulerLease = lease
			logger.Info("scheduler leader election enabled",
				"holder", lease.HolderID(), "leader", lease.IsLeader())
		}

		// Start the notification outbox recovery sweep, gated on the scheduler
		// leader when election is active (so only one replica re-delivers), or
		// always-on for a lone replica / disabled election.
		if startNotifyRecovery != nil {
			// Re-delivery is an external retry: it also waits out an
			// instance restore's queue hold and a backup's quiet window.
			isLeader := quiesce.QueueGate(schedulerLease).IsLeader
			startNotifyRecovery(isLeader)
		}

		// Start agent scheduler (cron-based scheduled runs)
		if deps.DB != nil && deps.Container != nil {
			sched := scheduler.New(
				deps.DB, srv.Orchestrator(), deps.Container,
				resolver, srv.LogWriter(), srv.ConversationStore(),
				scheduler.Config{
					DefaultMemoryMB: cfg.Container.DefaultMemoryMB,
					DefaultCPUs:     cfg.Container.DefaultCPUs,
				},
				logger,
			)
			// quiesce.SchedulerGate: no fire while an instance restore holds
			// routines or a backup's quiet window is open; a due occurrence
			// stays due and the overdue sweep fires it afterwards. A nil
			// lease (election off) still reads "leader" otherwise.
			sched.SetLeaderGate(quiesce.SchedulerGate(schedulerLease))
			// A scheduled occurrence must reach the same durable admission
			// transaction as webhook work. Open its bounded write handle before
			// cron starts; a missing handle is a startup error, never permission
			// to fall back to the old direct RunAgent path.
			dbFile, pathErr := mainDatabaseFile(deps.DB)
			if pathErr != nil {
				return fmt.Errorf("scheduled work database path: %w", pathErr)
			}
			scheduleAcceptor, acceptErr := work.OpenAcceptor(dbFile, work.DefaultAcceptanceBudget)
			if acceptErr != nil {
				return fmt.Errorf("scheduled work acceptance handle: %w", acceptErr)
			}
			defer scheduleAcceptor.Close()
			if err := sched.InitializeMissingCursors(ctx, time.Now()); err != nil {
				return fmt.Errorf("initialize scheduled occurrence cursors: %w", err)
			}
			// The one dispatcher that EXECUTES accepted webhook work.
			//
			// Acceptance and execution are separate now: the webhook route
			// commits a delivery and its work and then hints, and this is what
			// claims that work, starts a runtime and settles it. Without it a
			// delivery is accepted durably and never runs — which is a visible,
			// recoverable state rather than a lost one, but it is not a working
			// system, so a failure to start it is logged loudly.
			//
			// It runs serially for every adapter. The parallel profile is not
			// verified against a real Claude runtime, and a dispatcher that
			// quietly permitted two concurrent runs would be enabling it by
			// omission.
			apiRouter := srv.APIRouter()
			if apiRouter == nil {
				return fmt.Errorf("scheduled work requires an API router for shared dispatch")
			}
			stopDispatcher, scheduleHint, derr := apiRouter.StartAgentWorkDispatcher(ctx, logger,
				srv.ConversationStore(), cfg.Container.DefaultMemoryMB, cfg.Container.DefaultCPUs)
			if derr != nil {
				return fmt.Errorf("shared agent work dispatcher: %w", derr)
			}
			srv.OwnWorkDispatcher(stopDispatcher)
			defer srv.StopWorkDispatcher()
			if err := sched.SetDurableAcceptance(scheduleAcceptor, work.NewDiskGuard(filepath.Dir(dbFile)), scheduleHint); err != nil {
				return err
			}

			if err := sched.Start(ctx); err != nil {
				logger.Error("scheduler failed to start", "error", err)
			} else {
				defer sched.Stop()
				if apiRouter := srv.APIRouter(); apiRouter != nil {
					apiRouter.SetScheduler(sched)
				}
				// PR-C F4: register the two daily Keeper Phase 2 sweeps
				// (skill_review F4.1, memory_health_check F4.3) on the
				// same cron engine. Each routine is independent — a
				// missing evaluator (e.g. ANTHROPIC_API_KEY not set
				// during server bootstrap) results in the matching
				// routine being skipped with an info log, never a hard
				// failure that would defer the rest of startup.
				srv.RegisterKeeperRoutines(sched)
				// #1845: the daily crew-image freshness sweep. Same cron
				// engine, same leader gate; skipped with an info log when
				// the container provider cannot report image digests.
				srv.RegisterImageFreshnessRoutine(sched)
			}
		}

		// Wire the pipeline AgentRunner.
		//
		// Two implementations exist; selection logic:
		//
		//   1. CREWSHIP_PIPELINE_RUNNER=llm_direct (explicit override)  → LLMRunner
		//   2. deps.Container == nil (no Docker provider available)     → LLMRunner
		//   3. otherwise (default; production)                          → OrchestratorRunner
		//
		// OrchestratorRunner is the production path: pipelines route
		// every step through the same orchestrator the scheduler uses,
		// the agent runs in its real container with its real CLI
		// adapter (Claude Code / Codex / Gemini / etc.), no raw LLM
		// API key required. This is the "reuse the firm's own
		// employees" model.
		//
		// LLMRunner is the eval / CI / no-Docker fallback. It calls
		// the workspace's Anthropic credential directly via
		// internal/llm, skipping the container + adapter layer. Used
		// for cross-tier eval scenarios (where skills + MCP loops are
		// out of scope by design) and for `--no-docker` smoke runs.
		// See internal/pipeline/runner_llm.go for the trade-off
		// analysis vs. the orchestrator path.
		//
		// Wired here (not in server.go) because OrchestratorRunner
		// needs chatbridge.ChatResolver, which is constructed in this
		// file. The router exposes PipelinesHandler so either runner
		// can be plugged in post-router-construction.
		if deps.DB != nil && srv.APIRouter() != nil && srv.APIRouter().PipelinesHandler != nil {
			runnerMode := os.Getenv("CREWSHIP_PIPELINE_RUNNER")
			useLLMDirect := runnerMode == "llm_direct" || deps.Container == nil
			switch {
			case useLLMDirect:
				// LLMRunner takes a journal Emitter. The router's
				// Emitter() accessor returns the wired writer; in
				// boot order it's already set by the time we get
				// here (server.go constructs the writer before
				// returning).
				// LLMRunner takes journal.Emitter for the middleware
				// stack (paymaster cost ledger). PipelinesHandler.Emitter()
				// returns the narrower pipeline.Emitter; we pass the full
				// Server.JournalWriter() so cost ledger entries land in
				// the same buffer as the rest of the server. Falls back
				// to a no-op writer when journalWriter is nil (test path
				// — should never happen in `crewship start`).
				pipeRunner := pipeline.NewLLMRunner(deps.DB, srv.JournalWriter(), logger)
				srv.APIRouter().PipelinesHandler.SetRunner(pipeRunner)
				// No SetScriptRunner here: the no-Docker LLMRunner can't exec in a
				// crew container, so type:script steps correctly fail closed.
				reason := "no Docker provider"
				if runnerMode == "llm_direct" {
					reason = "CREWSHIP_PIPELINE_RUNNER=llm_direct"
				}
				logger.Info("pipeline runner wired (LLM-direct mode — bypasses container/adapter layer)",
					"reason", reason)
			default:
				// The pipeline runner resolves agent config by calling the
				// daemon's OWN internal API. Point it at the loopback address
				// (127.0.0.1:<port>), NOT cfg.Auth.NextjsURL: the scheduler fires
				// in the background (incl. seconds after a restart) and Next.js may
				// not be up yet, so a NextjsURL-based resolver fails the scheduled
				// run at "resolve agent config" with connection-refused. This
				// mirrors the loopback pick the webhook resolver already makes
				// (#535/#538). Chat runs keep the NextjsURL resolver (the dashboard
				// is up when a human drives them).
				loopbackURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
				pipelineResolver := chatbridge.NewIPCResolver(loopbackURL, cfg.Auth.InternalToken, logger)
				pipeRunner, err := pipeline.NewOrchestratorRunner(pipeline.OrchestratorRunnerDeps{
					ArtifactPublisher: api.NewRoutineArtifactPublisher(deps.DB, cfg.Storage.BasePath),
					DB:                deps.DB,
					Orch:              srv.Orchestrator(),
					Container:         deps.Container,
					Resolver:          pipelineResolver,
					LogWriter:         srv.LogWriter(),
					ConvStore:         srv.ConversationStore(),
					// Journal is the sink for agent sub-span capture (run.agent_span,
					// the leaf of the drillable run-trace). Without it journalE is nil
					// and emitRunAgentSpan silently no-ops, so the trace shows steps
					// but never the agent's tool calls.
					Journal: srv.JournalWriter(),
					Logger:  logger,
					// CrewRuntime lets a script step resolve the crew's PROVISIONED
					// container config (with interpreters) so a cold crew doesn't
					// launch from the bare base. Injected here because internal/api
					// can't be imported by internal/pipeline (cycle).
					CrewRuntime: func(ctx context.Context, crewID, workspaceID string) (provider.CrewConfig, error) {
						return api.BuildCrewRuntimeConfig(ctx, deps.DB, crewID, workspaceID)
					},
					// Cross-surface exclusivity (#2269 follow-up, defect 6): an
					// agent_run routine step and a live assignment/chat turn for
					// the same agent must not both exec into its tmux session.
					AgentRunLock: bridge.AgentRunLock(),
				})
				if err != nil {
					logger.Error("pipeline orchestrator runner construct failed", "error", err)
				} else {
					srv.APIRouter().PipelinesHandler.SetRunner(pipeRunner)
					// Same object implements ScriptRunner (RunScript) — wire it so
					// type:script steps exec in the crew container.
					srv.APIRouter().PipelinesHandler.SetScriptRunner(pipeRunner)
					logger.Info("pipeline runner wired (orchestrator mode — agent runs in its container via CLI adapter)")
				}
			}

			// Wire HMAC secret for save_token signing. Reuses the
			// process internal token — it's already required to be
			// set + stable for the lifetime of the binary, so it
			// satisfies the "process-stable secret" contract without
			// adding new config surface. Token validity is bound to
			// 5 minutes regardless, so internal-token rotation
			// invalidates outstanding tokens by design.
			if cfg.Auth.InternalToken == "" {
				// Fail-fast: silent degrade to body-trust would defeat
				// the threat-model closure that PIPELINES.md §17 calls
				// out as a hard requirement. Better to refuse to start
				// than to ship a server that quietly keeps the
				// loophole open.
				return fmt.Errorf("crewship start: cfg.Auth.InternalToken is required for save_token HMAC signing — set CREWSHIP_INTERNAL_TOKEN or auth.internal_token in config")
			}
			srv.APIRouter().PipelinesHandler.SetSaveTokenSecret([]byte(cfg.Auth.InternalToken))
			logger.Info("pipeline save_token signing enabled (HMAC-SHA256 over internal token)")

			// Post-run outcome verdict (#1403) — the same resolver every
			// pipeline.NewWiredExecutor call site below shares via
			// Router.RunVerdict (also used by internal_runs.go's ad-hoc
			// agent-run verdict wiring). Handing over the method rather
			// than a resolved provider is what keeps a run_summary
			// override from needing a restart (#1556).
			srv.APIRouter().PipelinesHandler.SetRunVerdict(srv.APIRouter().RunVerdict)

			// Wire the production CodeRunner for type:code steps. The
			// MultiCodeRunner dispatches by runtime to pure-Go, deterministic,
			// token-zero evaluators — `expr` (single comparison) and `cel`
			// (Google CEL: bool logic, arithmetic, strings, lists). Both are
			// non-Turing-complete with no container/exec/network surface, so
			// they work in every deployment incl. the no-Docker llm_direct
			// branch. Reserved runtimes (bash/python/go) fail closed with a
			// wiring hint until a WASM/Starlark sandbox lands.
			//
			// Hoisted to a variable because the boot-resume and scheduler
			// executors below (pipeline.NewWiredExecutor) must wire the
			// same runner — a resumed or cron-fired routine with a
			// type:code step behaves exactly like an HTTP-driven one.
			codeRunner := pipeline.NewMultiCodeRunner()
			srv.APIRouter().PipelinesHandler.SetCodeRunner(codeRunner)
			logger.Info("pipeline code runner wired (deterministic expr+cel runtimes; token-zero, no container)")

			// Shared signal registry for wait:event input-stream injection
			// (Wave 4.3) — one process-wide instance so the signal endpoint
			// and the executing run share delivery channels.
			signalRegistry := pipeline.NewSignalRegistry()
			srv.APIRouter().PipelinesHandler.SetSignalRegistry(signalRegistry)
			logger.Info("pipeline signal registry wired (wait:event input-stream injection)")

			// Wire production WaitpointStore so StepWait approvals
			// persist across restarts and the inbox UI can fire
			// /pipelines/waitpoints/{token}/approve. Without this,
			// approval steps timeout after 60s in-memory only.
			//
			// wpStore + runStore are hoisted because the boot-time
			// run recovery block below (after the full executor
			// wiring) must reuse the SAME waitpoint store instance —
			// the in-memory listener registry is what connects a
			// resumed run's WaitFor to the HTTP approve endpoint.
			var wpStore *pipeline.SQLWaitpointStore
			var runStore *pipeline.RunStore
			if deps.DB != nil {
				wpStore = pipeline.NewSQLWaitpointStore(deps.DB)
				defer wpStore.Close()
				srv.APIRouter().PipelinesHandler.SetWaitpointStore(wpStore)
				// Recovery scan: sweep elapsed-timeout waitpoints
				// eagerly and log how many pending remain. Pending
				// waitpoints whose run resumes below get a fresh
				// listener re-registered; the count here is the
				// pre-resume snapshot.
				if timedOut, pending, err := wpStore.RecoverPending(ctx); err != nil {
					logger.Warn("pipeline waitpoint recovery scan failed", "error", err)
				} else {
					logger.Info("pipeline waitpoint store wired (DB-backed; survives restart)",
						"recovered_timed_out", timedOut, "stranded_pending", pending)
				}
				// Repair gates whose run can no longer act on them (#2163).
				// MarkInterrupted cascades now, so this cannot recur — but
				// rows that already had the defect before the upgrade are
				// still approvable and still inert, and a non-zero count
				// here is worth seeing.
				if orphans, err := wpStore.CancelOrphanedWaitpoints(ctx); err != nil {
					logger.Warn("pipeline orphaned-waitpoint repair failed", "error", err)
				} else if orphans > 0 {
					logger.Info("cancelled waitpoints whose run had already ended",
						"count", orphans)
				}

				// Wire RunStore (migration v83) so the executor
				// persists per-run state alongside journal_entries
				// and the boot recovery scan below can resume (or
				// mark interrupted) previously in-flight runs. The
				// PipelinesHandler holds the store reference;
				// newExecutor() picks it up via WithRunStore on
				// every handler path.
				runStore = pipeline.NewRunStore(deps.DB)
				// A run marked interrupted must not leave an approvable
				// gate behind (#2163): without this the inbox keeps
				// offering a decision on a run that cannot act on it, the
				// approve endpoint accepts it, and the operator is told
				// they approved something that never ran. wpStore is
				// created just above, so the ordering here is load-bearing.
				runStore.SetWaitpointCanceller(wpStore)
				// /runs reads a routine's status from the journal alone, so
				// a run settled by writing pipeline_runs only (interrupted
				// at boot or on a failed resume, cancelled while resuming)
				// needs its pipeline.run.* terminal written too, or it shows
				// RUNNING there forever.
				if em := srv.APIRouter().PipelinesHandler.Emitter(); em != nil {
					runStore.SetJournal(em)
				}
				srv.APIRouter().PipelinesHandler.SetRunStore(runStore)
				logger.Info("pipeline_runs store wired (persistent per-run state; v83)")

				// Outbound notification channels (#850): when a run
				// commits to a completed/failed terminal state, fan out
				// to the workspace's e-mail / signed-webhook channels.
				// Hooked on the RunStore finalize path (not the CLI) so
				// scheduled runs with no connected client still notify.
				// Async + best-effort: delivery never slows or fails a run.
				notifyDispatcher := notify.NewDispatcher(
					notify.NewChannelStore(deps.DB), mailer.NewFromEnv(), logger, deps.DB)
				notifyDispatcher.SetPrivateRun(chataudience.RoutineRunIsPrivate(deps.DB))
				rs := runStore
				rs.SetTerminalNotifier(func(_ context.Context, runID string, status pipeline.RunStatus) {
					et := notify.EventTypeForStatus(string(status))
					if et == "" {
						return
					}
					go func() {
						// Best-effort delivery touches the network and
						// manager-configured URLs/secrets/payloads; a panic
						// here must never take down the server (this
						// goroutine is detached from any request). Recover
						// and log — the run itself already committed.
						defer func() {
							if r := recover(); r != nil {
								logger.Error("outbound notification goroutine panicked",
									"panic", r, "run_id", runID)
							}
						}()
						bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						defer cancel()
						rec, err := rs.Get(bg, runID)
						if err != nil || rec == nil {
							return
						}
						// The crew that authored the routine owns the egress
						// policy the webhook delivery is gated on (#1367) —
						// the same crews.network_mode/allowed_domains dial the
						// sidecar proxy enforces for that crew's agents. Empty
						// (grandfathered/system routine) → the gate allows.
						authorCrewID := ""
						if rec.PipelineID != "" {
							_ = deps.DB.QueryRowContext(bg,
								`SELECT COALESCE(author_crew_id, '') FROM pipelines WHERE id = ?`,
								rec.PipelineID).Scan(&authorCrewID)
						}
						notifyDispatcher.Dispatch(bg, notify.NotificationEvent{
							Type:          et,
							WorkspaceID:   rec.WorkspaceID,
							RunID:         rec.ID,
							RoutineSlug:   rec.PipelineSlug,
							Status:        string(status),
							AuthorCrewID:  authorCrewID,
							OutputPreview: runNotificationPreview(bg, deps.DB, logger, rec),
							TriggeredBy:   rec.InvokingUserID,
						})
					}()
				})
				logger.Info("outbound notification channels wired (email + signed webhook on run terminal; #850)")
			}

			// Wire WS broadcaster so pipeline run + step events
			// reach subscribed frontend clients live (PipelineRunNode
			// status updates without polling). Without it, the UI
			// only catches up via journal poll. wsHub is exposed
			// via Server.WSHub() in production; tests skip this
			// branch when wsHub is nil.
			if hub := srv.WSHub(); hub != nil {
				srv.APIRouter().PipelinesHandler.SetWSBroadcaster(hub)
				logger.Info("pipeline WS broadcaster wired (live event push)")
			}

			// Interface-typed views of the optional deps for the
			// executor factory calls below (boot resume + scheduler).
			// Converted ONCE behind a nil check so a nil *ws.Hub or
			// *SQLWaitpointStore can never reach an ExecutorDeps
			// interface field as a typed-nil (non-nil interface
			// wrapping a nil pointer would defeat the factory's
			// nil-guard and panic at first use).
			var pipelineWS pipeline.WSBroadcaster
			if hub := srv.WSHub(); hub != nil {
				pipelineWS = hub
			}
			var pipelineWaitpoints pipeline.WaitpointStore
			if wpStore != nil {
				pipelineWaitpoints = wpStore
			}

			// Run registry — process-singleton tracker for cancel +
			// concurrency. Lives for the binary's lifetime; no Stop
			// needed because runs are tracked, not goroutines.
			runRegistry := pipeline.NewRunRegistry()
			srv.APIRouter().PipelinesHandler.SetRunRegistry(runRegistry)
			leave := srv.LeaveRoutines
			leaveRoutines.Store(&leave)
			srv.APIRouter().PipelinesHandler.SetAgentStopSignal(srv.Orchestrator().RunStopRequested)
			srv.APIRouter().PipelinesHandler.SetAgentStopFollower(srv.Orchestrator().FollowStop)
			if runStore != nil {
				runStore.SetSourceStopped(srv.Orchestrator().StopEndsRoutines)
			}
			logger.Info("pipeline run registry wired (cancel + concurrency_key gating)")

			// Wire the waitpoint sweeper's resume path (#1425). When an
			// approval waitpoint times out while the server is up, the 30s
			// sweeper flips it terminal but nothing drove the async-parked
			// run out of 'waiting' — it stranded until restart. Point the
			// sweeper at a fully-wired executor's ResumeAfterApproval so a
			// timed-out run fails/continues per its on_fail immediately,
			// sharing the same runStore / waitpoint / registry instances as
			// HTTP-driven runs.
			if wpStore != nil && runStore != nil {
				if ph := srv.APIRouter().PipelinesHandler; ph.Runner() != nil {
					timeoutResumeExec := pipeline.NewWiredExecutor(pipeline.ExecutorDeps{
						Store:        pipeline.NewStore(deps.DB),
						Resolver:     pipeline.NewResolver(deps.DB),
						Runner:       ph.Runner(),
						Emitter:      ph.Emitter(),
						DB:           deps.DB,
						Waitpoints:   pipelineWaitpoints,
						WS:           pipelineWS,
						Runs:         runRegistry,
						RunStore:     runStore,
						CodeRunner:   codeRunner,
						ScriptRunner: ph.ScriptRunner(),
						Signals:      signalRegistry,
						RunVerdict:   srv.APIRouter().RunVerdict,
						// Dispatch gates on the in-process call_pipeline path,
						// and `crewship` step dispatch — both shared with the
						// HTTP path so an unattended run behaves identically.
						Preflight: ph.RunPreflight(),
						Crewship:  ph.CrewshipActions(),
						// Share the pipeline handler's verdict WaitGroup so
						// this boot executor's async verdicts drain at shutdown.
						VerdictWG: srv.APIRouter().PipelinesHandler.VerdictWaitGroup(),
						Lifetime:  ctx,
					})
					wpStore.SetTimeoutResumer(func(runID string) {
						timeoutResumeExec.ResumeAfterApproval(runID, logger)
					})
					logger.Info("pipeline waitpoint timeout-resume wired (parked runs resume on timeout without restart; #1425)")
				}
			}

			// Boot cutoff for the resume scan's lifetime fence,
			// captured BEFORE any run source (scheduler, HTTP server)
			// exists: every pipeline_runs row started before this
			// instant belongs to a previous process lifetime; anything
			// at-or-after it was started by this process and must not
			// be double-entered by the scan.
			pipelineBootCutoff := time.Now()
			if deps.DB != nil {
				if err := pipeline.RecoverPendingStartsAtBoot(ctx, deps.DB); err != nil {
					return fmt.Errorf("recover durable routine starts before dispatch: %w", err)
				}
			}

			// Webhook store — event-driven triggers. Dispatch is
			// public (no auth middleware); auth comes from the token
			// in the URL plus optional HMAC.
			if deps.DB != nil {
				webhookStore := pipeline.NewWebhookStore(deps.DB)
				srv.APIRouter().PipelinesHandler.SetWebhookStore(webhookStore)
				logger.Info("pipeline webhooks wired (event-driven triggers; HMAC + per-token rate limit)")
			}

			// Boot-time pipeline run recovery (W6 resume-from-step).
			// MUST run BEFORE the scheduler below starts: the
			// scheduler fires an immediate tick on Start, and a
			// freshly-fired scheduled run inserts a 'running' row that
			// a later scan would otherwise "resume" a second time
			// under the same run id. The scan additionally fences on
			// pipelineBootCutoff + the shared run registry (defense in
			// depth), but correct ordering keeps the fence a backstop
			// rather than the primary defence.
			//
			// Default: re-enter previously in-flight runs from their
			// persisted step state (completed steps restored, in-flight
			// step re-executed, wait-step approvals re-attached to the
			// original token). Runs whose state is insufficient fall
			// back to "interrupted", same as before.
			//
			// CREWSHIP_PIPELINE_RESUME=off restores the old
			// stamp-everything-interrupted behaviour — the operator
			// escape hatch if resumed agent steps re-burning tokens
			// after a crash loop is worse than losing the runs.
			if runStore != nil {
				// Before the resume scan: repair runs a previous lifetime
				// settled in pipeline_runs without the journal terminal
				// /runs reads (older versions, or an entry lost at
				// shutdown). Nothing has started a run yet, so every row it
				// can see is from that lifetime; runs this boot settles are
				// journalled by the RunStore hooks instead.
				if n, err := runStore.ReconcileJournalTerminals(ctx, pipelineBootCutoff); err != nil {
					logger.Warn("pipeline journal terminal reconcile failed", "error", err)
				} else if n > 0 {
					logger.Info("pipeline runs given a missing journal terminal", "count", n)
				}
				// A stop that the previous process took but could not carry out.
				// The agent of a step can have started a routine as well.
				for {
					n, err := runStore.CancelRunsOfStoppedAgents(ctx)
					if err != nil {
						logger.Error("could not cancel every routine whose agent was stopped", "error", err)
					} else if n > 0 {
						logger.Info("routines cancelled with their stopped agent runs", "count", n)
					}
					steps, err := srv.StopStepsOfCancelledRoutines(ctx)
					if err != nil {
						logger.Error("could not stop every agent of a cancelled routine", "error", err)
					}
					if steps == 0 {
						break
					}
				}
				ph := srv.APIRouter().PipelinesHandler
				if pipelineResumeEnabled() && ph.Runner() != nil {
					// Full wiring via the shared factory — a resumed run
					// must be able to do everything an HTTP-driven run
					// can (code steps, step overrides, wait:event
					// signals, idempotency), not just the subset the old
					// hand-rolled construction happened to include.
					resumeExec := pipeline.NewWiredExecutor(pipeline.ExecutorDeps{
						Store:        pipeline.NewStore(deps.DB),
						Resolver:     pipeline.NewResolver(deps.DB),
						Runner:       ph.Runner(),
						Emitter:      ph.Emitter(),
						DB:           deps.DB,
						Waitpoints:   pipelineWaitpoints,
						WS:           pipelineWS,
						Runs:         runRegistry,
						RunStore:     runStore,
						CodeRunner:   codeRunner,
						ScriptRunner: ph.ScriptRunner(),
						Signals:      signalRegistry,
						RunVerdict:   srv.APIRouter().RunVerdict,
						// Dispatch gates on the in-process call_pipeline path,
						// and `crewship` step dispatch — both shared with the
						// HTTP path so an unattended run behaves identically.
						Preflight: ph.RunPreflight(),
						Crewship:  ph.CrewshipActions(),
						// Share the pipeline handler's verdict WaitGroup so
						// this resume executor's async verdicts drain at shutdown.
						VerdictWG: srv.APIRouter().PipelinesHandler.VerdictWaitGroup(),
					}).
						// Per-site difference, stated explicitly: only the
						// boot scan fences on the pre-scheduler cutoff so
						// it never double-enters a run started by THIS
						// process lifetime.
						WithResumeCutoff(pipelineBootCutoff)
					// resumeScan reports false when the hold came back between
					// the wait and the scan; the rows are then untouched and
					// the caller waits again rather than dropping them.
					resumeScan := func() bool {
						resumed, interrupted, err := resumeExec.ResumeInterruptedRuns(ctx, logger)
						switch {
						case errors.Is(err, pipeline.ErrResumeQueueHeld):
							logger.Warn("pipeline boot resume deferred again: the instance queue hold is set")
							return false
						case err != nil:
							logger.Warn("pipeline run resume scan failed; falling back to interrupted stamp", "error", err)
							// Fenced like the resume scan: after a deferred
							// wait the scheduler has started runs of its own.
							if n, rerr := runStore.RecoverInterruptedBefore(ctx, pipelineBootCutoff); rerr != nil {
								logger.Warn("pipeline_runs recovery scan failed", "error", rerr)
							} else {
								logger.Info("pipeline runs recovered as interrupted", "interrupted_recovered", n)
							}
						default:
							logger.Info("pipeline boot recovery done (resume-from-step)",
								"resumed", resumed, "interrupted", interrupted)
						}
						return true
					}
					scanAfterHold := func() {
						for pipeline.WaitQueueHoldReleased(ctx, 0) == nil {
							if resumeScan() {
								return
							}
						}
					}
					if quiesce.DefaultHolds().Held(quiesce.HoldQueue) {
						// A recovered instance keeps its queue hold until an
						// administrator resumes it. Re-entering in-flight runs
						// would restart agent steps with the source's
						// credentials, so the scan waits for the resume. The
						// boot cutoff keeps the later scan away from runs this
						// process starts in the meantime.
						logger.Warn("pipeline boot resume deferred: the instance queue hold is set; " +
							"in-flight runs resume after `crewship holds resume queue`")
						go scanAfterHold()
					} else if !resumeScan() {
						// The hold was set between the check and the scan.
						go scanAfterHold()
					}
				} else {
					// Resume disabled (env gate) or no runner wired —
					// stamp in-flight rows interrupted like before.
					if interrupted, err := runStore.RecoverInterruptedAtBoot(ctx); err != nil {
						logger.Warn("pipeline_runs recovery scan failed", "error", err)
					} else {
						logger.Info("pipeline runs recovered as interrupted (resume disabled)",
							"interrupted_recovered", interrupted)
					}
				}
			}

			// Event waits have their own original deadline (#2903). The worker
			// owns its resumes, uses the scheduler leadership/quiet-window gate,
			// and joins before the server's DB and journal teardown.
			if deps.DB != nil && runStore != nil {
				ph := srv.APIRouter().PipelinesHandler
				if ph.Runner() != nil {
					eventResumeExec := pipeline.NewWiredExecutor(pipeline.ExecutorDeps{
						Store: pipeline.NewStore(deps.DB), Resolver: pipeline.NewResolver(deps.DB),
						Runner: ph.Runner(), Emitter: ph.Emitter(), DB: deps.DB,
						Waitpoints: pipelineWaitpoints, WS: pipelineWS, Runs: runRegistry,
						RunStore: runStore, CodeRunner: codeRunner, ScriptRunner: ph.ScriptRunner(),
						Signals: signalRegistry, RunVerdict: srv.APIRouter().RunVerdict,
						Preflight: ph.RunPreflight(), Crewship: ph.CrewshipActions(),
						VerdictWG: ph.VerdictWaitGroup(),
					})
					stopEventWaits := pipeline.StartEventWaitSweeper(ctx, deps.DB, eventResumeExec,
						quiesce.QueueGate(schedulerLease), logger, time.Second)
					srv.RegisterBackgroundStop(stopEventWaits)
					defer stopEventWaits()
				}
			}

			// pipeline_runs retention sweep (#1407) — mirrors the memory
			// consolidation worker started in server_lifecycle.go: one
			// background ticker, daily by default, per-workspace override
			// via workspaces.run_retention_days. Started here (rather than
			// server_lifecycle.go) because it needs deps.DB, which this
			// scope already has wired for the pipeline stores above.
			if deps.DB != nil {
				pipeline.StartRunRetentionSweeper(ctx, deps.DB, srv.JournalWriter(), 24*time.Hour)

				// Audit retention (#1887) — the same daily shape, for the two
				// audit tables that had no pruning at all. credential_audit
				// defaults to 90 days; audit_logs defaults to keeping
				// everything, because a retention obligation is the
				// operator's to declare and not ours to assume. See
				// internal/api/audit_retention.go.
				go api.StartAuditRetentionSweeper(ctx, deps.DB, logger, 24*time.Hour)

				if apiRouter := srv.APIRouter(); apiRouter != nil {
					go apiRouter.StartAuditVerification(ctx, time.Hour)
				}

				// approvals_queue retention (#2233) — same daily shape, for
				// terminal HITL approval rows that were kept forever before
				// this. Defaults to 90 days; see
				// internal/harbormaster/retention.go.
				go harbormaster.StartApprovalsRetentionSweeper(ctx, deps.DB, logger, 24*time.Hour, srv.JournalWriter())

				// Inbox, chats and Keeper decisions — the windows an instance
				// admin sets in Admin › Data retention. Forever until set, so
				// this deletes nothing on an instance nobody configured. See
				// internal/retention/sweep.go.
				go retention.StartSweeper(ctx, deps.DB, logger, 24*time.Hour)

				// Routine webhook receipts — the dedup record a routine
				// delivery leaves behind. §6 keeps it for 30 days from
				// acceptance; after that the same identifier is new work
				// again, and this is the sweeper that makes it so. See
				// internal/pipeline/webhook_receipts.go.
				go pipeline.StartRoutineReceiptRetentionSweeper(ctx, deps.DB, logger, 24*time.Hour)

				// Agent webhook delivery receipts and raw payloads have separate
				// 30-day and 7-day retention clocks. Non-terminal work keeps both
				// regardless of age; Sweep enforces that predicate in each write.
				go work.StartRetentionSweeper(ctx, work.NewStore(deps.DB), logger, 24*time.Hour)

				// Backup plans (Admin › Backups › Schedules): a backend service,
				// never an agent. Start marks runs the last process died in as
				// interrupted (and retries each once), then every 30 s starts
				// due plans in their timezone — one catch-up after downtime,
				// waiting out busy workspaces — and works the run queue.
				// Gated on the scheduler lease like the other schedulers.
				if apiRouter := srv.APIRouter(); apiRouter != nil {
					if bp := apiRouter.BackupPlans(); bp != nil {
						if schedulerLease != nil {
							bp.Leader = schedulerLease
						}
						bp.Start(ctx)
						logger.Info("backup scheduler wired (plans, busy window, catch-up; 30s tick)")
					}
				}
			}

			// Pipeline schedules — cron triggers for saved pipelines.
			// The store backs the CRUD endpoints; the scheduler runs
			// in-process and fires due schedules every 30s. Started
			// strictly AFTER the boot recovery scan above so its
			// immediate first tick cannot race the scan (see F1).
			//
			// Single-instance: running multiple replicas would
			// double-fire (no leader election yet); deferring leader
			// election until we have a multi-replica deployment story.
			if deps.DB != nil && srv.APIRouter().PipelinesHandler != nil {
				schedStore := pipeline.NewScheduleStore(deps.DB)
				srv.APIRouter().PipelinesHandler.SetScheduleStore(schedStore)
				// Build a fresh executor for the scheduler. Reusing
				// the handler's lazy newExecutor would couple scheduler
				// lifetime to a specific HTTP request scope; wiring an
				// independent executor is cleaner.
				ph := srv.APIRouter().PipelinesHandler
				schedPipelineStore := pipeline.NewStore(deps.DB)
				// Full wiring via the shared factory. Notably this gives
				// cron-fired runs the WaitpointStore (a scheduled routine
				// with a wait:approval step PARKS as waiting + lands an
				// inbox approval instead of stalling into the 60s
				// nil-store fallback — the old hand-rolled construction
				// omitted it), and shares:
				//   - runRegistry with HTTP-driven runs, so a cron +
				//     manual run of the same concurrency_key cannot slip
				//     past the gate;
				//   - runStore, so scheduled runs land in the
				//     pipeline_runs projection (/run-records endpoint +
				//     boot-time recovery would otherwise skip them);
				//   - codeRunner + step overrides + signal registry, so
				//     code-step / overridden / wait:event routines behave
				//     exactly like HTTP-driven ones.
				schedExec := pipeline.NewWiredExecutor(pipeline.ExecutorDeps{
					Store:        schedPipelineStore,
					Resolver:     pipeline.NewResolver(deps.DB),
					Runner:       ph.Runner(),
					Emitter:      ph.Emitter(),
					DB:           deps.DB,
					Waitpoints:   pipelineWaitpoints,
					WS:           pipelineWS,
					Runs:         runRegistry,
					RunStore:     runStore,
					CodeRunner:   codeRunner,
					ScriptRunner: ph.ScriptRunner(),
					Signals:      signalRegistry,
					RunVerdict:   srv.APIRouter().RunVerdict,
					// Dispatch gates on the in-process call_pipeline path,
					// and `crewship` step dispatch — both shared with the
					// HTTP path so an unattended run behaves identically.
					Preflight: ph.RunPreflight(),
					Crewship:  ph.CrewshipActions(),
					// Share the pipeline handler's verdict WaitGroup so this
					// scheduler executor's async verdicts drain at shutdown.
					VerdictWG: srv.APIRouter().PipelinesHandler.VerdictWaitGroup(),
				})
				scheduler := pipeline.NewPipelineScheduler(schedStore, schedPipelineStore, schedExec, logger)
				scheduler.SetLeaderGate(quiesce.SchedulerGate(schedulerLease))
				// Journal emitter for scheduler-level events (circuit breaker
				// trips #1405, missed-occurrence catch-up #1409) — reuses the
				// same writer the executor emits run/step events through.
				scheduler.SetEmitter(ph.Emitter())
				scheduler.Start(ctx)
				defer scheduler.Stop()
				logger.Info("pipeline scheduler wired (cron triggers; 30s tick)")

				// Deferred-dispatch dispatcher fires delayed/debounced
				// triggers (pending_runs, v122) priority-first and expires
				// past-ttl rows. Shares the scheduler's executor so deferred
				// runs hit the same registry + run-store projection.
				pendingDispatcher := pipeline.NewPendingRunDispatcher(pipeline.NewPendingRunStore(deps.DB), schedExec, logger)
				pendingDispatcher.SetPaused(quiesce.QueuePaused)
				pendingDispatcher.Start(ctx)
				defer pendingDispatcher.Stop()
				logger.Info("pending-run dispatcher wired (delay/ttl/debounce/priority; 5s tick)")

				// Recurring-issue dispatcher stamps a new issue from each due
				// recurring_issues template and advances its schedule. Without
				// it, recurring issues had CRUD + a next_run column but no
				// runtime consumer — they looked scheduled and never fired.
				recurringIssues := api.NewRecurringIssueDispatcher(deps.DB, srv.WSHub(), logger)
				recurringIssues.SetLeaderGate(quiesce.SchedulerGate(schedulerLease))
				recurringIssues.Start(ctx)
				defer recurringIssues.Stop()
				logger.Info("recurring-issue dispatcher wired (cron triggers; 30s tick)")

				// Pages' freshness sweeper (docs/specs/pages.md §4 rule 4).
				// Nothing else notices a panel that stopped reporting: the
				// verdict is computed on READ, so an unwatched page would go
				// quiet and say nothing. One minute; the lapse is recorded in
				// page_panel_alerts, so a missed tick delays the issue by one
				// interval and cannot duplicate or drop it.
				if apiRouter := srv.APIRouter(); apiRouter != nil {
					if ph := apiRouter.Pages(); ph != nil {
						ph.StartPanelFreshnessSweeper(ctx, 0)
						ph.StartProjectRetention(ctx)
						logger.Info("pages freshness sweeper wired (on_failure → issue; 1m tick)")
					}
				}
			}
		}

		// Online eval sampler — watches completed pipeline_runs and
		// queues a configurable percentage for rubric grading via
		// eval_runs(kind='online'). The DSL resolver wraps pipeline.Store
		// so the sampler can read each routine's eval.online.sample_rate
		// without importing the executor. Sampler is in-memory + singleton
		// (sync.Once inside Start); the partial UNIQUE INDEX from
		// migration v97 makes accidental double-wiring harmless.
		if deps.DB != nil {
			samplerPipeStore := pipeline.NewStore(deps.DB)
			samplerResolver := &samplerDSLResolver{store: samplerPipeStore}
			sampler, samplerErr := quartermaster.NewOnlineSampler(quartermaster.SamplerConfig{
				DB:          deps.DB,
				Emitter:     srv.JournalWriter(),
				Logger:      logger,
				Interval:    time.Minute,
				DSLResolver: samplerResolver,
			})
			if samplerErr != nil {
				logger.Warn("online eval sampler init failed; continuous grading disabled",
					"err", samplerErr)
			} else {
				go sampler.Start(ctx)
				logger.Info("online eval sampler wired (1m tick; per-routine sample_rate)")
			}
		}

		// Start OAuth token refresh worker (refreshes tokens expiring soon)
		if deps.DB != nil {
			oauthStop := make(chan struct{})
			var oauthWg sync.WaitGroup
			api.StartOAuthRefreshWorker(deps.DB, srv.WSHub(), logger, oauthStop, &oauthWg)
			defer func() {
				close(oauthStop)
				oauthWg.Wait()
			}()
		}

		// Start MCP registry sync worker (syncs official registry every 24h)
		if deps.DB != nil {
			registryStop := make(chan struct{})
			var registryWg sync.WaitGroup
			api.StartRegistrySyncWorker(deps.DB, logger, registryStop, &registryWg)
			defer func() {
				close(registryStop)
				registryWg.Wait()
			}()
		}

		// Credential rotation expiry worker (CONNECTIONS.md §7.1):
		// every hour, scrub old_value on rotations whose grace
		// window has passed. Runs once on startup so any rotations
		// that aged out while the server was down get cleaned up
		// before we serve traffic.
		if deps.DB != nil {
			rotationStop := make(chan struct{})
			var rotationWg sync.WaitGroup
			api.StartCredentialRotationExpiryWorker(deps.DB, logger, rotationStop, &rotationWg)
			defer func() {
				close(rotationStop)
				rotationWg.Wait()
			}()
		}

		// PR-E F6 — PeerCardSync routine. Walks every workspace once
		// per day at ~04:00 UTC (offset chosen to avoid colliding
		// with EphemeralExpiry, which lands at ~03:00 in PR-D), runs
		// the per-(agent, user) eligibility tree, and writes / purges
		// peer cards on disk under cfg.Storage.BasePath. Without this
		// worker, peer cards would never be generated and F6 ("agent
		// reacts differently to different operators") is paper-only.
		// Extractor defaults to NoopExtractor — production wiring of
		// the aux-LLM-driven extractor lands in PR-F.
		if deps.DB != nil {
			peerStop := make(chan struct{})
			var peerWg sync.WaitGroup
			usermodel.StartFeedbackPreferenceWorker(deps.DB, logger, peerStop, &peerWg)
			consolidate.StartPeerCardSyncWorker(
				deps.DB, logger,
				consolidate.PeerCardWorkerConfig{
					BasePath: cfg.Storage.BasePath,
					BlobRoot: memoryVersionsBlobRoot(cfg.Storage.MemoryRoot),
				},
				peerStop, &peerWg,
			)
			defer func() {
				close(peerStop)
				peerWg.Wait()
			}()
		}

		// PR#10 — UserModelSync routine. Companion to PeerCardSync above:
		// walks every workspace once per day at ~05:00 UTC (staggered one
		// hour after peer cards) and writes / purges the per-(user,
		// workspace) operator model under cfg.Storage.BasePath. Without this
		// worker the [OPERATOR MODEL] prompt block never gets a file to read.
		//
		// #1669: the extractor is now a real one. It writes only what the
		// person stated, in words it can point at in their own turns — see
		// internal/usermodel for the policy and the gate that enforces it.
		// The profile is read from app_settings on every sweep, so
		// `crewship instance settings set memory.user_model_profile off`
		// takes effect on the next sweep rather than the next restart.
		//
		// An unbuildable curator slot (the common case being no
		// ANTHROPIC_API_KEY) leaves the extractor returning nothing, which
		// the sweep records as skip_empty_content — the opt-out purge and
		// the index upkeep still run.
		if deps.DB != nil {
			userModelStop := make(chan struct{})
			var userModelWg sync.WaitGroup
			var userModelExtractor consolidate.UserModelExtractor
			if apiRouter := srv.APIRouter(); apiRouter != nil {
				userModelExtractor = usermodel.New(
					deps.DB,
					apiRouter.UserModelAux,
					usermodel.ProfileFromSettings(deps.DB, logger),
					logger,
				)
			}
			consolidate.StartUserModelSyncWorker(
				deps.DB, logger,
				consolidate.UserModelWorkerConfig{
					BasePath:  cfg.Storage.BasePath,
					Extractor: userModelExtractor,
					BlobRoot:  memoryVersionsBlobRoot(cfg.Storage.MemoryRoot),
				},
				userModelStop, &userModelWg,
			)
			defer func() {
				close(userModelStop)
				userModelWg.Wait()
			}()
		}

		// Post-deployment migrations run HERE, not before Start: their whole
		// purpose is to keep a row-count-proportional backfill out of the boot
		// path, so an install with a large journal starts serving in seconds
		// instead of minutes. They batch, commit per batch, and resume if this
		// process dies partway.
		//
		// A failure is logged, not fatal. The server is already serving and the
		// schema change is additive by contract
		// (internal/database/migrations/post_deploy/README.md), so refusing to
		// serve over an incomplete backfill would trade a degraded feature for
		// an outage. `crewship db migration-status` reports what is outstanding.
		go func() {
			if err := database.RunPostDeployMigrations(ctx, db.DB, logger); err != nil {
				logger.Error("post-deployment migrations did not complete; "+
					"run `crewship db migration-status` for what is outstanding", "error", err)
				return
			}
			if err := database.FinishUpgrade(ctx, db, logger); err != nil && ctx.Err() == nil {
				logger.Error("the finished upgrade could not be recorded; the next start tries again", "error", err)
			}
		}()

		if err := srv.Start(ctx); err != nil {
			return fmt.Errorf("server error: %w", err)
		}

		if err := db.VerifyWriterLease(); err != nil {
			return fmt.Errorf("server stopped after losing database ownership: %w", err)
		}
		logger.Info("crewship stopped")
		return nil
	},
}

// cfgBoltPathFromEnv reports whether CREWSHIP_BOLT_PATH supplied the
// current State.BoltPath value. The default-data-dir branch in start
// rewrites BoltPath to live under the data dir for non-root installs,
// but only when the operator hasn't explicitly pinned it. We don't
// have a separate "value came from env" flag, so we ask the env
// directly — applyEnvOverrides already trimmed-and-applied any value
// it found, so seeing it set here means the override path won.
func cfgBoltPathFromEnv() bool {
	return strings.TrimSpace(os.Getenv("CREWSHIP_BOLT_PATH")) != ""
}

// cfgSocketPathFromEnv reports whether CREWSHIP_SOCKET_PATH supplied the
// current IPC.SocketPath value. Same mechanism, and same reasoning, as
// cfgBoltPathFromEnv above: there is no "value came from env" flag on the
// config, so we ask the env directly after applyEnvOverrides has run.
func cfgSocketPathFromEnv() bool {
	return strings.TrimSpace(os.Getenv("CREWSHIP_SOCKET_PATH")) != ""
}

// sweepEngineLeftovers removes the document engine modules an earlier server
// left, without holding up the start: 200 directories took 37 seconds on one
// server. The returned stop ends it after the directory in hand and waits for
// that at most a second; the next start removes the rest.
func sweepEngineLeftovers(dir string, logger *slog.Logger) (stop func()) {
	found, err := craftengine.FindLeftovers(dir)
	if err != nil {
		logger.Warn("document engine files an earlier server left could not be listed", "error", err)
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		removed, err := found.Remove(ctx)
		if err != nil {
			logger.Warn("document engine files an earlier server left were not all removed", "error", err)
		}
		if removed > 0 {
			logger.Info("removed document engine files an earlier server left", "directories", removed)
		}
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
}

// startSocketPath returns the IPC socket path `crewship start` should listen
// on, given the path config.Load produced and the data dir the daemon actually
// resolved. It is the socket's half of the defaulted-boltpath rewrite above,
// and deliberately mirrors it predicate for predicate.
//
// Why it is needed at all: config.Default() derives the socket from
// CREWSHIP_DATA_DIR, but database.DefaultDataDir falls back to $HOME/.crewship
// when that var is unset — not to /var/lib/crewship. So an instance started
// with no env vars at all got a private bolt file (rewritten above) and the
// shared /tmp/crewship.sock. Two such instances — two users on one host, each
// with their own CREWSHIP_PORT — collided on that socket: before #1922's
// ensureSocketPathFree the second silently unlinked the first's socket and left
// a healthy daemon nobody could reach; with the guard the second refuses to
// boot. The relocation was meant to make that impossible by construction, and
// the operator running two instances is exactly the one who never set
// CREWSHIP_DATA_DIR.
//
// Operator intent is protected by the same two predicates the bolt path uses:
// an env pin via CREWSHIP_SOCKET_PATH, and a YAML ipc.socket_path holding
// anything other than the package default (empty, the platform default, or the
// unix literal — kept as an alias so a config written on one platform does not
// pin a windows daemon to a path it cannot create).
func startSocketPath(current, dataDirRoot string) string {
	if cfgSocketPathFromEnv() {
		return current
	}
	defaulted := current == "" ||
		current == config.DefaultSocketPath() ||
		current == "/tmp/crewship.sock"
	if !defaulted {
		return current
	}
	return config.DefaultSocketPathFor(dataDirRoot)
}

// pipelineResumeEnabled reads the CREWSHIP_PIPELINE_RESUME gate for
// boot-time resume-from-step. Default ON — resume is the behaviour
// users expect from a durable run store; the env var is the operator
// escape hatch (e.g. a crash loop where every restart re-burns the
// in-flight agent step's tokens). Same env-first style as
// CREWSHIP_PIPELINE_RUNNER above; accepted falsey spellings mirror
// config.envBool.
func pipelineResumeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CREWSHIP_PIPELINE_RESUME"))) {
	case "0", "false", "off", "no", "n", "f":
		return false
	}
	return true
}

// schedulerLeaderElectionEnabled reports whether the scheduler leader-election
// lease should be wired (#1376). Default ON — it is safe for a single replica
// (which wins the lease immediately). Set CREWSHIP_SCHEDULER_LEADER_ELECTION to
// a falsey value to disable it and leave every scheduling loop always-fire, the
// pre-#1376 behaviour.
func schedulerLeaderElectionEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CREWSHIP_SCHEDULER_LEADER_ELECTION"))) {
	case "0", "false", "off", "no", "n", "f":
		return false
	}
	return true
}

// Container provider names as they appear in config and in the log lines an
// operator reads at startup.
const (
	providerDocker = "docker"
	providerApple  = "apple"
)

// containerProviderCandidate is one runtime `container.provider: auto` may
// select, paired with the constructor that proves the runtime is usable. The
// constructor is deliberately lazy: nothing is probed until the candidate is
// reached, so probing order is the slice order and nothing else.
type containerProviderCandidate struct {
	name string
	new  func() (provider.ContainerProvider, error)
	// admission is read back off the very Config the constructor will use, so
	// the `auto` path's wiring is assertable without a live daemon and cannot
	// drift from what is actually passed (#1668). Recording the gate
	// separately from the closure is the only way to see inside a lazy
	// constructor that needs a running Docker to be called at all.
	admission provider.AdmissionGate
}

// dockerProviderConfig / appleProviderConfig build the two providers'
// configuration from the daemon config plus the host-admission gate (#1668).
//
// They exist because the same two literals used to appear four times — once
// each for the explicit `provider: docker` / `provider: apple` branches and
// once each again as an `auto` candidate — and a field that four literals have
// to remember is the same shape of defect admission control was written to
// fix. One builder per provider means a new field lands in one place, and the
// gate cannot be present on one construction path and missing on another.
//
// A nil gate stays nil: it must not become a non-nil interface holding a nil
// value, or the providers' `if gate == nil` short-circuit stops working and
// every start is routed through a controller that is not there.
func dockerProviderConfig(cfg *config.Config, gate provider.AdmissionGate) docker.Config {
	var catalog quota.Catalog
	if cfg.Container.QuotaHelperSocket != "" {
		catalog = quota.Client{Socket: cfg.Container.QuotaHelperSocket, Namespace: cfg.Container.QuotaHelperNamespace}
	}
	return docker.Config{
		// Only an explicit docker choice may turn readiness red for runtime
		// files the daemon cannot see; auto selection stays as it was.
		ReportRuntimeReadiness:   cfg.Container.Provider == providerDocker,
		QuotaCatalog:             catalog,
		RuntimeImage:             cfg.Container.RuntimeImage,
		DefaultRuntime:           cfg.Container.DefaultRuntime,
		EgressFenceCrews:         cfg.Container.EgressFenceCrews,
		CrewNetworkAll:           cfg.Container.SeparateCrewNetworks(),
		CrewNetworkAuto:          cfg.Container.CrewNetworkAuto,
		CrewNetworkSource:        cfg.Container.CrewNetworkSource,
		CrewNetworkCrews:         cfg.Container.CrewNetworkCrews,
		CrewNetworkPool:          cfg.Container.CrewNetworkPool,
		Network:                  cfg.Container.Network,
		InstanceID:               cfg.Container.InstanceID,
		OutputBasePath:           cfg.Storage.BasePath,
		ContainerPrefix:          cfg.Container.ContainerPrefix,
		AgentCLIBinaryPath:       cfg.Container.AgentCLIBinaryPath,
		RequireAgentCLI:          true,
		ExpectedAgentCLICommit:   buildinfo.Resolve(version, commit, date).Commit,
		RequiredAgentCLICommands: agentSDKCommandPaths(rootCmd),
		SidecarBinaryPath:        cfg.Container.SidecarBinaryPath,
		EntrypointPath:           cfg.Container.EntrypointPath,
		Admission:                gate,
	}
}

func appleProviderConfig(cfg *config.Config, gate provider.AdmissionGate) apple.Config {
	return apple.Config{
		RuntimeImage:      cfg.Container.RuntimeImage,
		Network:           cfg.Container.Network,
		OutputBasePath:    cfg.Storage.BasePath,
		ContainerPrefix:   cfg.Container.ContainerPrefix,
		SidecarBinaryPath: cfg.Container.SidecarBinaryPath,
		EntrypointPath:    cfg.Container.EntrypointPath,
		Admission:         gate,
		CrewNetworkAll:    cfg.Container.SeparateCrewNetworks(),
		CrewNetworkAuto:   cfg.Container.CrewNetworkAuto,
		CrewNetworkSource: cfg.Container.CrewNetworkSource,
		CrewNetworkCrews:  cfg.Container.CrewNetworkCrews,
	}
}

// autoContainerCandidates returns the runtimes `auto` tries, in the order it
// tries them.
//
// Docker first, Apple Containers second, because the two providers are not
// interchangeable. Every crew isolation control — Init, the core-dump ulimit,
// GroupAdd, ShmSize, MemorySwap, RestartPolicy, Labels, CapDrop ALL,
// no-new-privileges, the /secrets tmpfs, the noexec mounts — and the whole
// `restricted` egress fence are applied on the Docker path only. So on a host
// with both installed, "pick the sensible one" has to mean the hardened one;
// Apple Containers stay a fallback for hosts with nothing else (#1647).
// docs/configuration/providers.mdx documents this order and
// cmd_start_provider_order_test.go pins both sides against drift.
func autoContainerCandidates(ctx context.Context, cfg *config.Config, gate provider.AdmissionGate, logger *slog.Logger) []containerProviderCandidate {
	dockerCfg := dockerProviderConfig(cfg, gate)
	appleCfg := appleProviderConfig(cfg, gate)
	return []containerProviderCandidate{
		{name: providerDocker, admission: dockerCfg.Admission, new: func() (provider.ContainerProvider, error) {
			d, err := docker.New(ctx, dockerCfg, logger)
			if err != nil {
				return nil, err
			}
			return d, nil
		}},
		{name: providerApple, admission: appleCfg.Admission, new: func() (provider.ContainerProvider, error) {
			a, err := apple.New(ctx, appleCfg, logger)
			if err != nil {
				return nil, err
			}
			return a, nil
		}},
	}
}

// selectAutoContainerProvider returns the first candidate that constructs,
// with the name it was selected under, or (nil, "") when none is available.
func selectAutoContainerProvider(candidates []containerProviderCandidate, logger *slog.Logger) (provider.ContainerProvider, string) {
	tried := make([]string, 0, len(candidates))
	for _, c := range candidates {
		tried = append(tried, c.name)
		p, err := c.new()
		if err != nil {
			logger.Debug("container provider not available, trying the next one",
				"provider", c.name, "error", err)
			continue
		}
		if c.name == providerApple {
			warnAppleProviderIsolationGap(logger)
		}
		return p, c.name
	}
	logger.Warn("no container provider available, running without containers",
		"tried", strings.Join(tried, ", "))
	return nil, ""
}

// warnAppleProviderIsolationGap says, at startup, what running crews on the
// apple provider costs. "Apple Containers selected" on its own reads as an
// equivalent choice; it is not, and the operator has to be told which controls
// are simply not applied on that path (#1647, #1648).
func warnAppleProviderIsolationGap(logger *slog.Logger) {
	logger.Warn("apple container provider selected: crew containers run with less isolation than the docker provider applies",
		"not_applied", "cap_drop ALL, no-new-privileges, noexec mounts, memory-swap and shm limits, restart policy",
		"applied", "/secrets tmpfs, crewship-sidecar egress fence, init process, core-dump and file-size rlimits",
		"remedy", "install Docker and set container.provider to docker for the remaining hardening")
}

func initProviders(ctx context.Context, cfg *config.Config, gate provider.AdmissionGate, logger *slog.Logger, skipDocker bool) (*server.Deps, error) {
	deps := &server.Deps{}

	switch cfg.Container.Provider {
	case "k8s":
		return nil, fmt.Errorf("container.provider %q is not implemented; use docker, apple, or auto", cfg.Container.Provider)

	case providerDocker:
		if skipDocker {
			logger.Info("docker provider disabled via --no-docker")
			break
		}
		d, err := docker.New(ctx, dockerProviderConfig(cfg, gate), logger)
		if err != nil {
			logger.Warn("docker provider unavailable, running without containers", "error", err)
		} else {
			deps.Container = d
		}

	case providerApple:
		if skipDocker {
			logger.Info("apple container provider disabled via --no-docker")
			break
		}
		a, err := apple.New(ctx, appleProviderConfig(cfg, gate), logger)
		if err != nil {
			logger.Warn("apple container provider unavailable, running without containers", "error", err)
		} else {
			warnAppleProviderIsolationGap(logger)
			deps.Container = a
		}

	case "auto":
		if skipDocker {
			logger.Info("container provider disabled via --no-docker")
			break
		}
		if c, name := selectAutoContainerProvider(autoContainerCandidates(ctx, cfg, gate, logger), logger); c != nil {
			logger.Info("auto-detected container provider", "provider", name)
			deps.Container = c
		}

	default:
		if cfg.Container.Provider != "" {
			logger.Warn("unknown container provider", "provider", cfg.Container.Provider)
		}
	}

	if !skipDocker && cfg.Container.InstanceID != "" && cfg.Container.Provider != "apple" {
		if _, appleSelected := deps.Container.(*apple.Provider); !appleSelected {
			deps.ContainerCleanup = &resourcelifecycle.Controller{InstanceID: cfg.Container.InstanceID, VolumePrefix: cfg.Container.ContainerPrefix, Connect: func(ctx context.Context) (resourcelifecycle.Runtime, error) { return docker.NewCleanupRuntime(ctx) }}
		}
	}

	switch cfg.Storage.Provider {
	case "localfs":
		fs, err := localfs.New(cfg.Storage.BasePath)
		if err != nil {
			return nil, fmt.Errorf("init localfs provider: %w", err)
		}
		if n, err := fs.RemoveUnfinishedSaves(); err != nil || n > 0 {
			logger.Info("removed the temporary files of unfinished saves", "count", n, "error", err)
		}
		deps.Storage = fs
	default:
		// Unlike Container and State next door, an unrecognised storage
		// provider is fatal rather than a warning. Those two have callers that
		// legitimately run with a nil provider (--no-docker leaves Container
		// nil by design); Storage has no such contract, so warn-and-continue
		// hands every later caller a nil it does not expect.
		//
		// config.Validate() already refuses anything but localfs, which makes
		// this branch unreachable on a real boot. It stays because the fault it
		// catches is not a typo — it is adding a value to validStorageProviders
		// without adding the case here, which is exactly how `s3` shipped
		// (#1768 item 7). Failing at init names the wiring; a nil surfacing
		// later names whichever feature happened to dereference it first.
		if cfg.Storage.Provider != "" {
			return nil, fmt.Errorf("storage provider %q is accepted by config validation but not wired in initProviders", cfg.Storage.Provider)
		}
	}

	switch cfg.State.Provider {
	case "bbolt":
		b, err := bbolt.New(cfg.State.BoltPath)
		if err != nil {
			return nil, fmt.Errorf("init bbolt provider: %w", err)
		}
		deps.State = b
	default:
		if cfg.State.Provider != "" {
			logger.Warn("unknown state provider", "provider", cfg.State.Provider)
		}
	}

	return deps, nil
}

// printFirstRunWelcome detects a fresh install ("no rows in `users`")
// and writes a short stdout banner pointing the operator at the
// browser-side onboarding wizard. Query errors are logged as warnings
// and swallowed — a stale or half-migrated database is already
// surfaced via the migration log, and a missing `users` table would
// indicate the upstream migration runner skipped a step we want
// visible, not silently re-handled here.
//
// Suppressed when stdout is not a TTY (CI, redirected starts) so the
// banner doesn't pollute structured log files or systemd journal output.
func printFirstRunWelcome(db *sql.DB, logger *slog.Logger) {
	fi, err := os.Stdout.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		return
	}
	var n int
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		logger.Warn("first-run welcome: count(users) failed", "error", err)
		return
	}
	if n > 0 {
		return
	}
	port := os.Getenv("CREWSHIP_PORT")
	if port == "" {
		port = "8080"
	}
	cli.PrintStartLine(os.Stdout, version)
	fmt.Printf("  %sWelcome to Crewship!%s  %s%s%s\n",
		cli.Bold, cli.Reset, cli.Dim, version, cli.Reset)
	fmt.Println()
	fmt.Printf("  This is a fresh install. To finish setup:\n")
	fmt.Println()
	fmt.Printf("    1. open  %shttp://localhost:%s%s\n", cli.Green, port, cli.Reset)
	fmt.Printf("    2. work through the 6-step wizard\n")
	fmt.Printf("       workspace → crew → agent → credentials → done\n")
	fmt.Println()
	fmt.Printf("  Prefer the CLI? Run %screwship init --email you@example.com --name \"You\"%s\n", cli.Dim, cli.Reset)
	fmt.Printf("  then follow https://docs.crewship.ai/guides/onboarding\n")
	fmt.Println()
}

func init() {
	startCmd.Flags().String("config", "", "Path to config file (YAML)")
	startCmd.Flags().String("db", "", "Database URL (default: <data-dir>/crewship.db)")
	startCmd.Flags().String("data-dir", "", "Absolute installation data directory (overrides CREWSHIP_HOME and CREWSHIP_DATA_DIR)")
	startCmd.Flags().Bool("no-docker", false, "Start without Docker (dashboard only)")
}

// relativeDatabaseURL detects persistent SQLite file URLs whose location still
// depends on cwd. Keep their behavior for this compatibility release.
func relativeDatabaseURL(databaseURL string) bool {
	if !strings.HasPrefix(databaseURL, "file:") {
		return false
	}
	path, query, _ := strings.Cut(strings.TrimPrefix(databaseURL, "file:"), "?")
	parameters, _ := url.ParseQuery(query)
	if path == "" || path == ":memory:" || parameters.Get("mode") == "memory" {
		return false
	}
	return !filepath.IsAbs(path)
}

// memoryVersionsBlobRoot is {memoryRoot}/versions, the blob store the memory
// mutation ledger and memory_versions share, or "" when no memory root is
// configured (the sweeps then write without a ledger).
func memoryVersionsBlobRoot(memoryRoot string) string {
	if memoryRoot == "" {
		return ""
	}
	return filepath.Join(memoryRoot, "versions")
}
