package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

// skillOwnerRequest names the workspace an unowned skill is given to.
// DetachOthers also removes the skill from agents of every other workspace;
// without it a skill other workspaces still use is refused.
type skillOwnerRequest struct {
	WorkspaceID  string `json:"workspace_id"`
	DetachOthers bool   `json:"detach_others"`
}

// SetSkillOwner gives a skill with no owning workspace to one workspace
// (migration 20261217183356 leaves a skill unowned when it cannot tell whose
// it is). Only an unowned, non-bundled skill can be given; once owned, only
// that workspace sees and changes it.
//
// POST /api/v1/admin/instance/skills/{skillId}/owner
func (h *InstanceAdminHandler) SetSkillOwner(w http.ResponseWriter, r *http.Request) {
	skillID := strings.TrimSpace(r.PathValue("skillId"))
	var req skillOwnerRequest
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.WorkspaceID) == "" {
		replyError(w, http.StatusBadRequest, "workspace_id is required")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "skill owner: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	if live, err := liveWorkspaceTx(ctx, tx, req.WorkspaceID); err != nil {
		replyInternalError(w, h.logger, "skill owner: workspace", err)
		return
	} else if !live {
		replyError(w, http.StatusNotFound, "workspace not found")
		return
	}
	var source, slug string
	var owner sql.NullString
	switch err := tx.QueryRowContext(ctx,
		`SELECT source, slug, workspace_id FROM skills WHERE id = ?`, skillID).Scan(&source, &slug, &owner); {
	case errors.Is(err, sql.ErrNoRows):
		replyError(w, http.StatusNotFound, "skill not found")
		return
	case err != nil:
		replyInternalError(w, h.logger, "skill owner: skill", err)
		return
	}
	if source == "BUNDLED" {
		replyError(w, http.StatusConflict, "bundled skills belong to no workspace")
		return
	}
	if owner.Valid {
		replyError(w, http.StatusConflict, "the skill already has an owning workspace")
		return
	}
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		WHERE h.skill_id = ? AND a.workspace_id != ?`, skillID, req.WorkspaceID).Scan(&others); err != nil {
		replyInternalError(w, h.logger, "skill owner: holders", err)
		return
	}
	if others > 0 && !req.DetachOthers {
		replyError(w, http.StatusConflict, "agents of other workspaces use this skill; pass detach_others to remove it from them")
		return
	}
	if others > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_skills WHERE skill_id = ?
			AND agent_id IN (SELECT id FROM agents WHERE workspace_id != ?)`, skillID, req.WorkspaceID); err != nil {
			replyInternalError(w, h.logger, "skill owner: detach", err)
			return
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE skills SET workspace_id = ?, updated_at = ?
		WHERE id = ? AND workspace_id IS NULL`, req.WorkspaceID, time.Now().UTC().Format(time.RFC3339), skillID); err != nil {
		replyInternalError(w, h.logger, "skill owner: update", err)
		return
	}
	if err := auditInstance(ctx, r, tx, "skill.owner_set", "skill", skillID, req.WorkspaceID,
		map[string]any{"slug": slug, "detached_assignments": others}); err != nil {
		replyInternalError(w, h.logger, "skill owner: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "skill owner: commit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"skill_id": skillID, "workspace_id": req.WorkspaceID, "detached_assignments": others,
	})
}
