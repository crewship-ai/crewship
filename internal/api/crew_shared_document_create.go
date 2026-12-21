package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Making the crew's document from a shared file
// (POST /api/v1/crews/{crewId}/shared-files/{attachmentId}/document).
//
// The person who shared the file opens it first. The server then makes a
// Page owned by them (never private, never in a folder), records it as the
// crew's document in state "preparing", reads the stored file itself,
// checks it against the attachment's digest and publishes it as version 1
// through the unchanged initialize path: same owner proof, storage
// admission, validation and edit lease as any new document. Only after that
// publication does the row become "ready" and the crew gain access. The
// client never supplies the content, and no other initialize or import is
// accepted for a crew's document.
//
// Anyone in the crew asking again gets the existing document. A "preparing"
// row that never published (a lost request) is taken over after a short
// time by the next request of the person who shared the file, so nothing
// stays half made.

const (
	// Native Word imports retain their own limit.
	crewSharedDocumentMaxBytes = 32 << 20
	// A shared file itself is served whole, checked against its digest first.
	crewSharedFileMaxBytes = maxChatAttachmentBytes
	// crewSharedDocumentStale is how long a document being made is left to
	// its request before the uploader's next request makes it again.
	crewSharedDocumentStale = 2 * time.Minute
)

// crewSharedPublication names the crew document a server-held initialize
// publishes.
type crewSharedPublication struct {
	pageID, workspaceID string
}

type crewSharedDocumentResponse struct {
	PageID      string `json:"page_id"`
	Slug        string `json:"slug"`
	Application string `json:"application"`
	State       string `json:"state"`
}

// crewSharedApplication names the Craft application that opens a file.
func crewSharedApplication(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".xlsx", ".xlsm":
		return "gridcraft"
	case ".docx", ".doc":
		return "wordcraft"
	}
	return ""
}

