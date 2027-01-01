package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// Chat attachments — the upload, the list, the download and the delete.
//
// ── Where the bytes live ───────────────────────────────────────────────────
//
// A chat attachment is stored in the content-addressed blob tree every other
// owner uses (<root>/attachments/<workspace>/<sha[:2]>/<sha>), with
// attachments.storage = 'blob'. No container mounts that tree. It used to be
// written into the agent's output tree at
//
//	/output/<agentSlug>/attachments/<chatId>/<attachmentId>/<filename>
//
// but that tree is the crew container's /output mount, and every agent of a
// crew runs in that one container as one uid: a run started from any chat,
// by any member, could open any other chat's files. Rows written that way keep
// storage = 'output' and keep working exactly as before — listed with their
// agent path, downloaded and deleted through the crewshipd file routes.
//
// A run reads a blob attachment only through the server
// (chat_attachments_internal.go), which admits a run for the attachments of
// its own chat. The agent is told the attachment id and the command, not a
// path (chatbridge agentTurnContent).
//
// ── The reference a message names ──────────────────────────────────────────
//
// The upload still answers `path` = attachments/<chatId>/<attachmentId>/<filename>
// for a blob row. The composer writes that string into the message
// (lib/attachment-message.ts) and the chat queue resolves it back to this row
// by chat, id and filename (chatqueue.StoredChatAttachments), so the message
// format and its chips are the same for both storages. For a blob row it is a
// reference, not a file.
//
// ── Identity ───────────────────────────────────────────────────────────────
//
// The identity is the ROW ID. A blob row's bytes are content-addressed and
// may be shared by every row in the workspace with the same digest, so
// deleting one is "remove the row, then the blob if nothing names it" — the
// refcount every content-addressed owner uses (attachments.go). An output
// row's directory is its own, so deleting it unlinks that directory.
//
// ── The publication order ──────────────────────────────────────────────────
//
// Metadata first, bytes second, promotion third. See storeChatAttachment and
// the migration 20260813212500_chat_attachment_publication_state.sql. The rule
// the whole surface rests on:
//
//	a 201 means there is a `stored` row AND bytes behind it.
//
// Every failure leaves at most a `pending` row — invisible to the list, never
// returned to a caller, reclaimable with its bytes by the collector in
// attachments_gc.go.

// Attachment publication states. The domain is enforced here rather than by a
// CHECK constraint (SQLite cannot ALTER one on), and both readers fail safe on
// an unrecognised value: the list matches `stored` exactly, the reclaimer
// matches everything that is not `stored`.
const (
	attachmentStatePending = "pending"
	attachmentStateStored  = "stored"
)

