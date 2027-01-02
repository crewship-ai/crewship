package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The person responsible for an agent's approvals, for an agent nobody is
// recorded as having created. It gives them no right to the agent. It says who
// may not approve the credentials the agent asks for, so that somebody else can.

// ApprovalOwnerHandler serves /api/v1/agents/{agentId}/approval-owner.
type ApprovalOwnerHandler struct {
	db      *sql.DB
	journal journal.Emitter
	logger  *slog.Logger
}

func NewApprovalOwnerHandler(db *sql.DB, emitter journal.Emitter, logger *slog.Logger) *ApprovalOwnerHandler {
	return &ApprovalOwnerHandler{db: db, journal: emitter, logger: logger}
}

type approvalOwnerResponse struct {
	AgentID string `json:"agent_id"`
	// CreatorKnown: the agent has a recorded creator, who answers for it.
	// Nobody else can be set then.
	CreatorKnown bool    `json:"creator_known"`
	UserID       *string `json:"user_id"`
	UserName     *string `json:"user_name"`
	UserEmail    *string `json:"user_email"`
	SetByUserID  *string `json:"set_by_user_id"`
	SetAt        *string `json:"set_at"`
}

func readApprovalOwner(ctx context.Context, q rowQuerier, agentID, workspaceID string) (approvalOwnerResponse, error) {
	out := approvalOwnerResponse{AgentID: agentID}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(a.created_by_user_id,'') <> '', o.user_id, u.full_name, u.email, o.set_by_user_id, o.set_at
		FROM agents a
		LEFT JOIN agent_approval_owners o ON o.agent_id = a.id AND o.ended_at IS NULL AND o.user_id IS NOT NULL
		LEFT JOIN users u ON u.id = o.user_id
		WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL`, agentID, workspaceID).
		Scan(&out.CreatorKnown, &out.UserID, &out.UserName, &out.UserEmail, &out.SetByUserID, &out.SetAt)
	return out, err
}

func (h *ApprovalOwnerHandler) begin(w http.ResponseWriter, r *http.Request) (agentID, workspaceID, actorID string, ok bool) {
	if !canRole(RoleFromContext(r.Context()), "manage") {
		replyError(w, http.StatusForbidden, "Only an Owner or Admin can see or set who is responsible for an agent's approvals.")
		return "", "", "", false
	}
	user := UserFromContext(r.Context())
	if user == nil || user.ID == "" {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return "", "", "", false
	}
	return r.PathValue("agentId"), WorkspaceIDFromContext(r.Context()), user.ID, true
}

// Get handles GET /api/v1/agents/{agentId}/approval-owner.
func (h *ApprovalOwnerHandler) Get(w http.ResponseWriter, r *http.Request) {
	agentID, workspaceID, _, ok := h.begin(w, r)
	if !ok {
		return
	}
	out, err := readApprovalOwner(r.Context(), h.db, agentID, workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "read who answers for the agent's approvals", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Put handles PUT /api/v1/agents/{agentId}/approval-owner.
func (h *ApprovalOwnerHandler) Put(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	body.UserID = strings.TrimSpace(body.UserID)
	if body.UserID == "" {
		replyError(w, http.StatusBadRequest, "user_id is required")
		return
	}
	h.change(w, r, body.UserID)
}

// Delete handles DELETE /api/v1/agents/{agentId}/approval-owner.
func (h *ApprovalOwnerHandler) Delete(w http.ResponseWriter, r *http.Request) { h.change(w, r, "") }

// change replaces the responsible person, or removes them when userID is
// empty. The earlier row stays: whoever answered for the agent while a request
// waited, and whoever changed that, still may not approve it.
func (h *ApprovalOwnerHandler) change(w http.ResponseWriter, r *http.Request, userID string) {
	agentID, workspaceID, actorID, ok := h.begin(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "set approval owner: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	current, err := readApprovalOwner(ctx, tx, agentID, workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "set approval owner: read", err)
		return
	}
	before := ""
	if current.UserID != nil {
		before = *current.UserID
	}
	if userID != "" {
		if current.CreatorKnown {
			replyError(w, http.StatusConflict, "This agent has a recorded creator, who answers for it. Nobody else can be set.")
			return
		}
		var member bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_members m JOIN users u ON u.id = m.user_id
			WHERE m.workspace_id = ? AND m.user_id = ? AND u.suspended_at IS NULL)`, workspaceID, userID).Scan(&member); err != nil {
			replyInternalError(w, h.logger, "set approval owner: member", err)
			return
		}
		if !member {
			replyError(w, http.StatusBadRequest, "The person has to be an active member of this workspace.")
			return
		}
	}
	if userID == before {
		writeJSON(w, http.StatusOK, current)
		return
	}
	now := tsformat.Format(time.Now())
	if _, err := tx.ExecContext(ctx, `UPDATE agent_approval_owners SET ended_at = ?, ended_by_user_id = ? WHERE agent_id = ? AND ended_at IS NULL`,
		now, actorID, agentID); err != nil {
		replyInternalError(w, h.logger, "set approval owner: end the earlier one", err)
		return
	}
	action := "approval_owner.remove"
	if userID != "" {
		action = "approval_owner.set"
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_approval_owners (id, workspace_id, agent_id, user_id, set_by_user_id, set_at) VALUES (?, ?, ?, ?, ?, ?)`,
			generateCUID(), workspaceID, agentID, userID, actorID, now); err != nil {
			replyInternalError(w, h.logger, "set approval owner: insert", err)
			return
		}
	}
	notify, err := appendAgentAudit(ctx, tx, h.journal, workspaceID, actorID, action, agentID,
		map[string]any{"user_id": userID, "previous_user_id": before})
	if err != nil {
		replyInternalError(w, h.logger, "set approval owner: audit", err)
		return
	}
	out, err := readApprovalOwner(ctx, tx, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "set approval owner: read back", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "set approval owner: commit", err)
		return
	}
	if notify != nil {
		notify()
	}
	writeJSON(w, http.StatusOK, out)
}