func (d *craftNativeDocumentsHTTP) crewSharedDocument(w http.ResponseWriter, r *http.Request) {
	m := d.human
	if m == nil || !m.enabled || m.clock == nil || m.pages == nil || d.sharedFiles == nil {
		craftNativeDocumentError(w, mooring.ErrNativeDisabled)
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	crewID, ws, ok := d.sharedFiles.crewSharedFilesScope(w, r)
	if !ok {
		return
	}
	db := m.pages.db
	attachmentID := r.PathValue("attachmentId")
	shared, err := loadCrewSharedFile(r, db, crewID, ws, attachmentID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "File not found")
		return
	}
	if err != nil {
		replyInternalError(w, d.sharedFiles.logger, "load crew shared file", err)
		return
	}
	filename, digest := shared.filename, shared.digest
	var uploader string
	if err = db.QueryRowContext(r.Context(), `SELECT COALESCE(uploaded_by_user_id, '') FROM attachments WHERE id = ?`, attachmentID).Scan(&uploader); err != nil {
		replyInternalError(w, d.sharedFiles.logger, "load crew shared file uploader", err)
		return
	}
	application := crewSharedApplication(filename)
	if application == "" {
		replyCode(w, http.StatusUnprocessableEntity, "unsupported", "Only Excel (.xlsx) and Word (.docx, .doc) files open as documents.")
		return
	}

	// An existing document, ready or still being made.
	var existing crewSharedDocumentResponse
	// Ready is recorded with version 1 (crewSharedRecord), never after it.
	var stale bool
	err = db.QueryRowContext(r.Context(), `SELECT d.page_id, p.slug, d.application, d.state,
		julianday(d.created_at) < julianday('now', ?)
		FROM crew_shared_documents d JOIN pages p ON p.id = d.page_id AND p.workspace_id = d.workspace_id
		WHERE d.attachment_id = ? AND d.workspace_id = ? AND d.crew_id = ?`, fmt.Sprintf("-%d seconds", int(crewSharedDocumentStale/time.Second)), attachmentID, ws, crewID).
		Scan(&existing.PageID, &existing.Slug, &existing.Application, &existing.State, &stale)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		replyInternalError(w, d.sharedFiles.logger, "load crew shared document", err)
		return
	case existing.State == "ready":
		writeJSON(w, http.StatusOK, existing)
		return
	case uploader != source.UserID:
		replyCode(w, http.StatusConflict, "preparing", "This document is still being prepared. Try again in a moment.")
		return
	default:
		if !stale {
			w.Header().Set("Retry-After", "5")
			replyCode(w, http.StatusConflict, "preparing", "This document is still being prepared. Try again in a moment.")
			return
		}
		// Abandoned: the empty Page and its row go, and it is made again below.
		if _, err = db.ExecContext(r.Context(), `DELETE FROM pages WHERE id = ? AND workspace_id = ? AND owner_user_id = ?
			AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id = pages.id)`, existing.PageID, ws, source.UserID); err != nil {
			replyInternalError(w, d.sharedFiles.logger, "clear abandoned crew shared document", err)
			return
		}
	}
	if uploader != source.UserID {
		replyCode(w, http.StatusConflict, "not_opened", "The person who shared this file has not opened it as a document yet. You can download it meanwhile.")
		return
	}
	if application == "gridcraft" && !d.workbookSheets() {
		// Sheets kept in the native format need a conversion the server does
		// not verify; they open as downloads meanwhile.
		replyCode(w, http.StatusUnprocessableEntity, "unsupported", "This file cannot be opened as a shared document on this server yet. You can download it.")
		return
	}
	// Word converts the file with its own engine: it must be installed, running
	// and open for new documents.
	if _, running := d.creationProfile(application); application == "wordcraft" && (!running || !m.apps.allows(r.Context(), application, craftapps.OpCreate)) {
		replyCode(w, http.StatusConflict, "app_off", craftAppLabel(application)+" isn't turned on. You can download the file.")
		return
	}

	// The stored bytes, checked against what was recorded at upload.
	limit, ok := shared.admitDocument(w, application)
	if !ok {
		return
	}
	defer releaseUpload(limit)
	data, _, err := d.sharedFiles.crewSharedFileBytes(r.Context(), crewID, ws, shared, limit)
	if err != nil {
		replyError(w, http.StatusBadGateway, "The file could not be read")
		return
	}
	if sum := sha256.Sum256(data); int64(len(data)) != limit || hex.EncodeToString(sum[:]) != digest {
		replyCode(w, http.StatusConflict, "source_changed", "The stored file no longer matches what was shared.")
		return
	}
	// Word keeps its native model: the Word engine converts the file before
	// anything is made (craft_native_word_import.go).
	native := data
	if application == "wordcraft" {
		if native, err = d.convertWordFile(r.Context(), data, filename); err != nil {
			if errors.Is(err, mooring.ErrEnginePreparing) {
				craftNativeDocumentError(w, err) // 503: Word's engine is still being prepared
				return
			}
			replyWordImportFailed(w)
			return
		}
	}

	pageID, err := d.createCrewSharedPage(r.Context(), ws, crewID, attachmentID, digest, application, filename, source.UserID)
	if errors.Is(err, errCrewSharedCannotCreate) {
		replyCode(w, http.StatusForbidden, "cannot_create", "Your role no longer allows creating documents. You can download the file.")
		return
	}
	if errors.Is(err, errCrewSharedBusy) {
		w.Header().Set("Retry-After", "5")
		replyCode(w, http.StatusConflict, "preparing", "This document is still being prepared. Try again in a moment.")
		return
	}
	if err != nil {
		if limit, ok := pagesLimitFrom(err); ok {
			writePagesLimit(w, limit)
			return
		}
		replyInternalError(w, d.sharedFiles.logger, "create crew shared document", err)
		return
	}
	init := r.Clone(r.Context())
	init.SetPathValue("slug", "@"+pageID)
	init.Header.Del("X-Craft-Chat")
	rec := &statusRecorder{ResponseWriter: w}
	d.initializeFrom(rec, init, &craftNativeImportSource{native: native, application: application, crew: &crewSharedPublication{pageID: pageID, workspaceID: ws}})
	if rec.statusOrDefault() != http.StatusCreated {
		// Nothing was published: the empty Page and its row go now rather
		// than waiting to be taken over.
		_, _ = db.ExecContext(context.WithoutCancel(r.Context()), `DELETE FROM pages WHERE id = ? AND workspace_id = ?
			AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id = pages.id)`, pageID, ws)
	}
}

var errCrewSharedBusy = errors.New("crew shared document is being made")

