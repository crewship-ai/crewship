package memory

// Memory audit watcher — closes the observability gap where agents
// inside crew containers write to /crew/agents/{slug}/.memory/
// directly via Claude Code's Write/Edit tools instead of going
// through the sidecar's POST /memory/write endpoint.
//
// Direct writes hit the host bind-mount at
// {basePath}/crews/{crewID}/agents/{slug}/.memory/{relPath}, but they
// bypass the sidecar's audit pipeline: no scrubber pass, no
// memory_versions row, no memory.updated journal entry. The HITL
// proposal flow, the retention sweeper, and any operator dashboard
// downstream all read off memory_versions — none of those features
// see a direct write today.
//
// This watcher closes the loop:
//
//   1. fsnotify watches {basePath}/crews/** for IN_CLOSE_WRITE,
//      MOVED_TO, and CREATE events on regular files (handled inside
//      memory.Watcher's existing dedup window).
//
//   2. For each changed path, parse out workspace_id, crew_id,
//      agent slug, and the tier (agent / daily / pins / learned)
//      from the path itself. Unknown shapes (not actually a memory
//      file) are skipped silently — fsnotify catches a lot of
//      noise on this tree (tmpfiles, lock files, .git, etc.).
//
//   3. Dedup check against memory_versions: if a row with this
//      exact (workspace_id, path, sha256) was inserted in the last
//      auditDedupWindow seconds, assume the sidecar already
//      recorded it and skip. Two-way protection — the sidecar's
//      write path and the watcher race; whichever lands second
//      sees the first's row and bows out.
//
//   4. Otherwise, run scrubber.Validate on the content. If hits
//      surface, emit memory.write_rejected at WARN severity — the
//      file still got written (we can't undo it from here), but
//      the operator now knows there's PII at rest. Future hardening
//      can quarantine-rename the file at this point.
//
//   5. Call RecordVersion to persist the blob + insert the
//      memory_versions row. Use WrittenBy="audit-watcher" so the
//      audit trail is honest about who recorded the version.
//
//   6. Emit memory.updated journal event so dashboards + the
//      consolidator's post-run trigger see the activity.
//
// Why retroactive instead of mounting .memory/ read-only and
// forcing sidecar IPC:
//
//   - Claude Code (and similar CLI adapters) have first-class
//     filesystem tools (Write, Edit). Telling agents "use curl
//     against localhost:9119 instead of Write" works inconsistently
//     across CLI adapters; even with explicit system-prompt
//     instructions, ~75% of write events on dev1 bypass the
//     sidecar today.
//
//   - A read-only mount with a sidecar-managed overlay is the
//     cleanest architecture but adds significant deployment
//     complexity (FUSE or layered mount) and breaks the "agents
//     see a normal filesystem" UX that the Linux container
//     framing promises.
//
//   - The retroactive watcher gives us the audit trail without
//     changing agent UX. Defense-in-depth, not gatekeeping.
//
// Wired into the server lifecycle alongside the harbormaster
// timeout sweeper. If fsnotify cannot start on the host (inotify
// limits, unsupported filesystem) the watcher degrades to the poll
// fallback instead of disabling the audit.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"database/sql"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// auditDedupWindow is how recently a memory_versions row with the same
// (workspace, path, sha256) needs to exist for the audit watcher to
// assume the sidecar already recorded the write and skip. 60 seconds
// is generous — the sidecar's atomic-rename write usually completes
// within hundreds of milliseconds end-to-end; a longer window gives
// us safety margin against slow CI hosts without making real
// content-identical-back-to-back-writes appear undocumented.
const auditDedupWindow = 60 * time.Second

