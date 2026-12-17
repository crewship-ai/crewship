package api

// Chat attachments — the AGENT read door.
//
//	GET /api/v1/internal/agent-attachments/{attachmentId}?workspace_id=&agent_id=&run_id=
//	GET /api/v1/internal/agent-attachments/{attachmentId}/content?workspace_id=&agent_id=&run_id=
//
// The first answers budgeted JSON for a model to read; the second streams the
// exact bytes for `crewship agent attachment save`. Both apply one rule.
//
// Reached only through the sidecar (internal token) with the calling run's
// own run token as proof (X-Crewship-Run-Token). The sidecar route is
// GET /attachment/{id}; the agent-facing command is
// `crewship agent attachment read <id>`.
//
// ── Why this door exists ───────────────────────────────────────────────────
//
// A chat attachment stored in the blob store (attachments.storage = 'blob') is
// outside every container mount. That is the point: all agents of a crew run
// in one container as one uid, so a file in the shared /output tree is
// readable from every chat of every agent. The only way a run reaches a blob
// attachment is this handler, and it decides per RUN and per ATTACHMENT.
//
// ── The rule ───────────────────────────────────────────────────────────────
//
// A run may read an attachment when all of these hold, and otherwise gets a
// 404 that does not say which one failed or whether the attachment exists:
//
//   - the run token verifies under the run key of the agent's crew and names
//     exactly the workspace, agent and run in the request;
//   - the run is live and is a chat run with a live human authority: its chat
//     comes from the server-recorded run.started entry (runauthority.Resolve),
//     never from anything the agent or the sidecar sent;
//   - the attachment is a stored, blob-stored chat attachment in the token's
//     workspace, and chatAttachmentRunAudience admits it for that run.
//
// A run without a chat (scheduled, routine, webhook, assignment) reads
// nothing here. Output attachments (uploaded before the blob store) are not
// served: they are files in the agent's tree and the agent is told their
// path.
//
// Nothing here writes anything, and the content goes back in the response
// only — no copy is placed in the container by this door. A copy exists only
// where the run itself chooses to save one.

import (
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// InternalChatAttachmentHandler serves the agent read door for chat
// attachments.
type InternalChatAttachmentHandler struct {
	db            *sql.DB
	logger        *slog.Logger
	internalToken string
	// storagePath is the storage root of the blob tree. Empty: every read is
	// a 404 (there is nothing this instance could have stored).
	storagePath string
}

// NewInternalChatAttachmentHandler wires the door.
func NewInternalChatAttachmentHandler(db *sql.DB, logger *slog.Logger, internalToken, storagePath string) *InternalChatAttachmentHandler {
	return &InternalChatAttachmentHandler{db: db, logger: logger, internalToken: internalToken, storagePath: storagePath}
}

// chatAttachmentRunAudience is the ONE place that decides which chat
// attachments a run may read, as a SQL condition over `a` (attachments) and
// `c` (the attachment's chat).
//
// Today a run reads the attachments of its own chat, and only when it is a
// turn of that chat itself, with the chat's own agent. A run that only
// inherits the chat as its origin — an assignment, a mission or a pipeline
// started from the chat, by this agent or another, possibly much later — is
// not a turn of the chat, and a file kept in the chat is not its to read. A
// future audience — an attachment the person shared with the crew — is a
// second OR branch here, and nowhere else.
//
// In a PRIVATE chat the person behind the run must also be the chat's own
// creator: a workspace admin can open someone else's private chat, but a run
// it starts there reads none of that chat's files (owner decision,
// 2026-12-17). Group chats keep the rule above until their RBAC work.
func chatAttachmentRunAudience(auth runauthority.Authority) (string, []any) {
	if auth.ChatID == "" || auth.AgentID == "" || auth.ChatOriginID != "" {
		return "0", nil
	}
	person := ""
	if auth.HumanAuthority != nil {
		person = auth.HumanAuthority.UserID
	}
	return "(a.chat_id = ? AND c.agent_id = ? AND (c.visibility <> 'private' OR (? <> '' AND c.created_by = ?)))",
		[]any{auth.ChatID, auth.AgentID, person, person}
}

// Read answers one attachment's content to the run that asked, fenced and
// budgeted exactly like the issue attachment read.
func (h *InternalChatAttachmentHandler) Read(w http.ResponseWriter, r *http.Request) {
	att, workspaceID, ok := h.authorizeRunRead(w, r)
	if !ok {
		return
	}
	data, err := readAttachmentBlob(h.storagePath, workspaceID, att.SHA256)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			h.logger.Warn("read chat attachment blob for run", "attachment_id", att.ID, "error", err)
		}
		replyError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, agentAttachmentContentFor(att, data))
}

