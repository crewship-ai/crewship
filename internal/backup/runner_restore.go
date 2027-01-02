package backup

// RestoreOptions / RestoreResult / RestoreBackup and the slug/ID
// rewriting helpers plus replayVerifiedBackfills. Split from runner.go
// so the restore-side flow (open bundle → verify checksum → decrypt
// → extract payload → rewrite IDs → apply DB dump → replay schema
// backfills → docker phase) is self-contained.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/pages"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/blobhold"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
)

// RestoreOptions collects the parameters for RestoreBackup.
type RestoreOptions struct {
	postponed bool // see RestoreTargetSpec

	Path        string
	Passphrase  string
	Identities  []age.Identity
	AsWorkspace string // optional slug override for workspace scope
	AsCrew      string // optional slug override for crew scope
	// FilesOnly restores ONLY the per-crew container filesystem state,
	// into the crews of the workspace named by ResumeWorkspaceID. The DB
	// dump is not applied.
	//
	// It exists because disaster recovery genuinely takes three steps and
	// only ever had two that worked (#1716). A --as-workspace / --as-crew
	// restore forks the bundle's rows under a new identity but cannot
	// land container state — the crews it just created have no containers
	// yet. The operator provisions them, and then needs a way to say
	// "now land the files into what I just provisioned". Re-running the
	// full restore cannot do that: it would re-insert the bundle's rows
	// under their ORIGINAL ids, into a workspace that already holds
	// remapped copies of all of them.
	//
	// Authorised by provenance, not by a flag: the resume is permitted
	// only for a workspace that backup_restore_origins records as having
	// been forked from THIS bundle (matched on payload digest). See
	// origins.go.
	FilesOnly bool
	// ResumeWorkspaceID is the caller's current workspace, used to look
	// up the provenance that authorises a FilesOnly restore and to
	// resolve the bundle's crew slugs onto this instance's crew rows.
	ResumeWorkspaceID string
	// OnDatabaseCommit refreshes live consumers of restored rows before
	// any post-commit work can fail. Dry runs and files-only restores skip it.
	OnDatabaseCommit func(context.Context)
	Actor            Actor
	DockerOps        DockerOps
	ContainerFor     func(id, slug string) string // map crew (id, slug) -> container ID
	// DryRun, when true, runs every validation (checksum, schema-skew,
	// decrypt, payload walk) but commits no DB writes and performs no
	// docker CopyTo. RestoreResult reports what WOULD have happened.
	DryRun bool
	// Replace, when true, deletes every existing workspace-scoped row
	// on the target whose workspace matches the bundle by either id or
	// slug BEFORE the INSERT pass. This is the canonical
	// disaster-recovery path: a post-`dev.sh nuke` bootstrap
	// regenerates the workspace CUID with the same slug, and a normal
	// restore would either no-op (id collision against fresh empty row)
	// or fail UNIQUE(slug). --replace clears the conflicting target
	// state so the bundle lands with its original IDs intact.
	//
	// Mutually exclusive with AsWorkspace / AsCrew — those flags exist
	// to FORK the workspace under a new slug; --replace exists to
	// REASSERT the bundle's identity over whatever the target has.
	Replace bool
	// DiscardWorkbooks acknowledges that Replace destroys the target
	// workspace's experimental workbooks. Their target-only history may not
	// appear in the incoming bundle; Replace refuses a target holding any workbook
	// (ErrWorkbookTargetReplacement) and names the workbook Pages.
	DiscardWorkbooks bool
	// InstanceAdmin says that the actor administers this whole server. Only
	// they may confirm that people in the bundle are accounts here, by passing
	// the code from PeopleUnconfirmedError in ConfirmPeople. OnPeopleConfirmed
	// records it in the restore's own transaction.
	InstanceAdmin     bool
	ConfirmPeople     string
	OnPeopleConfirmed func(context.Context, *sql.Tx, []PersonMatch) error
	// Logger, if set, receives human-readable progress/warning
	// messages (e.g. "docker phase skipped …"). The CLI wires this
	// into stderr; the REST handler can log to slog.
	Logger func(string)
	// Storage overrides file-system operations used while reading the
	// bundle. Nil uses LocalStorageOps (see CreateOptions.Storage for
	// the rationale).
	Storage StorageOps
	// BlobRoot is the content-addressed memory-version blob directory
	// on THIS (target) instance — {MemoryRoot}/versions. When set and
	// the bundle carries a memory-blobs section, RestoreBackup writes
	// each blob under blobRoot (idempotent — existing content-addressed
	// files are left alone) AND rewrites every restored memory_versions
	// row's payload_ref to point at blobRoot instead of whatever
	// absolute path the SOURCE instance recorded. That rewrite matters
	// even when restoring onto "the same host": payload_ref is an
	// absolute filesystem path baked in at write time
	// (internal/memory/versions.go RecordVersion), so leaving it
	// untouched would restore rows pointing at a path this instance
	// never had. Empty skips both steps — matches CreateOptions.BlobRoot's
	// "empty disables" convention.
	BlobRoot         string
	PageProjectsPath string
	// AttachmentRoot is the storage root on THIS (target) instance that
	// attachment blobs are written back under, at attachments/<target
	// workspace id>/<sha[:2]>/<sha> — the TARGET id, so a forked restore's
	// rows (whose workspace_id RemapIDs regenerated) find their files. Empty
	// lands no attachment files; the report then counts them as missing.
	AttachmentRoot string
	// ConversationRoot is the host storage base containing conversations/*.jsonl.
	ConversationRoot string
	// LockTranscripts fences live JSONL writers before acquiring a DB transaction.
	LockTranscripts func(context.Context) (func(), error)
	// EnvironmentStore is an extra place complete-environment layers are
	// read from, after the bundle's inline blobs and the store beside the
	// bundle file (e.g. layers an off-site download fetched elsewhere).
	EnvironmentStore          *EnvironmentStore
	ServiceSnapshots          ServiceSnapshotRuntime
	RecoverServiceMaintenance bool
	// AllowPlaintextLegacy accepts a bundle whose manifest says its payload
	// is not encrypted even though the caller supplied a passphrase or an
	// identity. No release writes such a bundle (create refuses
	// --no-encrypt), and the manifest is not protected by the key, so a
	// plaintext manifest next to a supplied key is refused by default: it is
	// the shape of a bundle someone stripped of its encryption. Only a
	// caller that knows it holds a legacy development bundle sets this.
	AllowPlaintextLegacy bool
}

// RestoreResult summarises what was restored.
type RestoreResult struct {
	// ArtifactsKept counts artifacts of the bundle that are here today. Nothing
	// was added to them.
	ArtifactsKept int
	// StayInTrash counts what of the bundle is in the trash here and stays there.
	StayInTrash int
	// ArtifactsRenamed are the new names of returning artifacts whose name
	// another artifact has now.
	ArtifactsRenamed []string
	// Changes lists what of the bundle does not come back as it was. A dry run
	// says what it would be.
	Changes []RestoreChange
	// CrewFiles says for each crew which files were added, or would be.
	CrewFiles []CrewFiles
	// RowsHere counts, per table, bundle rows that this server has already. They
	// stay as they are today and are no loss.
	RowsHere map[string]int

	// PeopleToConfirm is set by a dry run for an instance administrator: whom
	// the restore takes for an account here once ConfirmPeople is given back.
	PeopleToConfirm []PersonMatch
	ConfirmPeople   string

	// Environments reports each crew's complete environment: restored,
	// rebuilt (architecture or missing layers: data back, environment
	// rebuilt from the crew image) or skipped, with the reason and what
	// was not carried over for safety. On a dry run: what would happen.
	Environments        []EnvironmentOutcome
	Manifest            *Manifest
	RestoredWs          string
	RestoredWorkspaceID string // new CUID when --as-workspace remapped IDs
	CrewsCount          int
	// CrewsRestored counts crews whose CONTAINER STATE actually landed,
	// which is not the same number as CrewsCount — that one reports what
	// the bundle describes. A restore can walk every crew and write to
	// none of them (no container resolved, no provenance covering it),
	// and reporting the bundle's count for that is how a no-op reads as
	// a success.
	CrewsRestored      int
	RowsInserted       int
	DockerPhaseSkipped bool
	// DroppedCrewFilesystems carries the slugs of crews whose bundle
	// section included filesystem data (workspace / memory / system
	// paths) that this restore did NOT land — typically because the
	// caller supplied --as-workspace or --as-crew, which forces a
	// docker-phase skip to avoid clobbering the source's still-live
	// containers. Empty for a clean full-fidelity restore; non-empty
	// means an admin should treat the operation as DB-rows-only and
	// either provision matching crews then re-run restore without the
	// rewrite flag, or accept the loss explicitly.
	//
	// Surfacing this as structured state (vs the Logger-callback path
	// only) is on purpose — when an API handler passes a nil Logger
	// the old path silently dropped data.
	DroppedCrewFilesystems []string
	// SecurityLevelClamped counts credentials rows whose bundle-supplied
	// security_level was not a tier keeper's table defines, and which
	// were therefore written at the strictest tier instead (#1603). On a
	// dry run this is what WOULD be clamped.
	//
	// Structured for the same reason DroppedCrewFilesystems is: the
	// admin who has to go and re-tier those credentials cannot do it
	// from a log line the API handler never printed.
	SecurityLevelClamped int
	// SecurityLevelClamps is a bounded sample of the above, with the
	// credential id, its name, and the value the bundle carried.
	SecurityLevelClamps []SecurityLevelClamp
	// ColumnsDropped counts the values this restore discarded because the
	// bundle named a column the target schema does not have (#2034). On a
	// dry run it is what WOULD be discarded.
	//
	// Structured, and not only a log line, for the same reason
	// DroppedCrewFilesystems is: this is schema skew, the operator is the
	// only one who can judge whether the missing column mattered, and a
	// restore that has already committed cannot tell them later.
	ColumnsDropped int
	// DroppedColumns names them — table, column, and how many rows carried
	// it. Bounded; ColumnsDropped stays exact.
	DroppedColumns []DroppedColumn
	// IssueCountersMigrated counts issue_counters rows this restore
	// translated from a pre-#1797 {crew_id, next_number} shape into the
	// current {workspace_id, prefix, next_number} shape instead of losing
	// them to ColumnsDropped (#2034). On a dry run this is what WOULD be
	// migrated. Zero for a bundle that already carries the current shape.
	IssueCountersMigrated int
	// JournalEntriesResigned / JournalCheckpointsResigned count the journal
	// rows a FORKED restore (--as-workspace / --as-crew) had to re-sign,
	// because RemapIDs rewrote the ids their hash chain commits to (#2226).
	// Zero for a plain restore, which remaps nothing and leaves the chain
	// exactly as the bundle carried it.
	//
	// Structured rather than log-only for the reason DroppedCrewFilesystems
	// is: a re-signed chain attests to THIS instance and no longer links
	// back to the source, and that is a fact the operator has to be handed
	// at the moment it happens.
	JournalEntriesResigned     int
	JournalCheckpointsResigned int
	// CapabilityTokensReminted counts, per table, the capability-token
	// rows a FORKED restore (--as-workspace / --as-crew) re-keyed
	// (#2274): workspace_invitations, port_exposures, pipeline_webhooks,
	// page_public_tokens, page_webhooks. A fork does not inherit live
	// capabilities — every secret that worked against the source keeps
	// working only against the source — and each re-keyed row is a
	// capability the fork's admin must re-issue (re-send the invitation,
	// rotate the webhook, re-request the exposure/public link). Zero on
	// a plain restore and on a fork whose bundle carried none of these
	// rows. Structured rather than log-only so an API caller with no
	// Logger still receives it.
	CapabilityTokensReminted map[string]int
	// PayloadRowCountMismatches lists every table whose decrypted payload
	// row count does not match Manifest.Contents.TableRowCounts (#2009) —
	// the same comparison Verify makes, run here because restore already
	// has the decrypted dump for other reasons and an encrypted bundle
	// never reaches Verify's version of this check at all. Empty when the
	// manifest carries no recorded counts (bundle predates #2009) or when
	// every table agrees. Reported, not refused: a divergence here means
	// the bundle is not what its own manifest claims, which the operator
	// needs to know about but which restoring anyway (with that caveat)
	// may still be the right call in a DR scenario.
	PayloadRowCountMismatches []TableRowCountMismatch
	// RowsInsertedShortfalls lists every table where fewer rows landed on
	// the committed path (RestoreStats.RowsInsertedByTable) than the
	// manifest recorded at create time (#2009). Unlike
	// PayloadRowCountMismatches this is about the TARGET, not the bundle:
	// the payload can be complete and a table still come up short here —
	// a schema-skew column drop (#2034), a PK collision INSERT OR IGNORE
	// swallowed, a table the target schema lacks entirely. Those each have
	// their own more specific report (ColumnsDropped, the no-op-restore
	// error); this is the summary that catches whatever they don't. Empty
	// on a dry run (nothing was inserted to compare) and on a bundle with
	// no recorded counts. Never names "skills", and never counts a
	// by-email-reconciled user row as short — see expectedInsertCounts's
	// doc comment for why those two are excluded rather than reported.
	RowsInsertedShortfalls []TableRowCountMismatch
	// AttachmentsRestored counts attachment blobs this restore wrote (or,
	// on a dry run, would write); AttachmentsAlreadyPresent those whose
	// identical file was already on the target; AttachmentsMissing the
	// attachment rows' distinct blobs the bundle did not carry, so their
	// downloads will 404; AttachmentsConflicts blobs whose path on the
	// target already held DIFFERENT bytes — never overwritten, reported.
	AttachmentsRestored       int
	AttachmentsAlreadyPresent int
	AttachmentsMissing        int
	AttachmentsConflicts      int
	// Incomplete lists what this restore could not land: the gaps the
	// bundle's manifest already recorded, plus what the restore itself
	// found (attachment blobs absent from the bundle or in conflict, and
	// entries the payload extraction left out, such as absolute links in a
	// crew's /output or /crew: kind link_skipped).
	Incomplete []IncompleteItem
	// UsersCreated counts the bundle users this restore created on the
	// target; each is an identity that can sign in here. Users already on
	// the target (by id or email) keep their own rows and are not counted.
	// InstanceRolesDropped counts those created users whose bundle row
	// carried an instance role: a workspace or crew bundle never grants
	// instance authority, so the role was written empty. Zero on a dry run.
	UsersCreated         int
	InstanceRolesDropped int
	// RevokedRowsKept counts, per table, bundle rows this restore did not
	// land because the target holds a deleted (revoked) row with the same
	// id: a webhook, credential, grant, invitation or public link revoked
	// here after the bundle was taken stays revoked. A member this instance
	// has removed (and not added back) stays removed: their workspace_members and
	// crew_members rows (and rows hanging off the member row) are counted
	// here too. These rows are not counted again in RowsInsertedShortfalls.
	// Nil on a dry run.
	RevokedRowsKept map[string]int
	// LinksOfDeletedKeys: see RestoreStats. Changes names the credentials.
	LinksOfDeletedKeys int
	// RightsNotRestored counts, per table, the bundle's memberships and grants,
	// which a restore never brings back; InvitationsWaiting is how many people
	// were invited instead. Neither is a shortfall. Empty on a dry run.
	RightsNotRestored  map[string]int
	InvitationsWaiting int
	// SwitchedOff counts schedules, webhooks and automations that arrived
	// switched off.
	SwitchedOff int
	// WorkEnded counts runs, missions and queued work of the bundle that are not
	// continued.
	WorkEnded int
	// EnvironmentRebuilds names the restored crews whose recorded
	// environment image this restore did not land and the target does not
	// have. They were restored and marked to rebuild their environment on
	// their next start, which may resolve newer dependencies.
	EnvironmentRebuilds []string
	// MigrationReplays lists the file migrations this restore re-applied,
	// limited to the restored workspaces, because the target had run them
	// and the bundle was taken before them (database.RestoreReplayFor). On
	// a dry run: the ones it would re-apply.
	MigrationReplays []int
	// AddressesKeptOut names the short addresses this restore did not bring
	// back: a copy under a new name takes none, and one that another
	// workspace uses now stays there.
	AddressesKeptOut []string
}

