package backup

// CreateOptions / CreateResult / CreateBackup and their private
// helpers. Split from runner.go so the create-side flow (validate →
// resolve → lock → collect → seal → write bundle) is self-contained;
// restore-side code lives in runner_restore.go and the other runner
// helpers (list/inspect/verify/delete/rotate + shared utilities)
// stay in runner.go.

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/crewship-ai/crewship/internal/pages"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
)

// takes these rather than a long positional list so call sites (CLI,
// REST handler) read cleanly.
type CreateOptions struct {
	Scope           Scope  // ScopeCrew or ScopeWorkspace (instance is PR 4)
	WorkspaceID     string // required for Scope=workspace
	CrewID          string // required for Scope=crew
	OutputDir       string // defaults to $CREWSHIP_DATA_DIR/backups, or ~/.crewship/backups if unset
	CrewshipVersion string // for manifest.CrewshipVersionAtBackup
	// Level selects which per-crew sections the collector includes.
	// Empty resolves to DefaultScopeLevel (standard) so existing CLI
	// / API callers that don't yet know about presets keep producing
	// the same bundles they did before.
	Level ScopeLevel
	// Actor is stamped into the manifest and audit log.
	Actor Actor
	// Encryption — exactly one of Passphrase, Recipients, or NoEncrypt
	// must be set. The CLI / API layers enforce this before we get here,
	// but WriteBundle will reject the bad input regardless.
	Passphrase string
	Recipients []age.Recipient
	NoEncrypt  bool
	// SchemaMigrationVersions is the list of DB migrations applied on
	// the source instance at backup time. Typically produced by the
	// migration subsystem; caller passes it through unchanged.
	SchemaMigrationVersions []int
	// CrewContainerName maps a crew (id, slug) to a Docker container name
	// (the provider owns this). The id is required so names stay globally
	// unique across tenants (audit C1). Nil is valid for tests.
	CrewContainerName func(id, slug string) string
	// DockerOps executes pause/unpause/CopyFrom against the daemon.
	DockerOps DockerOps
	// AppleContainers: crews run in Apple containers; DockerOps is nil and
	// the gaps say that no action makes them readable.
	AppleContainers           bool
	ServiceSnapshots          ServiceSnapshotRuntime
	RecoverServiceMaintenance bool
	// Storage overrides the file-system operations used for bundle
	// output. Nil uses LocalStorageOps; tests can inject an in-memory
	// or S3-backed implementation via package-level SetDefaultStorage
	// or this field.
	Storage StorageOps
	// BlobRoot is the content-addressed memory-version blob directory
	// on THIS (source) instance — {MemoryRoot}/versions, the same path
	// RecordVersion writes under (internal/memory/versions.go). When
	// set, CreateBackup collects the blob referenced by every
	// memory_versions row the DB dump carries into a dedicated bundle
	// section so a restore can bring back readable memory history
	// instead of DB rows pointing at nothing. Empty disables the
	// section — matches the rest of the memory subsystem's "empty
	// BlobRoot disables versioning" convention.
	BlobRoot         string
	PageProjectsPath string
	// AttachmentRoot is the storage root attachment blobs live under on
	// THIS (source) instance — the directory holding attachments/<workspace>/
	// <sha[:2]>/<sha> (internal/api attachmentBlobPath). When set, every blob
	// the dump's `attachments` rows reference is collected into the bundle.
	// Empty collects none, and every referenced blob is then recorded as
	// missing in the manifest rather than silently left behind.
	AttachmentRoot string
	// ConversationRoot is the host storage base containing conversations/*.jsonl.
	ConversationRoot string
	// LockTranscripts briefly fences live JSONL writers while pinning file descriptors
	// and sizes after the DB dump. Validation and compression run after release.
	LockTranscripts func(context.Context) (func(), error)
	// Categories, when non-empty, makes this a custom bundle that carries
	// only these contents categories (categories.go): the dump keeps the
	// tables of those categories plus the anchor rows, and the collectors
	// skip every section outside them. The caller passes the resolved list
	// (dependencies included, see ResolveContents). The manifest records
	// kind=custom and the list, and such a bundle never counts as
	// protecting a workspace. Empty means a full bundle.
	Categories []string
	// Progress, when set, is told as the run enters each phase: "copy"
	// (crew files and the database dump), "pack" (closing the payload),
	// "encrypt" (sealing it) and "write" (the bundle file). Called from
	// CreateBackup's goroutine; it must not block for long.
	Progress func(phase string)
	// EnvMode "complete" also captures each crew container's complete
	// environment (environment.go) under the same pause as its files: the
	// committed image goes into the environment store beside the bundle,
	// the configuration and extra mounts into the payload. "" or "files"
	// takes the files alone.
	EnvMode string
	// EnvInline puts the environment blobs in the payload too, so the
	// bundle restores without the store — what an off-site copy needs.
	EnvInline bool
	// EncoderConcurrency caps the zstd encoder's goroutines (the backup
	// settings' cpu_cores). <= 0 keeps the library default.
	EncoderConcurrency int
	// DiskThrottle caps the bytes written to staging and to the bundle
	// file (the backup settings' disk_mbps, one limiter shared by every
	// run). Nil: no cap.
	DiskThrottle Throttle
}