// Content streams one attachment's exact bytes to the run that asked, under
// the same rule as Read.
//
//	GET /api/v1/internal/agent-attachments/{attachmentId}/content?workspace_id=&agent_id=&run_id=
//
// Read inlines content for a model to look at, so it is budgeted. This door is
// for a run that needs the FILE — a workbook, a PDF, an archive — whose prefix
// is useless: `crewship agent attachment save` writes the stream to a file and
// checks it against the size and digest sent here before it keeps it. Nothing
// passes through the model's context, so the only bound is the one the upload
// enforced, read from the stored row rather than from the file.
func (h *InternalChatAttachmentHandler) Content(w http.ResponseWriter, r *http.Request) {
	att, workspaceID, ok := h.authorizeRunRead(w, r)
	if !ok {
		return
	}
	notFound := func() { replyError(w, http.StatusNotFound, "Attachment not found") }
	abs, err := attachmentBlobPath(h.storagePath, workspaceID, att.SHA256)
	if err != nil {
		notFound()
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			h.logger.Warn("open chat attachment blob for run", "attachment_id", att.ID, "error", err)
		}
		notFound()
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		notFound()
		return
	}
	// The row is what the upload checked. A blob of another length is not
	// this attachment, whatever its name says; refusing here keeps a damaged
	// store from handing a run a file that only looks complete.
	if info.Size() != att.SizeBytes {
		h.logger.Warn("chat attachment blob size differs from its row", "attachment_id", att.ID, "row", att.SizeBytes, "blob", info.Size())
		notFound()
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set(agentAttachmentSizeHeader, strconv.FormatInt(att.SizeBytes, 10))
	w.Header().Set(agentAttachmentSHA256Header, att.SHA256)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		h.logger.Debug("chat attachment stream to run ended early", "attachment_id", att.ID, "error", err)
	}
}

// The headers Content sends with the bytes; the agent CLI checks the file it
// wrote against them. The sidecar forwards them unchanged.
const (
	agentAttachmentSizeHeader   = "X-Crewship-Attachment-Size"
	agentAttachmentSHA256Header = "X-Crewship-Attachment-Sha256"
)

