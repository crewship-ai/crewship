package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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
		f.CanOpen = crewSharedApplication(f.Filename) == "gridcraft" && (doc.State == "ready" || uploader == userID && userID != "")
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list crew shared files", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// loadCrewSharedFile reads one stored attachment shared with crewID. The
// storage key must lie in that crew's attachment area.
func loadCrewSharedFile(r *http.Request, db *sql.DB, crewID, workspaceID, attachmentID string) (filename, contentType, storageKey, digest string, err error) {
	var ct sql.NullString
	err = db.QueryRowContext(r.Context(), `SELECT filename, content_type, storage_key, sha256 FROM attachments
		WHERE id = ? AND workspace_id = ? AND shared_crew_id = ? AND owner_type = ? AND state = ?`,
		attachmentID, workspaceID, crewID, string(attachmentOwnerChat), attachmentStateStored).Scan(&filename, &ct, &storageKey, &digest)
	if err != nil {
		return "", "", "", "", err
	}
	if _, inChat := chatAttachmentFolderChat(crewID, storageKey); !inChat || !strings.HasPrefix(storageKey, crewID+"/") {
		return "", "", "", "", sql.ErrNoRows
	}
	return filename, ct.String, storageKey, digest, nil
}

// DownloadCrewSharedFile streams one shared file.
//
// GET /api/v1/crews/{crewId}/shared-files/{attachmentId}
func (h *ProxyHandler) DownloadCrewSharedFile(w http.ResponseWriter, r *http.Request) {
	crewID, workspaceID, ok := h.crewSharedFilesScope(w, r)
	if !ok {
		return
	}
	filename, contentType, storageKey, digest, err := loadCrewSharedFile(r, h.db, crewID, workspaceID, r.PathValue("attachmentId"))
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "File not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load crew shared file", err)
		return
	}
	resp, err := h.ipcGet(r.Context(), fmt.Sprintf("/crews/%s/files/download?path=%s", url.PathEscape(crewID), url.QueryEscape(storageKey)))
	if err != nil {
		replyError(w, http.StatusNotFound, "File not found")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		forwardFileDownloadError(w, resp.StatusCode)
		return
	}
	// The file sits in the agent's folder, which the agent can write: serve
	// it only while it is still what its uploader shared. Chat attachments
	// are at most 25 MB, so it is checked whole before anything is sent.
	data, err := io.ReadAll(io.LimitReader(resp.Body, crewSharedDocumentMaxBytes+1))
	if err != nil {
		replyError(w, http.StatusBadGateway, "The file could not be read")
		return
	}
	if sum := sha256.Sum256(data); len(data) > crewSharedDocumentMaxBytes || hex.EncodeToString(sum[:]) != digest {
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