// warnSecurityLevelClamps emits the operator-facing warning for a restore
// that had to rewrite credential tiers. Shared by the dry-run and the
// committed path so the two cannot describe the same bundle differently.
func warnSecurityLevelClamps(logger func(string), clamps []SecurityLevelClamp, total int, dryRun bool) {
	if total == 0 || logger == nil {
		return
	}
	verb := "clamped to"
	if dryRun {
		verb = "would be clamped to"
	}
	strictest := strictestSecurityLevel()
	details := make([]string, 0, len(clamps))
	for _, c := range clamps {
		label := c.CredentialID
		if c.Name != "" {
			label = fmt.Sprintf("%s (%s)", c.Name, c.CredentialID)
		}
		details = append(details, fmt.Sprintf("%s: %s", label, c.From))
	}
	more := ""
	if total > len(clamps) {
		more = fmt.Sprintf(" (+%d more)", total-len(clamps))
	}
	logger(fmt.Sprintf(
		"WARNING: %d restored credential(s) carried a security_level outside the tier table and %s %s, the strictest tier — re-set each one deliberately with `crewship credential update <name> --security-level N`: %s%s",
		total, verb, strictest.Label(), strings.Join(details, "; "), more))
}

// RestoreBackup applies a bundle to the target DB + docker engine. It
// does NOT recreate containers — the caller must provision them via
// the usual devcontainer path before calling this function, so the
// mount points exist and CopyTo has somewhere to land.
//
// In MVP this is gated to workspace / crew scope; instance scope is
// rejected up-front because it requires cross-workspace orchestration
// that lives outside this package.
func RestoreBackup(ctx context.Context, db *sql.DB, opts RestoreOptions) (result *RestoreResult, retErr error) {
	ctx, release, limitErr := BeginRestoreRead(ctx)
	if limitErr != nil {
		return nil, limitErr
	}
	defer release()
	operationCtx := ctx
	defer func() {
		if retErr == nil {
			retErr = restoreOperationError(operationCtx)
		}
	}()

	if opts.Actor.UserID == "" {
		return nil, fmt.Errorf("backup: RestoreOptions.Actor.UserID required")
	}
	if err := RequireAdmin(opts.Actor.Role); err != nil {
		return nil, err
	}
	if opts.Path == "" {
		return nil, fmt.Errorf("backup: RestoreOptions.Path required")
	}
	st := resolveStorage(opts.Storage)

	// Manifest metadata captured as the restore progresses, so the
	// webhook can report scope/workspace even on failure paths that
	// abort before `result` is populated. Updated right after
	// ReadBundleStream parses the manifest below.
	var (
		manifestScope       string
		manifestWorkspaceID string
	)
	// Observability: classify outcome regardless of return path. Do NOT
	// observe a DryRun — it is not a "real" restore and would skew the
	// restored_total counter.
	defer func() {
		if retErr == nil {
			retErr = restoreOperationError(operationCtx)
		}
		if opts.DryRun {
			return
		}
		ObserveRestore(retErr)
		cfg := WebhookConfigFromEnv()
		event := "backup.restored"
		errStr := ""
		scope := manifestScope
		workspaceID := manifestWorkspaceID
		if result != nil && result.Manifest != nil {
			scope = string(result.Manifest.Scope)
			if ws := result.Manifest.Contents.Workspace; ws != nil {
				workspaceID = ws.ID
			}
		}
		// result.RestoredWorkspaceID takes precedence when the admin
		// used --as-workspace — that's the NEW id after RemapIDs, not
		// the one the bundle carried.
		if result != nil && result.RestoredWorkspaceID != "" {
			workspaceID = result.RestoredWorkspaceID
		}
		if retErr != nil {
			event = "backup.failed"
			errStr = retErr.Error()
		}
		SendEventAsync(cfg, WebhookEvent{
			Event:       event,
			Timestamp:   time.Now().UTC(),
			WorkspaceID: workspaceID,
			Scope:       scope,
			Path:        opts.Path,
			Error:       errStr,
		}, nil)
	}()

	f, err := st.Open(ctx, opts.Path)
	if err != nil {
		return nil, fmt.Errorf("backup: open bundle: %w", err)
	}
	defer func() { _ = f.Close() }()

	manifest, sealedReader, closeBundle, err := ReadBundleStream(f, ctx)
	if err != nil {
		return nil, WithConvertHint(opts.Path, manifest, err)
	}
	defer func() {
		if closeBundle != nil {
			_ = closeBundle()
		}
	}()
	// Capture manifest metadata so the deferred webhook above can
	// still emit scope + workspace on failure paths that never reach
	// a successful `result`.
	manifestScope = string(manifest.Scope)
	if ws := manifest.Contents.Workspace; ws != nil {
		manifestWorkspaceID = ws.ID
	}
	// Where the bundle may land — scope against target, a custom bundle
	// never replacing, a new name that is a free slug — is one rule shared
	// with the restore checks (restore_target.go), applied before anything
	// is read or rewritten.
	// A plaintext manifest next to a supplied key is refused before anything
	// else is read: see checkPlaintextBundle.
	if err := checkPlaintextBundle(manifest, opts); err != nil {
		return nil, err
	}
	spec, err := TargetFromOptions(opts)
	if err != nil {
		return nil, err
	}
	spec.WorkspaceByID, spec.postponed = DBWorkspaceByID(db), opts.postponed
	if _, err := ValidateRestoreTarget(ctx, manifest, spec, DBSlugLookup(db)); err != nil {
		return nil, err
	}

	// Schema skew detection. The bundle records which DB migrations
	// had been applied on the source; the target might be newer (OK —
	// migrations are additive), or older (NOT OK — missing columns
	// would silently drop on INSERT because RestoreDumpTx skips
	// unknown columns). Fail loudly rather than silently corrupting
	// a restore.
	//
	// One rule decides (checkRestoreSchema, shared with the restore checks):
	// superseded versions count as applied when their adopting migration is,
	// and a post-deployment migration still running here is named as such.
	// The ledger is read with its errors: a failed read is not "nothing
	// missing", and the same list selects the scoped replays below.
	var targetApplied []int
	if len(manifest.SchemaMigrationVersions) > 0 {
		applied, err := database.ReadAppliedMigrationVersions(ctx, db)
		if err != nil {
			return nil, fmt.Errorf("backup: read this server's migration ledger: %w", err)
		}
		if err := checkRestoreSchema(manifest.SchemaMigrationVersions, applied, manifest.CrewshipVersionAtBackup); err != nil {
			return nil, err
		}
		targetApplied = applied
	}

	// Wrap the sealed stream with a hashing reader so we can verify
	// the payload SHA-256 recorded in the manifest as we consume. The
	// verification happens at the end of extraction — a mismatch
	// surfaces as ErrInvalidChecksum and the caller must abort.
	hashed := NewHashingReader(sealedReader)

	// Decrypt payload if needed. The hasher sits on the SEALED bytes
	// (outside encryption) because that's what the writer hashed.
	var effectivePayload io.Reader = hashed
	if manifest.Encryption.Enabled {
		switch {
		case opts.Passphrase != "":
			r, err := DecryptStreamPassphrase(hashed, opts.Passphrase)
			if err != nil {
				return nil, err
			}
			effectivePayload = r
		case len(opts.Identities) > 0:
			r, err := DecryptStream(hashed, opts.Identities...)
			if err != nil {
				return nil, err
			}
			effectivePayload = r
		default:
			return nil, fmt.Errorf("backup: bundle is encrypted; supply Passphrase or Identities")
		}
	}

	// Extract sections. ExtractPayload consumes until EOF, which means
	// the hasher sees every sealed byte and can produce a final sum.
	// Large per-crew sections live in temp files owned by the returned
	// ExtractedPayload — Close must fire on every exit path to clean
	// them up.
	extracted, err := ExtractPayload(ctx, effectivePayload, filepath.Dir(opts.Path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = extracted.Close() }()
	var payloadTableRowCounts map[string]int
	// Refuse unqualified scope transformation or history collision before any
	// destination admission, replacement, service import or database write.
	if !opts.FilesOnly {
		// The payload must be the workspace the manifest (which the caller
		// was authorized against) names, before any rewrite touches it and
		// on a dry run too.
		if err := checkPayloadWorkspaceAnchor(manifest, extracted.DBDump); err != nil {
			return nil, err
		}
		if err := checkPayloadParentAnchor(ctx, db, manifest, extracted.DBDump, opts.AsWorkspace != "" || opts.AsCrew != ""); err != nil {
			return nil, err
		}
		if err := validateChatDocuments(extracted.DBDump); err != nil {
			return nil, err
		}
		if err := validateWaitpointIdentities(extracted.DBDump); err != nil {
			return nil, err
		}
		if opts.AsWorkspace != "" || opts.AsCrew != "" {
			if err := rejectMooringCollaborationRemap(extracted.DBDump); err != nil {
				return nil, err
			}
		}
		if !opts.postponed {
			// What the manifest promised is compared with the whole payload.
			payloadTableRowCounts = tableRowCounts(extracted.DBDump)
			if extracted.kept, err = keepTodaysArtifacts(ctx, db, extracted.DBDump); err != nil {
				return nil, err
			}
		}
	}

	if err := runAdmissionBundlePreflight(ctx, db, extracted.DBDump, manifest.SchemaMigrationVersions, opts.ResumeWorkspaceID); err != nil {
		return nil, err
	}
	// Apply the same pure privacy preflight before dry-run success or any
	// replacement service fence can mutate the current installation.
	if !opts.FilesOnly {
		if err := validatePrivateArtifactContextDump(extracted.DBDump, manifest.SchemaMigrationVersions); err != nil {
			return nil, err
		}
	}
	servicePlan, err := extracted.prepareServiceRestorePlan(ctx, manifest.Contents.ServiceSnapshots)
	if err != nil {
		return nil, err
	}
	volumeGaps := extracted.serviceVolumeGaps()
	serviceDatabaseCommitted := false
	var filePlans []*crewFilesPlan
	defer func() {
		if retErr != nil && !serviceDatabaseCommitted {
			retErr = filesAddedBefore(filePlans, retErr)
		}
		if retErr != nil && !serviceDatabaseCommitted {
			if cleanupErr := servicePlan.removeUncommittedImports(ctx, opts.ServiceSnapshots); cleanupErr != nil {
				retErr = errors.Join(retErr, cleanupErr)
			}
		}
	}()
	if len(servicePlan.items) > 0 && !opts.FilesOnly && (opts.ServiceSnapshots == nil || opts.ServiceSnapshots.QuotaSnapshotNamespace() == "") {
		return nil, fmt.Errorf("backup: quota service restore requires verified image import transport")
	}

	// Drain any trailer bytes the AGE reader may hold back, then
	// verify checksum. Mismatch means corruption or tampering and
	// aborts the restore before we touch the DB or docker volumes.
	_, _ = io.Copy(io.Discard, hashed)
	if err := VerifyChecksum(manifest.Checksums.PayloadSHA256, hashed.Sum()); err != nil {
		return nil, err
	}

	if !opts.postponed {
		if opts.FilesOnly {
			extracted.trash, err = filesOfTrashedAgents(ctx, db, extracted.DBDump)
		} else if extracted.DBDump != nil {
			extracted.trash, err = keepTodaysTrash(ctx, db, extracted)
		}
		if err != nil {
			return nil, err
		}
		servicePlan.items = slices.DeleteFunc(servicePlan.items, func(item serviceImport) bool { return extracted.trash.stays("crews", item.crewRow) })
	}

	var relationChecks []credentialRelationBatch
	if !opts.FilesOnly {
		// The bundle was checked whole. What is compared with this instance is
		// only what the restore still brings.
		if err := rejectMooringCollaborationCollision(ctx, db, extracted.DBDump); err != nil {
			return nil, err
		}
		if err := validatePrivateArtifactContextTarget(ctx, db, extracted.DBDump); err != nil {
			return nil, err
		}
		fieldsStay := !opts.postponed && !opts.Replace && opts.AsWorkspace == "" && opts.AsCrew == ""
		relationChecks, err = credentialRelationBatches(extracted.DBDump, extracted.trash, fieldsStay)
		if err != nil {
			return nil, err
		}
		if err := checkCredentialRelations(ctx, db, relationChecks); err != nil {
			return nil, err
		}
	}

	// Reject replacement before dry-run success or any service/file effects.
	// ReplaceWorkspaceContents repeats this under its deleting transaction.
	replaceOpts := ReplaceOptions{DiscardWorkbooks: opts.DiscardWorkbooks}
	if opts.Replace && !opts.FilesOnly && extracted.DBDump != nil {
		replaceOpts.credentialHosts = make(map[string]string)
		for _, row := range extracted.DBDump.Tables["credentials"] {
			id, ok := row["id"].(string)
			if !ok || id == "" {
				return nil, fmt.Errorf("%w: invalid credential ID in replacement bundle", ErrInvalidManifest)
			}
			if _, duplicate := replaceOpts.credentialHosts[id]; duplicate {
				return nil, fmt.Errorf("%w: duplicate credential ID in replacement bundle", ErrInvalidManifest)
			}
			raw, _ := normalizeRestoredAllowedHosts(row["allowed_hosts"]).(string)
			replaceOpts.credentialHosts[id] = raw
		}
		if err := rejectPrivateArtifactWorkspaceReplacement(ctx, db, firstWorkspaceID(extracted.DBDump), firstWorkspaceSlug(extracted.DBDump), replaceOpts); err != nil {
			return nil, err
		}
	}

	// #2009: snapshot the payload's row counts HERE, before anything below
	// gets a chance to touch extracted.DBDump. This is what
	// payloadMismatches (below, near the dry-run short-circuit) compares
	// against the manifest — the question it answers is "does the bundle
	// contain what its manifest claims", which is a property of the
	// payload as extracted, not of whatever restore's own logic does to
	// its in-memory copy afterward.
	//
	// That distinction is not academic: on a forked restore (--as-workspace
	// / --as-crew), rechainForkedJournal appends a chain re-sign notice to
	// journal_entries AFTER this point, which is legitimate and no sign that
	// the bundle disagrees with its manifest. Comparing post-mutation
	// counts against the manifest (as an earlier version of this code did)
	// made every forked restore of an otherwise-intact bundle print a
	// false "payload does not match its own manifest" warning on
	// journal_entries.
	if payloadTableRowCounts == nil {
		payloadTableRowCounts = tableRowCounts(extracted.DBDump)
	}

	// Disaster-recovery provenance (#1716). Two directions:
	//
	//   - A FilesOnly resume READS it, to learn which local crews the
	//     bundle's crews became. Without a row that matches this exact
	//     bundle the resume is refused — the flag alone authorises
	//     nothing.
	//   - A rewritten restore (--as-workspace / --as-crew) WRITES it,
	//     inside the same transaction as the rows it describes, so a
	//     later resume has something to be authorised by.
	// The provenance row is looked up on EVERY restore that names a
	// caller workspace, not only on a --files-only one, because it
	// answers two different questions and the second is the dangerous
	// one:
	//
	//   FilesOnly     — "which local crews did this bundle's crews
	//                    become?" Without a matching row the resume is
	//                    refused; the flag alone authorises nothing.
	//   NOT FilesOnly — "is the caller standing in a workspace that was
	//                    FORKED from this bundle?" If so, an ordinary
	//                    restore is the wrong operation and must not
	//                    run: the crews it would address come from the
	//                    manifest, which still carries the SOURCE crew's
	//                    identity, so on a same-instance restore it
	//                    overwrites the live crew's workspace and memory
	//                    with the older backup while INSERT OR IGNORE
	//                    makes the row counts look untroubled.
	//
	// That second case is exactly the command the CLI used to print
	// ("re-run restore without the rewrite flag"), so it is the one an
	// operator is most likely to type from memory or from an old
	// runbook. It gets a refusal that names the mode that is safe.
	var origin *RestoreOrigin
	if opts.ResumeWorkspaceID != "" {
		o, oerr := LookupRestoreOrigin(ctx, db, opts.ResumeWorkspaceID)
		if oerr != nil {
			return nil, oerr
		}
		origin = o
	}
	forkedFromThisBundle := origin != nil &&
		manifest.Checksums.PayloadSHA256 != "" &&
		origin.BundleSHA256 == manifest.Checksums.PayloadSHA256

	if !opts.FilesOnly && forkedFromThisBundle && opts.AsWorkspace == "" && opts.AsCrew == "" {
		return nil, fmt.Errorf("backup: workspace %s was created by restoring this bundle, so an ordinary restore here would address the crews the BUNDLE names — on this instance those are the source crews, whose workspace and agent memory it would overwrite with this older backup. "+
			"Its rows are already present under new ids. To land container state into the crews this workspace actually has, use --files-only",
			opts.ResumeWorkspaceID)
	}

	if opts.FilesOnly {
		if opts.ResumeWorkspaceID == "" {
			return nil, fmt.Errorf("backup: --files-only requires a target workspace")
		}
		if opts.AsWorkspace != "" || opts.AsCrew != "" || opts.Replace {
			return nil, fmt.Errorf("backup: --files-only cannot be combined with --as-workspace, --as-crew or --replace; it lands container state into crews that already exist")
		}
		if !forkedFromThisBundle && (manifest.Contents.Workspace == nil || manifest.Contents.Workspace.ID != opts.ResumeWorkspaceID) {
			return nil, fmt.Errorf("backup: --files-only adds files only to the workspace the bundle was made of, and workspace %s is another one", opts.ResumeWorkspaceID)
		}
	}

	// Stage DB rewrites before any writes so both --as-* flags and the
	// FK rows land consistently. A FilesOnly resume applies no DB dump
	// at all, so none of this runs for it.
	// bundleCrewSlugs snapshots each crew row's ORIGINAL slug, by row
	// position, before rewriteCrewSlug and RemapIDs mutate the dump in
	// place. Pairing by position afterwards yields the bundle-slug ->
	// created-crew map the DR resume needs; taking it after the rewrites
	// would only ever recover the new identity, which is the half we
	// already know.
	var bundleCrewSlugs []string
	bundlePageIDs := originalPageIDs(extracted.DBDump)
	// journalChainResigned records what the forked-restore chain re-sign
	// touched, so RestoreResult can report it rather than leaving the
	// operator to discover a new genesis by reading the journal.
	var journalChainResigned journalRechainStats
	// capabilityTokensReminted records, per table, how many capability
	// token rows the fork re-keyed instead of silently losing them to a
	// UNIQUE collision (#2274). Non-empty only on a forked restore.
	var capabilityTokensReminted map[string]int
	var addressesKeptOut []string
	var checkpointSourceWorkspaces []string
	var checkpointSourceIDs []string
	// The workspace whose member removals this restore honours, read before
	// a fork remaps it: a fork honours the removals of its source.
	var memberRemovals *memberRemovalFence
	if extracted.DBDump != nil && !opts.FilesOnly {
		if err := checkPayloadCrewIDs(extracted.DBDump); err != nil {
			return nil, err
		}
		memberRemovals = &memberRemovalFence{workspaceID: firstWorkspaceID(extracted.DBDump)}
		if memberRemovals.workspaceID == "" && manifest.Contents.Workspace != nil {
			memberRemovals.workspaceID = manifest.Contents.Workspace.ID
		}
		for _, r := range extracted.DBDump.Tables["crews"] {
			slug, _ := r["slug"].(string)
			bundleCrewSlugs = append(bundleCrewSlugs, slug)
		}
		// Same trick, same reason, for journal_chain_checkpoints: the
		// row's MAC commits to the workspace_id the BUNDLE carried, and
		// RemapIDs is about to overwrite that column in place. Without
		// this snapshot the re-sign below could not tell a checkpoint
		// that was validly signed on the source from one somebody
		// forged there — and re-MACing both would hand the forgery a
		// signature this installation vouches for (#2226).
		for _, r := range extracted.DBDump.Tables[journalCheckpointsTable] {
			ws, _ := r["workspace_id"].(string)
			checkpointSourceWorkspaces = append(checkpointSourceWorkspaces, ws)
			checkpointSourceIDs = append(checkpointSourceIDs, rowString(r, "id"))
		}
		if addressesKeptOut, err = keepOutArtifactAddresses(ctx, db, extracted.DBDump, opts.AsWorkspace != "" || opts.AsCrew != ""); err != nil {
			return nil, err
		}
		if err := withoutErasedClients(ctx, db, extracted.DBDump); err != nil {
			return nil, err
		}
		if opts.AsWorkspace != "" {
			rewriteWorkspaceSlug(extracted.DBDump, opts.AsWorkspace)
		}
		if opts.AsCrew != "" && manifest.Scope == ScopeCrew && len(manifest.Contents.Crews) > 0 {
			rewriteCrewSlug(extracted.DBDump, manifest.Contents.Crews[0].ID, opts.AsCrew)
			// A crew-scope bundle carries its parent `workspaces` row
			// purely to satisfy FK columns (crews.workspace_id,
			// chats.workspace_id, agents.workspace_id, …) — DumpCrew
			// pulls in exactly the one row matching the crew's
			// workspace_id. --as-crew forks the CREW under a fresh
			// slug, but until this rewrite the carried workspace row
			// kept its ORIGINAL slug. RemapIDs (below) regenerates its
			// id unconditionally, and workspaces.slug is globally
			// UNIQUE: on a same-instance restore (the documented,
			// common case — "crew-scope bundles restore independently
			// of their parent workspace") the target already has a
			// workspace row under that same slug, so the freshly
			// regenerated row collided on INSERT OR IGNORE and was
			// silently dropped, stranding every workspace_id FK the
			// crew's rows point at (#1190).
			//
			// Forking the workspace's slug alongside the crew's — not
			// just its id — fixes that AND sidesteps a second-order
			// collision: agents has UNIQUE(workspace_id, slug), so a
			// forked crew whose agents kept the ORIGINAL (shared)
			// workspace_id would still collide against the source
			// crew's agents of the same slug. Giving the fork its own
			// dedicated workspace avoids every UNIQUE(workspace_id, …)
			// collision at once, matching how --as-workspace already
			// behaves for workspace-scope bundles.
			rewriteWorkspaceSlug(extracted.DBDump, opts.AsCrew)
		}
		// When the admin picked a new slug via --as-* they want the
		// restored data to live alongside the source. Regenerate every
		// primary key and rewrite every FK so INSERT OR IGNORE does
		// not drop the whole bundle on PK collision.
		if opts.AsWorkspace != "" || opts.AsCrew != "" {
			// Decided before RemapIDs rewrites the crew id it compares.
			crewJournalExtract := isCrewJournalExtract(manifest, extracted.DBDump)
			if err := RemapIDs(ctx, db, extracted.DBDump); err != nil {
				return nil, err
			}
			// Capability tokens are instance-unique, so a fork that kept
			// them would collide with the source row (INSERT OR IGNORE
			// then dropped the fork's row in silence — #2274's whole
			// shape). Re-mint every one through the auth layer's own
			// digest primitive, and report: the fork does not inherit
			// live capabilities, and the operator is the one who has to
			// re-issue them. See remap_capability_tokens.go.
			capabilityTokensReminted, err = rekeyForkedCapabilityTokens(extracted.DBDump)
			if err != nil {
				return nil, err
			}
			// RemapIDs just rewrote identity columns the journal's
			// keyed hash commits to (the entry's own id, and every FK
			// column SQLite reports or virtualForeignKeys lists)
			// while seq/prev_hash/entry_hash rode through verbatim, so
			// every restored row now carries a signature over values it
			// no longer holds. Left alone, the restore
			// reports success and the very next integrity check on the
			// new workspace calls the whole journal tampered (#2226).
			//
			// Re-sign the fork as a NEW genesis under this
			// installation's key, and record that in the journal
			// itself — see rechainForkedJournal. This runs BEFORE any
			// insert, so a failure costs nothing; there is deliberately
			// no branch that skips it and proceeds.
			var chainProv resignProvenance
			if manifest.Contents.Workspace != nil {
				chainProv.SourceWorkspaceID = manifest.Contents.Workspace.ID
				chainProv.SourceWorkspace = manifest.Contents.Workspace.Slug
			}
			chainProv.BundlePath = opts.Path
			chainProv.BundleSHA256 = manifest.Checksums.PayloadSHA256
			chainProv.Actor = opts.Actor
			chainProv.CheckpointSourceWorkspaces = checkpointSourceWorkspaces
			chainProv.CheckpointSourceIDs = checkpointSourceIDs
			chainProv.CrewExtract = crewJournalExtract
			auditKeys, keyErr := journal.SigningKeysForContext(ctx)
			if keyErr != nil {
				return nil, keyErr
			}
			chainStats, err := rechainForkedJournalWithKeys(ctx, db, extracted.DBDump, auditKeys, chainProv)
			if err != nil {
				return nil, err
			}
			journalChainResigned = chainStats
			// A checkpoint the re-sign refused to bless is not a fatal
			// condition — it was already inert on the source, and the
			// fork inherits it inert — but it is the shape a forged
			// mid-chain delete takes, so it does not pass in silence.
			if chainStats.CheckpointsUnverified > 0 && opts.Logger != nil {
				opts.Logger(fmt.Sprintf(
					"%d journal compaction checkpoint(s) in this bundle carry a MAC that does not validate for the workspace they came from. "+
						"They were carried across UNSIGNED rather than re-signed, so any chain gap they claimed to cover still reads as tampering in the fork — "+
						"which is what it also does on the source. Run `crewship journal verify` on the source workspace.",
					chainStats.CheckpointsUnverified))
			}
		}
		// memory_versions.payload_ref is an absolute filesystem path
		// baked in on the SOURCE instance at RecordVersion time. Unlike
		// the --as-* rewrites above, this one runs on EVERY restore
		// (not just forked-slug ones) — the path problem exists even
		// for a same-slug disaster-recovery restore onto a fresh
		// instance, because {MemoryRoot}/versions is rarely the same
		// absolute path on two installs. Content-addressing makes the
		// rewrite safe: the new payload_ref is always recomputed from
		// the row's own sha256, never trusted from the bundle as-is.
		rewriteMemoryVersionsPayloadRef(extracted.DBDump, opts.BlobRoot)
	}

	// Commit the DB restore only after the Docker phase completes.
	// RestoreDumpTx runs the inserts inside a transaction and defers
	// the commit to preCommit, so a CopyTo failure leaves the target
	// DB untouched — no half-restored workspace rows with no volume
	// data behind them.
	//
	// When the admin picked --as-workspace / --as-crew we SKIP the
	// Docker phase entirely. manifest.Contents.Crews carries the
	// ORIGINAL slugs, so ContainerFor(slug) would resolve to the
	// source crew's containers — CopyTo would then clobber the
	// original workspace's live container data. The new crews do not
	// yet have provisioned containers anyway (their DB rows were only
	// just inserted in this very transaction). Admins restoring under
	// a new slug therefore get DB rows only; they must provision the
	// new crews via `crewship crew provision` and then re-run restore
	// without --as-* to land the container state.
	skipDocker := opts.AsWorkspace != "" || opts.AsCrew != ""

	// crewTargetFor maps a manifest crew entry onto the container this
	// restore should write into.
	//
	// On a normal restore that is the crew's own recorded identity. On a
	// FilesOnly resume it is NOT: the bundle's crews were re-created
	// under fresh ids (and, under --as-crew, a fresh slug), so resolving
	// from the manifest would address the SOURCE crew's container — on a
	// same-instance DR that is the source crew's live data being
	// overwritten by a sibling crew's backup. The provenance map
	// recorded at fork time is the only thing that relates the two.
	crewTargetFor := func(c CrewSummary) (id, slug string, ok bool) {
		if !opts.FilesOnly || !forkedFromThisBundle {
			return c.ID, c.Slug, true
		}
		target, found := origin.CrewsByBundleSlug[c.Slug]
		if !found || target.ID == "" {
			return "", "", false
		}
		return target.ID, target.Slug, true
	}
	// Compute the dropped-filesystem set up front so it ends up on the
	// RestoreResult even when dockerRestore is never called (dry-run)
	// or short-circuits via skipDocker.
	var droppedCrewFilesystems []string
	// A crew that is not here now has no container to add files to. Its rows
	// come back, and --files-only adds its files once it runs.
	later := map[string]bool{}
	if !skipDocker && !opts.postponed {
		for _, c := range manifest.Contents.Crews {
			id, _, ok := crewTargetFor(c)
			if !ok || !c.HasFilesystemSections(manifest.FormatVersion) {
				continue
			}
			var here bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id=? AND deleted_at IS NULL)`, id).Scan(&here); err != nil {
				return nil, fmt.Errorf("backup: look for crew %s: %w", c.Slug, err)
			}
			if !here {
				later[c.ID] = true
				into := ""
				if opts.FilesOnly {
					into = opts.ResumeWorkspaceID
				}
				if no, err := extracted.trash.cannotStart(ctx, db, id, c.Slug, into); err != nil {
					return nil, fmt.Errorf("backup: look for crew %s: %w", c.Slug, err)
				} else if no {
					continue // its files are not offered for later
				}
				droppedCrewFilesystems = append(droppedCrewFilesystems, c.Slug)
			}
		}
	}
	if skipDocker {
		for _, c := range manifest.Contents.Crews {
			if c.HasFilesystemSections(manifest.FormatVersion) {
				droppedCrewFilesystems = append(droppedCrewFilesystems, c.Slug)
			}
		}
	}
	// A bundle written before #1713 was fixed carries no crew memory
	// tree, and reports memory_included: true anyway. Restoring one is
	// legitimate — its workspace files, volumes and DB rows are all
	// real — but the operator has to hear, once, that the memory is not
	// coming back, because the bundle itself will keep claiming
	// otherwise for as long as it exists.
	if manifest.FormatVersion < FormatVersionCrewMemory {
		var claimed []string
		for _, c := range manifest.Contents.Crews {
			if c.MemoryIncluded {
				claimed = append(claimed, c.Slug)
			}
		}
		if len(claimed) > 0 {
			msg := fmt.Sprintf("bundle format v%d predates the crew-memory fix (#1713): it carries NO agent or crew-shared memory for %s, "+
				"despite its manifest reporting memory_included. Everything else in the bundle restores normally; "+
				"agent memory from before this bundle was taken cannot be recovered from it",
				manifest.FormatVersion, strings.Join(claimed, ", "))
			slog.Warn("backup restore: " + msg)
			if opts.Logger != nil {
				opts.Logger(msg)
			}
		}
	}
	// crewsRestored counts crews whose container state ACTUALLY landed,
	// as distinct from the crews the bundle happens to describe. The
	// difference is the whole of #1713 restated one layer up: a
	// `--files-only` resume can walk its loop and write nothing —
	// ContainerFor returning "" for every crew, or a provenance map that
	// covers none of them — and, without this, would report the
	// manifest's crew count and exit 0. An operator would read that as
	// "my crews' files are back".
	crewsRestored := 0
	var crewFiles []CrewFiles
	var envOutcomes []EnvironmentOutcome
	defer func() {
		if result == nil {
			return
		}
		if envOutcomes == nil && opts.DryRun {
			envOutcomes = restoreBundleEnvironments(ctx, opts, extracted, true)
			if retErr == nil {
				retErr = restoreOperationError(ctx)
			}
		}
		result.Environments = envOutcomes
	}()
	// containersReady refuses while a crew with files has no container.
	containersReady := func() error {
		for _, c := range manifest.Contents.Crews {
			if !c.HasFilesystemSections(manifest.FormatVersion) || later[c.ID] {
				continue
			}
			targetID, targetSlug, ok := crewTargetFor(c)
			if !ok {
				return fmt.Errorf("backup: --files-only: bundle crew %q has no crew on this instance recorded against it; the workspace's restore provenance does not cover it", c.Slug)
			}
			containerID := opts.ContainerFor(targetID, targetSlug)
			if containerID == "" {
				continue
			}
			exists, err := opts.DockerOps.ContainerExists(ctx, containerID)
			if err != nil {
				return fmt.Errorf("backup: preflight crew %s: %w", targetSlug, err)
			}
			if !exists {
				return fmt.Errorf("%s", restoreMissingContainerRemediation(targetSlug, containerID))
			}
		}
		return nil
	}
	dockerRestore := func(_ context.Context) error {
		if skipDocker {
			// The Logger callback is best-effort (a nil Logger from an
			// API handler is allowed). slog goes through the runtime's
			// default handler and reaches the operator regardless —
			// silent data loss from a nil-Logger caller was the gap.
			if len(droppedCrewFilesystems) > 0 {
				slog.Warn("backup restore: docker phase skipped under --as-* rewrite; crew filesystem data NOT landed",
					"dropped_crews", droppedCrewFilesystems,
					"as_workspace", opts.AsWorkspace,
					"as_crew", opts.AsCrew,
				)
			}
			if opts.Logger != nil {
				opts.Logger(restoreForkedWorkspaceRemediation())
			}
			return nil
		}
		if opts.DockerOps == nil || opts.ContainerFor == nil {
			return nil
		}
		// Complete environments first: a managed crew's image comes back
		// (and gets its crew image tag) before its container is looked
		// for. Never fatal — each crew reports restored, rebuilt or
		// skipped with its reason.
		envOutcomes = restoreBundleEnvironments(ctx, opts, extracted, false)
		if err := restoreOperationError(ctx); err != nil {
			return err
		}
		// Preflight: every target container that ACTUALLY HAS DATA in
		// the bundle must exist before we start writing. Crews whose
		// manifest entries report WorkspaceIncluded=false AND
		// MemoryIncluded=false have no per-crew filesystem section to
		// restore — typically because they were never provisioned at
		// backup time — so requiring their containers to exist now is
		// useless friction (no data would land there anyway). Without
		// this skip, a brand-new restore target that hasn't yet
		// provisioned every crew refuses to restore the ones it CAN
		// land, even though the DB rows + the one running crew's
		// filesystem would all apply cleanly.
		if err := containersReady(); err != nil {
			return err
		}
		type crewTarget struct {
			bundle          CrewSummary
			slug, container string
			plan            *crewFilesPlan
		}
		var targets []crewTarget
		for _, c := range manifest.Contents.Crews {
			if !c.HasFilesystemSections(manifest.FormatVersion) {
				// Bundle has nothing to land for this crew (DB rows
				// already restored above). Skip silently.
				continue
			}
			if later[c.ID] {
				continue
			}
			targetID, targetSlug, ok := crewTargetFor(c)
			if !ok {
				continue
			}
			containerID := opts.ContainerFor(targetID, targetSlug)
			if containerID == "" {
				continue
			}
			if opts.FilesOnly && forkedFromThisBundle {
				// The fork gave this crew's chats and attachments new ids;
				// its /output section lands under them (see
				// remap_chat_attachment_paths.go).
				if paths := origin.CrewsByBundleSlug[c.Slug].AttachmentPaths; !paths.empty() {
					if extracted.outputPathsBySlug == nil {
						extracted.outputPathsBySlug = map[string]*ChatAttachmentPaths{}
					}
					extracted.outputPathsBySlug[c.Slug] = paths
				}
			}
			target := crewTarget{bundle: c, slug: targetSlug, container: containerID}
			// Every crew is checked before the first one gets a file.
			if !opts.postponed {
				plan, err := planCrewFiles(ctx, opts.DockerOps, containerID, c.Slug, targetSlug, extracted, false)
				if err != nil {
					return err
				}
				target.plan = plan
				filePlans = append(filePlans, plan)
			}
			targets = append(targets, target)
		}
		for _, target := range targets {
			c, targetSlug, containerID := target.bundle, target.slug, target.container
			// c.Slug (the BUNDLE's slug) selects the section inside the
			// payload; targetSlug names the crew being written to. On a
			// --as-crew resume the two differ, and swapping them silently
			// restores nothing.
			if target.plan != nil {
				if err := target.plan.add(ctx); err != nil {
					return err
				}
				crewFiles = append(crewFiles, target.plan.files)
			} else if err := RestoreCrew(ctx, opts.DockerOps, containerID, c.Slug, extracted); err != nil {
				// Degraded memory permissions are not a failed restore:
				// every section landed, and re-running cannot help
				// because the entry that blocked the chgrp blocks it
				// again. Failing here would roll back a DB transaction
				// over data already written to the container — the
				// worst of both. Surface it where the operator will see
				// it and carry on counting this crew as restored.
				if errors.Is(err, ErrMemoryPermsDegraded) {
					slog.Warn("backup restore: crew data landed but its memory permissions are degraded",
						"crew", targetSlug, "error", err)
					if opts.Logger != nil {
						opts.Logger(fmt.Sprintf("crew %s restored, but its memory tree permissions could not be fully re-applied — the memory sidecar may not be able to write it: %v", targetSlug, err))
					}
				} else {
					return fmt.Errorf("backup: restore crew %s: %w", targetSlug, err)
				}
			}
			crewsRestored++
			if opts.FilesOnly && opts.Logger != nil {
				opts.Logger(fmt.Sprintf("landed container state for crew %s (from bundle crew %s)", targetSlug, c.Slug))
			}
		}
		return nil
	}
	transcripts := &transcriptRestore{}
	var transcriptRelease func()
	defer func() {
		retErr = errors.Join(retErr, transcripts.finish(serviceDatabaseCommitted))
		if transcriptRelease != nil {
			transcriptRelease()
		}
	}()
	// memoryBlobsRestore lands the memory-blobs/ section (if any) onto
	// opts.BlobRoot. Unlike dockerRestore this is NOT gated on
	// skipDocker — memory_versions blobs are workspace-scoped content-
	// addressed files, not per-crew container state, so --as-workspace
	// / --as-crew forking a new workspace/crew identity doesn't change
	// which blobs are needed (the sha references are unchanged; only
	// rewriteMemoryVersionsPayloadRef above needed to run regardless of
	// scope too). Runs inside PreCommit alongside dockerRestore so a
	// write failure here also rolls back the DB insert, matching the
	// "docker phase failure leaves no half-restored rows" guarantee.
	memoryBlobsRestore := func(ctx context.Context) error {
		// expectedShas is sourced from the DB dump this restore is
		// landing — NOT from the archive being walked inside
		// RestoreMemoryBlobs. See memoryVersionShaSet's doc comment: this
		// is what lets the write destination for every blob be derived
		// from a trusted value instead of an arbitrary tar entry name.
		expectedShas := memoryVersionShaSet(extracted.DBDump)
		n, err := RestoreMemoryBlobs(ctx, opts.BlobRoot, extracted, expectedShas)
		if err != nil {
			return fmt.Errorf("backup: restore memory blobs: %w", err)
		}
		if n > 0 && opts.Logger != nil {
			opts.Logger(fmt.Sprintf("restored %d memory-version blob(s)", n))
		}
		return nil
	}
	// attachmentsRestore lands the attachment-blobs/ section under the
	// TARGET workspace id each restored row carries (after RemapIDs on a
	// fork). Not gated on skipDocker for the same reason as memory blobs:
	// these are host-side files, not container state. Runs inside PreCommit
	// so a write failure rolls the DB insert back too.
	var attachmentStats AttachmentRestoreStats
	attachmentsRestore := func(ctx context.Context, dryRun bool) error {
		st, err := RestoreAttachmentBlobs(ctx, opts.AttachmentRoot, extracted, extracted.DBDump, dryRun)
		if err != nil {
			return fmt.Errorf("backup: restore attachment files: %w", err)
		}
		attachmentStats = st
		if opts.Logger != nil && (st.Restored > 0 || st.Missing > 0 || st.Conflicts > 0) {
			verb := "restored"
			if dryRun {
				verb = "would restore"
			}
			opts.Logger(fmt.Sprintf("attachments: %s %d file(s), %d already present, %d missing from the bundle, %d left untouched because a different file was in the way",
				verb, st.Restored, st.AlreadyPresent, st.Missing, st.Conflicts))
		}
		return nil
	}
	// Bundles from rc.4 and earlier recorded persona history references as
	// memory_blob_missing gaps. Recount from the dump and the blobs the
	// bundle carries, by today's create rule, before anything classifies the
	// restore (see reconcileDumpMemoryGaps). A FilesOnly resume classifies
	// with the same list, so it is recounted there too.
	recordedIncomplete, personaRefs, err := reconcileDumpMemoryGaps(ctx, manifest.Contents.Incomplete, extracted)
	if err != nil {
		return nil, err
	}
	recordedIncomplete = withServiceVolumeGaps(recordedIncomplete, volumeGaps)
	if personaRefs > 0 {
		note := personaReferenceNote(personaRefs)
		slog.Info("backup restore: " + note)
		if opts.Logger != nil {
			opts.Logger("note: " + note)
		}
	}
	// restoreIncomplete is the report's list of gaps: what the manifest
	// already recorded, plus what this restore found.
	restoreIncomplete := func() []IncompleteItem {
		out := append([]IncompleteItem(nil), recordedIncomplete...)
		if missing := missingAgentTranscripts(extracted.DBDump); missing > 0 {
			known := false
			for _, item := range out {
				known = known || item.Kind == "agent_chat_transcript_missing"
			}
			if !known {
				out = append(out, IncompleteItem{Kind: "agent_chat_transcript_missing", Count: missing, Workspace: firstWorkspaceID(extracted.DBDump), Detail: "Bundle does not contain transcript files for recorded agent chat messages"})
			}
		}
		// The manifest's attachment_missing item and the restore's own
		// count describe the same files; keep the restore's (it also
		// covers a target without attachment storage) when it has one.
		restoreSide := attachmentStats.Incomplete(firstWorkspaceID(extracted.DBDump))
		if len(restoreSide) > 0 {
			kept := out[:0]
			for _, it := range out {
				if it.Kind != IncompleteAttachmentMissing {
					kept = append(kept, it)
				}
			}
			out = append(kept, restoreSide...)
		}
		// What the payload extraction itself left out (absolute links in a
		// crew's /output or /crew): never landed by any restore of this
		// bundle, so every report of it names them.
		return append(out, extracted.Incomplete...)
	}
	// #2009: compare what the decrypted payload actually carries against
	// what the manifest recorded at create time — the same comparison
	// Verify makes for an unencrypted bundle, run here unconditionally
	// because restore already holds the decrypted dump regardless of
	// encryption. Computed once and shared by both the dry-run and
	// committed results below, from payloadTableRowCounts captured right
	// after extraction — deliberately NOT re-derived from extracted.DBDump
	// here, since by this point it may carry rows the --as-workspace /
	// --as-crew fork path added on its own (journal re-sign notice,
	// restoring-admin membership row); see payloadTableRowCounts's comment.
	payloadMismatches := compareRowCounts(manifest.Contents.TableRowCounts, payloadTableRowCounts)
	if !opts.FilesOnly {
		// A --files-only resume applies no DB dump by design (see below) —
		// warning about the payload's DB section here would read as a
		// problem with a run that never touched the database at all.
		warnRowCountMismatches(opts.Logger, "payload row counts", payloadMismatches)
	}

	if !opts.FilesOnly {
		if err := servicePlan.selectGenerations(); err != nil {
			return nil, err
		}
	}

	// File migrations the target ran and the bundle predates: their data
	// transforms are re-applied, scoped to the restored workspaces, inside
	// the restore transaction (see runRestoreReplays). An empty manifest
	// version list (a hand-built bundle) cannot say what it predates.
	var replayVersions []int
	if !opts.FilesOnly && extracted.DBDump != nil && len(manifest.SchemaMigrationVersions) > 0 {
		replayVersions = restoreReplayVersions(targetApplied, manifest.SchemaMigrationVersions)
	}

	// Dry-run short-circuit: all validation already ran (manifest
	// parse, checksum verify, payload extract, schema-skew). Nothing
	// left mutates state, so return early with a synthetic success
	// result that reports what would have been inserted.
	pageApply := func(context.Context) error { return nil }
	if !opts.FilesOnly {
		var clean func()
		pageApply, clean, err = preparePageProjectsRestore(ctx, extracted, opts.PageProjectsPath, extracted.DBDump, bundlePageIDs)
		if err != nil {
			return nil, err
		}
		defer clean()
	}
	rights := &todaysRights{actor: opts.Actor, replace: opts.Replace, fork: opts.AsWorkspace != "" || opts.AsCrew != "", asIs: opts.postponed, artifacts: extracted.kept, trash: extracted.trash}
	var artifactsRenamed []string
	if opts.DryRun {
		var planned RestoreStats
		var unconfirmed PeopleUnconfirmedError
		if opts.FilesOnly {
			planned.Changes = extracted.trash.listed()
		}
		if !opts.FilesOnly && extracted.DBDump != nil {
			// The same target refusals the real restore applies before its
			// first write (#5593: a fork dry run
			// passed, the real fork then hit the Mooring delivery guard).
			if err := dryRunRestorePreflight(ctx, db, extracted.DBDump, manifest.SchemaMigrationVersions, extracted.kept != nil); err != nil {
				return nil, err
			}
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return nil, err
			}
			_, err = confirmPeople(ctx, tx, extracted.DBDump, manifest, opts)
			var ask *PeopleUnconfirmedError
			if errors.As(err, &ask) && ask.Code != "" {
				// What a dry run is for: the list, before anything happens.
				unconfirmed = *ask
			} else if err != nil {
				_ = tx.Rollback()
				return nil, err
			}
			users, err := ReconcileUsersByEmail(ctx, tx, extracted.DBDump)
			_ = tx.Rollback()
			if err != nil {
				return nil, err
			}
			reconcileTranscriptUsers(extracted.DBDump, users)
			existing, err := checkedTranscriptChats(ctx, db, extracted.DBDump, false)
			if err != nil {
				return nil, err
			}
			if opts.Replace {
				existing = nil
			}
			transcripts, err = stageAgentChatTranscripts(ctx, opts.ConversationRoot, extracted, true, existing)
			if err == nil {
				err = transcripts.reconcile(ctx, true, opts.Replace)
			}
			if err != nil {
				return nil, err
			}
		}
		if opts.Logger != nil {
			opts.Logger("dry-run: checksum + schema compat OK; no DB or docker writes performed")
		}
		rowsSeen := 0
		if extracted.DBDump != nil {
			for _, rows := range extracted.DBDump.Tables {
				rowsSeen += len(rows)
			}
		}
		// A dry run's whole point is telling the admin what a real
		// restore would do. "This bundle carries credentials at a tier
		// that does not exist" is the most actionable thing it can say,
		// so it is reported here as well as on the committed path.
		clamps, clamped := InspectSecurityLevels(extracted.DBDump)
		warnSecurityLevelClamps(opts.Logger, clamps, clamped, true)
		// Same argument for schema skew: "this bundle names columns your
		// schema does not have" is something the operator can still act on
		// before the restore, and cannot act on after it (#2034). The error
		// is returned rather than logged — a target that cannot answer
		// PRAGMA table_info is a target this bundle is not going to restore
		// into, and saying "validation OK" about it is the lie a dry run
		// exists to prevent.
		columnsDropped, droppedColumns, issueCountersMigrated, err := InspectDroppedColumns(ctx, db, extracted.DBDump)
		if err != nil {
			return nil, err
		}
		warnDroppedColumns(opts.Logger, droppedColumns, columnsDropped, true)
		warnIssueCountersMigrated(opts.Logger, issueCountersMigrated, true)
		warnCapabilityTokensReminted(opts.Logger, capabilityTokensReminted, true)
		if err := attachmentsRestore(ctx, true); err != nil {
			return nil, err
		}
		if !skipDocker && !opts.postponed && opts.DockerOps != nil && opts.ContainerFor != nil {
			if err := containersReady(); err != nil {
				return nil, err
			}
			for _, c := range manifest.Contents.Crews {
				id, slug, ok := crewTargetFor(c)
				if !ok || !c.HasFilesystemSections(manifest.FormatVersion) || later[c.ID] || opts.ContainerFor(id, slug) == "" {
					continue
				}
				plan, err := planCrewFiles(ctx, opts.DockerOps, opts.ContainerFor(id, slug), c.Slug, slug, extracted, true)
				if err != nil {
					return nil, err
				}
				crewFiles = append(crewFiles, plan.files)
			}
		}
		if !opts.FilesOnly && !opts.postponed && extracted.DBDump != nil {
			// The same steps the restore takes, on the same rows, without writing.
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return nil, err
			}
			if err = rights.remember(ctx, tx, extracted.DBDump); err == nil {
				if err = rights.leaveOut(ctx, tx, extracted.DBDump, &planned); err == nil {
					artifactsRenamed, err = giveFreeNames(ctx, tx, extracted.DBDump)
				}
			}
			_ = tx.Rollback()
			if err != nil {
				return nil, err
			}
		}
		return &RestoreResult{
			ArtifactsKept:             extracted.kept.count(),
			StayInTrash:               extracted.trash.count(),
			ArtifactsRenamed:          artifactsRenamed,
			Changes:                   append(planned.Changes, extracted.trash.unclear()...),
			RightsNotRestored:         planned.RightsNotRestored,
			SwitchedOff:               planned.SwitchedOff,
			WorkEnded:                 planned.WorkEnded,
			LinksOfDeletedKeys:        planned.LinksOfDeletedKeys,
			CrewFiles:                 crewFiles,
			PeopleToConfirm:           unconfirmed.Matches,
			ConfirmPeople:             unconfirmed.Code,
			Manifest:                  manifest,
			RestoredWs:                firstWorkspaceSlug(extracted.DBDump),
			RestoredWorkspaceID:       firstWorkspaceID(extracted.DBDump),
			CrewsCount:                len(manifest.Contents.Crews),
			RowsInserted:              rowsSeen, // dry-run reports potential inserts
			DockerPhaseSkipped:        skipDocker,
			DroppedCrewFilesystems:    droppedCrewFilesystems,
			SecurityLevelClamped:      clamped,
			SecurityLevelClamps:       clamps,
			ColumnsDropped:            columnsDropped,
			DroppedColumns:            droppedColumns,
			IssueCountersMigrated:     issueCountersMigrated,
			PayloadRowCountMismatches: payloadMismatches,
			MigrationReplays:          replayVersions,
			AddressesKeptOut:          addressesKeptOut,

			// A dry run of a FORKED restore already performed the
			// re-sign, in memory, on its way here — reporting 0 would
			// hide the new genesis the real run is going to create.
			// Reported for the same reason ColumnsDropped and
			// SecurityLevelClamped are: "what would happen" is the
			// entire question a dry run is asked.
			JournalEntriesResigned:     journalChainResigned.Entries,
			JournalCheckpointsResigned: journalChainResigned.Checkpoints,

			// Same reasoning for the capability re-key: the dry run has
			// already re-minted the dump in memory, and "your webhooks and
			// public links will arrive revoked" is exactly the kind of fact
			// an operator wants before committing, not after.
			CapabilityTokensReminted: capabilityTokensReminted,

			AttachmentsRestored:       attachmentStats.Restored,
			AttachmentsAlreadyPresent: attachmentStats.AlreadyPresent,
			AttachmentsMissing:        attachmentStats.Missing,
			AttachmentsConflicts:      attachmentStats.Conflicts,
			Incomplete:                restoreIncomplete(),
		}, nil
	}

	// A FilesOnly resume applies no DB dump: the rows are already on this
	// instance, under the ids the fork gave them. All that is left is the
	// docker phase, addressed through the provenance map, plus the
	// content-addressed memory blobs (idempotent, and keyed by sha rather
	// than by any identity the fork changed).
	if opts.FilesOnly {
		// Landing container state is the ONLY thing this mode does, so a
		// caller that cannot reach docker is asking for a no-op, not for
		// a restore. Refuse rather than return success having written
		// nothing.
		if opts.DockerOps == nil || opts.ContainerFor == nil {
			return nil, fmt.Errorf("backup: --files-only needs a container runtime; this instance has none configured, so there is nothing it could land")
		}
		if err := memoryBlobsRestore(ctx); err != nil {
			return nil, err
		}
		if err := dockerRestore(ctx); err != nil {
			return nil, err
		}
		if crewsRestored == 0 {
			return nil, fmt.Errorf("%s",
				restoreFilesOnlyEmptyRemediation(len(manifest.Contents.Crews), opts.ResumeWorkspaceID))
		}
		// RestoredWs is a SLUG everywhere else — it is what the CLI
		// prints as `workspace=`. Resolve it rather than echoing the id
		// into a field the operator reads as a name; a best-effort
		// lookup because a failure here must not fail a restore that has
		// already landed.
		restoredSlug := opts.ResumeWorkspaceID
		var slug string
		if err := db.QueryRowContext(ctx,
			`SELECT slug FROM workspaces WHERE id = ?`, opts.ResumeWorkspaceID,
		).Scan(&slug); err == nil && slug != "" {
			restoredSlug = slug
		}
		return &RestoreResult{
			Manifest:               manifest,
			RestoredWs:             restoredSlug,
			RestoredWorkspaceID:    opts.ResumeWorkspaceID,
			CrewsCount:             len(manifest.Contents.Crews),
			CrewsRestored:          crewsRestored,
			CrewFiles:              crewFiles,
			Changes:                append(extracted.trash.listed(), extracted.trash.unclear()...),
			StayInTrash:            extracted.trash.count(),
			DroppedCrewFilesystems: droppedCrewFilesystems,
			// Resuming crew files cannot supply standalone service volumes.
			Incomplete: withServiceVolumeGaps(extracted.Incomplete, volumeGaps),
		}, nil
	}

	restoreCtx, cancelRestore := context.WithCancel(ctx)
	defer cancelRestore()
	ctx = restoreCtx
	leaseCtx, stopServiceLease := context.WithCancel(ctx)
	defer stopServiceLease()
	restoreKeeper := &serviceFenceKeeper{db: db}
	go restoreKeeper.run(leaseCtx, cancelRestore)
	if err := servicePlan.fenceExistingTargets(ctx, db, opts.ServiceSnapshots, opts.Replace, opts.RecoverServiceMaintenance, manifest.Scope, restoreKeeper.add); err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			return
		}
		for _, fence := range servicePlan.fences {
			if err := servicelifecycle.EndBackupFence(context.WithoutCancel(ctx), db, fence.crew, fence.token); err != nil {
				result = nil
				retErr = err
				return
			}
		}
	}()

	var stats RestoreStats
	// The scoped migration replays that ran inside the restore transaction.
	var migrationReplays []int
	// Set inside the ReconcileUsersByEmail preInsertStep below, to however
	// many target users matched by email, even with unchanged IDs —
	// each of those is expected to no-op on insert, not a shortfall. Read
	// by expectedInsertCounts() at the rowsInsertedShortfalls comparison
	// further down.
	var reconciledUsers int
	if !opts.FilesOnly && !opts.DryRun && opts.PageProjectsPath != "" && extracted.DBDump != nil {
		release, err := (&pages.ProjectStore{Directory: opts.PageProjectsPath}).Lease(ctx, firstWorkspaceID(extracted.DBDump), true)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	// Until the rows commit, the attachment files this restore writes or finds
	// in place look unreferenced to the server's cleanup.
	defer blobhold.Hold()()
	if extracted.DBDump != nil {
		// PreInsert composition: --replace wipe FIRST (if enabled),
		// THEN user-email reconciliation. The order matters when
		// --replace drops a target user via cascade — reconciliation
		// must see the post-wipe state, not the pre-wipe state,
		// otherwise a stale "matching email" target id gets recorded
		// and the FK rewrites would point at a row that just got
		// deleted. Today users are not wiped by --replace (they're
		// global), so the ordering is defensive against future
		// schema changes.
		//
		// Before all of that, today's rights are read, and nobody is taken for
		// an account here unless an instance administrator confirmed it.
		preInsertSteps := []func(context.Context, *sql.Tx) error{func(ctx context.Context, tx *sql.Tx) error {
			// The workspace may have been deleted since the first look.
			if err := refusePostponed(ctx, manifest, RestoreTargetSpec{WorkspaceByID: DBWorkspaceByID(tx), postponed: opts.postponed}); err != nil {
				return err
			}
			confirmed, err := confirmPeople(ctx, tx, extracted.DBDump, manifest, opts)
			if err != nil {
				return err
			}
			if len(confirmed) > 0 && opts.OnPeopleConfirmed != nil {
				if err := opts.OnPeopleConfirmed(ctx, tx, confirmed); err != nil {
					return err
				}
			}
			if err := extracted.kept.stillSo(ctx, tx, extracted.DBDump); err != nil {
				return err
			}
			if err := extracted.trash.stillSo(ctx, tx, extracted.DBDump); err != nil {
				return err
			}
			if !opts.postponed {
				if artifactsRenamed, err = giveFreeNames(ctx, tx, extracted.DBDump); err != nil {
					return err
				}
			}
			return rights.remember(ctx, tx, extracted.DBDump)
		}}
		if opts.Replace {
			// --replace path: wipe every workspace-scoped row that
			// belongs to the bundle's workspace by either id
			// (re-restore into same instance) or slug (post-`dev.sh
			// nuke` fresh-bootstrap workspace with the same slug but
			// a new CUID). The bundle then lands its rows with the
			// original IDs intact.
			//
			// Resolving the bundle's workspace identity from the
			// dump directly so this works even when
			// manifest.Contents.Workspace is absent (older bundles,
			// custom dumps).
			bundleID := firstWorkspaceID(extracted.DBDump)
			bundleSlug := firstWorkspaceSlug(extracted.DBDump)
			if bundleID == "" {
				return nil, fmt.Errorf("backup: --replace requires the bundle to carry a workspace row; this one does not")
			}
			preInsertSteps = append(preInsertSteps, func(ctx context.Context, tx *sql.Tx) error {
				deleted, err := ReplaceWorkspaceContentsWithOptions(ctx, tx, bundleID, bundleSlug, replaceOpts)
				if err != nil {
					return err
				}
				if opts.Logger != nil && deleted["gridcraft_heads"] > 0 {
					opts.Logger(fmt.Sprintf("--replace --discard-workbooks: discarded %d target workbook(s) before restoring bundle content", deleted["gridcraft_heads"]))
				}
				if opts.Logger != nil && len(deleted) > 0 {
					opts.Logger(fmt.Sprintf("--replace: wiped target workspace state before restore (%d tables touched)", len(deleted)))
				}
				return nil
			})
		}
		// User reconciliation runs ALWAYS, not only under --replace.
		// The canonical "same admin email on source and target"
		// scenario produces UNIQUE(email) collisions on naive
		// INSERT OR IGNORE; bundle row drops and dependent
		// crew_members.user_id orphans → FK violation → restore
		// aborts. Aligning bundle user IDs to matching target IDs
		// (and rewriting every FK) makes the restore land cleanly.
		preInsertSteps = append(preInsertSteps, func(ctx context.Context, tx *sql.Tx) error {
			remap, matched, err := reconcileUsersByEmail(ctx, tx, extracted.DBDump)
			if err != nil {
				return err
			}
			reconcileTranscriptUsers(extracted.DBDump, remap)
			reconciledUsers = matched
			if opts.Logger != nil && len(remap) > 0 {
				opts.Logger(fmt.Sprintf("user reconciliation: aligned %d bundle user(s) to target by email", len(remap)))
			}
			return nil
		})
		// Rows the restored workspaces already held before this restore
		// must not be upgraded by a replay (see snapshotReplayGuard). Taken
		// after the --replace wipe, so a replaced workspace guards nothing.
		replayScope := database.NewRestoreReplayScope(restoredWorkspaceIDs(extracted.DBDump), replayVersions)
		var replayGuard restoreReplayGuard
		if len(replayVersions) > 0 {
			preInsertSteps = append(preInsertSteps, func(ctx context.Context, tx *sql.Tx) error {
				var err error
				if replayGuard, err = snapshotReplayGuard(ctx, tx, replayVersions, replayScope.WorkspaceIDs); err != nil || opts.postponed {
					return err
				}
				return replayGuard.addReturning(ctx, tx, replayVersions, extracted.DBDump)
			})
		}
		var returningSkills []string
		if !opts.postponed {
			preInsertSteps = append(preInsertSteps, func(ctx context.Context, tx *sql.Tx) (err error) {
				returningSkills, err = skillsComingBack(ctx, tx, extracted.DBDump)
				return err
			})
		}
		var commitTx *sql.Tx
		importedEnvironmentCrews := map[string]bool{}
		var existingTranscriptChats map[string]bool
		hooks := &RestoreDumpHooks{
			legacySourceVersions: manifest.SchemaMigrationVersions,
			credentialRelations:  relationChecks,
			relationsReady:       true,
			replayRows:           replayScope.Inserted,
			memberRemovals:       memberRemovals,
			rights:               rights,
			RejectNoOp:           opts.postponed,
			keepsArtifacts:       extracted.kept != nil,
			// Provenance for the DR resume (#1716), written only for a
			// rewritten restore — that is the only case that creates a
			// workspace whose identity the tenant guard cannot recognise
			// later. Inside the tx, so a rolled back restore leaves no
			// claim behind.
			PostInsert: func(ctx context.Context, tx *sql.Tx) error {
				var err error
				if err = extracted.kept.fenceReturning(ctx, tx, extracted.DBDump); err != nil {
					return err
				}
				// Before anything else reads the restored rows: a replay
				// can retire a grant or add an approval they depend on.
				if migrationReplays, err = runRestoreReplays(ctx, tx, replayVersions, replayScope, opts.Logger); err != nil {
					return err
				}
				// Every bundle, not only older ones: a skill keeps its id
				// across a restore, so a fork can land on its source's row.
				detached, err := database.ReconcileRestoredSkillOwners(ctx, tx, restoredWorkspaceIDs(extracted.DBDump))
				if err != nil {
					return errors.Join(ErrRestoreBackfillFailed, err)
				}
				if detached > 0 && opts.Logger != nil {
					opts.Logger(fmt.Sprintf("WARNING: %d skill assignment(s) of the restored agents were dropped: "+
						"the skill belongs to another workspace on this instance (skill names are instance-wide, "+
						"so a fork cannot hold its own copy). Import the skill under a new name in the restored workspace.", detached))
				}
				if err := replayGuard.restore(ctx, tx); err != nil {
					return errors.Join(ErrRestoreBackfillFailed, err)
				}
				if err := ownReturningSkills(ctx, tx, returningSkills, firstWorkspaceID(extracted.DBDump)); err != nil {
					return errors.Join(ErrRestoreBackfillFailed, err)
				}
				if _, err := checkedTranscriptChats(ctx, tx, extracted.DBDump, true); err != nil {
					return err
				}
				transcripts, err = stageAgentChatTranscripts(ctx, opts.ConversationRoot, extracted, false, existingTranscriptChats)
				if err != nil {
					return err
				}

				if err := servicePlan.insertFences(ctx, tx); err != nil {
					return err
				}
				commitTx = tx
				if !skipDocker {
					return nil
				}
				return recordForkOrigin(ctx, tx, opts, manifest, extracted.DBDump, bundleCrewSlugs)
			},
			PreCommit: func(ctx context.Context) error {

				if err := servicePlan.importImages(ctx, opts.ServiceSnapshots); err != nil {
					return err
				}
				if err := pageApply(ctx); err != nil {
					return err
				}
				if err := memoryBlobsRestore(ctx); err != nil {
					return err
				}
				if err := attachmentsRestore(ctx, false); err != nil {
					return err
				}
				if err := dockerRestore(ctx); err != nil {
					return err
				}
				if err := selectRestoredEnvironments(ctx, commitTx, extracted, envOutcomes, importedEnvironmentCrews); err != nil {
					return err
				}
				if err := servicePlan.renewCommitFences(ctx, commitTx); err != nil {
					return err
				}
				if len(transcripts.stages) > 0 && opts.LockTranscripts != nil {
					var err error
					transcriptRelease, err = opts.LockTranscripts(ctx)
					if err != nil {
						return err
					}
				}
				if err := transcripts.reconcile(ctx, false, opts.Replace); err != nil {
					return err
				}
				if err := attachmentStats.verifyLanded(opts.AttachmentRoot, extracted.DBDump); err != nil {
					return err
				}
				return transcripts.publish()
			},
			PreInsert: func(ctx context.Context, tx *sql.Tx) error {
				// The writer transaction now excludes all cross-process
				// admissions. Publish renewed target leases just before commit.
				stopServiceLease()
				if err := servicePlan.dropOldFences(ctx, tx); err != nil {
					return err
				}
				for _, step := range preInsertSteps {
					if err := step(ctx, tx); err != nil {
						return err
					}
				}
				for _, crew := range extracted.DBDump.Tables["crews"] {
					id := rowString(crew, "id")
					var exists bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id=?)`, id).Scan(&exists); err != nil {
						return err
					}
					if !exists {
						importedEnvironmentCrews[id] = true
					}
				}

				if !opts.Replace {
					var err error
					existingTranscriptChats, err = checkedTranscriptChats(ctx, tx, extracted.DBDump, false)
					if err != nil {
						return err
					}
				}
				return nil
			},
		}
		s, err := RestoreDumpTxHooks(ctx, db, extracted.DBDump, hooks)
		if err != nil && !errors.Is(err, ErrNoOpRestore) {
			return nil, err
		}
		serviceDatabaseCommitted = err == nil
		// Rollback/publication cleanup must complete while writers are fenced, but
		// schema backfills, reporting and slow post-commit work need no file lock.
		finishErr := transcripts.finish(serviceDatabaseCommitted)
		transcripts = &transcriptRestore{}
		if transcriptRelease != nil {
			transcriptRelease()
			transcriptRelease = nil
		}
		if serviceDatabaseCommitted && opts.OnDatabaseCommit != nil {
			opts.OnDatabaseCommit(context.WithoutCancel(ctx))
		}
		if finishErr != nil {
			return nil, finishErr
		}
		stats = s
		warnSecurityLevelClamps(opts.Logger, stats.SecurityLevelClamps, stats.SecurityLevelClamped, false)
		warnDroppedColumns(opts.Logger, stats.DroppedColumns, stats.ColumnsDropped, false)
		warnIssueCountersMigrated(opts.Logger, stats.IssueCountersMigrated, false)
		warnCapabilityTokensReminted(opts.Logger, capabilityTokensReminted, false)
	} else {
		if err := memoryBlobsRestore(ctx); err != nil {
			return nil, err
		}
		if err := attachmentsRestore(ctx, false); err != nil {
			return nil, err
		}
		if err := dockerRestore(ctx); err != nil {
			return nil, err
		}
	}

	// Replay forward-migration backfill hooks. The bundle's manifest
	// records the migrations applied on the source instance; any
	// migration applied on the TARGET but absent from the manifest
	// represents schema that did not exist when the backup was taken.
	// Pure ADD COLUMN migrations need no special handling (DB DEFAULT
	// covers them); migrations that need to populate new columns on
	// existing rows register a RestoreBackfillFunc via migrate.go so
	// the restored rows get the same treatment.
	//
	// Use the same verified ledger as the scoped SQL replays. A second
	// read could fail after commit and silently omit hooks.
	// Runs AFTER RestoreDumpTx commits — the rows we want to backfill
	// must already be visible. A hook failure surfaces as
	// ErrRestoreBackfillFailed; the admin must investigate because the
	// main restore is already committed.
	if extracted.DBDump != nil && !opts.DryRun && len(manifest.SchemaMigrationVersions) > 0 && !(stats.RowsSeen > 0 && stats.RowsInserted == 0) {
		if err := replayVerifiedBackfills(ctx, db, targetApplied, manifest.SchemaMigrationVersions, opts.Logger); err != nil {
			return nil, err
		}
	}

	// #2009: did what landed on the TARGET match what the manifest
	// recorded, table by table? Distinct from payloadMismatches above —
	// that one asks whether the bundle is what it claims to be; this one
	// asks whether the insert pass actually landed it. A table can come up
	// short here for reasons that already have their own, more specific
	// report (a dropped key column — #2034 — or a PK collision INSERT OR
	// IGNORE swallowed); this is the summary that catches whatever those
	// don't. Empty on a dry run — stats.RowsInsertedByTable is nil there,
	// since nothing was inserted to compare.
	//
	// expectedInsertCounts adjusts the recorded side first: skills,
	// (partially) users, and (partially) issue_counters are
	// excluded/discounted because their shortfall is the designed outcome
	// of an INSERT OR IGNORE or a legitimate pre-#1797 counter merge, not
	// a sign anything went wrong — see its doc comment.
	notLanded := maps.Clone(stats.RightsNotRestored)
	if notLanded == nil {
		notLanded = map[string]int{}
	}
	for table, n := range stats.RevokedRowsKept {
		notLanded[table] += n
	}
	if !opts.postponed {
		for table, n := range stats.RowsHere {
			notLanded[table] += n
		}
		for table, n := range extracted.kept.leftOut() {
			notLanded[table] += n
		}
		for table, n := range extracted.trash.leftOut() {
			notLanded[table] += n
		}
	}
	expectedInserts := expectedInsertCountsKeeping(manifest.Contents.TableRowCounts, reconciledUsers, stats.IssueCountersRowsCollapsed, notLanded)
	// The fork appends an admin membership before email reconciliation.
	// A successful re-chain appends one notice per touched workspace.
	// Require those inserts in addition to every recorded journal entry.
	if _, recorded := expectedInserts[journalEntriesTable]; recorded {
		expectedInserts[journalEntriesTable] += journalChainResigned.Workspaces
	}
	if n, recorded := expectedInserts[artifactAddressesTable]; recorded {
		expectedInserts[artifactAddressesTable] = max(0, n-len(addressesKeptOut))
	}
	if _, recorded := expectedInserts["mission_comments"]; recorded {
		expectedInserts["mission_comments"] += stats.notesAdded
	}
	rowsInsertedShortfalls := compareRowCounts(expectedInserts, stats.RowsInsertedByTable)
	warnRowCountMismatches(opts.Logger, "rows inserted", rowsInsertedShortfalls)

	// No-op restore detection: the bundle carried rows but every one
	// of them collided with an existing primary key and INSERT OR
	// IGNORE silently dropped it. The classic cause is "restore into
	// the same instance that produced the bundle" — the admin thinks
	// they rolled state back but nothing changed. Surface a loud
	// warning via a dedicated error so CLI + API both show it.
	if opts.postponed && stats.RowsSeen > 0 && stats.RowsInserted == 0 {
		// Carry the same metadata as the success path so callers
		// inspecting RestoreResult alongside ErrNoOpRestore (audit
		// log writers, the API handler's webhook emit) see the same
		// shape and don't lose DockerPhaseSkipped / DroppedCrewFilesystems
		// / RestoredWorkspaceID just because the no-op path fired.
		return &RestoreResult{
			Manifest:               manifest,
			RestoredWs:             firstWorkspaceSlug(extracted.DBDump),
			RestoredWorkspaceID:    firstWorkspaceID(extracted.DBDump),
			CrewsCount:             len(manifest.Contents.Crews),
			RowsInserted:           0,
			DockerPhaseSkipped:     skipDocker,
			DroppedCrewFilesystems: droppedCrewFilesystems,
			SecurityLevelClamped:   stats.SecurityLevelClamped,
			SecurityLevelClamps:    stats.SecurityLevelClamps,
			// A no-op restore whose bundle also carried unknown columns is
			// the one case where the two diagnoses compete: the generic
			// "every PK collided" message is wrong if what actually
			// happened is that the key columns were dropped. Carrying the
			// skew out here is what lets the operator tell them apart.
			ColumnsDropped:            stats.ColumnsDropped,
			DroppedColumns:            stats.DroppedColumns,
			IssueCountersMigrated:     stats.IssueCountersMigrated,
			PayloadRowCountMismatches: payloadMismatches,
			RowsInsertedShortfalls:    rowsInsertedShortfalls,
			AttachmentsRestored:       attachmentStats.Restored,
			AttachmentsAlreadyPresent: attachmentStats.AlreadyPresent,
			AttachmentsMissing:        attachmentStats.Missing,
			AttachmentsConflicts:      attachmentStats.Conflicts,
			Incomplete:                restoreIncomplete(),
			RevokedRowsKept:           stats.RevokedRowsKept,
			AddressesKeptOut:          addressesKeptOut,
		}, fmt.Errorf("%w: 0 of %d rows inserted — every primary key collided with an existing row. Restore into a clean target instance, or supply --as-workspace to re-scope IDs (workspace scope only)", ErrNoOpRestore, stats.RowsSeen)
	}

	return &RestoreResult{
		Manifest:            manifest,
		RestoredWs:          firstWorkspaceSlug(extracted.DBDump),
		RestoredWorkspaceID: firstWorkspaceID(extracted.DBDump),
		CrewsCount:          len(manifest.Contents.Crews),
		// Set on the ordinary path too, not just the resume: reporting 0
		// here while crews_count says 4 would be a fresh way of lying
		// about what landed, in a field added to stop exactly that.
		CrewsRestored:             crewsRestored,
		CrewFiles:                 crewFiles,
		RowsHere:                  stats.RowsHere,
		RowsInserted:              stats.RowsInserted,
		DockerPhaseSkipped:        skipDocker,
		DroppedCrewFilesystems:    droppedCrewFilesystems,
		SecurityLevelClamped:      stats.SecurityLevelClamped,
		SecurityLevelClamps:       stats.SecurityLevelClamps,
		ColumnsDropped:            stats.ColumnsDropped,
		DroppedColumns:            stats.DroppedColumns,
		IssueCountersMigrated:     stats.IssueCountersMigrated,
		PayloadRowCountMismatches: payloadMismatches,
		RowsInsertedShortfalls:    rowsInsertedShortfalls,

		JournalEntriesResigned:     journalChainResigned.Entries,
		JournalCheckpointsResigned: journalChainResigned.Checkpoints,
		CapabilityTokensReminted:   capabilityTokensReminted,
		AttachmentsRestored:        attachmentStats.Restored,
		AttachmentsAlreadyPresent:  attachmentStats.AlreadyPresent,
		AttachmentsMissing:         attachmentStats.Missing,
		AttachmentsConflicts:       attachmentStats.Conflicts,
		Incomplete:                 restoreIncomplete(),
		UsersCreated:               stats.UsersCreated,
		InstanceRolesDropped:       stats.InstanceRolesDropped,
		RevokedRowsKept:            stats.RevokedRowsKept,
		LinksOfDeletedKeys:         stats.LinksOfDeletedKeys,
		RightsNotRestored:          stats.RightsNotRestored,
		ArtifactsKept:              extracted.kept.count(),
		StayInTrash:                extracted.trash.count(),
		ArtifactsRenamed:           artifactsRenamed,
		Changes:                    append(stats.Changes, extracted.trash.unclear()...),
		InvitationsWaiting:         stats.InvitationsWaiting,
		SwitchedOff:                stats.SwitchedOff,
		WorkEnded:                  stats.WorkEnded,
		EnvironmentRebuilds:        stats.EnvironmentRebuilds,
		MigrationReplays:           migrationReplays,
		AddressesKeptOut:           addressesKeptOut,
	}, nil
}

// firstWorkspaceID returns the "id" of the first workspace row in
// the dump — after RemapIDs this is the freshly generated CUID, so
// callers can populate RestoreResult.RestoredWorkspaceID without a
// second lookup.
func firstWorkspaceID(dump *DBDump) string {
	if dump == nil {
		return ""
	}
	rows, ok := dump.Tables["workspaces"]
	if !ok || len(rows) == 0 {
		return ""
	}
	if s, ok := rows[0]["id"].(string); ok {
		return s
	}
	return ""
}

// rewriteWorkspaceSlug updates the single workspace row in the dump
// so --as-workspace <slug> lands under the new identity. The ID (PK)
// stays stable; only slug + display name change here.
func rewriteWorkspaceSlug(dump *DBDump, newSlug string) {
	rows, ok := dump.Tables["workspaces"]
	if !ok || len(rows) == 0 {
		return
	}
	rows[0]["slug"] = newSlug
	rows[0]["name"] = newSlug
}

// rewriteCrewSlug does the equivalent for crew-scope restores.
// recordForkOrigin writes the provenance row for a rewritten restore:
// which bundle this workspace was forked from, and which local crew each
// of the bundle's crews became.
//
// bundleCrewSlugs is the crews table's ORIGINAL slugs by row position,
// snapshotted before the rewrites; the dump's crew rows now carry the
// post-remap identities at the same positions. Pairing them is what lets
// a later --files-only resume address the crew this restore created
// rather than the one the bundle names — which, on a same-instance
// restore, is the source crew whose live data would be overwritten.
//
// A length mismatch means something reordered or resized the crews table
// between the snapshot and here; rather than guess at the pairing, record
// no map. The resume then refuses with a clear message instead of
// writing a crew's files into a different crew.
func recordForkOrigin(ctx context.Context, tx *sql.Tx, opts RestoreOptions, manifest *Manifest, dump *DBDump, bundleCrewSlugs []string) error {
	if dump == nil {
		return nil
	}
	workspaceID := firstWorkspaceID(dump)
	if workspaceID == "" {
		return nil
	}
	crews := map[string]RestoreOriginCrew{}
	rows := dump.Tables["crews"]
	if len(rows) == len(bundleCrewSlugs) {
		for i, r := range rows {
			bundleSlug := bundleCrewSlugs[i]
			if bundleSlug == "" {
				continue
			}
			id, _ := r["id"].(string)
			slug, _ := r["slug"].(string)
			if id == "" {
				continue
			}
			crews[bundleSlug] = RestoreOriginCrew{ID: id, Slug: slug, AttachmentPaths: dump.chatAttachmentPaths[id]}
		}
	} else {
		slog.Warn("backup restore: crew row count changed during rewrite; recording origin without a crew map",
			"snapshot", len(bundleCrewSlugs), "after", len(rows), "workspace_id", workspaceID)
	}
	return RecordRestoreOrigin(ctx, tx, RestoreOrigin{
		WorkspaceID:       workspaceID,
		BundleSHA256:      manifest.Checksums.PayloadSHA256,
		BundlePath:        opts.Path,
		CrewsByBundleSlug: crews,
		RestoredAt:        time.Now().UTC(),
		RestoredBy:        opts.Actor.UserID,
	})
}

func rewriteCrewSlug(dump *DBDump, crewID, newSlug string) {
	rows, ok := dump.Tables["crews"]
	if !ok {
		return
	}
	for _, r := range rows {
		if r["id"] == crewID {
			r["slug"] = newSlug
			r["name"] = newSlug
			return
		}
	}
}

// replayVerifiedBackfills walks the migrations the TARGET has applied
// but the BUNDLE did not, and invokes any registered backfill hook so
// columns added post-backup get sensible values on the restored rows.
// Each hook runs in its own transaction so one failure does not strand
// a half-applied backfill. Failure returns ErrRestoreBackfillFailed
// wrapping the inner error.
//
// Hook authors: RestoreBackfillFunc REQUIRES idempotency. The retry
// path after a partial failure re-executes earlier hooks against the
// same rows; a non-idempotent hook compounds on each retry. See the
// type comment in internal/database/migrate.go for the full contract
// and idiomatic recipes.
func replayVerifiedBackfills(ctx context.Context, db *sql.DB, applied, bundleVersions []int, logger func(string)) error {
	if len(applied) == 0 {
		return nil
	}
	bundleSet := make(map[int]bool, len(bundleVersions))
	for _, v := range bundleVersions {
		bundleSet[v] = true
	}
	var missing []int
	for _, v := range applied {
		if !bundleSet[v] {
			missing = append(missing, v)
		}
	}
	sort.Ints(missing)
	for _, v := range missing {
		fn := database.RestoreBackfillFor(v)
		if fn == nil {
			continue
		}
		if logger != nil {
			logger(fmt.Sprintf("restore backfill: replaying v%d", v))
		}
		// errors.Join keeps both the sentinel (so callers can use
		// errors.Is(err, ErrRestoreBackfillFailed)) AND the underlying
		// DB/tx error (so errors.As can reach the driver's concrete
		// type). A plain %w chain here could only carry one of the two
		// because fmt.Errorf supports a single wrapped error.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return errors.Join(
				ErrRestoreBackfillFailed,
				fmt.Errorf("backup: begin tx for backfill v%d: %w", v, err),
			)
		}
		if err := fn(ctx, tx, slog.Default()); err != nil {
			_ = tx.Rollback()
			return errors.Join(
				ErrRestoreBackfillFailed,
				fmt.Errorf("backup: run backfill v%d: %w", v, err),
			)
		}
		if err := tx.Commit(); err != nil {
			return errors.Join(
				ErrRestoreBackfillFailed,
				fmt.Errorf("backup: commit backfill v%d: %w", v, err),
			)
		}
	}
	return nil
}

// firstWorkspaceSlug returns the slug of the first (and typically only)
// workspace row in the dump, for populating RestoreResult.RestoredWs.
func firstWorkspaceSlug(dump *DBDump) string {
	if dump == nil {
		return ""
	}
	rows, ok := dump.Tables["workspaces"]
	if !ok || len(rows) == 0 {
		return ""
	}
	if s, ok := rows[0]["slug"].(string); ok {
		return s
	}
	return ""
}

// ErrPlaintextBundleRefused is the refusal for a bundle whose manifest says
// its payload is plaintext while the caller supplied a key. It wraps
// ErrInvalidManifest.
var ErrPlaintextBundleRefused = fmt.Errorf("%w: the bundle claims to be unencrypted although a key was supplied", ErrInvalidManifest)

// checkPlaintextBundle refuses the plaintext downgrade. The manifest is
// plain JSON beside the payload and is protected by neither the key nor the
// payload checksum, so flipping encryption.enabled to false and replacing the
// payload is all it takes to make a passphrase restore read rows nobody
// sealed. No release writes a plaintext bundle (create refuses
// --no-encrypt, upload refuses one), so a caller who brings a key expects
// an encrypted payload and a plaintext one is refused unless the caller
// explicitly allows a legacy plaintext bundle.
//
// A restore with no key at all keeps reading a plaintext bundle: that is the
// only way the development bundles written before encryption became
// mandatory restore, and the caller who supplied nothing was not relying on
// the key to vouch for the payload. It is logged as such.
func checkPlaintextBundle(m *Manifest, opts RestoreOptions) error {
	if m == nil || m.Encryption.Enabled {
		return nil
	}
	keySupplied := opts.Passphrase != "" || len(opts.Identities) > 0
	if keySupplied && !opts.AllowPlaintextLegacy {
		return fmt.Errorf("%w. A passphrase or identity was given, but this bundle's manifest says its payload is not encrypted. "+
			"No Crewship release writes unencrypted bundles, and the manifest is not protected by the key, "+
			"so this is either a development bundle from before encryption was required or a bundle whose encryption was stripped after it was written. "+
			"Nothing was restored. Restore an unmodified copy of the bundle; only if you know this is a legacy unencrypted bundle, "+
			"retry with --allow-plaintext-legacy (API: allow_plaintext_legacy)",
			ErrPlaintextBundleRefused)
	}
	msg := "restoring an unencrypted legacy bundle: its contents are vouched for only by its own manifest"
	slog.Warn("backup restore: " + msg)
	if opts.Logger != nil {
		opts.Logger("WARNING: " + msg)
	}
	return nil
}

// restoreReplayVersions returns, in ascending order, the migrations the
// target has applied that the bundle's manifest does not list and that have
// a scoped restore replay (database.RestoreReplayFor).
func restoreReplayVersions(applied, bundleVersions []int) []int {
	bundleSet := make(map[int]bool, len(bundleVersions))
	for _, v := range bundleVersions {
		bundleSet[v] = true
	}
	var out []int
	for _, v := range applied {
		if !bundleSet[v] && database.RestoreReplayFor(v) != nil {
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out
}

// restoredWorkspaceIDs names the workspaces a restore writes: every workspace
// row of the dump, after any fork remap. A crew bundle carries its one parent
// workspace row.
func restoredWorkspaceIDs(dump *DBDump) []string {
	if dump == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range dump.Tables["workspaces"] {
		if id := rowString(r, "id"); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// runRestoreReplays re-applies, inside the restore transaction, the data
// transform of every file migration in versions to the restored workspaces.
// An in-place upgrade ran those transforms over the rows that existed
// then; a bundle taken before them lands its rows in the old shape after they
// ran here. Without the replay a restored copy differs from an upgraded one:
// revoked grants come back, approvals are missing.
//
// Inside the transaction, so a failed replay rolls the whole restore back
// instead of leaving it committed and half-migrated. Returns the versions it
// ran.
func runRestoreReplays(ctx context.Context, tx *sql.Tx, versions []int, scope database.RestoreReplayScope, logger func(string)) ([]int, error) {
	if len(versions) == 0 || len(scope.WorkspaceIDs) == 0 {
		return nil, nil
	}
	var ran []int
	for _, v := range versions {
		fn := database.RestoreReplayFor(v)
		if fn == nil {
			continue
		}
		if logger != nil {
			logger(fmt.Sprintf("restore replay: re-applying migration v%d to the restored workspace(s), because the bundle predates it", v))
		}
		if err := fn(ctx, tx, scope); err != nil {
			return ran, errors.Join(
				ErrRestoreBackfillFailed,
				fmt.Errorf("backup: re-apply migration v%d to the restored rows (the restore was rolled back, nothing was written): %w", v, err),
			)
		}
		ran = append(ran, v)
	}
	return ran, nil
}

// Migrations whose replay widens what a row allows rather than narrowing it:
// the MCP binding approval marker, routine http step approvals and skill
// ownership. Their replays are scoped by workspace, so a restore into an
// existing workspace could also reach the target's own rows.
const (
	replayMCPBindingApproval   = 20261205151434
	replayRoutineHTTPApprovals = 20261205185757
	replaySkillOwnership       = 20261217183356
)

// restoreReplayGuard holds the target's own rows, present in a restored
// workspace before the restore inserted anything, that a widening replay
// must leave as they are. After the upgrade ran here, an unapproved MCP
// binding or a routine without step approvals is a deliberate state (a
// MANAGER binding, an approval dropped by a non-admin change); a restore of
// an old bundle must not approve it.
type restoreReplayGuard struct {
	bindings      []string
	pipelines     []string
	unownedSkills []string
}

// snapshotReplayGuard records those rows. It runs inside the restore
// transaction before the inserts, after any --replace wipe.
func snapshotReplayGuard(ctx context.Context, tx *sql.Tx, versions []int, workspaceIDs []string) (restoreReplayGuard, error) {
	var g restoreReplayGuard
	if len(workspaceIDs) == 0 {
		return g, nil
	}
	scope, err := json.Marshal(workspaceIDs)
	if err != nil {
		return g, err
	}
	if slices.Contains(versions, replayMCPBindingApproval) {
		if g.bindings, err = queryIDs(ctx, tx,
			`SELECT b.id FROM agent_mcp_bindings b JOIN agents a ON a.id = b.agent_id
			  WHERE b.credential_approved_by IS NULL
			    AND a.workspace_id IN (SELECT value FROM json_each(?))`, string(scope)); err != nil {
			return g, fmt.Errorf("backup: record the target's unapproved MCP bindings before the restore replay: %w", err)
		}
	}
	if slices.Contains(versions, replayRoutineHTTPApprovals) {
		if g.pipelines, err = queryIDs(ctx, tx,
			`SELECT p.id FROM pipelines p
			  WHERE p.workspace_id IN (SELECT value FROM json_each(?))
			    AND NOT EXISTS (SELECT 1 FROM routine_http_credential_approvals ap WHERE ap.pipeline_id = p.id)`, string(scope)); err != nil {
			return g, fmt.Errorf("backup: record the target's unapproved routines before the restore replay: %w", err)
		}
	}
	if slices.Contains(versions, replaySkillOwnership) {
		// A restored assignment can make an existing unowned skill look
		// like the workspace's own, even if it had no holders before the
		// restore. Protect those rows too. The catalogue is instance-wide.
		if g.unownedSkills, err = queryIDs(ctx, tx,
			`SELECT id FROM skills WHERE workspace_id IS NULL AND source != 'BUNDLED'`); err != nil {
			return g, fmt.Errorf("backup: record unowned skills before the restore replay: %w", err)
		}
	}
	return g, nil
}

// restore puts the guarded rows back as they were before the replays ran.
// A guarded routine had no approval row before the restore, and a bundle
// that predates the approvals table carries none, so every approval row it
// has now came from the replay.
func (g restoreReplayGuard) restore(ctx context.Context, tx *sql.Tx) error {
	if len(g.unownedSkills) > 0 {
		ids, err := json.Marshal(g.unownedSkills)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE skills SET workspace_id = NULL
			  WHERE workspace_id IS NOT NULL AND id IN (SELECT value FROM json_each(?))`, string(ids)); err != nil {
			return fmt.Errorf("backup: keep the target's unowned skills unowned after the restore replay: %w", err)
		}
	}
	if len(g.bindings) > 0 {
		ids, err := json.Marshal(g.bindings)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_mcp_bindings SET credential_approved_by = NULL
			  WHERE credential_approved_by IS NOT NULL AND id IN (SELECT value FROM json_each(?))`, string(ids)); err != nil {
			return fmt.Errorf("backup: keep the target's unapproved MCP bindings unapproved after the restore replay: %w", err)
		}
	}
	if len(g.pipelines) > 0 {
		ids, err := json.Marshal(g.pipelines)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM routine_http_credential_approvals WHERE pipeline_id IN (SELECT value FROM json_each(?))`, string(ids)); err != nil {
			return fmt.Errorf("backup: keep the target's unapproved routines unapproved after the restore replay: %w", err)
		}
	}
	return nil
}

// addReturning: a replay approves what the history of an upgraded server would
// have approved. A routine that comes back waits for somebody here instead.
func (g *restoreReplayGuard) addReturning(ctx context.Context, tx *sql.Tx, versions []int, dump *DBDump) error {
	if !slices.Contains(versions, replayRoutineHTTPApprovals) {
		return nil
	}
	keys := primaryKeys{}
	for _, row := range dump.Tables["pipelines"] {
		here, err := hereToday(ctx, tx, keys, "pipelines", row)
		if err != nil {
			return err
		}
		if !here {
			g.pipelines = append(g.pipelines, rowString(row, "id"))
		}
	}
	return nil
}

func queryIDs(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