// Validate returns an error if opts lack the fields required by its
// scope. Called by CreateBackup before any side effects.
func (o *CreateOptions) Validate() error {
	switch o.Scope {
	case ScopeWorkspace:
		if o.WorkspaceID == "" {
			return fmt.Errorf("backup: CreateOptions.WorkspaceID required for workspace scope")
		}
	case ScopeCrew:
		if o.CrewID == "" {
			return fmt.Errorf("backup: CreateOptions.CrewID required for crew scope")
		}
	default:
		return fmt.Errorf("backup: unsupported scope %q", o.Scope)
	}
	if o.Actor.UserID == "" {
		return fmt.Errorf("backup: CreateOptions.Actor.UserID required")
	}
	if err := RequireAdmin(o.Actor.Role); err != nil {
		return err
	}
	// Reject conflicting encryption modes up front. Letting a bad combo
	// (e.g. Passphrase + Recipients) slip past here means it fails
	// later, after we've already acquired the lock and written a
	// .partial, which leaves cleanup on the caller. Exactly one of the
	// three must be set.
	modes := 0
	if o.Passphrase != "" {
		modes++
	}
	if len(o.Recipients) > 0 {
		modes++
	}
	if o.NoEncrypt {
		modes++
	}
	if modes != 1 {
		return fmt.Errorf("backup: exactly one of Passphrase, Recipients, or NoEncrypt=true must be set")
	}
	return nil
}

// CreateResult is returned by CreateBackup on success.
type CreateResult struct {
	volumeGaps []IncompleteItem
	Path       string
	Size       int64
	SHA256     string
	Manifest   *Manifest
	// MissingContainerCrews names crews that had a provisioned image
	// (cached_image set — the marker the provisioning flow leaves) but
	// no container on the daemon at create time, so the bundle carries
	// their DB rows and none of their files (#2612). Empty when every
	// crew's container was present, and deliberately EMPTY for crews
	// that were never provisioned at all: no container ever existed,
	// so no filesystem section is missing from the bundle. Mirrored in
	// the manifest (Contents.MissingContainerCrews), the create
	// response and the CLI, because "success" that silently omits a
	// provisioned crew's files is how an incomplete export reads as a
	// complete one six weeks later.
	MissingContainerCrews []string
}

// LockTimeout is how long CreateBackup will hold the advisory lock
// before its TTL kicks in and allows reclamation. Matches the
// DefaultLockTTL used by the lock manager.
const LockTimeout = DefaultLockTTL

