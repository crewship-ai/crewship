package api

// Chat attachments — the AGENT list door.
//
//	GET /api/v1/internal/agent-attachments?workspace_id=&agent_id=&run_id=[&q=][&limit=][&offset=]
//
// Reached the same way as the read door next to it (chat_attachments_internal.go):
// only through the sidecar, with the calling run's own run token as proof. The
// sidecar route is GET /attachments; the agent-facing command is
// `crewship agent attachment list`.
//
// ── Why ────────────────────────────────────────────────────────────────────
//
// A run learns an attachment id only from the message that carries it. A file
// the person dropped into the chat's Files panel, or attached three messages
// ago, or a document the agent made in an earlier turn, has no message in the
// current turn, so the agent could not find it even though the read door would
// admit it. This door answers which files the run may look at, with minimal
// metadata and never their content.
//
// ── The scope (List, Read and Write are authorised separately) ─────────────
//
// The list is never wider than the read door. Every row it names is admitted
// by chatAttachmentRunAudience and is a stored chat attachment of the run's
// own chat. A legacy row kept in the agent's output tree (storage 'output',
// from before the blob store) is listed with can_read=false and no path, so
// the agent knows it exists; the read door does not serve it. On top of that:
//
//   - PRIVATE chat: every such attachment of the chat — message attachments,
//     Files uploads and documents the agent made — but only when the person
//     whose live authority the run carries is the chat's own creator. A run
//     started in someone else's private chat (a workspace admin can see it)
//     lists nothing: the person's access and the agent's must both hold.
//   - GROUP chat: only the attachments the run's trigger message names, which
//     is exactly what the agent is already told today. Widening that needs
//     the group-chat RBAC decision, not this door.
//   - Anything else (a chatless run, a run started FROM a chat, a revoked
//     person, another chat): an empty list or the read door's uniform 404.
//
// There is no per-run tool grant in Crewship today (no agent capability table
// a run could carry "may search the chat" in), so the private-chat rule above
// is the gate. The architecture (P1a: "a run with explicitly allowed search")
// requires a per-run grant before customer GA; it is one more condition in
// chatAttachmentListScope.
//
// The group-chat branch finds the message's files by their reference
// attachments/<chat>/<id>/ in the stored message text. That is safe (the row
// must belong to the chat and be named by the run's own trigger message) but
// textual; it stands until the group-chat RBAC work replaces it.
//
// Read stays the read door's decision: can_read here only reports what that
// door will answer, it opens nothing. can_edit is always false and open
// always false (P1a is read-only; P1b fills open from the client's
// open_document).
//
// Names are untrusted data a person or an agent typed. They are returned as
// JSON strings and never placed in a prompt by this door.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// Page bounds of the list door.
const (
	chatAttachmentListDefaultLimit = 50
	chatAttachmentListMaxLimit     = 200
	chatAttachmentListMaxQuery     = 200
)

// Scope names the list door answers with, so the agent knows why the list is
// what it is.
const (
	chatAttachmentListScopeChat    = "chat"    // every file of a private chat
	chatAttachmentListScopeMessage = "message" // a group chat: the files the trigger message names
	chatAttachmentListScopeNone    = "none"    // nothing beyond what the message itself says
)

// chatAttachmentListItem is one row of the agent's list: the minimal metadata
// the architecture fixes, nothing more.
type chatAttachmentListItem struct {
	AttachmentID string `json:"attachment_id"`
	Name         string `json:"name"`
	Application  string `json:"application"`
	Version      int64  `json:"version"`
	Size         int64  `json:"size"`
	CreatedAt    string `json:"created_at"`
	ModifiedAt   string `json:"modified_at"`
	CanRead      bool   `json:"can_read"`
	CanEdit      bool   `json:"can_edit"`
	Open         bool   `json:"open"`
}

// chatAttachmentListResponse is the list door's answer.
type chatAttachmentListResponse struct {
	Scope       string                   `json:"scope"`
	Attachments []chatAttachmentListItem `json:"attachments"`
	Total       int                      `json:"total"`
	NextOffset  *int                     `json:"next_offset,omitempty"`
}

// chatAttachmentListScope narrows chatAttachmentRunAudience to what a run may
// LIST, as a SQL condition over `a` and `c`. It is always ANDed with the
// audience, never used instead of it.
func chatAttachmentListScope(auth runauthority.Authority) (string, []any) {
	if auth.HumanAuthority == nil || auth.HumanAuthority.UserID == "" || auth.ChatOriginID != "" {
		return "0", nil
	}
	return `((c.visibility = 'private' AND c.created_by = ?)
		OR (c.visibility = 'group' AND ? <> '' AND EXISTS (
			SELECT 1 FROM conversation_messages m
			WHERE m.id = ? AND m.session_id = a.chat_id
			  AND instr(m.content, 'attachments/' || a.chat_id || '/' || a.id || '/') > 0)))`,
		[]any{auth.HumanAuthority.UserID, auth.TriggerMessageID, auth.TriggerMessageID}
}

