package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// Files from chats shared with a crew (owner decision 2026-12-08).
//
// A chat's text and its metadata stay with the chat's audience. A file the
// uploader shared with the crew is reachable by the crew's members through
// these routes, named by the attachment's id alone: the listing carries no
// chat id, chat title or message, and the generic file routes keep refusing
// the chat's attachment folder (chat_attachment_paths.go), whose path would
// name the chat. Reading is all these routes do; the document made from a
// shared file is edited through the native Craft routes.

// attachmentAudience is the audience the upload answer and the listing
// report: "chat" (the chat's audience) or "crew" (with the crew's id).
func attachmentAudience(sharedCrewID string) map[string]string {
	if sharedCrewID == "" {
		return map[string]string{"kind": "chat"}
	}
	return map[string]string{"kind": "crew", "crew_id": sharedCrewID}
}

type crewSharedFile struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	CreatedAt   string `json:"created_at"`
	UploadedBy  string `json:"uploaded_by,omitempty"`
	// Document names the native document made from the file, once it is
	// ready; the uploader also sees one still being made.
	Document *crewSharedFileDocument `json:"document,omitempty"`
	// CanOpen: this caller may open the file as a document now. Until the
	// person who shared it opens it first, the others can only download it,
	// and the panel says so before they try.
	CanOpen bool `json:"can_open"`
}

type crewSharedFileDocument struct {
	PageID      string `json:"page_id"`
	Slug        string `json:"slug"`
	Application string `json:"application"`
	State       string `json:"state"`
}

// crewSharedFilesScope checks the crew and the caller's reach, replying
// itself when the answer is no.
func (h *ProxyHandler) crewSharedFilesScope(w http.ResponseWriter, r *http.Request) (crewID, workspaceID string, ok bool) {
	crewID, workspaceID = r.PathValue("crewId"), WorkspaceIDFromContext(r.Context())
	if crewID == "" || workspaceID == "" {
		replyError(w, http.StatusNotFound, "Crew not found")
		return "", "", false
	}
	found, err := crewExists(r.Context(), h.db, crewID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return "", "", false
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return "", "", false
	}
	if !requireCrewReach(w, r, h.db, crewID) {
		return "", "", false
	}
	return crewID, workspaceID, true
}