// CreateBackup runs the full workspace / crew backup flow:
//
//  1. Validate options and RBAC.
//  2. Resolve targets (workspace + crews with container IDs).
//  3. Acquire the per-workspace advisory lock.
//  4. Check agent-idle guard (no agents currently running).
//  5. Pause each crew, stream its data into the payload tar, unpause.
//  6. Dump DB rows.
//  7. Seal the payload (AGE) and wrap it in the outer bundle.
//  8. Atomic rename .partial → final path.
//  9. Audit log row.
//
// All steps release resources on error; if unpause fails after a
// successful tar, the error surfaces as ErrPauseUnpauseLost so the
// caller can alert an operator.
func CreateBackup(ctx context.Context, db *sql.DB, opts CreateOptions) (result *CreateResult, retErr error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	filter, err := newCategoryFilter(opts.Categories)
	if err != nil {
		return nil, err
	}
	progress := func(phase string) {
		if opts.Progress != nil {
			opts.Progress(phase)
		}
	}
	st := resolveStorage(opts.Storage)

	// Observability: capture duration + classify outcome regardless of
	// which return path fires. The deferred hook records bytes from the
	// successful result (or 0 on failure) and emits the outbound webhook
	// so downstream consumers see create.success / create.failed events.
	finish := ObserveCreateStart(string(opts.Scope))
	// Close over target so crew-scope events carry a workspace id too —
	// LoadCrewTarget resolves it even when opts.WorkspaceID is empty.
	var target *WorkspaceTarget
	defer func() {
		var bytes int64
		var sha, path string
		workspaceID := opts.WorkspaceID
		if result != nil {
			bytes = result.Size
			sha = result.SHA256
			path = result.Path
		}
		if workspaceID == "" && target != nil {
			workspaceID = target.ID
		}
		finish(retErr, bytes)
		cfg := WebhookConfigFromEnv()
		event := "backup.created"
		errStr := ""
		if retErr != nil {
			event = "backup.failed"
			errStr = retErr.Error()
		}
		SendEventAsync(cfg, WebhookEvent{
			Event:       event,
			Timestamp:   time.Now().UTC(),
			WorkspaceID: workspaceID,
			Scope:       string(opts.Scope),
			Path:        path,
			Bytes:       bytes,
			SHA256:      sha,
			Error:       errStr,
		}, nil)
	}()

	// 1. Resolve targets. `target` is declared in the deferred webhook
	// block above so crew-scope events can populate WorkspaceID from
	// the resolved target.ID.
	switch opts.Scope {
	case ScopeWorkspace:
		target, err = LoadWorkspaceTarget(ctx, db, opts.WorkspaceID, opts.CrewContainerName)
	case ScopeCrew:
		target, err = LoadCrewTarget(ctx, db, opts.CrewID, opts.CrewContainerName)
	}
	if err != nil {
		return nil, err
	}

	serviceCrews := target.CrewTargets
	// Custom exports without crew declarations must not stop or copy services
	// they did not select. Their filtered dump carries neither bindings nor intent.
	if !filter.has(CategoryAgents) {
		serviceCrews = nil
	}
	if err := requireSupportedServiceBackups(ctx, db, serviceCrews, opts.ServiceSnapshots); err != nil {
		return nil, err
	}

	// 2. Reconcile each crew's ContainerID against the Docker daemon.
	// LoadX populates ContainerID purely from the slug→name function,
	// which means crews that have never been provisioned (no container
	// ever created) still get an ID. Trying to pause a non-existent
	// container later produces the cryptic "No such container" error
	// instead of a clean skip — and that fails the WHOLE backup, not
	// just the missing crew. Probe upfront and clear ContainerID for
	// any crew whose container doesn't exist; CollectCrew already
	// no-ops on empty ContainerID, so DB rows still backup correctly
	// while the live filesystem section is simply absent for those
	// crews. Probe is cheap (single Docker /containers/$name/json
	// call per crew) and runs in serial — workspaces with hundreds of
	// crews would want batching, but that's not a v1 concern.
	//
	// A crew whose container is gone while its provisioning marker
	// (cached_image) or a completed run says one existed gets ContainerMissing set below;
	// buildContents turns that into the manifest's per-crew flag and
	// Contents.MissingContainerCrews, and CreateResult reads it back
	// from there — one source, three surfaces (#2612).
	target.AppleContainers = opts.AppleContainers
	if err := reconcileCrewContainers(ctx, opts.DockerOps, target); err != nil {
		return nil, err
	}
	pinCrewImageDigests(ctx, opts.DockerOps, target)

	// 2a. Acquire the in-process workspace guard BEFORE the DB lock.
	// This closes the TOCTOU race with mission-start: without it, a
	// request already past refuseIfBackupInProgress could register a
	// new agent run between our DB lock insert and ensureAgentsIdle,
	// silently missing from the dump. See internal/backup/guard.go.
	guardRelease, err := DefaultGuard().BeginBackup(target.ID)
	if err != nil {
		return nil, err
	}
	defer guardRelease()

	// 2b. Acquire DB advisory lock (per-workspace). The DB row is the
	// durable, user-visible status marker (`crewship backup status`
	// reads it) and the multi-process-safety net.
	lockMgr := NewSQLLockManager(db)
	release, err := lockMgr.AcquireWorkspaceLock(ctx, target.ID, opts.Actor.UserID, LockTimeout)
	if err != nil {
		return nil, err
	}
	ObserveLockAcquired(target.ID)
	defer func() {
		_ = release(context.Background())
		ObserveLockReleased(target.ID)
	}()

	// 3. Agent idle guard — refuse if any agent is actively running.
	// With the in-process guard already held, no new mission can slip
	// in between this check and the payload build.
	if err := ensureAgentsIdle(ctx, db, target); err != nil {
		return nil, err
	}

	// 4. Output directory. Supports --output via opts.OutputDir and
	// falls back to defaultBackupsDirFor (#2262: $CREWSHIP_DATA_DIR/backups,
	// or ~/.crewship/backups if unset). The preflight (disk-space
	// check, partial-file cleanup) operates on the effective path so
	// a non-default --output is not left with stale .partial files.
	outDir := opts.OutputDir
	if outDir == "" {
		outDir, err = defaultBackupsDirFor(st)
		if err != nil {
			return nil, err
		}
	}
	if err := st.MkdirAll(ctx, outDir, 0o700); err != nil {
		return nil, fmt.Errorf("backup: ensure output dir: %w", err)
	}
	// Sweep stale .partial files older than one hour. A process that
	// crashed mid-CreateBackup leaves one behind; without this sweep
	// the admin accumulates orphans forever and disk fills up.
	// Scope the sweep to THIS workspace/crew slug so a concurrent
	// long-running backup of a sibling tenant whose .partial happens
	// to be >1h old isn't deleted out from under it.
	cleanupSlug := target.Slug
	if opts.Scope == ScopeCrew && len(target.CrewTargets) > 0 {
		cleanupSlug = target.CrewTargets[0].Slug
	}
	cleanupStalePartials(ctx, st, outDir, cleanupSlug, time.Hour)

	progress("copy")
	// 5. Stream the payload tar through zstd and the sealer straight into
	// one temp file (seal_stream.go): peak memory is bounded by the zstd
	// encoder's window, and no plaintext payload ever touches disk — the
	// only staging file is ciphertext, hashed and counted as it is written.
	now := time.Now().UTC()
	sealedFile, err := st.CreateTemp(ctx, "", "crewship-backup-sealed-*")
	if err != nil {
		return nil, fmt.Errorf("backup: create sealed temp: %w", err)
	}
	sealedPath := sealedFile.Name()
	// Cleanup must run even if the request ctx is cancelled — we
	// still need to remove the temp file, otherwise a client
	// disconnect leaks GBs of staging data.
	defer func() { _ = st.Remove(context.Background(), sealedPath) }()

	sealer, err := NewSealWriter(NewThrottledWriter(ctx, sealedFile, opts.DiskThrottle), WriteBundleOptions{
		Recipients: opts.Recipients,
		Passphrase: opts.Passphrase,
		NoEncrypt:  opts.NoEncrypt,
	})
	if err != nil {
		_ = sealedFile.Close()
		return nil, err
	}
	payloadWriter, err := NewTarZstWriterConcurrency(sealer, opts.EncoderConcurrency)
	if err != nil {
		_ = sealedFile.Close()
		return nil, err
	}

	captureCtx, cancelCapture := context.WithCancel(ctx)
	defer cancelCapture()
	ctx = captureCtx
	fenceKeeper := &serviceFenceKeeper{db: db}
	go fenceKeeper.run(ctx, cancelCapture)
	serviceFences, capturedServiceSnapshots, err := captureServiceSnapshots(ctx, db, opts.ServiceSnapshots, payloadWriter, serviceCrews, now, opts.RecoverServiceMaintenance, fenceKeeper.add)
	if err != nil {
		_ = payloadWriter.Close()
		_ = sealedFile.Close()
		return nil, err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, fence := range serviceFences {
			if err := servicelifecycle.EndBackupFence(cleanupCtx, db, fence.crew, fence.token); err != nil {
				if retErr == nil {
					result = nil
					retErr = err
				}
				slog.Error("backup: release service maintenance", "error", err)

			}
		}
	}()
	serviceSnapshotCount := len(capturedServiceSnapshots)
	// 5a. Per-crew live data.
	level := opts.Level
	if !level.Valid() {
		level = DefaultScopeLevel
	}
	envRun := newEnvironmentRun(db, outDir, opts.EnvMode, opts.EnvInline, now, opts.Recipients, opts.Passphrase)
	level = envRun.level(level)
	defer func() {
		if retErr != nil {
			envRun.release()
		}
	}()
	captures := map[string]CrewCapture{}
	for _, crew := range target.CrewTargets {
		if opts.DockerOps != nil && crew.ContainerID != "" {
			capture, err := envRun.collect(ctx, opts.DockerOps, payloadWriter, crew, level, filter.section)
			if err != nil {
				_ = payloadWriter.Close()
				_ = sealedFile.Close()
				return nil, err
			}
			captures[crew.Slug] = capture
			// A crew whose container exists but whose memory tree came
			// back empty is the shape of #1713 recurring — a path that
			// stopped resolving, a mount that stopped being mounted.
			// The manifest will say so honestly either way; this is the
			// breadcrumb for whoever has to work out why.
			if capture.CrewMemoryFiles == 0 {
				slog.Warn("backup: crew has a running container but no memory files were captured",
					"crew", crew.Slug, "path", ContainerCrewPath,
					"crew_files", capture.CrewFiles, "workspace_id", target.ID)
			}
		}
	}

	// 5b. Devcontainer / mise config per crew (crew settings).
	if filter.has(CategoryAgents) {
		if err := WriteDevcontainerSection(payloadWriter, target.CrewTargets, now); err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
	}

	// 5c. DB dump.
	var pageRelease func()
	pageProjectsPath := opts.PageProjectsPath
	if !filter.has(CategoryPages) {
		pageProjectsPath = ""
	}
	if pageProjectsPath != "" && opts.Scope == ScopeWorkspace {
		pageRelease, err = (&pages.ProjectStore{Directory: pageProjectsPath}).Lease(ctx, target.ID, false)
		if err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
		defer pageRelease()
	}
	var dump *DBDump
	switch opts.Scope {
	case ScopeWorkspace:
		dump, err = DumpWorkspace(ctx, db, target.ID)
	case ScopeCrew:
		if len(target.CrewTargets) > 0 {
			dump, err = DumpCrew(ctx, db, target.CrewTargets[0].ID)
		}
	}
	if err != nil {
		_ = payloadWriter.Close()
		_ = sealedFile.Close()
		return nil, err
	}
	// A custom bundle keeps only its categories' tables (plus the anchor
	// rows). Filtered before anything reads the dump, so the row counts,
	// the memory and attachment sections and the page files all follow.
	filter.filterDump(dump)
	pinnedTranscripts, err := pinAgentChatTranscripts(ctx, opts.ConversationRoot, dump, opts.LockTranscripts)
	if err != nil {
		_ = payloadWriter.Close()
		_ = sealedFile.Close()
		return nil, err
	}
	defer pinnedTranscripts.Close()
	chatMissing := pinnedTranscripts.missing
	chatIncomplete, err := pinnedTranscripts.write(ctx, payloadWriter, dump, now)
	if err != nil {
		_ = payloadWriter.Close()
		_ = sealedFile.Close()
		return nil, err
	}
	pinnedTranscripts.Close()

	if dump != nil {
		if err := requireSupportedDumpServiceBackups(dump, capturedServiceSnapshots); err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
		if err := WriteDBSection(payloadWriter, dump, now); err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
	}

	if err := WritePageProjectsSection(ctx, payloadWriter, pageProjectsPath, dump, now); err != nil {
		_ = payloadWriter.Close()
		_ = sealedFile.Close()
		return nil, err
	}
	if pageRelease != nil {
		pageRelease()
	}

	// 5d. Memory-version blobs referenced by the DB dump's
	// memory_versions rows. Must run AFTER the dump is built (it reads
	// dump.Tables["memory_versions"]) and BEFORE the payload tar is
	// closed. See memoryblobs.go for why this section exists at all —
	// memory_versions rode every workspace bundle already; the blob
	// files it points at did not.
	var memoryBlobsResult *MemoryBlobsResult
	if dump != nil && filter.has(CategoryMemory) {
		memoryBlobsResult, err = WriteMemoryBlobsSection(payloadWriter, opts.BlobRoot, dump, now)
		if err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
		if len(memoryBlobsResult.Missing) > 0 {
			// Not fatal — see WriteMemoryBlobsSection doc comment. Still
			// worth a loud breadcrumb: a memory_versions row with no
			// blob on disk is exactly the shape of the bug this section
			// exists to prevent from recurring.
			slog.Warn("backup: memory_versions rows reference blobs missing on disk",
				"count", len(memoryBlobsResult.Missing), "workspace_id", target.ID)
		}
		if memoryBlobsResult.ReferenceOnly > 0 {
			// Persona history rows point at the live PERSONA.md and never
			// had a version-store object. They are not a gap, so they stay
			// out of MemoryBlobsMissing and the Incomplete list.
			slog.Debug("backup: persona versions carried as references without content",
				"count", memoryBlobsResult.ReferenceOnly, "workspace_id", target.ID)
		}
	}
	// 5e. Attachment blobs referenced by the dump's attachments rows and by
	// files attached to artifact versions (which belong to pages) — same
	// ordering constraint as 5d. See attachmentblobs.go.
	var attachmentBlobsResult *AttachmentBlobsResult
	if dump != nil && (filter.has(CategoryAtt) || filter.has(CategoryPages)) {
		attachmentBlobsResult, err = WriteAttachmentBlobsSection(payloadWriter, opts.AttachmentRoot, dump, now)
		if err != nil {
			_ = payloadWriter.Close()
			_ = sealedFile.Close()
			return nil, err
		}
		// Chat attachments ride in their crew's /output section, not in
		// attachment-blobs/. One whose crew's output tree was not captured
		// (no container, a plan without files, a failed copy) is not in the
		// bundle, and must be reported missing rather than dropped in
		// silence (#5588).
		outputCaptured := map[string]bool{}
		for _, crew := range target.CrewTargets {
			if c, ok := captures[crew.Slug]; ok && crewOutputCaptured(c) {
				outputCaptured[crew.ID] = true
			}
		}
		alreadyMissing := map[string]bool{}
		for _, sha := range attachmentBlobsResult.Missing {
			alreadyMissing[sha] = true
		}
		for _, sha := range chatAttachmentsNotCarried(dump, outputCaptured) {
			if !alreadyMissing[sha] {
				attachmentBlobsResult.Missing = append(attachmentBlobsResult.Missing, sha)
			}
		}
		if len(attachmentBlobsResult.Missing) > 0 {
			slog.Warn("backup: attachment rows reference files that are not in the bundle",
				"count", len(attachmentBlobsResult.Missing), "root_unset", attachmentBlobsResult.RootUnset, "workspace_id", target.ID)
		}
	}
	progress("pack")
	if err := payloadWriter.Close(); err != nil {
		_ = sealedFile.Close()
		return nil, fmt.Errorf("backup: close payload tar: %w", err)
	}

	// 6. Flush the sealer. The payload was encrypted as it was written, so
	// "encrypt" only finishes the last age chunk; the size and SHA-256 of
	// the sealed bytes are known without re-reading them. The sealed temp
	// is streamed into the final .partial output in step 8.
	progress("encrypt")
	if err := sealer.Close(); err != nil {
		_ = sealedFile.Close()
		return nil, err
	}
	sha, sealedSize := sealer.Sum(), sealer.Size()
	if err := sealedFile.Close(); err != nil {
		return nil, fmt.Errorf("backup: close sealed temp: %w", err)
	}

	// 7. Build the manifest with derived fields populated. Version and
	// migration-version fields fall back to runtime detection so the
	// resulting manifest is never empty in those slots.
	migrations := opts.SchemaMigrationVersions
	if len(migrations) == 0 {
		// A failed read must never look like a legacy manifest or a
		// complete prefix that would trigger spurious restore replays.
		migrations, err = database.ReadAppliedMigrationVersions(ctx, db)
		if err != nil {
			return nil, fmt.Errorf("backup: read source migration ledger: %w", err)
		}
	}
	contents := buildContents(target, level, captures)
	contents.ChatRunAuditsOmitted = true
	contents.ServiceSnapshots = serviceSnapshotCount
	if memoryBlobsResult != nil {
		contents.MemoryBlobsIncluded = memoryBlobsResult.Included
		contents.MemoryBlobsMissing = len(memoryBlobsResult.Missing)
	}
	if attachmentBlobsResult != nil {
		contents.AttachmentsIncluded = attachmentBlobsResult.Included
		contents.AttachmentsMissing = len(attachmentBlobsResult.Missing)
	}
	contents.Incomplete = buildIncomplete(target, contents, attachmentBlobsResult)
	volumeGaps := (&ExtractedPayload{DBDump: dump}).serviceVolumeGaps()
	contents.Incomplete = append(contents.Incomplete, serviceVolumeSummary(volumeGaps)...)
	contents.Incomplete = append(contents.Incomplete, chatIncomplete...)
	if chatMissing > 0 {
		contents.Incomplete = append(contents.Incomplete, IncompleteItem{Kind: "agent_chat_transcript_missing", Count: chatMissing, Workspace: target.ID, Detail: "Agent chat transcript files were missing or chat storage was not configured"})
	}
	contents.Environments = envRun.summaries()
	contents.Incomplete = append(contents.Incomplete, envRun.incompleteItems()...)
	// #2009: record what the dump actually carries so verify and restore
	// have something to compare the payload against later. Read from dump
	// itself (the exact object WriteDBSection just serialised into the
	// payload), not re-derived — see TableRowCounts's doc comment for what
	// that does and does not guarantee.
	if dump != nil {
		contents.TableRowCounts = tableRowCounts(dump)
		contents.ScopeReconciliation = dump.scope.forTables(dump)
	}
	manifest := &Manifest{
		FormatVersion:           FormatVersion,
		CrewshipVersionAtBackup: DetectCrewshipVersion(opts.CrewshipVersion),
		SchemaMigrationVersions: migrations,
		Scope:                   opts.Scope,
		ScopeLevel:              level,
		CompatibleTargets:       compatibleTargetsFor(opts.Scope),
		CreatedAt:               now,
		CreatedBy:               opts.Actor,
		SourceInstance:          currentInstance(),
		Contents:                contents,
		Checksums:               Checksums{PayloadSHA256: sha},
	}
	if filter != nil {
		manifest.Kind = KindCustom
		manifest.Categories = filter.sorted()
	}
	switch {
	case opts.NoEncrypt:
		manifest.Encryption = Encryption{Enabled: false}
	case len(opts.Recipients) > 0:
		manifest.Encryption = Encryption{Enabled: true, Algorithm: EncryptionAlgorithm}
		for _, r := range opts.Recipients {
			manifest.Encryption.Recipients = append(manifest.Encryption.Recipients, recipientString(r))
		}
	case opts.Passphrase != "":
		manifest.Encryption = Encryption{Enabled: true, Algorithm: EncryptionAlgorithm, KeyDerivation: "scrypt"}
	}

	progress("write")
	// 8. Stream the outer bundle into .partial and atomic-rename.
	fname := BundleFileName(opts.Scope, target.Slug, now)
	if opts.Scope == ScopeCrew && len(target.CrewTargets) > 0 {
		fname = BundleFileName(opts.Scope, target.CrewTargets[0].Slug, now)
	}
	finalPath := filepath.Join(outDir, fname)
	partialPath := finalPath + ".partial"
	outFile, err := st.Create(ctx, partialPath, 0o600)
	if err != nil {
		return nil, fmt.Errorf("backup: open partial: %w", err)
	}
	sealedIn, err := st.Open(ctx, sealedPath)
	if err != nil {
		_ = outFile.Close()
		_ = st.Remove(context.Background(), partialPath)
		return nil, fmt.Errorf("backup: reopen sealed: %w", err)
	}
	err = WriteBundleStream(NewThrottledWriter(ctx, outFile, opts.DiskThrottle), manifest, sealedIn, sealedSize)
	_ = sealedIn.Close()
	if cerr := outFile.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = st.Remove(context.Background(), partialPath)
		return nil, err
	}
	info, err := st.Stat(ctx, partialPath)
	if err != nil {
		_ = st.Remove(context.Background(), partialPath)
		return nil, fmt.Errorf("backup: stat partial: %w", err)
	}
	if err := publishServiceSnapshotBundle(ctx, db, serviceFences, func() error { return st.Rename(ctx, partialPath, finalPath) }); err != nil {
		_ = st.Remove(context.Background(), partialPath)
		return nil, fmt.Errorf("backup: rename final bundle: %w", err)
	}
	if err := envRun.commit(ctx, finalPath); err != nil {
		// The bundle is written; its layers stay under the pending ref,
		// which protects them for a day. Loud, not fatal.
		slog.Warn("backup: could not record which environment layers the bundle needs", "path", finalPath, "error", err)
	}

	return &CreateResult{
		volumeGaps: volumeGaps,
		Path:       finalPath,
		Size:       info.Size(),
		SHA256:     manifest.Checksums.PayloadSHA256,
		Manifest:   manifest,
		// From the manifest's own contents rather than the local, so
		// the two cannot disagree by construction.
		MissingContainerCrews: contents.MissingContainerCrews,
	}, nil
}