// List answers the run's own chat files, paginated, optionally filtered by a
// case-insensitive name search.
func (h *InternalChatAttachmentHandler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset, ok := chatAttachmentListPage(w, q.Get("limit"), q.Get("offset"))
	if !ok {
		return
	}
	search := strings.TrimSpace(q.Get("q"))
	if len(search) > chatAttachmentListMaxQuery {
		replyError(w, http.StatusBadRequest, "q is too long")
		return
	}
	auth, workspaceID, ok := h.authorizeRun(w, r)
	if !ok {
		return
	}
	out := chatAttachmentListResponse{Attachments: []chatAttachmentListItem{}}
	scope, scopeArgs := chatAttachmentListScope(auth)
	var visibility string
	if err := h.db.QueryRowContext(r.Context(), `SELECT COALESCE(visibility,'') FROM chats WHERE id = ? AND workspace_id = ?`,
		auth.ChatID, workspaceID).Scan(&visibility); err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "look up chat for attachment list", err)
		return
	}
	switch {
	case scope == "0" || h.storagePath == "":
		out.Scope = chatAttachmentListScopeNone
	case visibility == "private":
		out.Scope = chatAttachmentListScopeChat
	case visibility == "group":
		out.Scope = chatAttachmentListScopeMessage
	default:
		out.Scope = chatAttachmentListScopeNone
	}
	if out.Scope == chatAttachmentListScopeNone {
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, http.StatusOK, out)
		return
	}

	audience, audienceArgs := chatAttachmentRunAudience(auth)
	where := `a.workspace_id = ? AND a.owner_type = ? AND a.state = ?
		AND ` + audience + ` AND ` + scope
	args := append([]any{workspaceID, string(attachmentOwnerChat), attachmentStateStored}, audienceArgs...)
	args = append(args, scopeArgs...)
	if search != "" {
		where += ` AND lower(a.filename) LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(strings.ToLower(search))+"%")
	}
	from := ` FROM attachments a JOIN chats c ON c.id = a.chat_id AND c.workspace_id = a.workspace_id WHERE ` + where
	if err := h.db.QueryRowContext(r.Context(), `SELECT COUNT(*)`+from, args...).Scan(&out.Total); err != nil {
		replyInternalError(w, h.logger, "count chat attachments for run", err)
		return
	}
	rows, err := h.db.QueryContext(r.Context(), `SELECT a.id, a.filename, a.size_bytes, a.created_at, COALESCE(a.storage, '')`+from+`
		ORDER BY a.created_at DESC, a.id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		replyInternalError(w, h.logger, "list chat attachments for run", err)
		return
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var it chatAttachmentListItem
		var storage string
		if err := rows.Scan(&it.AttachmentID, &it.Name, &it.Size, &it.CreatedAt, &storage); err != nil {
			replyInternalError(w, h.logger, "scan chat attachment for run", err)
			return
		}
		// Only a blob row opens through the read door; a legacy output row
		// is named so the agent knows it exists, nothing more.
		it.Version, it.ModifiedAt, it.CanRead = 1, it.CreatedAt, storage == attachmentStorageBlob
		out.Attachments = append(out.Attachments, it)
		ids = append(ids, it.AttachmentID)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list chat attachments for run", err)
		return
	}
	docs, err := chatAttachmentListDocuments(r.Context(), h.db, workspaceID, auth.ChatID, ids)
	if err != nil {
		replyInternalError(w, h.logger, "list chat attachment documents for run", err)
		return
	}
	for i := range out.Attachments {
		if d, found := docs[out.Attachments[i].AttachmentID]; found {
			out.Attachments[i].Application = d.application
			if d.version > 1 {
				out.Attachments[i].Version = d.version
				if d.modifiedAt != "" {
					out.Attachments[i].ModifiedAt = d.modifiedAt
				}
			}
		}
	}
	if next := offset + len(out.Attachments); next < out.Total && len(out.Attachments) > 0 {
		out.NextOffset = &next
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, out)
}

// chatAttachmentListPage parses limit and offset. On a bad value it has
// answered 400 and returns ok=false.
func chatAttachmentListPage(w http.ResponseWriter, rawLimit, rawOffset string) (int, int, bool) {
	limit, offset := chatAttachmentListDefaultLimit, 0
	if rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 || n > chatAttachmentListMaxLimit {
			replyError(w, http.StatusBadRequest, "limit must be 1-"+strconv.Itoa(chatAttachmentListMaxLimit))
			return 0, 0, false
		}
		limit = n
	}
	if rawOffset != "" {
		n, err := strconv.Atoi(rawOffset)
		if err != nil || n < 0 {
			replyError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

// chatAttachmentListDocument is what the list says about a file opened in its
// Craft application: the application and the latest saved version.
type chatAttachmentListDocument struct {
	application string
	version     int64
	modifiedAt  string
}

// chatAttachmentListDocuments returns, for the listed attachments of one chat,
// the Craft application each was opened in and its latest saved version.
//
// The chat's Craft documents (chat_attachment_documents) arrive with the Craft
// file editing work (#5909), which also makes the read door answer the latest
// saved version. Until that table exists every file is its upload: no
// application, version 1. Probing for the table keeps this door correct in
// either merge order without duplicating that change's read logic; the probe
// and this note go once both are on main.
func chatAttachmentListDocuments(ctx context.Context, db *sql.DB, workspaceID, chatID string, ids []string) (map[string]chatAttachmentListDocument, error) {
	out := map[string]chatAttachmentListDocument{}
	if len(ids) == 0 {
		return out, nil
	}
	var present int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'chat_attachment_documents'`).Scan(&present); err != nil {
		return nil, err
	}
	if present == 0 {
		return out, nil
	}
	args := []any{workspaceID, chatID}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := db.QueryContext(ctx, `SELECT d.attachment_id, d.application, COALESCE(h.latest_version, 1), COALESCE(v.created_at, '')
		FROM chat_attachment_documents d
		LEFT JOIN artifact_version_heads h ON h.workspace_id = d.workspace_id AND h.page_id = d.page_id
		LEFT JOIN artifact_versions v ON v.workspace_id = h.workspace_id AND v.page_id = h.page_id AND v.version = h.latest_version
		WHERE d.workspace_id = ? AND d.chat_id = ? AND d.state = 'ready'
		  AND d.attachment_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var d chatAttachmentListDocument
		if err := rows.Scan(&id, &d.application, &d.version, &d.modifiedAt); err != nil {
			return nil, err
		}
		out[id] = d
	}
	return out, rows.Err()
}