// AgentChatAttachment handles file uploads attached to a specific chat session.
//
// POST /api/v1/agents/{agentId}/chats/{chatId}/attachments
//
// Body: multipart/form-data with one "file" field (capped by the instance upload limit and file type).
// Returns: {filename, size, path, agent_path, id, storage}. agent_path is empty
// for a blob-stored attachment: there is no file in the container.
func (h *ProxyHandler) AgentChatAttachment(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	chatID := r.PathValue("chatId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		noteUploadRefusal(r, uploadRefusedRole)
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if agentID == "" || chatID == "" {
		replyError(w, http.StatusBadRequest, "agentId and chatId required")
		return
	}

	scope, ok := h.resolveChatUploadScope(w, r, agentID, chatID, workspaceID)
	if !ok {
		return
	}

	if !parseChatMultipart(w, r, uploadLimit(r)+chatFormOverhead) {
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["file"]
	if len(files) != 1 {
		noteUploadRefusal(r, uploadRefusedFileCount)
		replyError(w, http.StatusBadRequest, "exactly one file field is required")
		return
	}
	header := files[0]

	// Who besides the chat's audience may use the file, chosen by the uploader
	// and stored with it: "crew" shares it with the crew of the chat's agent
	// (the message text stays private), anything else keeps it in the chat.
	// The default is the chat: a client shares only after it showed the
	// audience to the person uploading.
	sharedCrew := ""
	switch r.FormValue("share") {
	case "", "chat":
	case "crew":
		if scope.crewID == "" {
			noteUploadRefusal(r, uploadRefusedShareNoCrew)
			replyError(w, http.StatusBadRequest, "this chat's agent has no crew to share the file with")
			return
		}
		// The crew the person was shown. The agent may have moved to another
		// one since; the file never goes to a crew they did not see. A client
		// that does not name it is treated as before.
		if seen := r.FormValue("share_crew_id"); seen != "" && seen != scope.crewID {
			noteUploadRefusal(r, uploadRefusedCrewMembers)
			replyCode(w, http.StatusForbidden, "crew_members_only", "This agent is no longer in the crew the file was to be shared with.")
			return
		}
		// Only someone who can use the crew's files shares into them.
		if !requireCrewReach(w, r, h.db, scope.crewID) {
			return
		}
		sharedCrew = scope.crewID
	default:
		noteUploadRefusal(r, uploadRefusedShareValue)
		replyError(w, http.StatusBadRequest, `share must be "chat" or "crew"`)
		return
	}

	filename, msg := chatAttachmentFilename(header.Filename)
	if msg != "" {
		noteUploadRefusal(r, uploadRefusedFilename)
		replyError(w, http.StatusBadRequest, msg)
		return
	}

	body, err := readChatUpload(header)
	if err != nil {
		replyError(w, http.StatusBadRequest, "read upload body")
		return
	}

	ref, status, msg := h.storeChatAttachment(r, workspaceID, chatID, filename, body, scope, sharedCrew)
	if status != 0 {
		replyError(w, status, msg)
		return
	}

	if _, ok := h.resolveChatUploadScope(w, r, agentID, chatID, workspaceID); !ok {
		return
	}
	// The stored rule, not the requested one: a re-upload keeps an earlier share.
	var stored sql.NullString
	if err := h.db.QueryRowContext(r.Context(), `SELECT shared_crew_id FROM attachments WHERE id = ?`, ref.id).Scan(&stored); err != nil {
		replyInternalError(w, h.logger, "read chat attachment audience", err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		chatStartAttachment
		// Who may use the file: "chat" (the chat's audience) or "crew".
		Audience map[string]string `json:"audience"`
	}{ref.uploadResponse(filename, len(body), scope), attachmentAudience(stored.String)})
}

// ListAgentChatAttachments returns every published attachment on one chat.
//
// GET /api/v1/agents/{agentId}/chats/{chatId}/attachments
//
// Scope and status codes mirror the neighbouring chat routes (ListChats,
// MarkChatRead, UpdateChat): the workspace comes from the request context and
// never from the query, and a chat that is not this agent's — or not this
// workspace's — is a 404 that does not distinguish "yours but mis-nested" from
// "someone else's" from "never existed".
func (h *ProxyHandler) ListAgentChatAttachments(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	chatID := r.PathValue("chatId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if agentID == "" || chatID == "" {
		replyError(w, http.StatusBadRequest, "agentId and chatId required")
		return
	}
	scope, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID)
	if !ok {
		return
	}

	rows, err := h.db.QueryContext(r.Context(), chatAttachmentSelect+`
		WHERE a.chat_id = ? AND a.workspace_id = ? AND a.owner_type = ? AND a.state = ?
		ORDER BY a.created_at DESC, a.id DESC`,
		chatID, workspaceID, string(attachmentOwnerChat), attachmentStateStored)
	if err != nil {
		replyInternalError(w, h.logger, "list chat attachments", err)
		return
	}
	defer rows.Close()

	result := []chatAttachmentResponse{}
	for rows.Next() {
		item, err := scanChatAttachment(rows, scope)
		if err != nil {
			replyInternalError(w, h.logger, "scan chat attachment", err)
			return
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (chat attachments)", err)
		return
	}
	rows.Close()
	if _, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID); !ok {
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// DeleteAgentChatAttachment removes one attachment: the bytes and the row.
//
// DELETE /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}
//
// IDEMPOTENT, and 204 either way. An attachment that is already gone is not an
// error — the caller asked for "this is not attached any more" and after the
// call it is not. The refusal that matters happens one step earlier: an
// attachment in another workspace is reachable only through a chat in that
// workspace, and that chat 404s here, so a cross-tenant delete never reaches
// the row at all.
//
// The bytes go FIRST and the row second. The other order — row, then
// best-effort unlink, as DeleteChat does for a whole chat directory — would
// on a failed unlink leave bytes that no row names, in a tree the
// content-addressed sweep deliberately never walks: permanently unreachable.
// This way a failure leaves a row whose bytes are gone, which is visible,
// truthful, and repaired by retrying the same call.
func (h *ProxyHandler) DeleteAgentChatAttachment(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	chatID := r.PathValue("chatId")
	attachmentID := r.PathValue("attachmentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !canRole(RoleFromContext(r.Context()), "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if agentID == "" || chatID == "" || attachmentID == "" {
		replyError(w, http.StatusBadRequest, "agentId, chatId and attachmentId required")
		return
	}
	scope, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID)
	if !ok {
		return
	}

	var storageKey, storage, digest, legacyOutputKey string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT storage_key, storage, sha256, COALESCE(legacy_output_key, '') FROM attachments
		  WHERE id = ? AND chat_id = ? AND workspace_id = ? AND owner_type = ?`,
		attachmentID, chatID, workspaceID, string(attachmentOwnerChat)).Scan(&storageKey, &storage, &digest, &legacyOutputKey)
	if errors.Is(err, sql.ErrNoRows) {
		// Already gone (or never existed under this chat). Idempotent.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load chat attachment for delete", err)
		return
	}
	if storage == attachmentStorageBlob {
		// A row the administrator migration moved here still has its old copy
		// in the agent's tree. That copy goes first, and a failure keeps the
		// row, so a delete never reports success while every agent of the
		// crew can still read the file. The copy is in the crew the agent
		// belonged to when the row moved, which may not be its crew now.
		if legacyOutputKey != "" {
			crewID, err := h.legacyOutputCrew(r.Context(), workspaceID, chatID, attachmentID, legacyOutputKey)
			if err != nil {
				replyInternalError(w, h.logger, "resolve the old copy of a chat attachment", err)
				return
			}
			if crewID != "" && !h.deleteChatOutputCopy(w, r, crewID, legacyOutputKey, attachmentID) {
				return
			}
		}
		// A blob may be shared by every row in the workspace with the same
		// bytes, so the ROW goes first and the blob only when nothing names it
		// any more — the issue delete's order. A failed unlink leaves an
		// unreferenced blob, which the hourly sweep collects.
		if _, err := h.db.ExecContext(r.Context(),
			`DELETE FROM attachments WHERE id = ? AND chat_id = ? AND workspace_id = ?`,
			attachmentID, chatID, workspaceID); err != nil {
			replyInternalError(w, h.logger, "delete chat attachment", err)
			return
		}
		unlinkAttachmentBlobIfUnreferenced(context.WithoutCancel(r.Context()), h.db, h.logger, h.storagePath, workspaceID, digest)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if !h.deleteChatOutputCopy(w, r, scope.crewID, storageKey, attachmentID) {
		return
	}
	res, err := h.db.ExecContext(r.Context(),
		`DELETE FROM attachments WHERE id = ? AND chat_id = ? AND workspace_id = ? AND storage = ?`,
		attachmentID, chatID, workspaceID, attachmentStorageOutput)
	if err != nil {
		replyInternalError(w, h.logger, "delete chat attachment", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// The administrator migration switched the row to a blob between the
		// read above and this delete. Delete it as the blob row it now is, so
		// the blob written for it does not wait for the hourly sweep.
		if _, err := h.db.ExecContext(r.Context(),
			`DELETE FROM attachments WHERE id = ? AND chat_id = ? AND workspace_id = ?`,
			attachmentID, chatID, workspaceID); err != nil {
			replyInternalError(w, h.logger, "delete chat attachment", err)
			return
		}
		unlinkAttachmentBlobIfUnreferenced(context.WithoutCancel(r.Context()), h.db, h.logger, h.storagePath, workspaceID, digest)
	}
	w.WriteHeader(http.StatusNoContent)
}

// legacyOutputCrew returns the crew whose tree holds the old copy of a moved
// attachment: the first segment of its legacy key
// (<crew>/<agent>/attachments/<chat>/<id>/<file>). The key must name exactly
// this chat and attachment, and the crew must be this workspace's. It returns
// "" when that crew no longer exists, because no agent can read its tree.
func (h *ProxyHandler) legacyOutputCrew(ctx context.Context, workspaceID, chatID, attachmentID, key string) (string, error) {
	segs := strings.Split(key, "/")
	if path.Clean(key) != key || len(segs) != 6 || segs[2] != "attachments" || segs[3] != chatID || segs[4] != attachmentID {
		return "", fmt.Errorf("attachment %s: the recorded output path does not name it", attachmentID)
	}
	var crewID string
	err := h.db.QueryRowContext(ctx, `SELECT id FROM crews WHERE id = ? AND workspace_id = ?`, segs[0], workspaceID).Scan(&crewID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return crewID, err
}

// deleteChatOutputCopy removes a chat attachment's file (its id directory
// when the key has one) from the agent's tree through crewshipd. It writes the
// error response and returns false when the removal failed.
func (h *ProxyHandler) deleteChatOutputCopy(w http.ResponseWriter, r *http.Request, crewID, storageKey, attachmentID string) bool {
	ipcPath := fmt.Sprintf("/crews/%s/files/delete?path=%s",
		url.PathEscape(crewID), url.QueryEscape(chatAttachmentUnlinkTarget(storageKey, attachmentID)))
	resp, err := h.ipcDelete(r.Context(), ipcPath)
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to delete attachment")
		return false
	}
	defer resp.Body.Close()
	// A file that is not there is a successful delete: the storage layer's
	// removal is a RemoveAll, so "already gone" arrives as 200 and only a real
	// failure (permissions, a stopped crew that owns the tree) is a 4xx/5xx.
	if resp.StatusCode >= 400 {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		writeJSON(w, resp.StatusCode, map[string]string{"error": attachmentDeleteErrorMessage(buf)})
		return false
	}
	return true
}

// ── scope ──────────────────────────────────────────────────────────────────

// chatAttachmentScope is what the storage path is built from — the crew that
// owns the tree and the agent slug that names the namespace inside it —
// resolved together with the proof that the chat is this agent's and this
// workspace's.
type chatAttachmentScope struct {
	crewID string
	slug   string
}

// resolveChatScope answers the two tenancy questions every chat attachment
// route asks, and replies itself when the answer is no (ok=false means a
// response has already been written).
//
// mismatchStatus is the code for "the chat exists in this workspace but under
// a different agent". Everything else — an agent outside the workspace, a
// missing agent, an agent with no crew, a chat outside the workspace — is a
// 404, indistinguishable from "never existed", so a caller cannot use this
// route to probe another tenant's ids.
func (h *ProxyHandler) resolveChatScope(w http.ResponseWriter, r *http.Request, agentID, chatID, workspaceID string) (chatAttachmentScope, bool) {
	return h.resolveChatScopeFor(w, r, agentID, chatID, workspaceID, false)
}

// resolveChatUploadScope is resolveChatScope for the routes that add a file.
// Someone who may use the conversation is told when its agent has no crew:
// such an agent cannot start and would never read the file. Anyone else gets
// the same 404 as before.
func (h *ProxyHandler) resolveChatUploadScope(w http.ResponseWriter, r *http.Request, agentID, chatID, workspaceID string) (chatAttachmentScope, bool) {
	return h.resolveChatScopeFor(w, r, agentID, chatID, workspaceID, true)
}

func (h *ProxyHandler) resolveChatScopeFor(w http.ResponseWriter, r *http.Request, agentID, chatID, workspaceID string, upload bool) (chatAttachmentScope, bool) {
	user := UserFromContext(r.Context())
	if user == nil || user.ID == "" {
		replyError(w, http.StatusUnauthorized, "auth required")
		return chatAttachmentScope{}, false
	}
	// Resolve the agent, chat and audience in one statement. An inaccessible
	// chat and a chat under a different agent have the same 404 response, before
	// any attachment metadata or bytes are touched.
	var slug, crewID sql.NullString
	err := h.db.QueryRowContext(r.Context(), `SELECT a.slug, a.crew_id
		FROM agents a JOIN chats c ON c.agent_id=a.id AND c.workspace_id=a.workspace_id
		WHERE a.id=? AND a.workspace_id=? AND a.deleted_at IS NULL AND c.id=?
		  AND (`+chataudience.VisibleSQL+`)`,
		append([]any{agentID, workspaceID, chatID}, chataudience.Args(user.ID)...)...).Scan(&slug, &crewID)
	if errors.Is(err, sql.ErrNoRows) {
		noteUploadRefusal(r, uploadRefusedChat)
		replyError(w, http.StatusNotFound, "Chat not found")
		return chatAttachmentScope{}, false
	}
	if err != nil {
		replyInternalError(w, h.logger, "check chat attachment audience", err)
		return chatAttachmentScope{}, false
	}
	hasCrew := crewID.String != ""
	if !hasCrew && !upload {
		replyError(w, http.StatusNotFound, "Chat not found")
		return chatAttachmentScope{}, false
	}
	allowed, err := chataudience.CanReadArtifactConversation(r.Context(), h.db, chatID, user.ID, workspaceID, false)
	if err != nil {
		replyInternalError(w, h.logger, "audit private conversation attachment access", err)
		return chatAttachmentScope{}, false
	}
	if !allowed {
		noteUploadRefusal(r, uploadRefusedChat)
		replyError(w, http.StatusNotFound, "Chat not found")
		return chatAttachmentScope{}, false
	}
	if !hasCrew {
		noteUploadRefusal(r, uploadRefusedAgentNoCrew)
		replyCode(w, http.StatusConflict, errCodeAgentWithoutCrew, agentWithoutCrewMessage)
		return chatAttachmentScope{}, false
	}
	return chatAttachmentScope{crewID: crewID.String, slug: slug.String}, true
}

// chatAttachmentInlineTypes are the types a browser may show inline from the
// download route; every other type is served as a download.
var chatAttachmentInlineTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "application/pdf": true,
}

// setSheetCalculation sets the header of the Sheet's own download on that of a
// chat file. The upload (current is nil) is version 1 of its Sheet; nothing is
// said about one whose results are not in doubt, which may be no Sheet at all.
func (h *ProxyHandler) setSheetCalculation(w http.ResponseWriter, r *http.Request, workspaceID, chatID, attachmentID string, current *chatAttachmentCurrent) {
	if h.sheetFile == nil || current != nil && current.application != craftapps.Sheet {
		return
	}
	version, state := int64(1), ""
	if current != nil {
		version, state = current.version, "current"
	}
	// A download never waits for its results, so what is not known is said too.
	if found, err := h.sheetFile(r.Context(), workspaceID, chatID, attachmentID, version); err != nil {
		state = sheetUnchecked
	} else if found != nil && !found.foreign() {
		state = found.State
	}
	if state != "" {
		w.Header().Set(craftSheetCalculationHeader, state)
	}
}

// DownloadAgentChatAttachment serves one attachment's bytes (V15 preview).
//
// GET /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}[?version=latest|original]
//
// A file saved in its Craft application is served as its latest saved version
// (chat_attachment_current.go); ?version=original serves the upload. The
// X-Crewship-Attachment-Source header says which (upload or document), and
// X-Crewship-Attachment-Version the document's version. X-Craft-Calculation says
// whether the formula results of a file opened as a Sheet can be used.
//
// The same audience check as list and delete, before and again after the
// storage read: a reader who cannot see this chat gets 404, as for a chat
// that never existed. The row, not the request, names the bytes.
func (h *ProxyHandler) DownloadAgentChatAttachment(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	chatID := r.PathValue("chatId")
	attachmentID := r.PathValue("attachmentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if agentID == "" || chatID == "" || attachmentID == "" {
		replyError(w, http.StatusBadRequest, "agentId, chatId and attachmentId required")
		return
	}
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	original, ok := chatAttachmentWantsOriginal(w, r)
	if !ok {
		return
	}
	scope, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID)
	if !ok {
		return
	}
	var filename, storageKey, storage, digest string
	var contentType sql.NullString
	err := h.db.QueryRowContext(r.Context(), `SELECT filename, content_type, storage_key, storage, sha256 FROM attachments
		WHERE id = ? AND chat_id = ? AND workspace_id = ? AND owner_type = ? AND state = ?`,
		attachmentID, chatID, workspaceID, string(attachmentOwnerChat), attachmentStateStored).Scan(&filename, &contentType, &storageKey, &storage, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load chat attachment", err)
		return
	}
	// The file as last saved in its Craft application, unless the upload is
	// asked for: the same row, the same audience, the bytes of the document's
	// latest version in the file's own format and name.
	if !original {
		current, err := loadChatAttachmentCurrent(r.Context(), h.db, workspaceID, chatID, attachmentID, h.chatDocumentExport)
		if errors.Is(err, mooring.ErrEnginePreparing) {
			// Word's engine is still being prepared: the file can be fetched again shortly.
			craftNativeDocumentError(w, err)
			return
		}
		if errors.Is(err, errChatAttachmentExport) {
			h.logger.Warn("export chat attachment document", "error", err, "chat_id", chatID, "attachment_id", attachmentID)
			replyChatAttachmentExportFailed(w)
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "load chat attachment document", err)
			return
		}
		if current != nil {
			if _, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID); !ok {
				return
			}
			filename, mediaType := current.fileMetadata(filename, contentType.String)
			ct, disposition := chatAttachmentDownloadFraming(mediaType)
			if current.application == "wordcraft" {
				ct, disposition = documentDOCXMediaType, "attachment"
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
			setChatAttachmentDownloadHeaders(w)
			w.Header().Set(chatAttachmentSourceHeader, chatAttachmentSourceDocument)
			w.Header().Set(chatAttachmentVersionHeader, strconv.FormatInt(current.version, 10))
			h.setSheetCalculation(w, r, workspaceID, chatID, attachmentID, current)
			w.Header().Set("Content-Length", strconv.Itoa(len(current.content)))
			if _, err := w.Write(current.content); err != nil {
				h.logger.Debug("chat attachment download stream error", "error", err, "chat_id", chatID)
			}
			return
		}
	}
	w.Header().Set(chatAttachmentSourceHeader, chatAttachmentSourceUpload)
	h.setSheetCalculation(w, r, workspaceID, chatID, attachmentID, nil)
	if storage == attachmentStorageBlob {
		f, size, ok := h.openChatAttachmentBlob(w, chatID, workspaceID, digest)
		if !ok {
			return
		}
		defer f.Close()
		if _, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID); !ok {
			return
		}
		ct, disposition := chatAttachmentDownloadFraming(contentType.String)
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
		setChatAttachmentDownloadHeaders(w)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if _, err := io.Copy(w, f); err != nil {
			h.logger.Debug("chat attachment download stream error", "error", err, "chat_id", chatID)
		}
		return
	}
	// The crewshipd funnel refuses the protected agent config files itself;
	// this door also refuses, before any IPC, a stored key that does not lie
	// under this chat's attachment directory in this crew.
	if !chatAttachmentKeyInChat(storageKey, chatID, scope) {
		replyError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	resp, err := h.ipcGet(r.Context(), fmt.Sprintf("/crews/%s/files/download?path=%s", url.PathEscape(scope.crewID), url.QueryEscape(storageKey)))
	if err != nil {
		replyError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		forwardFileDownloadError(w, resp.StatusCode)
		return
	}
	if _, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID); !ok {
		return
	}
	ct, disposition := chatAttachmentDownloadFraming(contentType.String)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	setChatAttachmentDownloadHeaders(w)
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		h.logger.Debug("chat attachment download stream error", "error", err, "chat_id", chatID)
	}
}

// openChatAttachmentBlob opens a blob-stored chat attachment for the
// download. The path is derived from (workspace, digest) — never from
// storage_key — exactly as the issue download does, so a drifted key cannot
// name another tenant's tree. Anything but a regular file is a 404.
func (h *ProxyHandler) openChatAttachmentBlob(w http.ResponseWriter, chatID, workspaceID, digest string) (*os.File, int64, bool) {
	notFound := func() (*os.File, int64, bool) {
		replyError(w, http.StatusNotFound, "Attachment not found")
		return nil, 0, false
	}
	if h.storagePath == "" {
		return notFound()
	}
	abs, err := attachmentBlobPath(h.storagePath, workspaceID, digest)
	if err != nil {
		return notFound()
	}
	f, err := os.Open(abs)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			h.logger.Warn("open chat attachment blob", "error", err, "chat_id", chatID)
		}
		return notFound()
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return notFound()
	}
	return f, info.Size(), true
}

// chatAttachmentDownloadFraming is the Content-Type and disposition of a chat
// attachment download, the same for both storages: a small set of types
// renders inline, anything else downloads as octet-stream.
func chatAttachmentDownloadFraming(contentType string) (ct, disposition string) {
	ct = strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if chatAttachmentInlineTypes[ct] {
		return ct, "inline"
	}
	return "application/octet-stream", "attachment"
}

// setChatAttachmentDownloadHeaders sets the hardening headers both storages
// share. Content-Type and Content-Disposition are set by the handler itself,
// where the file-bytes route invariant looks for them.
func setChatAttachmentDownloadHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, no-store")
}

// ── paths ──────────────────────────────────────────────────────────────────

// chatAttachmentRelPath is the agent-relative location of one attachment:
// attachments/<chatId>/<attachmentId>/<filename>.
//
// The id sits between the chat and the filename rather than replacing either:
// the chat segment keeps a conversation's files together (and is what
// cleanupChatAttachments removes wholesale when a chat is deleted), and the
// filename stays last so the path an agent is handed still says what the file
// is.
func chatAttachmentRelPath(chatID, attachmentID, filename string) string {
	return fmt.Sprintf("attachments/%s/%s/%s", chatID, attachmentID, filename)
}

// chatAttachmentAgentPath is the same location as the agent sees it inside its
// container.
func chatAttachmentAgentPath(slug, relPath string) string {
	return "/output/" + slug + "/" + relPath
}

// chatAttachmentUnlinkTarget is what a delete removes: the attachment's own
// DIRECTORY when it has one, and otherwise just the file.
//
// A current key ends .../attachments/<chatId>/<attachmentId>/<filename>, so the
// parent directory belongs to this attachment and nothing else — removing it
// leaves no empty directory behind for every deleted upload. A LEGACY key ends
// .../attachments/<chatId>/<filename>, where the parent is the chat's SHARED
// directory; removing that would take every other attachment in the
// conversation with it. The id check is what tells the two apart, and it is a
// comparison rather than a count of segments so a filename containing the id,
// or a chat id that looks like one, cannot fool it.
//
// Sending a directory is only safe because BOTH halves of the storage layer
// remove one: localfs.Delete is a RemoveAll host-side, and the container replay
// that a provisioned crew forces the removal through is recursive too
// (crewFileDeleteScript). It was not — `rm -f` cannot remove a directory — and
// that made every attachment on a provisioned crew undeletable, at 5xx, for ever.
func chatAttachmentUnlinkTarget(storageKey, attachmentID string) string {
	dir := path.Dir(storageKey)
	if attachmentID != "" && path.Base(dir) == attachmentID {
		return dir
	}
	return storageKey
}

// chatAttachmentKeyInChat reports whether a stored key names a file inside
// this chat's attachment directory of this crew: a clean path under the crew,
// whose agent-relative part starts attachments/<chatId>/, and none of the
// protected generated config files.
func chatAttachmentKeyInChat(storageKey, chatID string, scope chatAttachmentScope) bool {
	if storageKey == "" || chatID == "" || path.Clean(storageKey) != storageKey {
		return false
	}
	if !strings.HasPrefix(storageKey, scope.crewID+"/") || IsProtectedCrewConfigPath(scope.crewID, storageKey) {
		return false
	}
	rel := chatAttachmentRelFromStorageKey(storageKey, scope)
	return strings.HasPrefix(rel, "attachments/"+chatID+"/")
}

// chatAttachmentRelFromStorageKey turns a stored key back into the path the
// agent uses. storage_key is the authority on where an attachment lives — it
// is a column precisely so the layout can differ per row — so the response is
// derived from it rather than recomputed, which is what keeps attachments
// uploaded BEFORE the id segment existed listable and deletable at their
// original two-segment path.
//
// The prefix is stripped rather than assumed: a key that is not under this
// agent's namespace at all (its crew or slug changed since the upload) still
// yields the right relative path, because that is the part that does not
// depend on either.
func chatAttachmentRelFromStorageKey(key string, scope chatAttachmentScope) string {
	prefix := scope.crewID + "/" + scope.slug + "/"
	if rest, ok := strings.CutPrefix(key, prefix); ok {
		return rest
	}
	if i := strings.Index(key, "attachments/"); i >= 0 {
		return key[i:]
	}
	return key
}

// ── the two-phase write ────────────────────────────────────────────────────

// Where a chat attachment's bytes live (attachments.storage, migration
// 20261208160057_attachment_storage.sql). The column is consulted for chat rows
// only; every other owner is content-addressed and always was.
const (
	// attachmentStorageOutput: the bytes are at storage_key in the agent's
	// output tree, which the crew container mounts. Every chat attachment
	// uploaded before the blob store took over.
	attachmentStorageOutput = "output"
	// attachmentStorageBlob: the bytes are the content-addressed blob for
	// (workspace_id, sha256), outside every container mount. A run reads one
	// only through the server (chat_attachments_internal.go).
	attachmentStorageBlob = "blob"
)

// chatAttachmentRef is one reserved identity: the row that exists, and the
// place its bytes belong.
type chatAttachmentRef struct {
	id          string
	relPath     string
	storageKey  string
	storage     string
	workspaceID string
	sha256      string
	// published is true when the reservation resolved to a row that is
	// already stored and needs no write (an identical re-upload).
	published bool
	// sharedCrewID, when set, shares the attachment with that crew as it is
	// published. Only its uploader widens it; a re-upload never narrows it.
	sharedCrewID string
}

// uploadResponse is the wire answer of both upload doors.
//
// `path` stays attachments/<chatId>/<attachmentId>/<filename> for a blob row
// too: it is the reference the composer writes into the message, and what the
// chat queue resolves back to this row (chatqueue.StoredChatAttachments). It is
// no longer a file in the container, so `agent_path` is empty; the agent is
// told the id and the command that reads it instead (chatbridge
// agentTurnContent).
func (ref chatAttachmentRef) uploadResponse(filename string, size int, scope chatAttachmentScope) chatStartAttachment {
	out := chatStartAttachment{Filename: filename, Size: size, Path: ref.relPath, ID: ref.id, Storage: ref.storage}
	if ref.storage == attachmentStorageOutput {
		out.AgentPath = chatAttachmentAgentPath(scope.slug, ref.relPath)
	}
	return out
}

// storeChatAttachment is the one write path for a chat upload, shared by
// AgentChatAttachment and the first-send endpoint: reserve the row, write the
// blob, publish the row. On failure it returns the status and the sentence to
// answer with, and leaves no published row behind.
//
// The bytes go to the content-addressed blob store under the storage root —
// never into the agent's output tree. That tree is the crew container's
// /output mount, which every run of every agent of the crew can read, so a
// file put there is readable from any chat. Nothing here calls the crewshipd
// IPC file routes.
//
// The blob write and the publish run under the (workspace, digest) lock, so
// the refcounted unlink of a concurrent delete cannot remove the blob between
// the write and the row naming it as stored. The pending row already names
// the blob before the write, so the hourly sweep cannot collect it either.
func (h *ProxyHandler) storeChatAttachment(r *http.Request, workspaceID, chatID, filename string, body []byte, scope chatAttachmentScope, sharedCrewID string) (chatAttachmentRef, int, string) {
	if h.storagePath == "" {
		return chatAttachmentRef{}, http.StatusServiceUnavailable, "Attachment storage is not configured on this instance"
	}
	digest := attachmentDigest(body)

	// (1) Reserve the identity. Nothing reaches storage until this row exists.
	ref, err := h.reserveChatAttachment(r, workspaceID, chatID, filename, digest, len(body), scope)
	if err != nil {
		h.logger.Error("reserve chat attachment", "error", err)
		return chatAttachmentRef{}, http.StatusInternalServerError, "The attachment could not be saved."
	}
	ref.sharedCrewID = sharedCrewID
	if ref.published {
		// No write and no publish: an identical re-upload of a stored row may
		// still widen it to the crew, under the same rule as publish.
		if err := h.shareChatAttachment(r, ref); err != nil {
			h.logger.Error("share chat attachment", "error", err)
			return chatAttachmentRef{}, http.StatusInternalServerError, "The attachment could not be saved."
		}
		return ref, 0, ""
	}

	// (2) Write the blob and (3) publish the row, as one critical section.
	unlock := lockAttachmentBlob(workspaceID, digest)
	if _, _, err := storeAttachmentBlob(h.storagePath, workspaceID, body); err != nil {
		unlock()
		h.abandonChatAttachment(r, ref)
		h.logger.Error("write chat attachment blob", "error", err)
		return chatAttachmentRef{}, http.StatusInternalServerError, "Failed to save attachment"
	}
	err = h.publishChatAttachment(r, ref)
	unlock()
	if err != nil {
		// Until this commits the attachment does not exist as far as any
		// reader is concerned, and answering 201 for a row we could not
		// promote would break "success means recorded". The reservation (if
		// it is still there) and the blob go with it, unless another row
		// names the same bytes.
		h.abandonChatAttachment(r, ref)
		h.logger.Error("publish chat attachment", "error", err)
		return chatAttachmentRef{}, http.StatusInternalServerError, "The attachment could not be saved."
	}
	return ref, 0, ""
}

// reserveChatAttachment writes the metadata row BEFORE anything is stored, in
// state `pending`, with storage = 'blob' and the content-addressed key.
//
// It mirrors the issue path's rules where they are about the DATA — the
// filename is already a sanitised basename by the time it gets here, the
// content type is resolved from the extension against the shared allowlist,
// and the digest is computed over the bytes that are about to be stored.
//
// An extension outside the allowlist does NOT refuse the upload. The endpoint
// has shipped for releases with no type restriction at all, and turning an
// established chat feature into a 415 as a side effect of a storage change
// would be a breaking change smuggled into a bookkeeping one. The row records
// what the file actually is (application/octet-stream for an unrecognised
// extension) rather than pretending it was refused.
//
// A UNIQUE violation is the de-duplication index doing its job: the same FILE
// — same bytes, same name, same chat — is already an attachment, and the
// reservation RESOLVES to that row instead of making a second identity:
//
//   - a blob row: the blob is written again (a no-op when present, a repair
//     when a crash lost it) and the row re-published at the canonical key;
//   - a stored output row (uploaded before the blob store): returned as it is,
//     with nothing written. Its file is in the agent's tree and its messages
//     name that path; moving it is the separate migration's job, and writing
//     into the tree is exactly what this path no longer does;
//   - an unpublished output row (a crash before its write landed; never shown
//     to anybody): adopted into the blob store.
func (h *ProxyHandler) reserveChatAttachment(r *http.Request, workspaceID, chatID, filename, digest string, size int, scope chatAttachmentScope) (chatAttachmentRef, error) {
	contentType, err := resolveAttachmentType(filename)
	if err != nil {
		contentType = "application/octet-stream"
	}
	var userID string
	if u := UserFromContext(r.Context()); u != nil {
		userID = u.ID
	}

	id := generateCUID()
	ref := chatAttachmentRef{
		id:          id,
		relPath:     chatAttachmentRelPath(chatID, id, filename),
		storageKey:  attachmentStorageKey(workspaceID, digest),
		storage:     attachmentStorageBlob,
		workspaceID: workspaceID,
		sha256:      digest,
	}

	_, err = h.db.ExecContext(r.Context(), `
		INSERT INTO attachments
			(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes,
			 sha256, storage_key, storage, uploaded_by_user_id, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ref.id, workspaceID, string(attachmentOwnerChat), chatID, filename, contentType,
		size, digest, ref.storageKey, ref.storage, nullIfEmpty(userID), attachmentStatePending,
		time.Now().UTC().Format(time.RFC3339))
	if err == nil {
		return ref, nil
	}
	if !isUniqueViolation(err) {
		return chatAttachmentRef{}, err
	}

	var existingID, existingKey, existingStorage, existingState string
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT id, storage_key, storage, state FROM attachments
		 WHERE chat_id = ? AND sha256 = ? AND filename = ?`,
		chatID, digest, filename).Scan(&existingID, &existingKey, &existingStorage, &existingState); err != nil {
		return chatAttachmentRef{}, err
	}
	if existingStorage == attachmentStorageOutput && existingState == attachmentStateStored {
		return chatAttachmentRef{
			id:          existingID,
			relPath:     chatAttachmentRelFromStorageKey(existingKey, scope),
			storageKey:  existingKey,
			storage:     attachmentStorageOutput,
			workspaceID: workspaceID,
			sha256:      digest,
			published:   true,
		}, nil
	}
	ref.id = existingID
	ref.relPath = chatAttachmentRelPath(chatID, existingID, filename)
	return ref, nil
}

// publishChatAttachment promotes a reserved row to `stored` once its bytes are
// in place. storage and storage_key are written again in the same statement so
// the row and the blob cannot disagree even in the adoption cases above.
//
// An UPDATE that matches NOTHING is a failure, not a no-op. It is not an error
// to the driver — zero rows changed is a perfectly ordinary result — so the
// row count has to be read, or the one thing this function exists to guarantee
// ("a 201 means there is a `stored` row") would hold only when nothing went
// wrong. The way it matches nothing is the reservation disappearing underneath
// the request: a concurrent DELETE of the same attachment, or an operator
// clearing the table. The caller turns this into a 500 and abandons the
// reservation, which removes the blob it wrote unless another row names it.
func (h *ProxyHandler) publishChatAttachment(r *http.Request, ref chatAttachmentRef) error {
	res, err := h.db.ExecContext(r.Context(),
		`UPDATE attachments SET state = ?, storage = ?, storage_key = ?,
		        shared_crew_id = CASE WHEN shared_crew_id IS NULL AND uploaded_by_user_id = ? THEN ? ELSE shared_crew_id END
		  WHERE id = ?`,
		attachmentStateStored, ref.storage, ref.storageKey, requestUserID(r), nullIfEmpty(ref.sharedCrewID), ref.id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("promote attachment %s: %w", ref.id, err)
	}
	if n == 0 {
		return fmt.Errorf("promote attachment %s: the reservation is gone", ref.id)
	}
	return nil
}

// shareChatAttachment widens an already stored row to its crew under the rule
// publishChatAttachment applies: only while it is unshared and only by its
// uploader. A row shared earlier keeps its share; nothing here narrows it.
func (h *ProxyHandler) shareChatAttachment(r *http.Request, ref chatAttachmentRef) error {
	if ref.sharedCrewID == "" {
		return nil
	}
	_, err := h.db.ExecContext(r.Context(),
		`UPDATE attachments SET shared_crew_id = ?
		  WHERE id = ? AND shared_crew_id IS NULL AND uploaded_by_user_id = ?`,
		ref.sharedCrewID, ref.id, requestUserID(r))
	return err
}

// abandonChatAttachment removes a reservation whose bytes never landed, and
// then the blob if nothing else names it.
//
// Guarded on `state <> 'stored'` so a failed RE-upload against an attachment
// that already exists cannot delete the good row underneath it. If this delete
// itself fails there is nothing more to do on the request path — the row stays
// `pending`, which is the state the collector exists for, so the failure is
// bounded rather than silent.
//
// It runs on a context stripped of cancellation: the most common way to reach
// here with a dead request context is the client hanging up mid-upload, and
// that is precisely when the compensation is worth doing. Without this the
// cleanest failure — a cancelled upload — would be the one that always left a
// row for the collector.
func (h *ProxyHandler) abandonChatAttachment(r *http.Request, ref chatAttachmentRef) {
	ctx := context.WithoutCancel(r.Context())
	if _, err := h.db.ExecContext(ctx,
		`DELETE FROM attachments WHERE id = ? AND state <> ?`, ref.id, attachmentStateStored); err != nil {
		if h.logger != nil {
			h.logger.Warn("abandon chat attachment reservation",
				"attachment_id", ref.id, "error", err)
		}
		return
	}
	if ref.storage == attachmentStorageBlob {
		unlinkAttachmentBlobIfUnreferenced(ctx, h.db, h.logger, h.storagePath, ref.workspaceID, ref.sha256)
	}
}

// ── read projection ────────────────────────────────────────────────────────

// chatAttachmentResponse is one chat attachment on the wire: the shared
// attachment projection plus the two paths.
//
// The issue surface deliberately hides storage_key — publishing it there
// invites clients to construct paths instead of asking for resources. Here the
// path IS the resource: the agent is told to open it, so `path` and
// `agent_path` are the fields the caller came for. Neither is the raw key; the
// crew/agent prefix stays internal.
type chatAttachmentResponse struct {
	attachmentResponse
	Path      string `json:"path"`
	AgentPath string `json:"agent_path"`
	// Storage is "output" (a file in the agent's tree at agent_path) or "blob"
	// (outside every container; agent_path is empty and an agent reads it by
	// id through `crewship agent attachment read`).
	Storage string `json:"storage"`

	// The file as last saved in its Craft application, when its document has
	// a version newer than the uploaded one: when, by whom (a person's or an
	// agent's name) and, when the saved file is the file itself rather than
	// the application's own model (Word), its size. created_at and size_bytes
	// keep describing the upload.
	ModifiedAt       *string `json:"modified_at,omitempty"`
	ModifiedByName   *string `json:"modified_by_name,omitempty"`
	CurrentSizeBytes *int64  `json:"current_size_bytes,omitempty"`
}

// chatAttachmentSelect is attachmentSelect plus storage_key. It is spelled out
// rather than composed because the shared projection ends at its FROM clause
// and a column cannot be appended after it; the uploader CASE is identical on
// purpose, so a chat attachment and an issue attachment answer the "who
// attached this" question the same way.
//
// The last three columns are the latest version of the file's Craft document
// (chat_attachment_documents), only when it is newer than version 1, the
// server's publication of the upload. The size is the stored length of the
// entry file's blob: SQLite answers length() of a BLOB from its record header
// without reading the content, so the list never reads a document's bytes.
const chatAttachmentSelect = `
	SELECT a.id, a.workspace_id, a.owner_type, a.chat_id,
	       a.filename, a.content_type, a.size_bytes, a.sha256,
	       a.uploaded_by_user_id, a.uploaded_by_agent_id,
	       CASE
	         WHEN a.uploaded_by_user_id  IS NOT NULL THEN (SELECT full_name FROM users  WHERE id = a.uploaded_by_user_id)
	         WHEN a.uploaded_by_agent_id IS NOT NULL THEN (SELECT name      FROM agents WHERE id = a.uploaded_by_agent_id)
	       END,
	       a.created_at, a.storage_key, a.storage,
	       v.created_at,
	       CASE
	         WHEN v.actor LIKE 'agent:%' THEN (SELECT name FROM agents WHERE id = substr(v.actor, 7))
	         WHEN v.actor IS NOT NULL THEN (SELECT full_name FROM users WHERE id = CASE WHEN v.actor LIKE 'user:%' THEN substr(v.actor, 6) ELSE v.actor END)
	       END,
	       CASE WHEN json_extract(v.manifest_json, '$.entry_point') <> 'document.json' THEN
	         (SELECT length(b.content) FROM artifact_version_blobs b
	           WHERE b.workspace_id = v.workspace_id AND b.page_id = v.page_id
	             AND b.hash = json_extract(v.manifest_json, '$.files."' || json_extract(v.manifest_json, '$.entry_point') || '".hash'))
	       END
	FROM attachments a
	LEFT JOIN chat_attachment_documents d
	       ON d.attachment_id = a.id AND d.workspace_id = a.workspace_id AND d.chat_id = a.chat_id AND d.state = 'ready'
	LEFT JOIN artifact_version_heads h
	       ON h.workspace_id = d.workspace_id AND h.page_id = d.page_id AND h.latest_version > 1
	LEFT JOIN artifact_versions v
	       ON v.workspace_id = h.workspace_id AND v.page_id = h.page_id AND v.version = h.latest_version`

func scanChatAttachment(s interface{ Scan(...interface{}) error }, scope chatAttachmentScope) (chatAttachmentResponse, error) {
	var out chatAttachmentResponse
	var storageKey string
	var modifiedAt, modifiedBy sql.NullString
	var currentSize sql.NullInt64
	err := s.Scan(&out.ID, &out.WorkspaceID, &out.OwnerType, &out.OwnerID,
		&out.Filename, &out.ContentType, &out.SizeBytes, &out.SHA256,
		&out.UploadedByUserID, &out.UploadedByAgentID, &out.UploadedByName,
		&out.CreatedAt, &storageKey, &out.Storage,
		&modifiedAt, &modifiedBy, &currentSize)
	if err != nil {
		return chatAttachmentResponse{}, err
	}
	if modifiedAt.Valid {
		out.ModifiedAt = &modifiedAt.String
		if modifiedBy.Valid && modifiedBy.String != "" {
			out.ModifiedByName = &modifiedBy.String
		}
		if currentSize.Valid {
			out.CurrentSizeBytes = &currentSize.Int64
		}
	}
	if out.Storage == attachmentStorageBlob {
		// The reference the message names; there is no file behind it in
		// the container.
		out.Path = chatAttachmentRelPath(out.OwnerID, out.ID, out.Filename)
		return out, nil
	}
	out.Path = chatAttachmentRelFromStorageKey(storageKey, scope)
	out.AgentPath = chatAttachmentAgentPath(scope.slug, out.Path)
	return out, nil
}

// ── error text ─────────────────────────────────────────────────────────────

// attachmentDeleteErrorMessage turns the IPC delete endpoint's error body into
// one sentence the client can show, for an output-stored attachment.
//
// The IPC layer answers in JSON, so forwarding its body as the value of our own
// error field would nest a document inside a string; and the IPC route serves
// other callers, so only this layer knows the operation was an attachment
// delete and can say so.
func attachmentDeleteErrorMessage(body []byte) string {
	return attachmentIPCErrorMessage("delete", body)
}

// attachmentIPCErrorMessage decodes the IPC envelope and prefixes it with the
// operation this layer knows it was performing.
//
// A body that isn't the expected shape is forwarded as text rather than
// dropped — an unexpected body is still the best diagnostic available.
func attachmentIPCErrorMessage(verb string, body []byte) string {
	msg := strings.TrimSpace(string(body))
	var env struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil && strings.TrimSpace(env.Error) != "" {
		msg = strings.TrimSpace(env.Error)
	}
	if msg == "" {
		return "failed to " + verb + " attachment"
	}
	return "failed to " + verb + " attachment: " + msg
}

// requestUserID is the signed-in caller's id, or "".
func requestUserID(r *http.Request) string {
	if u := UserFromContext(r.Context()); u != nil {
		return u.ID
	}
	return ""
}

// chatAttachmentFilename checks the name a chat upload arrives with and returns
// it, or the 400 message that refuses it. Only the basename is kept; a name
// with a separator, an empty or dot name, or one over 255 bytes is refused.
//
// Control characters and invalid UTF-8 are refused as well, the same line
// sanitizeAttachmentFilename holds for issue attachments. The name is stored,
// listed to the agent and printed by the CLI, so an ESC or a line break in it
// would repaint another member's terminal or forge a line in the agent's
// attachment list. Go's multipart parser decodes an RFC 2231 filename* into
// raw bytes, so the check runs on the decoded name, not on the header.
func chatAttachmentFilename(raw string) (string, string) {
	filename := filepath.Base(raw)
	if filename == "" || filename == "." || filename == ".." || strings.ContainsAny(filename, "/\\") {
		return "", "invalid filename"
	}
	if len(filename) > maxAttachmentFilename {
		return "", "filename too long"
	}
	if !utf8.ValidString(filename) {
		return "", "invalid filename"
	}
	for _, r := range filename {
		if unicode.IsControl(r) {
			return "", "invalid filename"
		}
	}
	return filename, ""
}