// compatibleTargetsFor returns the Target set recorded in the
// manifest's compatible_targets slice. Crew bundles are only
// same-instance (FK / skills references); workspace and instance are
// any-instance.
func compatibleTargetsFor(s Scope) []Target {
	switch s {
	case ScopeCrew:
		return []Target{TargetSameInstance}
	default:
		return []Target{TargetAnyInstance}
	}
}

// buildContents assembles the manifest's Contents summary from what
// CollectCrew reported writing, keyed by crew slug.
//
// It used to predict instead: every per-section flag was set from
// `c.ContainerID != ""`, so the manifest described the bundle the
// collector was supposed to have produced rather than the one it did.
// That is how #1713 stayed invisible for as long as it did — the
// collector was reading /output and calling it memory, and the manifest
// dutifully reported memory_included: true on every bundle. A predicted
// flag cannot notice a wrong path; an observed one cannot miss it.
//
// The prediction was also load-bearing in the other direction: the
// restore docker phase gates on these flags, so a false positive turns
// into a hard "crew has filesystem data but is not provisioned" failure
// for a crew that has no data at all.
//
// Crews with no capture entry (no container, or docker ops absent) get
// zeroes, which is what a crew with nothing on disk should report.
func buildContents(t *WorkspaceTarget, level ScopeLevel, captures map[string]CrewCapture) Contents {
	contents := Contents{
		Workspace: &WorkspaceSummary{
			ID:   t.ID,
			Slug: t.Slug,
			Name: t.Name,
		},
	}
	for _, c := range t.CrewTargets {
		capture := captures[c.Slug]
		summary := CrewSummary{
			ID:                         c.ID,
			Slug:                       c.Slug,
			Name:                       c.Name,
			RuntimeImage:               c.RuntimeImage,
			BaseImageDigest:            c.BaseImageDigest,
			CachedImageDigest:          c.CachedImageDigest,
			ConfigHash:                 c.ConfigHash,
			DevcontainerConfigIncluded: c.DevcontainerConfig != "",
			MiseConfigIncluded:         c.MiseConfig != "",
			WorkspaceIncluded:          capture.WorkspaceFiles > 0,
			MemoryIncluded:             capture.CrewMemoryFiles > 0,
			CrewFilesIncluded:          capture.CrewFiles > 0,
			OutputIncluded:             capture.OutputFiles > 0,
			VolumesIncluded:            capture.Volumes(),
			SystemIncluded:             capture.VarLibFiles > 0,
			AgentCount:                 c.AgentCount,
			ContainerMissing:           c.ContainerMissing,
			FailedSections:             capture.FailedSections,
		}
		contents.Crews = append(contents.Crews, summary)
		if c.ContainerMissing {
			contents.MissingContainerCrews = append(contents.MissingContainerCrews, c.Slug)
		}
	}
	return contents
}

