package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A Word operation only has an inverse while its exact committed version is
// the head. Restoring the preceding version never replaces a later edit.
func (d *craftNativeDocumentsHTTP) undoWordCraftOperation(w http.ResponseWriter, r *http.Request, entry *craftNativeSession, store *mooring.NativeStore, lease mooring.EditLease, operation string) {
	ctx, db, scope := r.Context(), d.human.pages.db, entry.scope
	held, err := d.human.leases.Read(ctx, scope, craftNativePrincipal(entry))
	if err != nil || held.Generation != lease.Generation || held.Holder != lease.Holder {
		craftNativeDocumentError(w, mooring.ErrEditLeaseStale)
		return
	}
	change, err := loadWordCraftCommit(ctx, db, scope, operation)
	if errors.Is(err, sql.ErrNoRows) {
		replyCode(w, http.StatusNotFound, "not_found", "no saved Word change has this operation_id")
		return
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !change.Undoable || change.EnginePin != store.EnginePin() {
		replyCode(w, http.StatusConflict, "not_undoable", "this Word change cannot be undone")
		return
	}
	if !wordCraftCommitOwner(ctx, db, scope, change.ChatID, entry.source.UserID) {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	if previous, err := readCraftUndoReceipt(ctx, db, scope, operation); err == nil {
		writeJSON(w, http.StatusOK, previous)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		craftNativeDocumentError(w, err)
		return
	}
	record := func(ctx context.Context, tx *sql.Tx, version artifacts.VersionReceipt, _ []byte) error {
		if !wordCraftCommitOwner(ctx, tx, scope, change.ChatID, entry.source.UserID) {
			return errCraftNativeAccess
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO craft_version_undos(workspace_id,page_id,operation_id,version,skipped,restored,user_id,created_at)
			VALUES(?,?,?,?,0,1,?,?)`, scope.WorkspaceID, scope.ArtifactID, operation, version.Version,
			entry.source.UserID, tsformat.Format(time.Now().UTC()))
		return err
	}
	saved, err := store.RestoreRecorded(ctx, lease, change.Version, change.BaseVersion, record)
	if errors.Is(err, artifacts.ErrVersionConflict) {
		if previous, lookupErr := readCraftUndoReceipt(ctx, db, scope, operation); lookupErr == nil {
			writeJSON(w, http.StatusOK, previous)
			return
		}
		replyCode(w, http.StatusConflict, "stale_version", "the Word document changed after this operation")
		return
	}
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, craftUndoReceipt{Version: strconv.FormatInt(saved.Version, 10), Restored: 1})
}

func loadWordCraftCommit(ctx context.Context, q pageAuthQueryer, scope mooring.EditLeaseScope, operation string) (wordCraftCommitReceipt, error) {
	var receipt wordCraftCommitReceipt
	var raw []byte
	var version, base int64
	err := q.QueryRowContext(ctx, `SELECT a.receipt,o.version,o.base_version
		FROM craft_version_ops o
		JOIN chat_sheet_apply_audits a ON a.id=o.operation_id AND a.chat_id=o.chat_id AND a.run_id=o.run_id
		WHERE o.workspace_id=? AND o.page_id=? AND o.operation_id=? AND o.actor_kind='agent'
		AND a.application='wordcraft' AND a.state='saved'`, scope.WorkspaceID, scope.ArtifactID, operation).Scan(&raw, &version, &base)
	if err != nil {
		return receipt, err
	}
	return decodeWordCraftCommit(raw, scope.ArtifactID, operation, version, base)
}

func decodeWordCraftCommit(raw []byte, page, operation string, version, base int64) (wordCraftCommitReceipt, error) {
	var receipt wordCraftCommitReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.ID != operation || receipt.Application != craftapps.Word ||
		receipt.PageID != page || receipt.Version != version || receipt.BaseVersion != base || version != base+1 {
		return receipt, mooring.ErrNativeUnconfirmed
	}
	return receipt, nil
}

func wordCraftCommitOwner(ctx context.Context, q pageAuthQueryer, scope mooring.EditLeaseScope, chatID, user string) bool {
	var allowed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pages p JOIN chats c ON c.workspace_id=p.workspace_id
		WHERE p.workspace_id=? AND p.id=? AND p.owner_user_id=? AND p.owner_crew_id IS NULL
		AND p.private_audience=1 AND p.folder_id IS NULL AND p.archived_at IS NULL
		AND c.id=? AND c.created_by=p.owner_user_id AND c.visibility='private'
	)`, scope.WorkspaceID, scope.ArtifactID, user, chatID).Scan(&allowed)
	return err == nil && allowed
}

func latestWordCraftCommit(ctx context.Context, q pageAuthQueryer, scope mooring.EditLeaseScope, user string, after int64) (wordCraftCommitReceipt, bool) {
	var raw []byte
	var operation string
	var version, base int64
	err := q.QueryRowContext(ctx, `SELECT a.receipt,o.operation_id,o.version,o.base_version
		FROM craft_version_ops o
		JOIN chat_sheet_apply_audits a ON a.id=o.operation_id AND a.chat_id=o.chat_id AND a.run_id=o.run_id
		JOIN pages p ON p.workspace_id=o.workspace_id AND p.id=o.page_id
		JOIN chats c ON c.workspace_id=o.workspace_id AND c.id=o.chat_id
		WHERE o.workspace_id=? AND o.page_id=? AND o.version>? AND o.actor_kind='agent'
		AND a.application='wordcraft' AND a.state='saved'
		AND p.owner_user_id=? AND p.owner_crew_id IS NULL AND p.private_audience=1 AND p.folder_id IS NULL AND p.archived_at IS NULL
		AND c.created_by=p.owner_user_id AND c.visibility='private'
		ORDER BY o.version DESC LIMIT 1`, scope.WorkspaceID, scope.ArtifactID, after, user).Scan(&raw, &operation, &version, &base)
	if err != nil {
		return wordCraftCommitReceipt{}, false
	}
	receipt, err := decodeWordCraftCommit(raw, scope.ArtifactID, operation, version, base)
	return receipt, err == nil
}
