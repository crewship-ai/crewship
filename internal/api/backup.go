package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/journal"
)

// BackupHandler serves the /api/v1/admin/backups endpoints. Every route
// acts on the one workspace the request names and requires OWNER or ADMIN
// of it, or an instance administrator, who need not be a member
// (authedAdmin / authedAdminWrite in the router). Each handler double-checks
// via canAdministerInstance to avoid accidental downgrades when a caller
// supplies a stale token.
//
// The handler depends on backup.DockerOps (an abstraction implemented
// by backup.MobyDockerOps) rather than the concrete *docker.Client,
// keeping the HTTP layer honest about the provider pattern and
// trivially mockable from unit tests.

type BackupHandler struct {
	db              *sql.DB
	logger          *slog.Logger
	appleContainers bool             // crews run in Apple containers, which a backup cannot read
	dockerOps       backup.DockerOps // nil-safe: Create/Restore fall back to pure-DB mode
	// crewshipVersion is stamped into created manifests so restores on
	// future binaries can report what produced each bundle. Injected by
	// the router from main's build-info; empty string when unknown.
	crewshipVersion string
	// crewContainerName maps a crew (id, slug) to its Docker container name.
	// Injected by the router from the active ContainerProvider so the
	// per-instance prefix (e.g. "crewship-3-team-" on instance 3) is
	// honored — the previous hardcoded "crewship-team-" prefix broke
	// every non-default instance. The crew id is required (not just the
	// slug) so names stay globally unique across tenants on a shared
	// daemon (audit C1). Falls back to the hardcoded prefix when nil so
	// unit tests + early-init code still build.
	crewContainerName func(id, slug string) string
	// journal is the workspace event emitter. WriteAuditLog dual-emits
	// audit.entity_* entries when this is non-nil so backup admin
	// actions (create / delete / unlock / rotate / download) surface in
	// the unified Crew Journal alongside operational events. nil maps
	// to noopEmitter via the SetJournal setter below.
	journal journal.Emitter
	// memoryBlobRoot is the content-addressed memory-version blob
	// directory ({MemoryRoot}/versions) — the SAME path
	// r.memoryVersionsBlobRoot already resolves for the memory-versions
	// content-drilldown endpoint. Wired by SetMemoryBlobRoot so
	// CreateBackup can collect memory_versions blobs into the bundle
	// and RestoreBackup can land them back + rewrite payload_ref.
	// Empty disables both (matches the rest of the memory subsystem's
	// "empty BlobRoot disables versioning" convention).
	// In-process restore is deliberately unavailable while the live Mooring
	// controller is configured. Disable it and restart before recovery; a SQL
	// restore alone cannot retire original process-local admissions and sockets.
	mooringHTTPEnabled  bool
	lockTranscripts     func(context.Context) (func(), error)
	snapshotTranscripts func(context.Context) (func(), error)
	memoryBlobRoot      string
	pageProjectsPath    string
	// attachmentRoot is the storage root attachment blobs live under
	// (attachments/<workspace>/<sha[:2]>/<sha>) — the router's storagePath,
	// the same root AttachmentHandler writes to. Create collects the blobs
	// the dump's attachments rows reference; Restore writes them back.
	// Empty collects/lands none, and the manifest / report say so.
	attachmentRoot        string
	serviceSnapshots      backup.ServiceSnapshotRuntime
	notifyDatabaseRestore func(context.Context)
}

// NewBackupHandler constructs a BackupHandler. dockerOps may be nil
// in test setups; Create/Restore then run in pure-DB mode (useful for
// restoring a workspace that has no crews with containers).

func NewBackupHandler(db *sql.DB, logger *slog.Logger, dockerOps backup.DockerOps, crewshipVersion string) *BackupHandler {
	return &BackupHandler{db: db, logger: logger, dockerOps: dockerOps, crewshipVersion: crewshipVersion, journal: noopEmitter{}}
}