// AuditWatcherConfig parameterises StartAuditWatcher. Zero values yield
// the documented defaults; the only required field is BasePath.
type AuditWatcherConfig struct {
	// BasePath is the host-side root that contains the crews subtree.
	// Concrete path on dev1: /tmp/crewship-1-data — the watcher then
	// walks {BasePath}/crews/{crewID}/agents/{slug}/.memory/. Empty
	// disables the watcher (it logs and returns; the server boots
	// normally without it).
	BasePath string

	// BlobRoot is where RecordVersion writes the content-addressed
	// blob. Conventionally {BasePath}/versions. Empty disables blob
	// writes; the memory_versions row still lands but payload_ref
	// stays empty. Empty is the right setting on hosts where the
	// blob store is intentionally somewhere else (e.g. dedicated
	// volume).
	BlobRoot string

	// Scrubber detects PII in audited content. Required when the
	// caller wants memory.write_rejected emitted on PII findings.
	// Pass scrubber.New(ModeWarn) for the watcher-friendly mode that
	// reports findings without blocking the write (which already
	// happened on disk by the time we see it).
	Scrubber *scrubber.Scrubber

	// DebounceInterval is forwarded to memory.Watcher's WatchConfig.
	// Zero -> 1.5 s default (matches Watcher's own default).
	DebounceInterval time.Duration

	// PollFallbackInterval is forwarded to memory.Watcher. Zero ->
	// 30 s default. Polling fires when fsnotify can't keep up (Docker
	// Desktop bind-mounts, NFS, etc.).
	PollFallbackInterval time.Duration

	// DeferredBootInterval is how often waitForRootThenWatch
	// re-checks for the crews root after a deferred boot. Zero ->
	// 30 s default. Tests override this to a few milliseconds so
	// they can exercise the "root appears after start" code path
	// in well under a second; production leaves the default so a
	// crew provision doesn't burn a poll storm.
	DeferredBootInterval time.Duration

	// emitInitialSnapshot is enabled only when this boot observed no crews root.
	// It catches writes made before deferred watcher initialization completes.
	emitInitialSnapshot bool

	// watchHooks is forwarded to WatchConfig.hooks (test seam only).
	watchHooks fsnotifyHooks
}

// StartAuditWatcher launches a goroutine that watches BasePath/crews
// for memory-file changes and audits each one (scrubber + version row
// + journal). Returns immediately. The goroutine exits when ctx is
// cancelled or the watch root cannot be watched at all. An fsnotify
// failure alone does not stop it: the watcher logs a warning and keeps
// auditing through the poll fallback.
//
// db must be a live SQL connection; journal an Emitter; logger a
// non-nil slog.Logger. Passing nil for any of these is a programming
// error and panics here — by the time we boot the audit watcher, the
// server's dependency graph has already initialised them, so a nil
// argument is a wiring bug, not a runtime condition. Panicking at
// boot is loud; the alternative (surfacing the nil deref inside the
// audit goroutine) hides the wiring bug for hours.
func StartAuditWatcher(ctx context.Context, db *sql.DB, j journal.Emitter, cfg AuditWatcherConfig, logger *slog.Logger) {
	if logger == nil {
		panic("memory: StartAuditWatcher: nil logger")
	}
	if db == nil {
		panic("memory: StartAuditWatcher: nil db")
	}
	if j == nil {
		panic("memory: StartAuditWatcher: nil journal emitter")
	}
	if cfg.BasePath == "" {
		logger.Info("memory audit watcher: BasePath empty, watcher disabled")
		return
	}
	root := filepath.Join(cfg.BasePath, "crews")
	if _, err := os.Stat(root); err != nil {
		// On a fresh install the crews dir doesn't exist until the
		// first crew is provisioned. Wait for it to appear rather
		// than failing the watcher boot — the server is up; the
		// watcher just sits idle.
		logger.Info("memory audit watcher: crews root not yet present, deferring",
			"root", root, "error", err)
		// Re-attempt on a slow poll until the dir exists or ctx
		// cancels. 30 s is glacial but matches the install-time
		// expectation: a crew provision is operator-initiated, not
		// a hot-path event.
		go waitForRootThenWatch(ctx, db, j, cfg, root, logger)
		return
	}
	go runAuditWatcher(ctx, db, j, cfg, root, logger)
}

func waitForRootThenWatch(ctx context.Context, db *sql.DB, j journal.Emitter, cfg AuditWatcherConfig, root string, logger *slog.Logger) {
	interval := cfg.DeferredBootInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := os.Stat(root); err == nil {
				logger.Info("memory audit watcher: crews root now present, starting watcher", "root", root)
				// The root was absent when StartAuditWatcher ran; writes can
				// precede fsnotify registration and the first poll baseline.
				// Reuse that first snapshot as catch-up only for this path.
				cfg.emitInitialSnapshot = true
				runAuditWatcher(ctx, db, j, cfg, root, logger)
				return
			}
		}
	}
}