// buildIncomplete derives the manifest's Incomplete list from the same
// observations the per-kind counters were set from, so the two never
// disagree: one item for missing attachment files, one for missing memory
// blobs, one per provisioned crew whose container was not read.
func buildIncomplete(t *WorkspaceTarget, c Contents, att *AttachmentBlobsResult) []IncompleteItem {
	var out []IncompleteItem
	if item := attachmentIncomplete(att, t.ID); item != nil {
		out = append(out, *item)
	}
	if c.MemoryBlobsMissing > 0 {
		out = append(out, IncompleteItem{
			Kind:      IncompleteMemoryBlobMissing,
			Detail:    fmt.Sprintf("%d memory version(s) had no content file in the version store; their history rows are in the bundle without content", c.MemoryBlobsMissing),
			Count:     c.MemoryBlobsMissing,
			Workspace: t.ID,
		})
	}
	for _, crew := range c.Crews {
		if len(crew.FailedSections) == 0 {
			continue
		}
		out = append(out, IncompleteItem{
			Kind:      IncompleteCrewSectionFailed,
			Detail:    fmt.Sprintf("crew %s: Docker could not copy %s; the crew's other files are in the bundle", crew.Slug, strings.Join(crew.FailedSections, "; ")),
			Count:     len(crew.FailedSections),
			Workspace: t.ID,
		})
	}
	for _, slug := range c.MissingContainerCrews {
		out = append(out, IncompleteItem{
			Kind:      IncompleteContainerMissing,
			Detail:    missingContainerDetail(t, slug, false),
			Count:     1,
			Workspace: t.ID,
		})
	}
	return out
}