// SetJournal wires a journal emitter so backup admin actions land in
// the unified Crew Journal in addition to the audit_logs table. Pass
// nil (or skip the call) to keep the existing audit_logs-only path.
func (h *BackupHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

// SetCrewContainerName injects the slug→container-name mapping from the
// active ContainerProvider. Called by the router after the provider is
// known. Without this, multi-instance setups (crewship_1, _2, _3) would
// all collide on "crewship-team-<slug>" and backups would try to pause
// containers that don't exist with that name on the current instance.
func (h *BackupHandler) SetCrewContainerName(fn func(id, slug string) string) {
	h.crewContainerName = fn
}

// SetMemoryBlobRoot wires the content-addressed memory-version blob
// directory so Create/Restore can carry memory_versions blobs through
// the bundle instead of silently leaving them behind (see
// internal/backup/memoryblobs.go). Router wires this from the same
// r.memoryVersionsBlobRoot the memory-versions content-drilldown
// endpoint already uses.
func (h *BackupHandler) SetMemoryBlobRoot(root string) {
	h.memoryBlobRoot = root
}

// SetAttachmentRoot wires the storage root attachment blobs live under so
// bundles carry the files and not only the attachments rows.
func (h *BackupHandler) SetAttachmentRoot(root string) {
	h.attachmentRoot = root
}

// createRequest is the JSON body of POST /api/v1/admin/backups.
//
// Exactly one of Passphrase or Recipient must be set. Recipient is an
// `age1…` X25519 public key; Passphrase is a user-supplied secret run
// through scrypt. NoEncrypt is still parsed so a client that sends it gets
// a clear refusal rather than a silently encrypted bundle it cannot open:
// every new bundle is encrypted, because agent home folders inside it can
// hold credentials (~/.aws, ~/.ssh, tool logins) the vault never sealed.

type createRequest struct {
	RecoverServices bool   `json:"recover_services,omitempty" yaml:"recover_services,omitempty"`
	Scope           string `json:"scope"` // "crew" or "workspace"
	// ScopeLevel selects which per-crew sections the collector
	// pulls in: "quick" (workspace + memory), "standard" (default,
	// adds /home/agent + /opt/crew-tools), or "full" (adds
	// /var/lib so service data — redis, postgresql, ... — survives
	// a wipe-and-restore cycle). Empty resolves to "standard".
	ScopeLevel string `json:"scope_level,omitempty"`
	CrewID     string `json:"crew_id,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
	Recipient  string `json:"recipient,omitempty"`
	NoEncrypt  bool   `json:"no_encrypt,omitempty"`
	OutputDir  string `json:"output_dir,omitempty"`
}

type createResponse struct {
	Path          string    `json:"path"`
	Size          int64     `json:"size_bytes"`
	SHA256        string    `json:"payload_sha256"`
	FormatVersion int       `json:"format_version"`
	Scope         string    `json:"scope"`
	ScopeLevel    string    `json:"scope_level,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	Encrypted     bool      `json:"encrypted"`
	// MissingContainerCrews names provisioned crews whose container was
	// absent from the daemon, so the bundle carries their DB rows and
	// none of their files (#2612). Emitted unconditionally (nil for a
	// complete bundle) so a client never has to distinguish absent from
	// empty.
	MissingContainerCrews []string `json:"missing_container_crews"`
	// Attachment files the bundle carries / could not carry, and every gap
	// the manifest records (always an array).
	AttachmentsIncluded int                     `json:"attachments_included"`
	AttachmentsMissing  int                     `json:"attachments_missing"`
	Incomplete          []backup.IncompleteItem `json:"incomplete"`
}

// errNoEncryptRefused is the answer to no_encrypt=true on a new bundle.
const errNoEncryptRefused = "no_encrypt is no longer accepted: every new backup is encrypted, because agent home folders in a bundle can hold credentials (~/.aws, ~/.ssh, tool logins). Supply a passphrase or an age recipient"

// Create handles POST /api/v1/admin/backups. Runs the backup inline;
// typical durations are seconds-to-minute so no async job queue yet.

func (h *BackupHandler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	workspaceID := WorkspaceIDFromContext(ctx)
	role := backupActorRole(ctx)

	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}
	if user == nil || workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	scope := backup.Scope(req.Scope)
	if !scope.Valid() || scope == backup.ScopeInstance {
		replyError(w, http.StatusBadRequest, "scope must be 'crew' or 'workspace'")
		return
	}
	// Normalise + validate the trimmed crew_id so a whitespace-only
	// value is rejected server-side and the canonical form is what
	// CreateBackup sees. Direct API callers that skip the UI trim also
	// get caught by this.
	trimmedCrewID := strings.TrimSpace(req.CrewID)
	if scope == backup.ScopeCrew && trimmedCrewID == "" {
		replyError(w, http.StatusBadRequest, "crew_id required for crew scope")
		return
	}
	// Trim ONLY for the "is this a real selector or whitespace
	// padding?" gate. The actual encryption secret stays as the user
	// supplied it — Restore reads req.Passphrase verbatim, so any
	// silent rewrite here would create a bundle the same admin
	// could not decrypt afterwards. A "   "-only passphrase still
	// gets blocked because trimmedPassphrase is empty for selector
	// counting purposes.
	trimmedPassphrase := strings.TrimSpace(req.Passphrase)
	trimmedRecipient := strings.TrimSpace(req.Recipient)

	// New bundles are always encrypted. A bundle carries agent home
	// folders, and those can hold credentials the vault never sealed
	// (~/.aws, ~/.ssh, tool logins) — a plaintext bundle is a plaintext
	// copy of them. NoEncrypt survives only for reading legacy bundles and
	// for library-level tests.
	if req.NoEncrypt {
		replyError(w, http.StatusBadRequest, errNoEncryptRefused)
		return
	}
	// Exactly-one encryption selector: Passphrase or Recipient.
	encryptionSelectors := 0
	if trimmedPassphrase != "" {
		encryptionSelectors++
	}
	if trimmedRecipient != "" {
		encryptionSelectors++
	}
	if encryptionSelectors == 0 {
		replyError(w, http.StatusBadRequest, "passphrase or recipient required: every backup is encrypted")
		return
	}
	if encryptionSelectors > 1 {
		replyError(w, http.StatusBadRequest, "exactly one of passphrase / recipient may be supplied")
		return
	}

	ops := h.dockerOps

	// Explicit passphrase vs recipient wire — no prefix sniffing. CLI
	// and UI send the mode they picked, server parses the matching
	// field. An accidental age1-shaped passphrase no longer gets
	// silently reinterpreted as an X25519 recipient.
	var passphrase string
	var recipients []age.Recipient
	if trimmedRecipient != "" {
		// age public keys are bech32, so trimming-then-parsing is
		// safe and saves a "spurious whitespace" failure mode.
		rec, err := backup.ParseRecipient(trimmedRecipient)
		if err != nil {
			replyError(w, http.StatusBadRequest, "invalid age recipient: "+err.Error())
			return
		}
		recipients = []age.Recipient{rec}
	} else {
		// Use the user-supplied passphrase verbatim so Restore (which
		// reads req.Passphrase unchanged) can decrypt with the exact
		// same characters the admin typed.
		passphrase = req.Passphrase
	}

	// Constrain custom output directory to live under the default so an
	// admin cannot use POST /backups as a write primitive to arbitrary
	// host paths. validateBackupPath handles the symlink + prefix
	// checks we already use for Inspect / Restore / Download.
	outputDir := req.OutputDir
	if outputDir != "" {
		// output_dir reaches every staging and environment-store path of the
		// run. Reject traversal here, beside the request, as well as in
		// validateBackupPath, which also refuses symlinks and anything
		// outside the backups directory.
		if strings.Contains(outputDir, "..") {
			replyError(w, http.StatusBadRequest, "invalid backup path")
			return
		}
		if err := validateBackupPath(outputDir); err != nil {
			// Log the specific reason (which may include the backups
			// directory path) server-side only; return a generic message
			// so the client-facing response never leaks the absolute dir.
			h.logger.Warn("backup output_dir rejected", "error", err.Error())
			replyError(w, http.StatusBadRequest, "invalid backup path")
			return
		}
	}

	level := backup.ScopeLevel(strings.TrimSpace(req.ScopeLevel))
	if level == "" {
		level = backup.DefaultScopeLevel
	}
	if !level.Valid() {
		replyError(w, http.StatusBadRequest, "scope_level must be 'quick', 'standard', or 'full'")
		return
	}

	result, err := backup.CreateBackup(ctx, h.db, backup.CreateOptions{
		Scope:                     scope,
		Level:                     level,
		WorkspaceID:               workspaceID,
		CrewID:                    trimmedCrewID,
		OutputDir:                 outputDir,
		CrewshipVersion:           h.crewshipVersion,
		Actor:                     backup.Actor{UserID: user.ID, Email: user.Email, Role: role},
		Passphrase:                passphrase,
		Recipients:                recipients,
		CrewContainerName:         h.resolveCrewContainerName(),
		DockerOps:                 ops,
		AppleContainers:           h.appleContainers,
		BlobRoot:                  h.memoryBlobRoot,
		PageProjectsPath:          h.pageProjectsPath,
		AttachmentRoot:            h.attachmentRoot,
		ConversationRoot:          h.attachmentRoot,
		LockTranscripts:           h.createTranscriptLock(),
		ServiceSnapshots:          h.serviceSnapshots,
		RecoverServiceMaintenance: req.RecoverServices,
	})
	if err != nil {
		h.logger.Warn("backup create failed", "error", err, "workspace", workspaceID, "user", user.ID)
		status := statusForBackupError(err)
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	WriteAuditLog(ctx, h.db, h.journal, "backup.create", "backup", result.Path, user.ID, workspaceID, map[string]interface{}{
		"scope":          string(scope),
		"scope_level":    string(result.Manifest.ScopeLevel),
		"size_bytes":     result.Size,
		"payload_sha256": result.SHA256,
		"encrypted":      result.Manifest.Encryption.Enabled,
		// #2612: which provisioned crews' files this bundle does NOT
		// carry — the audit row is where "was this backup complete?"
		// gets answered days later.
		"missing_container_crews": result.MissingContainerCrews,
	})

	// Index the bundle in backup_catalog so the admin UI list view
	// does not have to filesystem-scan on every refresh. Failure to
	// catalogue does NOT fail the create — the bundle is safely on
	// disk either way; the admin just loses the fast-list affordance
	// for that row and gets back-filled on next startup scan.
	catEntry := backup.CatalogEntryFromResult(result, result.Manifest)
	if catEntry.CreatedBy == "" {
		catEntry.CreatedBy = user.Email
	}
	if err := backup.UpsertCatalogEntry(ctx, h.db, catEntry); err != nil {
		h.logger.Warn("backup catalog upsert failed", "error", err, "path", result.Path)
	}

	writeJSON(w, http.StatusCreated, createResponse{
		Path:                  result.Path,
		Size:                  result.Size,
		SHA256:                result.SHA256,
		FormatVersion:         result.Manifest.FormatVersion,
		Scope:                 string(result.Manifest.Scope),
		ScopeLevel:            string(result.Manifest.ScopeLevel),
		CreatedAt:             result.Manifest.CreatedAt,
		Encrypted:             result.Manifest.Encryption.Enabled,
		MissingContainerCrews: result.MissingContainerCrews,
		AttachmentsIncluded:   result.Manifest.Contents.AttachmentsIncluded,
		AttachmentsMissing:    result.Manifest.Contents.AttachmentsMissing,
		Incomplete:            nonNilIncomplete(result.ReportedGaps()),
	})
	if len(result.MissingContainerCrews) > 0 {
		h.logger.Warn("backup created without files for crews whose containers could not be read",
			"crews", result.MissingContainerCrews, "path", result.Path, "workspace_id", workspaceID, "user", user.ID)
	}
}

// List handles GET /api/v1/admin/backups.

type restoreRequest struct {
	RecoverServices bool   `json:"recover_services,omitempty" yaml:"recover_services,omitempty"`
	Path            string `json:"path"`
	Passphrase      string `json:"passphrase,omitempty"`
	// Identity is one age secret key, X25519 ("AGE-SECRET-KEY-1…") or
	// post-quantum ("AGE-SECRET-KEY-PQ-1…"): the private half of the key
	// the bundle was sealed to at create-with-recipient time. When
	// the bundle was sealed with --recipient, the holder of the
	// matching identity is the only one who can decrypt; the API
	// previously exposed only Passphrase, which made age-recipient
	// bundles impossible to restore via the admin UI / REST without
	// dropping into the CLI on the host.
	Identity    string `json:"identity,omitempty"`
	AsWorkspace string `json:"as_workspace,omitempty"`
	AsCrew      string `json:"as_crew,omitempty"`
	// Replace, when true, wipes existing target rows matching the
	// bundle's workspace (by id OR slug) before INSERT. Canonical
	// disaster-recovery path: after `dev.sh nuke` the fresh-bootstrap
	// workspace has a new CUID but the same slug — --replace clears
	// the conflicting target so the bundle lands with original IDs.
	Replace bool `json:"replace,omitempty"`
	// DiscardWorkbooks acknowledges that Replace destroys the target's
	// workbooks, which no bundle contains. Without it Replace refuses (409)
	// a target holding any workbook. Only valid together with Replace.
	DiscardWorkbooks bool `json:"discard_workbooks,omitempty"`
	DryRun           bool `json:"dry_run,omitempty"`
	// FilesOnly lands ONLY the per-crew container filesystem state, into
	// the crews of the caller's current workspace. It is step 3 of the
	// disaster-recovery flow, and it is authorised by the provenance row
	// the rewriting restore wrote — never by the flag alone (#1716).
	FilesOnly bool `json:"files_only,omitempty"`
	// AllowPlaintextLegacy accepts a bundle whose manifest says its payload
	// is not encrypted. No released Crewship writes such a bundle and upload
	// refuses one, so without this flag a plaintext bundle is refused: with a
	// key by backup.RestoreBackup (RestoreOptions.AllowPlaintextLegacy), and
	// without one here (refusePlaintextWithoutKey). Only a caller restoring a
	// legacy development bundle written before encryption was required sets it.
	AllowPlaintextLegacy bool `json:"allow_plaintext_legacy,omitempty"`
	// ConfirmPeople is the code from the refusal that lists which people of the
	// bundle are taken for accounts on this server. Instance administrators only.
	ConfirmPeople string `json:"confirm_people,omitempty"`
}

// errPlaintextBundleNoFlag is the refusal for a no-key restore of a bundle
// whose manifest says it is not encrypted.
const errPlaintextBundleNoFlag = "this bundle's manifest says its payload is not encrypted. No Crewship release writes unencrypted bundles, " +
	"and the manifest is not protected by any key, so this is either a development bundle from before encryption was required or a bundle whose encryption was stripped after it was written. " +
	"Nothing was restored. Restore an unmodified copy of the bundle; only if you know this is a legacy unencrypted bundle, set allow_plaintext_legacy (CLI: --allow-plaintext-legacy)"

// refusePlaintextWithoutKey reports whether a restore that supplies no key
// must be refused because the bundle claims to be plaintext and the caller
// did not opt in. With a key, backup.RestoreBackup makes the same refusal
// itself (checkPlaintextBundle). A manifest that cannot be read is left to
// the restore, which reports why.
func refusePlaintextWithoutKey(ctx context.Context, req restoreRequest, identities []age.Identity) bool {
	if req.AllowPlaintextLegacy || req.Passphrase != "" || len(identities) > 0 {
		return false
	}
	m, err := backup.Inspect(ctx, req.Path)
	if err != nil || m == nil {
		return false
	}
	return !m.Encryption.Enabled
}

// Restore handles POST /api/v1/admin/backups/restore.

func (h *BackupHandler) Restore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	role := backupActorRole(ctx)
	workspaceID := WorkspaceIDFromContext(ctx)

	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}
	if user == nil {
		replyError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	if h.mooringHTTPEnabled {
		replyError(w, http.StatusConflict, "disable Mooring and restart before restoring")
		return
	}
	var req restoreRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Path == "" {
		replyError(w, http.StatusBadRequest, "path required")
		return
	}
	if req.DiscardWorkbooks && !req.Replace {
		replyError(w, http.StatusBadRequest, "discard_workbooks applies only to replace")
		return
	}
	if err := backup.PostponedRestore(req.Replace, req.AsWorkspace, req.AsCrew); err != nil {
		replyError(w, statusForBackupError(err), err.Error())
		return
	}
	instanceAdmin, err := h.restoreCallerIsInstanceAdmin(ctx, user)
	if err != nil {
		replyInternalError(w, h.logger, "authorize restore", err)
		return
	}
	// Replace wipes the content of the whole workspace. Today's members and
	// roles are put back, but removing everything made since the backup is as
	// much as deleting the workspace, which only an OWNER may do. The dry run
	// is refused too, so a preview never promises a restore the caller cannot run.
	if req.Replace && RoleFromContext(ctx) != "OWNER" && !instanceAdmin {
		h.logger.Warn("backup restore replace denied", "workspace_id", workspaceID, "user", user.ID, "role", RoleFromContext(ctx))
		replyError(w, http.StatusForbidden, "replace requires the workspace OWNER or an instance administrator, because it wipes the workspace and its membership; ask an owner to run it, or restore without replace")
		return
	}
	if err := validateBackupPath(req.Path); err != nil {
		// Log the specific reason (which may include the backups directory
		// path) server-side only; return a generic message so the
		// client-facing response never leaks the absolute dir.
		h.logger.Warn("backup restore path rejected", "error", err.Error())
		replyError(w, http.StatusBadRequest, "invalid backup path")
		return
	}
	// Existence check returns 404 before RestoreBackup gets a chance
	// to fail with "open bundle: no such file" (which maps to 500).
	// Routed through backup.Exists rather than os.Stat to preserve
	// the provider-pattern boundary that the HTTP layer MUST NOT
	// cross (per internal/**/*.go guideline).
	if _, err := backup.Exists(ctx, req.Path); err != nil {
		if errors.Is(err, backup.ErrBundleNotFound) {
			replyError(w, http.StatusNotFound, "backup not found")
			return
		}
		replyError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Cross-tenant write guard: the bundle must either match the
	// caller's current workspace (by id OR slug — slug match covers
	// the post-`dev.sh nuke` DR scenario where the fresh-bootstrap
	// workspace has a NEW CUID but the same slug as the source) OR
	// the caller's instance must have no workspace yet (canonical
	// "first restore on a fresh instance" DR path). Otherwise
	// reject with 403 so an admin can't restore another tenant's
	// bundle into their workspace context.
	//
	// Pre-fix this handler dropped the binding entirely, which
	// CodeRabbit flagged as a cross-tenant write risk (issue #594
	// comment, internal/api/backup.go:348). This re-introduces the
	// check in a way that allows DR while blocking cross-tenant
	// abuse.
	authCtx := ctx
	if instanceAdmin {
		// allowRestore reads the instance-admin mark from the context. An
		// instance admin who is also a member of this workspace reaches the
		// handler through the member path, which does not set the mark, so
		// stamp what the lookup above established.
		authCtx = context.WithValue(ctx, ctxInstanceAdmin, true)
	}
	allowed, denyReason, err := allowRestore(authCtx, h.db, req.Path, workspaceID, req.FilesOnly)
	if err != nil {
		h.logger.Warn("backup restore authorization probe failed", "error", err, "path", req.Path)
		replyError(w, http.StatusInternalServerError, "authorize restore: "+err.Error())
		return
	}
	if !allowed {
		h.logger.Warn("backup restore denied", "reason", denyReason, "path", req.Path, "workspace_id", workspaceID, "user", user.ID)
		replyError(w, http.StatusForbidden, denyReason)
		return
	}
	if !instanceAdmin {
		ok, err := administersBundleSource(ctx, h.db, req.Path, workspaceID, user.ID)
		if err != nil {
			replyInternalError(w, h.logger, "authorize restore: source workspace", err)
			return
		}
		if !ok {
			h.logger.Warn("backup restore denied", "reason", "source workspace", "workspace_id", workspaceID, "user", user.ID)
			replyError(w, http.StatusForbidden, "this backup was made of another workspace on this server; an instance administrator must restore it")
			return
		}
	}

	ops := h.dockerOps

	var identities []age.Identity
	if id := strings.TrimSpace(req.Identity); id != "" {
		parsed, err := backup.ParseIdentity(id)
		if err != nil {
			replyError(w, http.StatusBadRequest, "invalid age identity: "+err.Error())
			return
		}
		identities = []age.Identity{parsed}
	}
	if refusePlaintextWithoutKey(ctx, req, identities) {
		h.logger.Warn("backup restore of an unencrypted bundle refused", "path", req.Path, "workspace_id", workspaceID, "user", user.ID)
		replyError(w, http.StatusBadRequest, errPlaintextBundleNoFlag)
		return
	}

	result, err := backup.RestoreBackup(ctx, h.db, backup.RestoreOptions{
		Path:                      req.Path,
		Passphrase:                req.Passphrase,
		Identities:                identities,
		AsWorkspace:               req.AsWorkspace,
		AsCrew:                    req.AsCrew,
		Replace:                   req.Replace,
		DiscardWorkbooks:          req.DiscardWorkbooks,
		DryRun:                    req.DryRun,
		FilesOnly:                 req.FilesOnly,
		ResumeWorkspaceID:         workspaceID,
		OnDatabaseCommit:          h.notifyDatabaseRestore,
		Actor:                     backup.Actor{UserID: user.ID, Email: user.Email, Role: role},
		DockerOps:                 ops,
		ContainerFor:              h.resolveCrewContainerName(),
		BlobRoot:                  h.memoryBlobRoot,
		PageProjectsPath:          h.pageProjectsPath,
		AttachmentRoot:            h.attachmentRoot,
		ConversationRoot:          h.attachmentRoot,
		LockTranscripts:           h.lockTranscripts,
		ServiceSnapshots:          h.serviceSnapshots,
		RecoverServiceMaintenance: req.RecoverServices,
		AllowPlaintextLegacy:      req.AllowPlaintextLegacy,
		InstanceAdmin:             instanceAdmin,
		ConfirmPeople:             req.ConfirmPeople,
		OnPeopleConfirmed: func(ctx context.Context, tx *sql.Tx, people []backup.PersonMatch) error {
			return auditInstance(ctx, r, tx, "instance.backup_people_confirmed", "backup", filepath.Base(req.Path), workspaceID, map[string]any{"people": people})
		},
		Logger: func(msg string) {
			h.logger.Info("backup restore", "message", msg, "path", req.Path, "workspace_id", workspaceID)
		},
	})
	if err != nil {
		h.logger.Warn("backup restore failed", "error", err, "path", req.Path, "user", user.ID)
		// A failed restore is recorded too — "what went wrong last Tuesday"
		// is exactly what an operator comes back to ask. A no-op restore
		// returns a result alongside its error; keep what it says.
		failed := map[string]any{"error": err.Error()}
		if result != nil {
			failed["result"] = restoreResponseFrom(result)
		}
		reportID := h.recordRestoreReport(ctx, req, user.ID, restoreTarget(req, result, workspaceID), backup.ClassifyRestore(result, err), failed)
		writeJSON(w, statusForBackupError(err), map[string]string{"error": err.Error(), "report_id": reportID})
		return
	}

	// Distinct audit action for dry-runs so an admin reading the
	// audit log can tell the difference between "verified that this
	// bundle would restore" and "actually restored data". Both are
	// worth recording for compliance, but they are NOT the same
	// event — the dry-run mutated nothing in workspaces / crews /
	// agents, only this audit row itself.
	auditAction := "backup.restore"
	if req.DryRun {
		auditAction = "backup.restore.dry_run"
	}
	WriteAuditLog(ctx, h.db, h.journal, auditAction, "backup", req.Path, user.ID, workspaceID, map[string]interface{}{
		"scope":                  string(result.Manifest.Scope),
		"crews_count":            result.CrewsCount,
		"rows_inserted":          result.RowsInserted,
		"dry_run":                req.DryRun,
		"security_level_clamped": result.SecurityLevelClamped,
		// Recorded on the restore event itself rather than as its own
		// action: unlike a clamped credential, schema skew is a property of
		// THIS restore and of nothing else. The pair is what makes the
		// audit row answer "was this restore complete?" — which
		// rows_inserted alone cannot, because a row that failed a NOT NULL
		// after its key column was dropped is not counted anywhere else.
		"columns_dropped": result.ColumnsDropped,
		"dropped_columns": result.DroppedColumns,
		// Pre-#1797 issue_counters rows this restore translated instead of
		// losing to columns_dropped (#2034).
		"issue_counters_migrated": result.IssueCountersMigrated,
		// #2009: does the decrypted payload actually carry what the
		// manifest claimed at create time, and did the insert pass land
		// what the payload carries. Both belong on the audit row for the
		// same reason columns_dropped does — completeness the moment it
		// happened is not reconstructable later from rows_inserted alone.
		"payload_row_count_mismatches": result.PayloadRowCountMismatches,
		"rows_inserted_shortfalls":     result.RowsInsertedShortfalls,
		// A forked restore re-signs the journal chain at a new genesis;
		// the audit row is where that fact has to be findable later.
		"journal_entries_resigned":     result.JournalEntriesResigned,
		"journal_checkpoints_resigned": result.JournalCheckpointsResigned,
		// A forked restore re-mints every capability token (#2274) — a
		// fork does not inherit live capabilities. On the audit row for
		// the same reason: "which of my webhooks stopped working and
		// when" is a question asked days later.
		"capability_tokens_reminted": result.CapabilityTokensReminted,
		// Who can now sign in here that could not before, which instance
		// roles the bundle carried and did not get, which rows stayed revoked
		// because the target had revoked them, which crews rebuild their
		// environment, and which file migrations were re-applied to the
		// restored rows. Each is a question an auditor asks after the fact.
		"users_created":          result.UsersCreated,
		"instance_roles_dropped": result.InstanceRolesDropped,
		"revoked_rows_kept":      result.RevokedRowsKept,
		"rights_not_restored":    result.RightsNotRestored,
		"invitations_waiting":    result.InvitationsWaiting,
		"switched_off":           result.SwitchedOff,
		"work_ended":             result.WorkEnded,
		"artifacts_kept":         result.ArtifactsKept,
		"artifacts_renamed":      result.ArtifactsRenamed,
		"changes":                result.Changes,
		"environment_rebuilds":   result.EnvironmentRebuilds,
		"migration_replays":      result.MigrationReplays,
		"addresses_kept_out":     result.AddressesKeptOut,
		"allow_plaintext_legacy": req.AllowPlaintextLegacy,
	})
	if result.ColumnsDropped > 0 {
		h.logger.Warn("backup restore dropped columns the target schema does not have",
			"count", result.ColumnsDropped, "columns", result.DroppedColumns,
			"path", req.Path, "workspace_id", workspaceID, "user", user.ID,
			"dry_run", req.DryRun)
	}
	if len(result.PayloadRowCountMismatches) > 0 {
		h.logger.Warn("backup restore: payload row counts do not match the manifest",
			"mismatches", result.PayloadRowCountMismatches,
			"path", req.Path, "workspace_id", workspaceID, "user", user.ID,
			"dry_run", req.DryRun)
	}
	if len(result.RowsInsertedShortfalls) > 0 {
		h.logger.Warn("backup restore: fewer rows landed than the manifest recorded",
			"shortfalls", result.RowsInsertedShortfalls,
			"path", req.Path, "workspace_id", workspaceID, "user", user.ID,
			"dry_run", req.DryRun)
	}

	// A credential whose tier the restore had to rewrite gets its own
	// journal entry, not just a field on the backup.restore one (#1603).
	// The point of the record is that somebody can find it later while
	// asking "why is this credential L4?", and a number buried in the
	// metadata of a different event is not findable. It also carries the
	// credential ids, which the restore event has no business listing.
	if result.SecurityLevelClamped > 0 {
		h.logger.Warn("backup restore clamped out-of-range credential security levels",
			"count", result.SecurityLevelClamped, "path", req.Path,
			"workspace_id", workspaceID, "user", user.ID, "dry_run", req.DryRun)
		WriteAuditLog(ctx, h.db, h.journal, "credential.security_level.clamped", "backup", req.Path,
			user.ID, workspaceID, map[string]interface{}{
				"count":       result.SecurityLevelClamped,
				"credentials": result.SecurityLevelClamps,
				"clamped_to":  clampedToTier(result),
				"dry_run":     req.DryRun,
				"reason":      "the bundle carried a security_level the tier table does not define; the strictest tier is the fail-closed reading, matching keeper.SecurityLevel.Tier",
			})
	}

	resp := restoreResponseFrom(result)
	resp.Result = backup.ClassifyRestore(result, nil)
	resp.ReportID = h.recordRestoreReport(ctx, req, user.ID, restoreTarget(req, result, workspaceID), resp.Result, resp)
	writeJSON(w, http.StatusOK, resp)
}

// restoreTarget names what a restore landed in, for restore_reports: the
// restored workspace's slug when the restore got that far, else the slug
// the caller asked for, else the caller's workspace id.
func restoreTarget(req restoreRequest, result *backup.RestoreResult, workspaceID string) string {
	switch {
	case result != nil && result.RestoredWs != "":
		return result.RestoredWs
	case req.AsWorkspace != "":
		return req.AsWorkspace
	case req.AsCrew != "":
		return req.AsCrew
	}
	return workspaceID
}

// recordRestoreReport persists one restore or dry run with its report and
// returns the report id ("" if it could not be written). Best effort: the
// restore already happened, and failing the response because its record
// could not be written would hide the result it describes.
func (h *BackupHandler) recordRestoreReport(ctx context.Context, req restoreRequest, userID, target, result string, report any) string {
	raw, err := json.Marshal(report)
	if err != nil {
		h.logger.Warn("backup restore report encode failed", "error", err, "path", req.Path)
		return ""
	}
	kind := backup.RestoreKindRestore
	if req.DryRun {
		kind = backup.RestoreKindDryRun
	}
	rec, err := backup.RecordRestoreReport(ctx, h.db, backup.RestoreReport{
		Kind: kind, ActorUserID: userID, BundlePath: req.Path, Target: target, Result: result, Report: raw,
	})
	if err != nil {
		h.logger.Warn("backup restore report not recorded", "error", err, "path", req.Path)
		return ""
	}
	return rec.ID
}

// restoreResponseFrom maps a RestoreResult onto the wire shape.
func restoreResponseFrom(result *backup.RestoreResult) backupRestoreResponse {
	people := result.PeopleToConfirm
	if people == nil {
		people = []backup.PersonMatch{}
	}
	changes := result.Changes
	if changes == nil {
		changes = []backup.RestoreChange{}
	}
	crewFiles := result.CrewFiles
	if crewFiles == nil {
		crewFiles = []backup.CrewFiles{}
	}
	return backupRestoreResponse{
		PeopleToConfirm:            people,
		ConfirmPeople:              result.ConfirmPeople,
		CrewFiles:                  crewFiles,
		RowsHere:                   result.RowsHere,
		Manifest:                   result.Manifest,
		RestoredWs:                 result.RestoredWs,
		RestoredWorkspaceID:        result.RestoredWorkspaceID,
		CrewsCount:                 result.CrewsCount,
		CrewsRestored:              result.CrewsRestored,
		RowsInserted:               result.RowsInserted,
		DockerPhaseSkipped:         result.DockerPhaseSkipped,
		DroppedCrewFilesystems:     result.DroppedCrewFilesystems,
		SecurityLevelClamped:       result.SecurityLevelClamped,
		SecurityLevelClamps:        result.SecurityLevelClamps,
		ColumnsDropped:             result.ColumnsDropped,
		DroppedColumns:             result.DroppedColumns,
		IssueCountersMigrated:      result.IssueCountersMigrated,
		PayloadRowCountMismatches:  result.PayloadRowCountMismatches,
		RowsInsertedShortfalls:     result.RowsInsertedShortfalls,
		JournalEntriesResigned:     result.JournalEntriesResigned,
		JournalCheckpointsResigned: result.JournalCheckpointsResigned,
		CapabilityTokensReminted:   result.CapabilityTokensReminted,
		AttachmentsRestored:        result.AttachmentsRestored,
		AttachmentsAlreadyPresent:  result.AttachmentsAlreadyPresent,
		AttachmentsMissing:         result.AttachmentsMissing,
		AttachmentsConflicts:       result.AttachmentsConflicts,
		Incomplete:                 nonNilIncomplete(result.Incomplete),
		Environments:               nonNilEnvironments(result.Environments),
		UsersCreated:               result.UsersCreated,
		InstanceRolesDropped:       result.InstanceRolesDropped,
		RevokedRowsKept:            result.RevokedRowsKept,
		RightsNotRestored:          result.RightsNotRestored,
		InvitationsWaiting:         result.InvitationsWaiting,
		SwitchedOff:                result.SwitchedOff,
		WorkEnded:                  result.WorkEnded,
		ArtifactsKept:              result.ArtifactsKept,
		ArtifactsRenamed:           nonNilStrings(result.ArtifactsRenamed),
		Changes:                    changes,
		EnvironmentRebuilds:        nonNilStrings(result.EnvironmentRebuilds),
		MigrationReplays:           nonNilInts(result.MigrationReplays),
		AddressesKeptOut:           nonNilStrings(result.AddressesKeptOut),
	}
}

// nonNilStrings keeps a string list an array on the wire.
func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// nonNilInts keeps an integer list an array on the wire.
func nonNilInts(v []int) []int {
	if v == nil {
		return []int{}
	}
	return v
}

// nonNilEnvironments keeps `environments` an array on the wire.
func nonNilEnvironments(v []backup.EnvironmentOutcome) []backup.EnvironmentOutcome {
	if v == nil {
		return []backup.EnvironmentOutcome{}
	}
	return v
}

// nonNilIncomplete keeps `incomplete` an array on the wire, never null.
func nonNilIncomplete(items []backup.IncompleteItem) []backup.IncompleteItem {
	if items == nil {
		return []backup.IncompleteItem{}
	}
	return items
}

// backupRestoreResponse is the body of POST /api/v1/admin/backups/restore. It
// used to be a map literal, which left the OpenAPI schema
// (FinalAdminPlatformBackupRestore) with nothing to be checked against, and it
// drifted: five fields (#2251, #2245, #2009) were emitted for months without
// the spec naming them. A struct with json tags is what
// openapi_schema_keys_test.go can compare, so it stays one.
//
// Every field is emitted unconditionally, exactly as the map was — a client
// reading `journal_entries_resigned` on a plain restore gets 0, not absent.
type backupRestoreResponse struct {
	Manifest            *backup.Manifest `json:"manifest"`
	RestoredWs          string           `json:"restored_ws"`
	RestoredWorkspaceID string           `json:"restored_workspace_id"`
	CrewsCount          int              `json:"crews_count"`
	// What the bundle describes (crews_count) and what actually landed
	// (crews_restored) are different numbers, and reporting the first as
	// if it were the second is how a restore that wrote nothing reads as a
	// success.
	CrewsRestored      int  `json:"crews_restored"`
	RowsInserted       int  `json:"rows_inserted"`
	DockerPhaseSkipped bool `json:"docker_phase_skipped"`
	// The only place that names WHICH crews lost their filesystem data. It
	// was computed and then dropped on the floor here, so the CLI could
	// print the generic warning and nothing else — leaving the operator to
	// work out for themselves which crews still needed the resume (#1716).
	DroppedCrewFilesystems []string                    `json:"dropped_crew_filesystems"`
	SecurityLevelClamped   int                         `json:"security_level_clamped"`
	SecurityLevelClamps    []backup.SecurityLevelClamp `json:"security_level_clamps"`
	// Schema skew: values the bundle carried in columns this instance's
	// schema does not have, which the restore discarded (#2034). A non-zero
	// count means the restore was incomplete in a way `rows_inserted`
	// cannot show — a row whose dropped column was part of its primary key
	// never landed at all, and INSERT OR IGNORE reported nothing.
	ColumnsDropped int                    `json:"columns_dropped"`
	DroppedColumns []backup.DroppedColumn `json:"dropped_columns"`
	// Pre-#1797 issue_counters rows this restore translated instead of
	// losing to columns_dropped (#2034).
	IssueCountersMigrated int `json:"issue_counters_migrated"`
	// #2009: the two completeness comparisons — does the payload match the
	// manifest, and did the insert land what the payload carries. See
	// RestoreResult's doc comments for what distinguishes them.
	PayloadRowCountMismatches []backup.TableRowCountMismatch `json:"payload_row_count_mismatches"`
	RowsInsertedShortfalls    []backup.TableRowCountMismatch `json:"rows_inserted_shortfalls"`
	// A FORKED restore regenerates the ids the journal hash chain commits
	// to, so it has to re-sign the chain under a new genesis (#2226).
	// Reported because the fork's journal no longer links back to the
	// source's history, and an operator who is not told will read a clean
	// `verify` as provenance it does not have. Zero on a plain restore,
	// which remaps nothing.
	JournalEntriesResigned     int `json:"journal_entries_resigned"`
	JournalCheckpointsResigned int `json:"journal_checkpoints_resigned"`
	// A FORKED restore re-mints every capability token row it carries
	// (#2274): invitations, exposures, pipeline/page webhooks, public
	// links. The source's secrets keep working only against the source;
	// the fork's versions have to be re-issued. Per-table counts, so the
	// operator can see WHICH capabilities arrived revoked. nil (not an
	// empty map) on a plain restore, which re-keys nothing.
	CapabilityTokensReminted map[string]int `json:"capability_tokens_reminted"`
	// Attachment files: written, already there, absent from the bundle
	// (their downloads will 404), and left alone because a DIFFERENT file
	// already sat at the path. On a dry run, what would happen.
	AttachmentsRestored       int `json:"attachments_restored"`
	AttachmentsAlreadyPresent int `json:"attachments_already_present"`
	AttachmentsMissing        int `json:"attachments_missing"`
	AttachmentsConflicts      int `json:"attachments_conflicts"`
	// Incomplete is every gap this restore could not close — the bundle's
	// own recorded gaps plus what the restore found. Always an array.
	Incomplete []backup.IncompleteItem `json:"incomplete"`
	// Environments reports each crew's complete environment: restored,
	// rebuilt (architecture or missing layers) or skipped, with the reason
	// and the settings not carried over for safety. Always an array.
	Environments []backup.EnvironmentOutcome `json:"environments"`
	// UsersCreated counts bundle users this restore created here, each an
	// identity that can now sign in; InstanceRolesDropped those whose bundle
	// row carried an instance role that a workspace or crew bundle never
	// grants, so it was written empty. Zero on a dry run.
	UsersCreated         int `json:"users_created"`
	InstanceRolesDropped int `json:"instance_roles_dropped"`
	// RevokedRowsKept counts, per table, bundle rows not landed because the
	// target holds a revoked row with the same id: what was revoked here
	// stays revoked. null on a dry run and when nothing was kept back.
	RevokedRowsKept map[string]int `json:"revoked_rows_kept"`
	// RightsNotRestored counts, per table, memberships and grants of the bundle
	// that a restore never brings back. InvitationsWaiting is how many people
	// wait for an instance administrator to approve their invitation.
	RightsNotRestored  map[string]int `json:"rights_not_restored"`
	InvitationsWaiting int            `json:"invitations_waiting"`
	// SwitchedOff counts schedules, webhooks and automations that arrived
	// switched off.
	SwitchedOff int `json:"switched_off"`
	// WorkEnded counts runs, missions and queued work that were under way when
	// the bundle was made and are not continued.
	WorkEnded int `json:"work_ended"`
	// ArtifactsKept counts artifacts of the bundle that are here today. They
	// stay whole, as they are; nothing was added to them. ArtifactsRenamed are
	// the new names of returning artifacts whose name another one has now.
	// Always an array.
	ArtifactsKept    int      `json:"artifacts_kept"`
	ArtifactsRenamed []string `json:"artifacts_renamed"`
	// Changes lists what of the bundle did not come back as it was, or on a dry
	// run would not: consents that are asked for again, connections that are
	// off, objects that arrive with the least they can do. Always an array.
	Changes []backup.RestoreChange `json:"changes"`
	// EnvironmentRebuilds names restored crews whose recorded environment
	// image neither the bundle nor the target has; they rebuild it on their
	// next start. MigrationReplays lists the file migrations re-applied to
	// the restored workspaces because the bundle predates them. Always arrays.
	EnvironmentRebuilds []string `json:"environment_rebuilds"`
	MigrationReplays    []int    `json:"migration_replays"`
	// AddressesKeptOut names the short addresses of artifacts that were not
	// brought back. Always an array.
	AddressesKeptOut []string `json:"addresses_kept_out"`
	// PeopleToConfirm lists, on a dry run by an instance administrator, whom the
	// restore takes for an account here. ConfirmPeople is the code that confirms
	// exactly these.
	PeopleToConfirm []backup.PersonMatch `json:"people_to_confirm"`
	ConfirmPeople   string               `json:"confirm_people"`
	// CrewFiles says for each crew how many missing files were added, or on a
	// dry run would be, and how many are here and stay. Always an array.
	CrewFiles []backup.CrewFiles `json:"crew_files"`
	// RowsHere counts, per table, bundle rows that are here already and stay as
	// they are today. null on a dry run and when there are none.
	RowsHere map[string]int `json:"rows_here"`
	// Result is ok | partial | failed (backup.ClassifyRestore): partial when
	// the report names anything skipped, missing or lowered. ReportID is the
	// restore_reports row this restore was recorded as ("" if the record
	// could not be written).
	Result   string `json:"result"`
	ReportID string `json:"report_id"`
}

// clampedToTier reports the tier the restore clamped to, read off the
// clamp records rather than re-derived, so the audit entry cannot claim a
// different tier from the one actually written.
func clampedToTier(result *backup.RestoreResult) int {
	if len(result.SecurityLevelClamps) == 0 {
		return 0
	}
	return result.SecurityLevelClamps[0].To
}

// allowRestore enforces the cross-tenant write guard described in
// the Restore handler above. Three allow paths:
//
//  1. Bundle's workspace ID matches the caller's current
//     workspaceID (canonical re-restore into the same workspace).
//  2. Bundle's workspace slug matches the slug of the row at the
//     caller's current workspaceID (post-nuke fresh-bootstrap
//     with the same slug under a new id — the DR scenario the
//     previous strict ID gate broke).
//  3. The instance has zero workspaces (canonical "first restore
//     on a fresh instance" — typical after `crewship start` with
//     no bootstrap completed).
//  4. The caller is running a FILES-ONLY restore into a workspace that
//     was itself created by a rewritten restore (--as-workspace /
//     --as-crew) of THIS bundle, matched on the payload digest
//     recorded in backup_restore_origins.
//
// The files-only condition on path 4 is load-bearing, and leaving it
// out was a hole rather than a simplification. Without it the path
// authorised ANY restore of the bundle a workspace was forked from —
// including the un-flagged re-run the CLI used to print. That call has
// no rewrite flag, so it takes the ordinary docker phase, whose crew
// identities come from the MANIFEST; on a same-instance restore those
// are the source crews, and it extracts the bundle's /workspace and
// /crew straight over their live code and agent memory. INSERT OR
// IGNORE keeps the row counts looking untroubled while the data goes.
// The provenance row exists to make one specific operation possible;
// it must not widen the guard for every other one.
//
// Path 4 is #1716. Without it, the second step of the documented
// disaster-recovery flow — provision the forked crews, then land their
// container state — is refused unconditionally, because a workspace
// created by `--as-workspace X` gets a fresh id and the slug X, so it
// can match neither the bundle's id (path 1) nor its slug (path 2),
// and path 3 stopped applying the moment that same restore inserted
// its rows. The result was a DR path whose only remaining step was the
// one the guard forbade.
//
// The relaxation is narrow on purpose. It does not trust a flag, a
// slug, or the caller's assertion; it trusts a row this server wrote
// itself, inside the restoring transaction, naming the payload digest.
// A bundle that was never restored into the caller's workspace still
// gets the same 403 it always did.
//
// Returns (true, "", nil) on allow, (false, reason, nil) on deny,
// or (_, _, err) on probe failure.
func allowRestore(ctx context.Context, db *sql.DB, bundlePath, callerWorkspaceID string, filesOnly bool) (bool, string, error) {
	// Path 3: empty instance → DR escape hatch.
	var wsCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspaces`).Scan(&wsCount); err != nil {
		return false, "", fmt.Errorf("count workspaces: %w", err)
	}
	if wsCount == 0 {
		return true, "", nil
	}
	// Need the bundle's workspace identity for paths 1 and 2.
	m, err := backup.Inspect(ctx, bundlePath)
	if err != nil || m == nil {
		// Defer the real error to the restore flow which gives a
		// better message; here we just deny. Guard against
		// (nil, nil) returns explicitly — current backup.Inspect
		// always pairs nil with an error, but a defensive nil
		// check is cheap and prevents a future contract change
		// from triggering a nil-pointer panic on the next line.
		return false, "could not read bundle manifest for authorization", nil
	}
	if m.Contents.Workspace == nil {
		// No workspace anchor in the manifest: an instance-scope bundle or
		// a hand-built one. Every workspace and crew bundle this server
		// writes names its workspace, so there is nothing to bind the
		// bundle to the caller's workspace with, and the payload may name
		// any workspace on this instance. Only an instance administrator,
		// who already answers for every workspace, may restore it.
		if isAdmin, _ := ctx.Value(ctxInstanceAdmin).(bool); isAdmin {
			return true, "", nil
		}
		return false, "this bundle names no workspace, so it cannot be bound to your current workspace; an instance administrator must restore it", nil
	}
	bundleID := m.Contents.Workspace.ID
	bundleSlug := m.Contents.Workspace.Slug
	if callerWorkspaceID != "" {
		// Path 1: ID match.
		if bundleID == callerWorkspaceID {
			return true, "", nil
		}
		// Path 2: slug match against caller's workspace row.
		var callerSlug string
		err := db.QueryRowContext(ctx, `SELECT slug FROM workspaces WHERE id = ? AND deleted_at IS NULL`, callerWorkspaceID).Scan(&callerSlug)
		if err == nil && callerSlug != "" && callerSlug == bundleSlug {
			return true, "", nil
		}
		// Unexpected probe failures must surface as 500, not 403 —
		// a deny here would mask a server-side issue and confuse
		// the operator into thinking the bundle is wrong when it's
		// actually a DB hiccup. sql.ErrNoRows is the only benign
		// case (caller's workspaceID points to a deleted row) and
		// falls through to deny normally.
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, "", fmt.Errorf("lookup caller workspace slug: %w", err)
		}
		// Path 4: a FILES-ONLY restore into a workspace forked from this
		// exact bundle. Compared on the payload digest, not the path — a
		// path can be re-pointed at a different file between the two
		// restores, and what has to match is the bytes that were
		// unpacked here.
		//
		// Gated on filesOnly: see the doc comment. Any other mode
		// reaching this branch would be authorised to run the ordinary
		// docker phase against the crews the manifest names, which on
		// this instance are the source crews.
		if filesOnly {
			origin, oerr := backup.LookupRestoreOrigin(ctx, db, callerWorkspaceID)
			if oerr != nil {
				return false, "", fmt.Errorf("lookup restore origin: %w", oerr)
			}
			if origin != nil && m.Checksums.PayloadSHA256 != "" &&
				origin.BundleSHA256 == m.Checksums.PayloadSHA256 {
				return true, "", nil
			}
		}
	}
	// Generic deny — deliberately does NOT echo bundleID / bundleSlug
	// back to the client. Returning those values would let an
	// unauthenticated probe enumerate workspace slugs by trying paths.
	// The real bundle identity stays in the server-side log written by
	// the caller (Restore handler logs the workspace_id at Warn level).
	return false, "bundle is not bound to your current workspace; a backup is restored only into the workspace it was made of. To move to another server, restore a backup of the whole instance with `crewship recover`", nil
}

// administersBundleSource says whether user may use what the bundle holds: when
// the workspace it was made of is still here, they must run that one too today.
// A matching slug proves nothing, because a renamed workspace frees its slug.
func administersBundleSource(ctx context.Context, db *sql.DB, bundlePath, callerWorkspaceID, userID string) (bool, error) {
	m, err := backup.Inspect(ctx, bundlePath)
	if err != nil || m == nil || m.Contents.Workspace == nil || m.Contents.Workspace.ID == callerWorkspaceID {
		// An unreadable bundle fails in the restore with a better message.
		return true, nil
	}
	var ok bool
	err = db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM workspaces WHERE id=?1)
		OR EXISTS(SELECT 1 FROM workspace_members WHERE workspace_id=?1 AND user_id=?2 AND role IN ('OWNER','ADMIN'))`,
		m.Contents.Workspace.ID, userID).Scan(&ok)
	return ok, err
}