func runAuditWatcher(ctx context.Context, db *sql.DB, j journal.Emitter, cfg AuditWatcherConfig, root string, logger *slog.Logger) {
	wc := auditWatchConfig(cfg, logger)
	w, err := StartWatcher(ctx, root, wc)
	if err != nil {
		logger.Warn("memory audit watcher: StartWatcher failed; audit disabled this boot",
			"error", err)
		return
	}
	defer w.Stop()

	logger.Info("memory audit watcher started", "root", root, "blob_root", cfg.BlobRoot)

	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-w.Events():
			if !ok {
				return
			}
			for _, p := range evt.Paths {
				if err := auditOnePath(ctx, db, j, cfg, p, logger); err != nil {
					// Per-file failures are warn-level; one bad
					// path must not stop the whole watcher.
					logger.Warn("memory audit watcher: path audit failed",
						"path", p, "error", err)
				}
			}
		}
	}
}

// defaultAuditPollFallback is the poll cadence used when
// AuditWatcherConfig.PollFallbackInterval is zero.
const defaultAuditPollFallback = 30 * time.Second

// auditWatchConfig maps the audit config onto the generic watcher.
//
// UseFsnotify=true so the audit lands within fsnotify's sub-second
// debounce window rather than the 30s poll fallback. The poll
// fallback still runs (PollInterval > 0) so the audit also catches
// the bind-mount cases where fsnotify on Docker Desktop / NFS misses
// events — fsnotify is the fast path, poll is the safety net.
//
// PollFallbackInterval zero means the documented 30 s default, never
// "no polling": production wiring leaves it zero, and an fsnotify-only
// audit watcher would record nothing once fsnotify fails or misses an
// event.
func auditWatchConfig(cfg AuditWatcherConfig, logger *slog.Logger) WatchConfig {
	poll := cfg.PollFallbackInterval
	if poll <= 0 {
		poll = defaultAuditPollFallback
	}
	return WatchConfig{
		EmitInitialSnapshot: cfg.emitInitialSnapshot,
		UseFsnotify:         true,
		Debounce:            cfg.DebounceInterval,
		PollInterval:        poll,
		Logger:              logger,
		hooks:               cfg.watchHooks,
	}
}

