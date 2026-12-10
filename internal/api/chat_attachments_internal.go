package api

// Chat attachments — the AGENT read door.
//
//	GET /api/v1/internal/agent-attachments/{attachmentId}?workspace_id=&agent_id=&run_id=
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
// only — no copy is placed in the container by this door.

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"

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
func chatAttachmentRunAudience(auth runauthority.Authority) (string, []any) {
	if auth.ChatID == "" || auth.AgentID == "" || auth.ChatOriginID != "" {
		return "0", nil
	}
	return "(a.chat_id = ? AND c.agent_id = ?)", []any{auth.ChatID, auth.AgentID}
}

// Read answers one attachment's content to the run that asked, fenced and
// budgeted exactly like the issue attachment read.
func (h *InternalChatAttachmentHandler) Read(w http.ResponseWriter, r *http.Request) {
	notFound := func() { replyError(w, http.StatusNotFound, "Attachment not found") }
	q := r.URL.Query()
	workspaceID, agentID, runID := q.Get("workspace_id"), q.Get("agent_id"), q.Get("run_id")
	attachmentID := r.PathValue("attachmentId")
	if workspaceID == "" || agentID == "" || runID == "" || attachmentID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id, agent_id, run_id and attachment id are required")
		return
	}
	// requireInternal already pins a query workspace to the token's binding;
	// this keeps the answer a 404 rather than a 403 that confirms anything.
	if bound := InternalTokenWorkspaceFromContext(r.Context()); bound != "" && bound != workspaceID {
		notFound()
		return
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
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "look up attachment run agent", err)
		return
	}

	// The run proves itself with its own token, minted under the crew's run
	// key. The sidecar can mint one for any run of its crew, which is why the
	// chat is never taken from the request: it comes from the run's start.
	tw, ta, tr, valid := internaltoken.ValidateAgentRunToken(
		internaltoken.DeriveAgentRunKey(h.internalToken, workspaceID, crewID), r.Header.Get("X-Crewship-Run-Token"))
	if !valid || tw != workspaceID || ta != agentID || tr != runID {
		notFound()
		return
	}
	auth, err := runauthority.Resolve(r.Context(), h.db, runID, agentID, workspaceID)
	if err != nil || auth.ChatID == "" || auth.HumanAuthority == nil {
		if err != nil && !errors.Is(err, runauthority.ErrUnavailable) &&
			!errors.Is(err, runauthority.ErrIdentityMismatch) && !errors.Is(err, runauthority.ErrRequesterStale) {
			h.logger.Warn("resolve attachment run authority", "run_id", runID, "error", err)
		}
		notFound()
		return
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
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "load chat attachment for run", err)
		return
	}
	if h.storagePath == "" {
		notFound()
		return
	}
	data, err := readAttachmentBlob(h.storagePath, workspaceID, att.SHA256)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			h.logger.Warn("read chat attachment blob for run", "attachment_id", att.ID, "error", err)
		}
		notFound()
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, agentAttachmentContentFor(att, data))
}