// Status handles GET /api/v1/admin/backups/status. Reports whether an
// advisory backup_lock row is currently held for the caller's workspace.
// Useful when Create returns 409 "another backup is already in progress"
// and the admin wants to know who has the lock and when it expires.

func bundleBelongsToWorkspace(ctx context.Context, path, workspaceID string) bool {
	if workspaceID == "" {
		return false
	}
	m, err := backup.Inspect(ctx, path)
	if err != nil || m == nil {
		return false
	}
	if m.Contents.Workspace != nil && m.Contents.Workspace.ID == workspaceID {
		return true
	}
	// Crew-scope bundles embed the parent workspace in the single
	// crew summary (CrewSummary doesn't carry the ws id directly, so
	// we fall through to the workspace summary match above for MVP).
	return false
}

// validateBackupPath refuses paths outside DefaultBackupsDir so these
// admin endpoints cannot be coerced into arbitrary-file read/write
// primitives. Symlinks are resolved before the prefix check so a
// malicious link under the backups dir (e.g.
// ~/.crewship/backups/evil -> /etc/passwd) cannot bypass the
// boundary once os.Open follows it. A future --allow-external-dir
// flag can relax this once a real use case appears.

func validateBackupPath(path string) error {
	if strings.Contains(path, "..") {
		return fmt.Errorf("path must not contain '..'")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}
	defaultDir, err := backup.DefaultBackupsDir()
	if err != nil {
		return fmt.Errorf("resolve default dir: %w", err)
	}
	absDefault, err := filepath.Abs(defaultDir)
	if err != nil {
		return fmt.Errorf("resolve default dir: %w", err)
	}
	// Reject symlinks outright: a Crewship backup file is always a
	// regular file written by us, never a symlink. Lstat probes the
	// link itself, not its target.
	if info, err := os.Lstat(absPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path must not be a symlink")
		}
	}
	// Resolve symlinks on both sides so the prefix check compares the
	// canonical paths. For a path that does not yet exist (e.g. the
	// final file name during Create), EvalSymlinks errors — walk up
	// the ancestry to the nearest existing directory, resolve that,
	// and re-append the trailing segments. Apple's /var → /private/var
	// redirect is the most common reason this matters.
	resolvedPath := resolveExistingAncestor(absPath)
	resolvedDefault := absDefault
	if rd, err := filepath.EvalSymlinks(absDefault); err == nil {
		resolvedDefault = rd
	}
	if !strings.HasPrefix(resolvedPath, resolvedDefault+string(filepath.Separator)) &&
		resolvedPath != resolvedDefault {
		return fmt.Errorf("path must live under %s", resolvedDefault)
	}
	return nil
}