// auditOnePath is the per-change worker: parse the path, dedup
// against memory_versions, scrub, record. Exported via the wrapper
// AuditDirectWrite for tests.
func auditOnePath(ctx context.Context, db *sql.DB, j journal.Emitter, cfg AuditWatcherConfig, fullPath string, logger *slog.Logger) error {
	parsed, ok := parseMemoryPath(cfg.BasePath, fullPath)
	if !ok {
		// Not a memory file we audit — silently skip. fsnotify
		// produces a lot of noise here (tmpfiles, hidden files,
		// container internals); spamming the log isn't useful.
		return nil
	}

	// Lstat (not Stat) so a symlinked memory file doesn't let a
	// malicious crew container point at e.g. /etc/passwd and have
	// the audit watcher slurp host secrets into the journal payload.
	// We refuse to follow symlinks under .memory/ — legitimate
	// memory writes are plain files written by the agent or the
	// sidecar's atomic-rename path.
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// File deleted between fsnotify event and our stat —
			// not an error, just a stale event. Future iteration
			// can emit memory.deleted here; today we skip.
			return nil
		}
		return fmt.Errorf("lstat: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		logger.Warn("memory audit watcher: refusing to follow symlink under .memory",
			"path", fullPath)
		return nil
	}
	if info.IsDir() {
		return nil
	}
	// Hidden file or staging artefact (lock files, .tmp suffix).
	base := filepath.Base(fullPath)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".lock") {
		return nil
	}

	// The Lstat above covers the last name only. A folder above it can be a
	// link out of the crew, and the file can be swapped after the check, so the
	// read resolves the whole path inside the crew directory.
	content, err := ReadPlainFile(fullPath)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	// Resolve workspace_id + crew_id from the parsed crew dir.
	var workspaceID string
	if err := db.QueryRowContext(ctx, `SELECT workspace_id FROM crews WHERE id = ?`, parsed.CrewID).Scan(&workspaceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Stale or out-of-band crew dir (e.g. crew was deleted
			// but the dir survived). Skip silently — there's no
			// workspace to attribute the audit to.
			return nil
		}
		return fmt.Errorf("lookup workspace for crew %s: %w", parsed.CrewID, err)
	}

	// Dedup against the sidecar's path. If a row with the same
	// (workspace, path, sha256) was inserted recently, the sidecar
	// already audited this write; we'd just duplicate the row.
	//
	// Error handling is deliberate: sql.ErrNoRows means "no recent
	// match → not a duplicate, fall through and record". Any OTHER
	// error means the DB is broken (locked, schema-skewed,
	// connection dropped) and we MUST NOT silently treat that as
	// "not deduped" — that would let a real duplicate sneak in
	// every time the DB hiccups. Propagate so the per-file warn
	// log surfaces the underlying failure.
	dedupCutoff := time.Now().Add(-auditDedupWindow).UTC().Format(time.RFC3339Nano)
	var existing int
	switch err := db.QueryRowContext(ctx, `
		SELECT 1 FROM memory_versions
		 WHERE workspace_id = ? AND path = ? AND sha256 = ?
		   AND written_at >= ?
		 LIMIT 1`,
		workspaceID, parsed.RelPath, hash, dedupCutoff,
	).Scan(&existing); {
	case err == nil:
		if existing == 1 {
			// Already audited within window — done.
			return nil
		}
		// Should be unreachable (SELECT 1 always returns 1 when a
		// row matches), but harmless fall-through.
	case errors.Is(err, sql.ErrNoRows):
		// No recent duplicate — proceed to record.
	default:
		return fmt.Errorf("dedup lookup: %w", err)
	}

	// Scrubber pass. ModeWarn surfaces hits but doesn't block — the
	// file already exists on disk; we can't unwrite it here. The
	// memory.write_rejected entry alerts the operator that a
	// direct-write contained PII.
	if cfg.Scrubber != nil {
		if result := cfg.Scrubber.Validate(string(content), scrubber.ModeWarn); len(result.Hits) > 0 {
			ruleNames := make([]string, 0, len(result.Hits))
			for _, h := range result.Hits {
				ruleNames = append(ruleNames, h.Pattern)
			}
			if _, jerr := j.Emit(ctx, journal.Entry{
				WorkspaceID: workspaceID,
				Type:        journal.EntryMemoryWriteRejected,
				Severity:    journal.SeverityWarn,
				ActorType:   journal.ActorSystem,
				ActorID:     "audit-watcher",
				Summary:     fmt.Sprintf("direct memory write contained PII (%d hits)", len(result.Hits)),
				Payload: map[string]any{
					"path":       parsed.RelPath,
					"crew_id":    parsed.CrewID,
					"agent_slug": parsed.AgentSlug,
					"rules":      ruleNames,
					"sha256":     hash,
				},
			}); jerr != nil {
				logger.Warn("memory audit watcher: journal emit (scrubber) failed", "error", jerr)
			}
		}
	}

	// Record the version. RecordVersion handles content-addressed
	// dedup of the blob; the row is always new. WrittenBy makes the
	// audit trail honest — operators can tell direct writes apart
	// from sidecar-mediated writes by this field.
	rec := VersionRecord{
		WorkspaceID: workspaceID,
		Path:        parsed.RelPath,
		Tier:        parsed.Tier,
		Content:     content,
		WrittenBy:   "audit-watcher",
		BlobRoot:    cfg.BlobRoot,
	}
	res, err := RecordVersion(ctx, db, rec)
	if err != nil {
		return fmt.Errorf("record version: %w", err)
	}

	// Mirror the memory.updated event the sidecar emits — same
	// shape, same consumers (post-run trigger, dashboards).
	if _, jerr := j.Emit(ctx, journal.Entry{
		WorkspaceID: workspaceID,
		Type:        journal.EntryMemoryUpdated,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorSystem,
		ActorID:     "audit-watcher",
		Summary:     fmt.Sprintf("memory %s updated (direct write, %d bytes)", parsed.RelPath, res.Bytes),
		Payload: map[string]any{
			"path":       parsed.RelPath,
			"tier":       string(parsed.Tier),
			"crew_id":    parsed.CrewID,
			"agent_slug": parsed.AgentSlug,
			"sha256":     res.Sha256,
			"bytes":      res.Bytes,
			"source":     "audit-watcher",
			"version_id": res.VersionID,
		},
	}); jerr != nil {
		logger.Warn("memory audit watcher: journal emit (updated) failed", "error", jerr)
	}

	return nil
}