// authorizeRunRead applies the run × attachment rule shared by Read and
// Content. On any refusal it has written the answer and returns ok=false.
func (h *InternalChatAttachmentHandler) authorizeRunRead(w http.ResponseWriter, r *http.Request) (attachmentResponse, string, bool) {
	notFound := func() { replyError(w, http.StatusNotFound, "Attachment not found") }
	attachmentID := r.PathValue("attachmentId")
	if attachmentID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id, agent_id, run_id and attachment id are required")
		return attachmentResponse{}, "", false
	}
	auth, workspaceID, ok := h.authorizeRun(w, r)
	if !ok {
		return attachmentResponse{}, "", false
	}

	audience, audienceArgs := chatAttachmentRunAudience(auth)
	args := append([]any{attachmentID, workspaceID, string(attachmentOwnerChat), attachmentStorageBlob, attachmentStateStored}, audienceArgs...)
	row := h.db.QueryRowContext(r.Context(), `
		SELECT a.id, a.workspace_id, a.owner_type, a.chat_id,
		       a.filename, a.content_type, a.size_bytes, a.sha256,
		       a.uploaded_by_user_id, a.uploaded_by_agent_id, NULL, a.created_at
		FROM attachments a
		JOIN chats c ON c.id = a.chat_id AND c.workspace_id = a.workspace_id
		WHERE a.id = ? AND a.workspace_id = ? AND a.owner_type = ? AND a.storage = ? AND a.state = ?
		  AND `+audience, args...)
	att, err := scanAttachment(row)
	if errors.Is(err, sql.ErrNoRows) {
		notFound()
		return attachmentResponse{}, "", false
	}
	if err != nil {
		replyInternalError(w, h.logger, "load chat attachment for run", err)
		return attachmentResponse{}, "", false
	}
	if h.storagePath == "" {
		notFound()
		return attachmentResponse{}, "", false
	}
	return att, workspaceID, true
}

// authorizeRun proves the calling run — its tokens, its crew and its live chat
// authority — for every door here. On any refusal it has written the answer
// (the same 404 the read door gives) and returns ok=false.
func (h *InternalChatAttachmentHandler) authorizeRun(w http.ResponseWriter, r *http.Request) (runauthority.Authority, string, bool) {
	notFound := func() { replyError(w, http.StatusNotFound, "Attachment not found") }
	q := r.URL.Query()
	workspaceID, agentID, runID := q.Get("workspace_id"), q.Get("agent_id"), q.Get("run_id")
	if workspaceID == "" || agentID == "" || runID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id, agent_id and run_id are required")
		return runauthority.Authority{}, "", false
	}
	// requireInternal already pins a query workspace to the token's binding;
	// this keeps the answer a 404 rather than a 403 that confirms anything.
	if bound := InternalTokenWorkspaceFromContext(r.Context()); bound != "" && bound != workspaceID {
		notFound()
		return runauthority.Authority{}, "", false
	}

	// The agent's crew, live, and the crew the internal token is bound to.
	boundCrew := InternalTokenCrewFromContext(r.Context())
	var crewID string
	err := h.db.QueryRowContext(r.Context(), `SELECT a.crew_id FROM agents a
		JOIN crews c ON c.id = a.crew_id AND c.workspace_id = a.workspace_id AND c.deleted_at IS NULL
		WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL AND (? = '' OR c.id = ?)`,
		agentID, workspaceID, boundCrew, boundCrew).Scan(&crewID)
	if errors.Is(err, sql.ErrNoRows) {
		notFound()
		return runauthority.Authority{}, "", false
	}
	if err != nil {
		replyInternalError(w, h.logger, "look up attachment run agent", err)
		return runauthority.Authority{}, "", false
	}

	// The run proves itself with its own token, minted under the crew's run
	// key. The sidecar can mint one for any run of its crew, which is why the
	// chat is never taken from the request: it comes from the run's start.
	tw, ta, tr, valid := internaltoken.ValidateAgentRunToken(
		internaltoken.DeriveAgentRunKey(h.internalToken, workspaceID, crewID), r.Header.Get("X-Crewship-Run-Token"))
	if !valid || tw != workspaceID || ta != agentID || tr != runID {
		notFound()
		return runauthority.Authority{}, "", false
	}
	auth, err := runauthority.Resolve(r.Context(), h.db, runID, agentID, workspaceID)
	if err != nil || auth.ChatID == "" || auth.HumanAuthority == nil {
		if err != nil && !errors.Is(err, runauthority.ErrUnavailable) &&
			!errors.Is(err, runauthority.ErrIdentityMismatch) && !errors.Is(err, runauthority.ErrRequesterStale) {
			h.logger.Warn("resolve attachment run authority", "run_id", runID, "error", err)
		}
		notFound()
		return runauthority.Authority{}, "", false
	}
	return auth, workspaceID, true
}
