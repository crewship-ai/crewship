package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A chat file opened as a Sheet follows the Sheet's rules wherever it leaves the
// editor: for an agent as a file, and for the Artifacts library.

// chatSheetFile says what is known about the results in a version of a chat
// file's Sheet; nil when they can be used or the file was never opened as one.
type chatSheetFile func(ctx context.Context, workspaceID, chatID, attachmentID string, version int64) (*sheetNotCalculated, error)

func (d *craftNativeDocumentsHTTP) chatSheetFile(ctx context.Context, workspaceID, chatID, attachmentID string, version int64) (*sheetNotCalculated, error) {
	if d.recalculations == nil {
		return nil, nil
	}
	scope := mooring.EditLeaseScope{WorkspaceID: workspaceID}
	err := d.recalculations.db.QueryRowContext(ctx, `SELECT page_id FROM chat_attachment_documents
		WHERE attachment_id=? AND chat_id=? AND workspace_id=? AND application=? AND state='ready'`, attachmentID, chatID, workspaceID, craftapps.Sheet).Scan(&scope.ArtifactID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found, err := d.recalculations.about(ctx, scope, version)
	if found != nil && found.calculating() && !d.recalculations.available(ctx) {
		found.Reason = "engine_off"
	}
	return found, err
}

// chatSheetFile is looked up per call, as chatDocumentExport.
func (r *Router) chatSheetFile(ctx context.Context, workspaceID, chatID, attachmentID string, version int64) (*sheetNotCalculated, error) {
	if r.craftNativeDocuments == nil {
		return nil, nil
	}
	return r.craftNativeDocuments.chatSheetFile(ctx, workspaceID, chatID, attachmentID, version)
}

// chatDocumentShareBody is optional. ShareAnyway is the version of a Sheet with
// formulas Crewship cannot calculate that the person decided to share.
type chatDocumentShareBody struct {
	ShareAnyway string `json:"share_anyway"`
}

func readChatDocumentShare(w http.ResponseWriter, r *http.Request) (anyway int64, err error) {
	var body chatDocumentShareBody
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&body); errors.Is(err, io.EOF) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return 0, errors.New("invalid share request")
	}
	if body.ShareAnyway == "" {
		return 0, nil
	}
	return craftNativeVersion(body.ShareAnyway)
}

// chatSheetShareRefused is a refusal with the version it is about.
type chatSheetShareRefused struct {
	error
	version int64
}

func (e *chatSheetShareRefused) Unwrap() error { return e.error }

// shareChatDocument puts the document into the library, unless it already is
// there. The current version of a Sheet needs usable results, or the person's
// decision about exactly that version.
func (d *craftNativeDocumentsHTTP) shareChatDocument(ctx context.Context, scope mooring.EditLeaseScope, application, user string, anyway int64) error {
	sheet := application == craftapps.Sheet && d.recalculations != nil
	if sheet {
		// Checks a file nobody looked at, which no transaction may wait for.
		if _, err := d.recalculations.about(ctx, scope, 0); err != nil {
			return err
		}
	}
	tx, err := d.human.pages.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Shared, the document counts as a page of the library from now on. Read before the update, which
	// already counts it; a document that is shared already needs no room.
	full := pages.CheckCap(ctx, tx, scope.WorkspaceID)
	res, err := tx.ExecContext(ctx, `UPDATE chat_attachment_documents SET shared_at = ? WHERE page_id = ? AND workspace_id = ? AND shared_at IS NULL`,
		tsformat.Format(time.Now()), scope.ArtifactID, scope.WorkspaceID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if full != nil {
		return full
	}
	var notify func()
	if sheet {
		var version int64
		if err = tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&version); err != nil {
			return err
		}
		err = d.recalculations.shareFence(ctx, tx, scope, version, sheetPerson{})
		var refused *sheetShareRefused
		if errors.As(err, &refused) && refused.code == sheetShareUnconfirmed && anyway == version {
			found, _, e := sheetResultsKnown(ctx, tx, scope, version)
			if e != nil {
				return e
			}
			notify, err = d.auditSheetDecision(ctx, tx, scope, user, auditActionSheetShareAnyway, "Chose to share a Sheet version with formulas Crewship cannot calculate", version, found)
		}
		if refused != nil && err != nil {
			return &chatSheetShareRefused{err, version}
		}
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if notify != nil {
		notify()
	}
	return nil
}

func replyChatSheetShare(w http.ResponseWriter, err error) bool {
	var about *chatSheetShareRefused
	var refused *sheetShareRefused
	if !errors.As(err, &about) || !errors.As(err, &refused) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusConflict, map[string]string{"error": refused.message, "code": refused.code, "version": strconv.FormatInt(about.version, 10)})
	return true
}