// createCrewSharedPage makes the empty Page, owned by the uploader and never
// private, with its "preparing" row, in one transaction.
func (d *craftNativeDocumentsHTTP) createCrewSharedPage(ctx context.Context, ws, crewID, attachmentID, digest, application, filename, owner string) (pageID string, err error) {
	db := d.human.pages.db
	name := strings.TrimSpace(strings.TrimSuffix(filename, filepath.Ext(filename)))
	if name == "" {
		name = filename
	}
	if len([]rune(name)) > 120 {
		name = string([]rune(name)[:120])
	}
	pageID = generateCUID()
	slug := "shared-" + strings.ToLower(pageID)
	spec := pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Slug: slug, Name: name}}
	if err = spec.ValidateEmpty(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = pages.CheckCap(ctx, tx, ws); err != nil {
		return "", err
	}
	// Making the document makes a Page: the uploader must still be allowed to
	// create Pages now, whatever role they had when they shared the file.
	var caps sql.NullString
	var role string
	if err = tx.QueryRowContext(ctx, `SELECT capabilities, role FROM workspace_members WHERE workspace_id = ? AND user_id = ? AND access_mode = 'trusted'`, ws, owner).Scan(&caps, &role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", errCrewSharedCannotCreate
		}
		return "", err
	}
	if !canRole(role, "create") && !HasCapability(resolveCapabilitiesFromRow(caps, role), CapabilityPageCreate) {
		return "", errCrewSharedCannotCreate
	}
	stamp := tsformat.Format(time.Now())
	if _, err = tx.ExecContext(ctx, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,private_audience) VALUES(?,?,?,?,?,?,?,?,0)`,
		pageID, ws, slug, name, owner, string(raw), stamp, stamp); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,attachment_id,source_sha256,application,state,created_by,created_at) VALUES(?,?,?,?,?,?,'preparing',?,?)`,
		pageID, ws, crewID, attachmentID, digest, application, owner, stamp); err != nil {
		if isUniqueViolation(err) {
			return "", errCrewSharedBusy
		}
		return "", err
	}
	return pageID, tx.Commit()
}

// crewSharedInitializeAllowed refuses every initialize of a crew's document
// except the server's own publication of its shared file.
func crewSharedInitializeAllowed(ctx context.Context, db *sql.DB, workspaceID, pageID string, held *craftNativeImportSource) (bool, error) {
	shared, err := pageIsCrewShared(ctx, db, workspaceID, pageID)
	if err != nil || !shared {
		return !shared, err
	}
	return held != nil && held.crew != nil && held.crew.pageID == pageID && held.crew.workspaceID == workspaceID, nil
}

// errCrewSharedCannotCreate: the uploader may no longer create Pages.
var errCrewSharedCannotCreate = errors.New("the uploader may not create pages")

// errCrewSharedSourceGone: when version 1 was about to be stored, the shared
// file was gone, changed, or no longer shared with the crew.
var errCrewSharedSourceGone = errors.New("the crew's shared file is gone or changed")

// crewSharedRecord holds the shared file to what the document is made from,
// in the transaction that stores version 1, and records the crew's access
// there: the attachment is still stored, in the same workspace, shared with
// the same crew and with the same bytes. No version without its source, no
// ready document without version 1.
func crewSharedRecord(inner mooring.NativeRecord, p *crewSharedPublication) mooring.NativeRecord {
	return func(ctx context.Context, tx *sql.Tx, r artifacts.VersionReceipt, native []byte) error {
		if err := inner(ctx, tx, r, native); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE crew_shared_documents SET state = 'ready', ready_at = ?
			WHERE page_id = ? AND workspace_id = ? AND state = 'preparing' AND EXISTS (
				SELECT 1 FROM attachments a JOIN crews c ON c.id = a.shared_crew_id AND c.workspace_id = a.workspace_id AND c.deleted_at IS NULL
				 WHERE a.id = crew_shared_documents.attachment_id AND a.workspace_id = crew_shared_documents.workspace_id
				   AND a.shared_crew_id = crew_shared_documents.crew_id AND a.owner_type = ? AND a.state = ?
				   AND a.sha256 = crew_shared_documents.source_sha256)`,
			tsformat.Format(time.Now()), p.pageID, p.workspaceID, string(attachmentOwnerChat), attachmentStateStored)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = errCrewSharedSourceGone
			}
			return err
		}
		return nil
	}
}