// parsedMemoryPath decomposes a host-side memory file path into its
// semantic components. Returns ok=false when the path doesn't match
// one of the two documented .memory shapes (see parseMemoryPath).
type parsedMemoryPath struct {
	CrewID    string
	AgentSlug string // empty for the crew-shared tree — it belongs to no one agent
	RelPath   string // shape: 'agent:{slug}/{rel}' or 'crew:{crewID}/{file}' —
	// matches the path convention RecordVersion expects so the version
	// row's path field is stable across sidecar, consolidator and
	// audit-watcher writes of the same logical file.
	Tier Tier
}

// parseMemoryPath does the shape match. Both halves of the crew
// directory are canonical memory (crewpaths.go states the layout once):
//
//	{basePath}/crews/{crewID}/agents/{slug}/.memory/<rel>   an agent's own
//	{basePath}/crews/{crewID}/shared/.memory/<rel>          the crew's shared
//
// The shared half was missing until the 2026-08-13 audit's §4.5: CREW.md
// is written there by memory.write's CREW tier (tools.go resolvePath →
// {CrewMemoryDir}/CREW.md), but the parser only walked the agent half,
// so the panel that lists crew:{crewID}/CREW.md showed an empty history
// for a file that existed. Nothing was wrong with the writer; the
// projection had a hole. (lessons.md, also written into this tree by
// consolidate.WriteCrewLesson, stays unrecorded — see classifyMemoryFile:
// its format is owned by the lesson writer, and the version trail has no
// tier for it.)
//
// Tier mapping lives in classifyMemoryFile (projection.go) — shared with
// the API's readability signal so the watcher's gate and the operator-
// facing "can this be read" answer cannot drift.
//
// Canonical path convention:
//   - agent half:  'agent:{slug}/{rel}' — keeps the sub-path, so
//     daily/2026-08-13.md stays distinguishable per day.
//   - shared half: 'crew:{crewID}/{file}', the basename for everything
//     except daily logs. This is byte-identical to what the consolidator
//     already records (consolidate.canonicalAuditPath), which is what
//     makes the 60 s dedup window work between the two writers instead
//     of producing a duplicate row per consolidation — and it is the
//     path the memory panel asks for.
func parseMemoryPath(basePath, fullPath string) (parsedMemoryPath, bool) {
	rel, err := filepath.Rel(basePath, fullPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return parsedMemoryPath{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 5 || parts[0] != "crews" {
		return parsedMemoryPath{}, false
	}
	crewID := parts[1]

	switch {
	// crews/{crewID}/agents/{slug}/.memory/<rel>
	case len(parts) >= 6 && parts[2] == "agents" && parts[4] == ".memory":
		slug := parts[3]
		memoryRel := strings.Join(parts[5:], "/")
		tier, ok := classifyMemoryFile(scopeAgent, memoryRel)
		if !ok {
			return parsedMemoryPath{}, false
		}
		return parsedMemoryPath{
			CrewID:    crewID,
			AgentSlug: slug,
			RelPath:   fmt.Sprintf("agent:%s/%s", slug, memoryRel),
			Tier:      tier,
		}, true

	// crews/{crewID}/shared/.memory/<rel>
	case parts[2] == "shared" && parts[3] == ".memory":
		memoryRel := strings.Join(parts[4:], "/")
		tier, ok := classifyMemoryFile(scopeShared, memoryRel)
		if !ok {
			return parsedMemoryPath{}, false
		}
		name := filepath.Base(memoryRel)
		if tier == TierCrew && strings.HasPrefix(memoryRel, "daily/") {
			// Keep the day out of the crew's single CREW.md lane.
			name = "daily/" + name
		}
		return parsedMemoryPath{
			CrewID:  crewID,
			RelPath: fmt.Sprintf("crew:%s/%s", crewID, name),
			Tier:    tier,
		}, true
	}
	return parsedMemoryPath{}, false
}
