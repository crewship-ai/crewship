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

// liveForeignHoldersSQL lists the live agents, in live workspaces other than
// the one bound second, that hold the skill bound first.
//
// "Live holder" is stricter here than in migration 20261217183356, which
// counts every agent with deleted_at NULL even when its workspace is
// deleted. The migration only decides whether to give a skill an owner, and
// a deleted workspace's agents blocking that is the safe side. Here the
// holders are refused or detached, and an agent of a deleted workspace runs
// nothing, so it neither blocks nor is touched.
const liveForeignHoldersSQL = `SELECT a.id, a.workspace_id FROM agent_skills h
	JOIN agents a ON a.id = h.agent_id AND a.deleted_at IS NULL
	JOIN workspaces w ON w.id = a.workspace_id AND w.deleted_at IS NULL
	WHERE h.skill_id = ? AND a.workspace_id != ?
	ORDER BY a.workspace_id, a.id`

// SetSkillOwner gives a skill an owning workspace. Two kinds of skill can be
// given one: an unowned skill (migration 20261217183356 leaves a skill
// unowned when it cannot tell whose it is, or when other workspaces' agents
// use it), and an owned skill that live agents of another workspace still
// hold. Every agent that holds a skill runs what its owner writes, so the
// skill is refused while other workspaces' agents hold it unless
// detach_others removes it from them. An owned skill nobody else holds is
// not reassigned.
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
		// Owned: only a skill another workspace's live agents still hold
		// needs an administrator.
		var heldElsewhere bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+liveForeignHoldersSQL+`)`,
			skillID, owner.String).Scan(&heldElsewhere); err != nil {
			replyInternalError(w, h.logger, "skill owner: owner holders", err)
			return
		}
		if !heldElsewhere {
			replyError(w, http.StatusConflict, "the skill already has an owning workspace")
			return
		}
	}
	rows, err := tx.QueryContext(ctx, liveForeignHoldersSQL, skillID, req.WorkspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "skill owner: holders", err)
		return
	}
	var agentIDs []string
	workspaceSet := map[string]bool{}
	var workspaceIDs []string
	for rows.Next() {
		var agentID, wsID string
		if err := rows.Scan(&agentID, &wsID); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "skill owner: holders", err)
			return
		}
		agentIDs = append(agentIDs, agentID)
		if !workspaceSet[wsID] {
			workspaceSet[wsID] = true
			workspaceIDs = append(workspaceIDs, wsID)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		replyInternalError(w, h.logger, "skill owner: holders", err)
		return
	}
	if len(agentIDs) > 0 && !req.DetachOthers {
		replyError(w, http.StatusConflict, "agents of other workspaces use this skill; pass detach_others to remove it from them")
		return
	}
	for _, agentID := range agentIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_skills WHERE skill_id = ? AND agent_id = ?`, skillID, agentID); err != nil {
			replyInternalError(w, h.logger, "skill owner: detach", err)
			return
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE skills SET workspace_id = ?, updated_at = ?
		WHERE id = ? AND workspace_id IS ?`, req.WorkspaceID, time.Now().UTC().Format(time.RFC3339), skillID, owner)
	if err != nil {
		replyInternalError(w, h.logger, "skill owner: update", err)
		return
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		replyError(w, http.StatusConflict, "the skill changed while its owner was being set; try again")
		return
	}
	meta := map[string]any{
		"slug": slug, "detached_assignments": len(agentIDs),
		"detached_agent_ids": nonNilStrings(agentIDs), "detached_workspace_ids": nonNilStrings(workspaceIDs),
	}
	if owner.Valid {
		meta["previous_workspace_id"] = owner.String
	}
	if err := auditInstance(ctx, r, tx, "skill.owner_set", "skill", skillID, req.WorkspaceID, meta); err != nil {
		replyInternalError(w, h.logger, "skill owner: audit", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "skill owner: commit", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"skill_id": skillID, "workspace_id": req.WorkspaceID, "detached_assignments": len(agentIDs),
	})
}