// rewriteWorkspaceSlug updates the single workspace row in the dump so
// a restore with --as-workspace <slug> lands under the new identity.
// It does NOT change the workspace ID (primary key) — callers that
// want a new ID regenerate one before insert. We only change the slug

// missingContainerDetail is the sentence of a container_missing gap: what is
// not in the bundle, why, and what can be done. It never claims that the
// container itself is lost. An instance bundle copies the crew's /workspace,
// /output and /crew folders from the server's own storage, so there what lives
// inside the container is missing, and what that copy does not keep (treeLosses).
func missingContainerDetail(t *WorkspaceTarget, slug string, instance bool) string {
	crew := "crew " + slug
	if instance {
		crew += " in " + t.Slug
	}
	lost := "none of the files in its container are in the bundle"
	if instance {
		lost = "its /workspace, /output and /crew folders are in the bundle, copied from the server's storage without their symbolic links and without the executable permission of scripts; files kept only inside the container (home folder, installed tools, system files) are not"
	}
	for _, c := range t.CrewTargets {
		if c.Slug == slug && c.RunUnknown && c.CachedImageDigest == "" {
			lost += ". The record of the crew's runs could not be read, so it is not known whether it ever had a container"
		}
	}
	switch {
	case t.AppleContainers && instance:
		return crew + " runs in Apple containers, which backups cannot read: " + lost
	case t.AppleContainers:
		return crew + " runs in Apple containers, which backups cannot read: " + lost + ". An instance backup holds the crew's /workspace, /output and /crew folders"
	case t.NoContainerRuntime:
		return crew + ": the backup had no access to Docker or Podman, so " + lost + ". Start Crewship with Docker or Podman running and without --no-docker, then back up again"
	}
	return crew + ": its container was not found when the backup ran, so " + lost + ". If it was removed, start the crew (crewship crew start " + slug + ") before the next backup"
}