// resolveExistingAncestor returns the symlink-resolved form of p using
// the closest existing directory on its way up. A leaf that does not
// yet exist still gets a canonical prefix so validateBackupPath can
// compare against a resolved default directory. When every ancestor
// fails EvalSymlinks we return the original absolute path unchanged.

func resolveExistingAncestor(p string) string {
	for dir := p; dir != "/" && dir != "." && dir != ""; dir = filepath.Dir(dir) {
		if rp, err := filepath.EvalSymlinks(dir); err == nil {
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return p
			}
			return filepath.Join(rp, rel)
		}
	}
	return p
}

// Metrics handles GET /api/v1/admin/backups/metrics. Returns the
// current in-memory counter snapshot — process-lifetime counters
// that reset on restart. The snapshot is PROCESS-WIDE (cross-workspace
// lock-held map, global counters), so workspace admins must not see
// it: the endpoint is gated to the instance-level OWNER
// (CREWSHIP_OWNER_EMAIL env) only.

func statusForBackupError(err error) int {
	if err == nil {
		return http.StatusOK
	}
	switch {
	case errors.Is(err, backup.ErrAdminRequired):
		return http.StatusForbidden
	case errors.Is(err, backup.ErrAgentRunning),
		errors.Is(err, backup.ErrLockHeld),
		errors.Is(err, backup.ErrPrivateArtifactTargetReplacement),
		errors.Is(err, backup.ErrCredentialRelationshipConflict),
		errors.Is(err, backup.ErrRevokedTargetReplacement),
		errors.Is(err, backup.ErrPeopleConflict),
		errors.Is(err, backup.ErrPeopleUnconfirmed),
		errors.Is(err, backup.ErrMissingPeople),
		errors.Is(err, backup.ErrRestorePostponed),
		errors.Is(err, backup.ErrWorkbookTargetReplacement):
		return http.StatusConflict
	case errors.Is(err, backup.ErrFormatTooNew),
		errors.Is(err, backup.ErrFormatTooOld),
		errors.Is(err, backup.ErrSchemaTooOld),
		errors.Is(err, backup.ErrInvalidManifest),
		errors.Is(err, backup.ErrInvalidScope):
		return http.StatusBadRequest
	case errors.Is(err, backup.ErrDecryption),
		errors.Is(err, backup.ErrInvalidChecksum):
		return http.StatusBadRequest
	case errors.Is(err, backup.ErrRestoreNameTaken):
		return http.StatusConflict
	case errors.Is(err, backup.ErrNoOpRestore):
		// The DB was never mutated; surface as 409 so the client sees
		// "nothing to do" rather than "internal error".
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// restoreCallerIsInstanceAdmin reports whether the caller administers the
// whole instance, not only the workspace in context. The router marks an
// instance admin who is not a member of the workspace (ctxInstanceAdmin);
// one who is also a member arrives with only their workspace role, so the
// users row is consulted as well. That lookup counts only for a session or
// a token that carries the instance:admin scope, as the instance gate
// requires, so a workspace-scoped CLI token of an instance admin keeps its
// workspace role here.
func (h *BackupHandler) restoreCallerIsInstanceAdmin(ctx context.Context, user *AuthUser) (bool, error) {
	if ok, _ := ctx.Value(ctxInstanceAdmin).(bool); ok {
		return true, nil
	}
	if user == nil || h.db == nil || !canScope(ctx, scopeInstanceAdmin) {
		return false, nil
	}
	ok, _, err := instanceAdminStatus(ctx, h.db, user.ID)
	if err != nil {
		return false, fmt.Errorf("look up instance administrator: %w", err)
	}
	return ok, nil
}

// backupActorRole is the role a backup or restore acts with: the caller's
// workspace role, or ADMIN for an instance administrator who is not a
// member of the workspace (the backup runner requires OWNER or ADMIN, and a
// restore into a new workspace grants the restoring admin this role there).
func backupActorRole(ctx context.Context) string {
	role := RoleFromContext(ctx)
	if !backup.IsAdminRole(role) && canAdministerInstance(ctx) {
		return "ADMIN"
	}
	return role
}

// resolveCrewContainerName returns the slug→container-name function
// the backup runner should use. Prefers the injected mapping (set by
// the router from the active ContainerProvider, so multi-instance
// prefixes like "crewship-3-team-" are honored), falls back to the
// default "crewship-team-" prefix only when no provider is wired —
// keeps unit tests + early-init code paths building without forcing
// every test to construct a provider stub.
func (h *BackupHandler) resolveCrewContainerName() func(id, slug string) string {
	if h.crewContainerName != nil {
		return h.crewContainerName
	}
	return func(id, slug string) string {
		name := "crewship-team-"
		if slug != "" {
			name += slug + "-"
		}
		return name + id
	}
}

// selfTestRequest is the JSON body of POST /api/v1/admin/backups/self-test.

// SetTranscriptLock coordinates host conversation files with snapshot/restore.
func (h *BackupHandler) SetTranscriptLock(lock func(context.Context) (func(), error)) {
	h.lockTranscripts = lock
}

// SetTranscriptSnapshotLock avoids flushing and closing live writers on create.
func (h *BackupHandler) SetTranscriptSnapshotLock(lock func(context.Context) (func(), error)) {
	h.snapshotTranscripts = lock
}

func (h *BackupHandler) createTranscriptLock() func(context.Context) (func(), error) {
	if h.snapshotTranscripts != nil {
		return h.snapshotTranscripts
	}
	return h.lockTranscripts
}