// ListCrewSharedFiles lists the files shared with a crew, newest first.
//
// GET /api/v1/crews/{crewId}/shared-files
func (h *ProxyHandler) ListCrewSharedFiles(w http.ResponseWriter, r *http.Request) {
	crewID, workspaceID, ok := h.crewSharedFilesScope(w, r)
	if !ok {
		return
	}
	var userID string
	if u := UserFromContext(r.Context()); u != nil {
		userID = u.ID
	}
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT a.id, a.filename, a.content_type, a.size_bytes, a.sha256, a.created_at,
		       COALESCE(NULLIF(u.full_name, ''), u.email, ''),
		       COALESCE(d.page_id, ''), COALESCE(p.slug, ''), COALESCE(d.application, ''), COALESCE(d.state, ''),
		       COALESCE(a.uploaded_by_user_id, '')
		  FROM attachments a
		  LEFT JOIN users u ON u.id = a.uploaded_by_user_id
		  LEFT JOIN crew_shared_documents d ON d.attachment_id = a.id AND d.workspace_id = a.workspace_id AND d.crew_id = a.shared_crew_id
		  LEFT JOIN pages p ON p.id = d.page_id AND p.workspace_id = a.workspace_id
		 WHERE a.workspace_id = ? AND a.shared_crew_id = ? AND a.owner_type = ? AND a.state = ?
		 ORDER BY a.created_at DESC, a.id DESC
		 LIMIT 500`, workspaceID, crewID, string(attachmentOwnerChat), attachmentStateStored)
	if err != nil {
		replyInternalError(w, h.logger, "list crew shared files", err)
		return
	}
	defer rows.Close()
	out := []crewSharedFile{}
	for rows.Next() {
		var f crewSharedFile
		var doc crewSharedFileDocument
		var uploader string
		if err := rows.Scan(&f.ID, &f.Filename, &f.ContentType, &f.SizeBytes, &f.SHA256, &f.CreatedAt, &f.UploadedBy,
			&doc.PageID, &doc.Slug, &doc.Application, &doc.State, &uploader); err != nil {
			replyInternalError(w, h.logger, "scan crew shared file", err)
			return
		}
		if doc.PageID != "" && (doc.State == "ready" || uploader == userID && userID != "") {
			f.Document = &doc
		}
		f.CanOpen = crewSharedApplication(f.Filename) != "" && (doc.State == "ready" || uploader == userID && userID != "")
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list crew shared files", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// crewSharedFileRow is one stored attachment shared with a crew.
type crewSharedFileRow struct {
	size                                               int64
	filename, contentType, storage, storageKey, digest string
}

// loadCrewSharedFile reads one stored attachment shared with crewID. A row
// kept in the crew's output tree must lie in that crew's attachment area; a
// blob row is named by its digest and read from the blob store.
func loadCrewSharedFile(r *http.Request, db *sql.DB, crewID, workspaceID, attachmentID string) (crewSharedFileRow, error) {
	var f crewSharedFileRow
	var ct sql.NullString
	err := db.QueryRowContext(r.Context(), `SELECT filename, content_type, storage, storage_key, sha256, size_bytes FROM attachments
		WHERE id = ? AND workspace_id = ? AND shared_crew_id = ? AND owner_type = ? AND state = ?`,
		attachmentID, workspaceID, crewID, string(attachmentOwnerChat), attachmentStateStored).Scan(&f.filename, &ct, &f.storage, &f.storageKey, &f.digest, &f.size)
	if err != nil {
		return crewSharedFileRow{}, err
	}
	f.contentType = ct.String
	if f.storage == attachmentStorageBlob {
		return f, nil
	}
	if _, inChat := chatAttachmentFolderChat(crewID, f.storageKey); !inChat || !strings.HasPrefix(f.storageKey, crewID+"/") {
		return crewSharedFileRow{}, sql.ErrNoRows
	}
	return f, nil
}

// crewSharedFileBytes reads the stored bytes of a shared file, at most
// limit+1 of them so the caller can refuse an oversized one. On failure the
// status says how to answer: 404 gone, 502 unreadable, 503 no storage, or the
// status the crew file service answered with.
func (h *ProxyHandler) crewSharedFileBytes(ctx context.Context, crewID, workspaceID string, f crewSharedFileRow, limit int64) ([]byte, int, error) {
	if f.storage == attachmentStorageBlob {
		if h.storagePath == "" {
			return nil, http.StatusServiceUnavailable, errors.New("attachment storage is not configured")
		}
		data, err := readAttachmentBlobUpTo(h.storagePath, workspaceID, f.digest, limit)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, http.StatusNotFound, err
		}
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		return data, 0, nil
	}
	resp, err := h.ipcGet(ctx, fmt.Sprintf("/crews/%s/files/download?path=%s", url.PathEscape(crewID), url.QueryEscape(f.storageKey)))
	if err != nil {
		return nil, http.StatusNotFound, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("crew file download: status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	return data, 0, nil
}

// DownloadCrewSharedFile streams one shared file.
//
// GET /api/v1/crews/{crewId}/shared-files/{attachmentId}
func (h *ProxyHandler) DownloadCrewSharedFile(w http.ResponseWriter, r *http.Request) {
	crewID, workspaceID, ok := h.crewSharedFilesScope(w, r)
	if !ok {
		return
	}
	f, err := loadCrewSharedFile(r, h.db, crewID, workspaceID, r.PathValue("attachmentId"))
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "File not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load crew shared file", err)
		return
	}
	filename, contentType, digest := f.filename, f.contentType, f.digest
	// An output-tree file sits in the agent's folder, which the agent can
	// write: serve it only while it is still what its uploader shared. Chat
	// attachments are at most crewSharedFileMaxBytes, so it is checked whole
	// before anything is sent.
	limit := int64(crewSharedFileMaxBytes)
	if workbookFilename(f.filename) {
		limit = mooring.MaxWorkbookBytes
	}
	if f.size < 0 || f.size > limit {
		replyCode(w, 409, "source_changed", "The stored file no longer matches what was shared.")
		return
	}
	if !reserveUpload(f.size) {
		replyError(w, 503, "Other large uploads are in progress. Try again in a minute.")
		return
	}
	defer releaseUpload(f.size)
	data, status, err := h.crewSharedFileBytes(r.Context(), crewID, workspaceID, f, f.size)
	if err != nil {
		switch status {
		case http.StatusNotFound:
			replyError(w, http.StatusNotFound, "File not found")
		case http.StatusBadGateway:
			replyError(w, http.StatusBadGateway, "The file could not be read")
		case http.StatusServiceUnavailable:
			replyError(w, http.StatusServiceUnavailable, "Attachment storage is not configured on this instance")
		default:
			forwardFileDownloadError(w, status)
		}
		return
	}
	if sum := sha256.Sum256(data); int64(len(data)) != f.size || hex.EncodeToString(sum[:]) != digest {
		replyCode(w, http.StatusConflict, "source_changed", "The stored file no longer matches what was shared.")
		return
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	disposition := "attachment"
	if chatAttachmentInlineTypes[ct] {
		disposition = "inline"
	} else {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if _, err := w.Write(data); err != nil {
		h.logger.Debug("crew shared file download stream error", "error", err, "crew_id", crewID)
	}
}