// reconcileCrewContainers clears ContainerID on every crew whose container
// is not on the daemon, and marks provisioned crews whose container vanished
// (ContainerMissing) — see CreateBackup step 2. With a nil ops (the server
// runs without a container runtime, for example with --no-docker)
// no container can be read, so every provisioned crew is missing its files.
func reconcileCrewContainers(ctx context.Context, ops DockerOps, target *WorkspaceTarget) error {
	if ops == nil {
		target.NoContainerRuntime = true
		for i := range target.CrewTargets {
			c := &target.CrewTargets[i]
			if !c.provisioned() {
				continue
			}
			c.ContainerMissing = true
			slog.Warn("backup: no access to the container runtime; the files in this crew's container are not in the bundle",
				"crew", c.Slug, "workspace_id", target.ID)
		}
		return nil
	}
	for i := range target.CrewTargets {
		c := &target.CrewTargets[i]
		if c.ContainerID == "" {
			// No name to look for (no CrewContainerName wired): the files of
			// a provisioned crew are still not in the bundle.
			c.ContainerMissing = c.provisioned()
			continue
		}
		exists, exErr := ops.ContainerExists(ctx, c.ContainerID)
		if exErr != nil {
			// Daemon hiccup / permission error — fail loudly. The
			// previous behaviour silently zeroed ContainerID and
			// kept going, which produced "successful" bundles
			// where every crew's filesystem was missing — much
			// worse than a clear backup error the operator can
			// retry. Only the definite-absent case (exists=false
			// below) skips the section.
			return fmt.Errorf("backup: probe container %s for crew %s: %w", c.ContainerID, c.Slug, exErr)
		}
		if !exists {
			// cached_image is what the provisioning flow sets on a
			// crew whose container was actually built, and a completed
			// run is the sign for a crew on a ready-made image. Either
			// separates "container vanished" (a provisioned
			// crew whose files are now MISSING from this bundle) from
			// "never provisioned" (a DB-only crew, nothing missing).
			// The first is recorded on the result and the manifest —
			// an incomplete export must not read as a complete one
			// (#2612); the second is a normal state and is not.
			if c.provisioned() {
				c.ContainerMissing = true
				slog.Warn("backup: crew's container is gone from the daemon; bundle carries DB rows only",
					"crew", c.Slug, "container", c.ContainerID, "workspace_id", target.ID)
			} else {
				slog.Info("backup: crew was never provisioned; backing up DB rows only",
					"crew", c.Slug, "workspace_id", target.ID)
			}
			c.ContainerID = ""
		}
	}
	return nil
}

// pinCrewImageDigests records, per crew, the digest of the runtime image the
// daemon holds now, so a later restore check can tell an archive built on an
// older image. Best effort: a daemon without the capability, or an image that
// is not local, leaves the digest empty and the check says nothing.
func pinCrewImageDigests(ctx context.Context, ops DockerOps, target *WorkspaceTarget) {
	d, ok := ops.(ImageDigester)
	if !ok {
		return
	}
	for i := range target.CrewTargets {
		c := &target.CrewTargets[i]
		if c.RuntimeImage == "" || c.BaseImageDigest != "" {
			continue
		}
		if dig, err := d.ImageDigest(ctx, c.RuntimeImage); err == nil {
			c.BaseImageDigest = dig
		}
	}
}
