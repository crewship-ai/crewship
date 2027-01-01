package api

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/database"
)

// handedWorkItem is one agent still at work, or waiting to start, for a chat.
type handedWorkItem struct {
	ID        string `json:"id"`
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	AgentSlug string `json:"agent_slug"`
	// Status is PENDING, QUEUED or RUNNING: finished work is never listed.
	Status string `json:"status"`
	// Stopping is true once somebody asked to stop it.
	Stopping bool `json:"stopping"`
	// Identifier and CrewID name the issue the work belongs to. Such work is
	// stopped with its issue, or the issue would hand it out again.
	Identifier string `json:"identifier,omitempty"`
	CrewID     string `json:"crew_id,omitempty"`
	CanStop    bool   `json:"can_stop"`
}

// ChatHandedWork lists the work that agents handed over from a chat and that
// has not finished. Stopping a chat's own agent leaves it running, so the
// person has to see who goes on. It names nobody to a reader who may not read
// the chat or that work.
func (h *AssignmentHandler) ChatHandedWork(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, chat, workspace, viewer := r.Context(), r.PathValue("chatId"), WorkspaceIDFromContext(r.Context()), runViewer(r)
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		replyInternalError(w, h.logger, "begin handed work read", err)
		return
	}
	defer tx.Rollback()
	if err := networkRequestChatAudience(ctx, tx, viewer, workspace, chat); err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, access.ErrDenied) {
			replyError(w, http.StatusNotFound, "Chat not found")
		} else {
			replyInternalError(w, h.logger, "read chat audience", err)
		}
		return
	}
	// A restricted member sees only the agents shared with them, and their chats
	// hand nothing over: no name is worth the risk.
	args := append([]any{workspace, chat, chat, viewer, workspace}, chataudience.HandedWorkReadArgs(viewer)...)
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, ag.id, ag.name, ag.slug, a.status, a.cancel_requested_at IS NOT NULL,
		       COALESCE(m.identifier,''), COALESCE(m.crew_id,'')
		FROM assignments a
		JOIN agents ag ON ag.id = a.assigned_to_id AND ag.deleted_at IS NULL
		LEFT JOIN missions m ON m.id = a.mission_id AND m.identifier IS NOT NULL
		WHERE a.workspace_id = ? AND a.status IN ('PENDING','QUEUED','RUNNING')
		  AND (a.chat_id = ? OR a.chat_origin_id IN (SELECT o.id FROM execution_origins o WHERE o.chat_id = ?))
		  AND NOT EXISTS (SELECT 1 FROM workspace_members wm WHERE wm.user_id = ? AND wm.workspace_id = ? AND wm.access_mode = 'restricted')
		  AND `+chataudience.AssignmentReadSQL("a")+`
		ORDER BY a.created_at, a.id LIMIT 50`, args...)
	if err != nil {
		replyInternalError(w, h.logger, "list handed work", err)
		return
	}
	defer rows.Close()
	canStop := canRole(RoleFromContext(ctx), roleCreate)
	items := []handedWorkItem{}
	for rows.Next() {
		item := handedWorkItem{CanStop: canStop}
		if err := rows.Scan(&item.ID, &item.AgentID, &item.AgentName, &item.AgentSlug, &item.Status, &item.Stopping, &item.Identifier, &item.CrewID); err != nil {
			replyInternalError(w, h.logger, "scan handed work", err)
			return
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "read handed work", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// StopOne stops one handed-over task and nothing else its agent does. The
// request is durable: queued work never starts and the dispatcher ends running
// work, so the answer is that the stop was taken, not that the agent is gone.
func (h *AssignmentHandler) StopOne(w http.ResponseWriter, r *http.Request) {
	ctx, id, workspace := r.Context(), r.PathValue("assignmentId"), WorkspaceIDFromContext(r.Context())
	var status, identifier string
	err := database.WithTx(ctx, h.db, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT a.status, COALESCE(m.identifier,'') FROM assignments a
			LEFT JOIN missions m ON m.id = a.mission_id
			WHERE a.id = ? AND a.workspace_id = ? AND `+chataudience.AssignmentReadSQL("a"),
			append([]any{id, workspace}, chataudience.HandedWorkReadArgs(runViewer(r))...)...).Scan(&status, &identifier); err != nil {
			return err
		}
		if identifier != "" {
			return nil
		}
		_, err := requestAssignmentCancelTx(ctx, tx, time.Now().UTC().Format(time.RFC3339), "stopped by a person",
			"id = ? AND status NOT IN ('COMPLETED','FAILED','CANCELLED') AND cancel_requested_at IS NULL", id)
		return err
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusNotFound, "Assignment not found")
	case err != nil:
		replyInternalError(w, h.logger, "stop assignment", err)
	case identifier != "":
		replyError(w, http.StatusConflict, "This work belongs to "+identifier+". Stop the issue instead.")
	case status == "COMPLETED" || status == "FAILED" || status == "CANCELLED":
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status, "stopping": false})
	default:
		h.logger.Info("assignment stop requested", "assignment_id", id)
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": status, "stopping": true})
	}
}
