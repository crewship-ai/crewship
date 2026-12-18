package api

// Read-only backup endpoints — list, inspect, status, verify, metrics.
// Extracted from backup.go for readability; the handler struct and
// shared helpers stay in the main file.

import (
	"net/http"
	"path/filepath"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

type backupStatusResponse struct {
	ServiceMaintenance []backup.ServiceMaintenance `json:"service_maintenance" yaml:"service_maintenance"`
	Held               bool                        `json:"held" yaml:"held"`
	WorkspaceID        string                      `json:"workspace_id,omitempty" yaml:"workspace_id,omitempty"`
	AcquiredBy         string                      `json:"acquired_by,omitempty" yaml:"acquired_by,omitempty"`
	AcquiredAt         string                      `json:"acquired_at,omitempty" yaml:"acquired_at,omitempty"`
	ExpiresAt          string                      `json:"expires_at,omitempty" yaml:"expires_at,omitempty"`
}

func (h *BackupHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := WorkspaceIDFromContext(ctx)
	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}

	type outEntry struct {
		Path          string    `json:"path"`
		FileName      string    `json:"file_name"`
		Size          int64     `json:"size_bytes"`
		Scope         string    `json:"scope"`
		ScopeLevel    string    `json:"scope_level,omitempty"`
		Encrypted     bool      `json:"encrypted"`
		CreatedAt     time.Time `json:"created_at,omitempty"`
		FormatVersion int       `json:"format_version,omitempty"`
	}

	// Prefer the backup_catalog index — since CRE-128 every create/
	// delete keeps it in sync, so a workspace-scoped SELECT is O(rows)
	// instead of O(bundles) filesystem scan + per-file Inspect. Fall
	// back to the filesystem when the catalog is empty (fresh install,
	// pre-migration data, or a startup backfill that hasn't run yet).
	//
	// Reconcile first: prune rows whose backing file disappeared (out-
	// of-band rm, pre-CRE-159 rotate that forgot to sync). Cheap on a
	// local filesystem (one stat per row) and keeps the admin UI from
	// showing entries that would 404 on Verify/Download/Restore.
	if pruned, rerr := backup.ReconcileCatalog(ctx, h.db, workspaceID); rerr != nil {
		h.logger.Warn("backup catalog reconcile failed", "error", rerr)
	} else if len(pruned) > 0 {
		h.logger.Info("backup catalog reconciled", "pruned_count", len(pruned))
	}
	cat, err := backup.ListCatalog(ctx, h.db, workspaceID)
	if err != nil {
		h.logger.Error("backup list catalog", "workspace_id", workspaceID, "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to list backup catalog")
		return
	}
	if len(cat) > 0 {
		out := make([]outEntry, 0, len(cat))
		for _, e := range cat {
			out = append(out, outEntry{
				Path:          e.FilePath,
				FileName:      filepath.Base(e.FilePath),
				Size:          e.Size,
				Scope:         e.Scope,
				ScopeLevel:    e.ScopeLevel,
				Encrypted:     e.Encrypted,
				CreatedAt:     e.CreatedAt,
				FormatVersion: e.FormatVersion,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out})
		return
	}

	// Legacy / fallback path — scan the filesystem and filter per
	// workspace. Kept so an admin with pre-catalog bundles can still
	// list without a manual backfill step.
	dir, err := backup.DefaultBackupsDir()
	if err != nil {
		h.logger.Error("backup default-dir resolve", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to resolve backup directory")
		return
	}
	entries, err := backup.ListBackups(ctx, dir)
	if err != nil {
		h.logger.Error("backup list disk", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to list backups on disk")
		return
	}
	filtered := entries[:0]
	for _, e := range entries {
		if bundleBelongsToWorkspace(ctx, e.Path, workspaceID) {
			filtered = append(filtered, e)
		}
	}
	entries = filtered

	out := make([]outEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, outEntry{
			Path:          e.Path,
			FileName:      filepath.Base(e.Path),
			Size:          e.Size,
			Scope:         string(e.Scope),
			ScopeLevel:    string(e.ScopeLevel),
			Encrypted:     e.Encrypted,
			CreatedAt:     e.CreatedAt,
			FormatVersion: e.FormatVersion,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// Inspect handles GET /api/v1/admin/backups/inspect?path=…

func (h *BackupHandler) Inspect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := WorkspaceIDFromContext(ctx)
	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		replyError(w, http.StatusBadRequest, "path query param required")
		return
	}
	if err := validateBackupPath(path); err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !bundleBelongsToWorkspace(ctx, path, workspaceID) {
		// Either the bundle doesn't exist, failed to inspect, or
		// belongs to a different workspace. Return 404 rather than
		// 403 so we don't confirm the existence of a bundle the
		// caller is not meant to see.
		replyError(w, http.StatusNotFound, "backup not found")
		return
	}
	m, err := backup.Inspect(ctx, path)
	if err != nil {
		// Inspect can fail because the file is gone (the realistic case
		// after validateBackupPath passed) or because the bundle is
		// malformed. Either way the caller doesn't need the raw error
		// — surface "not found" and keep the detail in logs.
		h.logger.Warn("backup inspect", "error", err)
		replyError(w, http.StatusNotFound, "backup not found")
		return
	}
	writeJSON(w, http.StatusOK, backupInspectResponse{Manifest: m, IntegrityVerified: false})
}

// restoreRequest is the body of POST /api/v1/admin/backups/restore.

func (h *BackupHandler) Status(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := WorkspaceIDFromContext(ctx)
	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}
	if workspaceID == "" {
		replyError(w, http.StatusBadRequest, "workspace context required")
		return
	}

	var out backupStatusResponse
	out.WorkspaceID = workspaceID
	maintenance, err := backup.ServiceMaintenanceStatus(ctx, h.db, workspaceID)
	if err != nil {
		h.logger.Error("backup service maintenance status", "workspace_id", workspaceID, "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to query service maintenance status")
		return
	}
	out.ServiceMaintenance = maintenance
	held, err := backup.IsLockHeld(ctx, h.db, workspaceID, time.Now())
	if err != nil {
		h.logger.Error("backup lock status", "workspace_id", workspaceID, "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to query backup lock status")
		return
	}
	out.Held = held
	if held {
		// Pull the row detail so the CLI can show who / when. Errors
		// here degrade to "held=true with empty fields" rather than a
		// 500 — the lock detection itself is authoritative.
		_ = h.db.QueryRowContext(ctx,
			`SELECT acquired_by, acquired_at, expires_at FROM backup_locks WHERE workspace_id = ?`,
			workspaceID,
		).Scan(&out.AcquiredBy, &out.AcquiredAt, &out.ExpiresAt)
	}
	writeJSON(w, http.StatusOK, out)
}

// Verify handles GET /api/v1/admin/backups/verify?path=…. Opens the
// bundle, verifies the sealed payload SHA-256 against the manifest,
// and returns a VerifyResult JSON. Does NOT decrypt an ENCRYPTED bundle —
// checksum covers sealed bytes so no key is needed for that half. Handy
// for periodic bundle-rot checks ("is my 3-month-old backup still
// restorable?") that should never need to hold a passphrase.
//
// For an UNENCRYPTED bundle (#2009), it also compares the payload's actual
// per-table row counts against Manifest.Contents.TableRowCounts — see
// `valid` below, which is now false on that divergence too, not only on a
// checksum mismatch. `completeness_checked` says whether that comparison
// ran at all; when it did not (encrypted bundle, or one written before
// #2009), `valid` reflects the checksum alone and `completeness_skip_reason`
// says why. An encrypted bundle's completeness can still be checked, just
// not here — `crewship backup restore <file> --dry-run` decrypts and makes
// the same comparison.

func (h *BackupHandler) Verify(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := WorkspaceIDFromContext(ctx)
	if !h.authorizeWorkspaceBackups(w, r) {
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		replyError(w, http.StatusBadRequest, "path query param required")
		return
	}
	if err := validateBackupPath(path); err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !bundleBelongsToWorkspace(ctx, path, workspaceID) {
		replyError(w, http.StatusNotFound, "backup not found")
		return
	}
	res, err := backup.Verify(ctx, path)
	if err != nil {
		h.logger.Error("backup verify", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to verify backup")
		return
	}
	errStr := ""
	if res.Err != nil {
		errStr = res.Err.Error()
	}
	writeJSON(w, http.StatusOK, backupVerifyResponse{
		Valid:                   res.Valid,
		SizeBytes:               res.Size,
		Manifest:                res.Manifest,
		Error:                   errStr,
		CompletenessChecked:     res.CompletenessChecked,
		CompletenessSkipReason:  res.CompletenessSkipReason,
		TableRowCountMismatches: res.TableRowCountMismatches,
		ScopeShortfalls:         res.ScopeShortfalls,
	})
}

// backupVerifyResponse is the body of GET /api/v1/admin/backups/verify — a
// struct rather than the map literal it replaced so that
// openapi_schema_keys_test.go can hold FinalAdminPlatformBackupVerify to it.
// Every field is emitted unconditionally, as the map's were.
type backupVerifyResponse struct {
	Valid     bool             `json:"valid"`
	SizeBytes int64            `json:"size_bytes"`
	Manifest  *backup.Manifest `json:"manifest"`
	Error     string           `json:"error"`
	// #2009: whether the payload's row counts were compared against the
	// manifest, and what came of it. See Verify's doc comment —
	// completeness_checked=false is "not evaluated", never "confirmed
	// complete".
	CompletenessChecked     bool                           `json:"completeness_checked"`
	CompletenessSkipReason  string                         `json:"completeness_skip_reason"`
	TableRowCountMismatches []backup.TableRowCountMismatch `json:"table_row_count_mismatches"`
	// Workspace rows the source held at create time that the bundle does not
	// carry (manifest scope_reconciliation, #2009).
	ScopeShortfalls []backup.ScopeShortfall `json:"scope_shortfalls"`
}

// Unlock handles DELETE /api/v1/admin/backups/status. Force-releases
// the advisory lock for the caller's workspace regardless of owner.
// Emergency escape hatch when a crashed backup left a stale lock
// behind and the 1 h TTL has not yet fired.

func (h *BackupHandler) Metrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	if user == nil {
		replyError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	// Instance-wide counters: an instance administrator only, not a
	// workspace ADMIN. The route's instance gate marks the request; the
	// lookup covers a handler reached without it. The env owner is one by
	// definition.
	if gated, _ := ctx.Value(ctxInstanceAdmin).(bool); !gated && !isInstanceAdmin(r, h.db) {
		replyError(w, http.StatusForbidden, "instance administrator required")
		return
	}

	// Pre-fix: the snapshot's `lock_held_seconds_by_workspace` map is
	// keyed by workspace ID, so calling instance owners learned the IDs
	// of every other workspace currently holding a backup lock — even
	// workspaces they are not members of. Filter the map to the calling
	// owner's own workspace before emitting. The aggregate counters
	// (created_total / failed_total / restored_total) stay full because
	// they're scalars and don't reveal cross-workspace identity.
	snapshot := backup.Snapshot()
	wsID := WorkspaceIDFromContext(ctx)
	if wsID != "" {
		if v, ok := snapshot.LockHeld[wsID]; ok {
			snapshot.LockHeld = map[string]int64{wsID: v}
		} else {
			snapshot.LockHeld = map[string]int64{}
		}
	} else {
		// No workspace context — drop the map entirely rather than
		// leaking IDs the caller doesn't have a request scope for.
		snapshot.LockHeld = map[string]int64{}
	}
	writeJSON(w, http.StatusOK, snapshot)
}

// statusForBackupError maps a backup package error to the right HTTP
// status using sentinel errors (errors.Is) rather than substring
// matching on the message. When the backup package reworks its
// wording the status codes stay stable.

// backupInspectResponse deliberately reports metadata, not payload integrity.
type backupInspectResponse struct {
	*backup.Manifest
	IntegrityVerified bool `json:"integrity_verified"`
}
