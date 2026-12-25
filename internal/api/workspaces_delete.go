package api

// Workspace delete path (#866.2). Destructive, so it layers three guards
// on top of the route-level roleManage gate: OWNER-only, a re-typed slug
// confirmation, and a refusal to delete the caller's only workspace.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

type deleteWorkspaceRequest struct {
	// ConfirmSlug must equal the workspace's slug — the type-the-slug
	// confirmation that guards against accidental deletion.
	ConfirmSlug string `json:"confirm_slug"`
}

// Delete soft-deletes a workspace and cascade-soft-deletes its crews and
// agents, removing the crew/workspace membership rows.
//
// DELETE /api/v1/workspaces/{workspaceId}
//
// Guards (all before any mutation):
//   - OWNER-only. The route sits behind roleManage (ADMIN+) in the
//     router; the destructive blast radius warrants the stricter
//     in-handler gate so a workspace ADMIN cannot nuke it.
//   - confirm_slug in the body must match the workspace slug.
//   - refuse when this is the caller's only (non-deleted) workspace —
//     they'd be left with nowhere to land.
//
// Container teardown: soft-deleted crews stop serving dispatches
// immediately (every query filters deleted_at IS NULL); their runtime
// containers are reaped by the orchestrator's idle-TTL lifecycle
// (internal/orchestrator/orchestrator_lifecycle.go), the same path crew
// deletion relies on — there is no separate teardown queue to enqueue to.
func (h *WorkspaceHandler) Delete(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	if user == nil {
		writeProblemContentType(w, r, http.StatusUnauthorized, "Unauthorized")
		return
	}

	if role != "OWNER" {
		writeProblemContentType(w, r, http.StatusForbidden, "Only the workspace owner can delete a workspace")
		return
	}

	var req deleteWorkspaceRequest
	if err := readJSON(r, &req); err != nil {
		writeProblemContentType(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	// Load the live workspace so we can validate the typed slug against
	// the real value (and 404 a missing/already-deleted workspace).
	var slug string
	err := h.db.QueryRowContext(r.Context(),
		"SELECT slug FROM workspaces WHERE id = ? AND deleted_at IS NULL", workspaceID).Scan(&slug)
	if err == sql.ErrNoRows {
		writeProblemContentType(w, r, http.StatusNotFound, "Workspace not found")
		return
	}
	if err != nil {
		h.logger.Error("load workspace for delete", "error", err)
		writeProblemContentType(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	if req.ConfirmSlug != slug {
		writeProblemContentType(w, r, http.StatusBadRequest, "confirm_slug does not match the workspace slug")
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// The DB opens transactions with _txlock=immediate
	// (internal/database/database.go), so BeginTx acquires the write lock
	// up front. Read the "only workspace" count INSIDE this tx so it is
	// serialized with the delete — otherwise two concurrent deletes could
	// both observe another workspace and both commit, leaving the owner
	// with none.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.logger.Error("begin delete tx", "error", err)
		writeProblemContentType(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer tx.Rollback()

	liveRole, err := invitationIssuerRole(r.Context(), tx, user.ID, workspaceID)
	if err == sql.ErrNoRows || err == nil && liveRole != "OWNER" {
		writeProblemContentType(w, r, http.StatusForbidden, "current workspace owner required")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "authorize workspace deletion", err)
		return
	}

	// Refuse deleting the caller's only workspace.
	var otherCount int
	if err := tx.QueryRowContext(r.Context(), `
		SELECT COUNT(*) FROM workspaces w
		JOIN workspace_members wm ON wm.workspace_id = w.id AND wm.user_id = ?
		WHERE w.deleted_at IS NULL AND w.id != ?
	`, user.ID, workspaceID).Scan(&otherCount); err != nil {
		h.logger.Error("count other workspaces", "error", err)
		writeProblemContentType(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	if otherCount == 0 {
		writeProblemContentType(w, r, http.StatusConflict, "Cannot delete your only workspace")
		return
	}

	var memberCount int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM workspace_members WHERE workspace_id=?`, workspaceID).Scan(&memberCount); err != nil {
		replyInternalError(w, h.logger, "snapshot workspace members for deletion", err)
		return
	}

	guests, err := workspaceGuestsTx(r.Context(), tx, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "snapshot workspace guests for deletion", err)
		return
	}
	crewIDs, err := softDeleteWorkspaceTx(r.Context(), tx, workspaceID, now)
	if err != nil {
		h.logger.Error("delete workspace", "error", err)
		writeProblemContentType(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	// A Guest who belonged only here loses their account with the workspace.
	endedGuests, err := endWorkspaceGuestsTx(r.Context(), tx, user.ID, guests)
	if err != nil {
		replyInternalError(w, h.logger, "end workspace guests", err)
		return
	}

	notify, err := appendAuthorizationAudit(r.Context(), tx, h.journal, journal.Entry{
		WorkspaceID: workspaceID, Type: journal.EntryType("workspace.deleted"), ActorType: journal.ActorUser, ActorID: user.ID,
		Summary: "Workspace deleted", Payload: map[string]any{"workspace_id": workspaceID, "slug": slug, "crew_ids": crewIDs, "member_count": memberCount, "action": "workspace_deleted"},
	})
	if err != nil {
		replyInternalError(w, h.logger, "audit workspace deletion", err)
		return
	}

	if err := acknowledgeWorkspaceDeletion(r.Context(), tx, workspaceID, now, crewIDs); err != nil {
		replyInternalError(w, h.logger, "acknowledge workspace deletion", err)
		return
	}

	if err := tx.Commit(); err != nil {
		h.logger.Error("commit delete tx", "error", err)
		writeProblemContentType(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	if notify != nil {
		notify()
	}

	// Realtime: tell connected clients the workspace (and its crews) are
	// gone so open settings / roster / crew views redirect or refresh
	// without a manual reload. Best-effort, post-commit — a nil hub or a
	// send failure never affects the delete outcome.
	for _, cid := range crewIDs {
		broadcastWorkspaceEvent(h.hub, workspaceID, "crew.deleted", map[string]string{"id": cid})
	}
	broadcastWorkspaceEvent(h.hub, workspaceID, "workspace.deleted", map[string]string{
		"id":   workspaceID,
		"slug": slug,
	})

	h.presence.workspaceGone(workspaceID)
	for _, guest := range endedGuests {
		announceGuestAccountEnded(h.sessions, h.streams, guest)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

// softDeleteWorkspaceTx is the delete cascade, inside the caller's
// transaction: agents and crews soft-deleted, crew and workspace memberships
// removed, the workspace marked deleted. It returns the crews it deleted so
// the caller can broadcast crew.deleted for each after commit.
//
// Cascade order: children first, join rows, then the workspace itself.
func softDeleteWorkspaceTx(ctx context.Context, tx *sql.Tx, workspaceID, now string) ([]string, error) {
	// A public Page link is a capability outside workspace membership. Revoke
	// it in the same transaction so deletion cannot leave an orphan link.
	if _, err := tx.ExecContext(ctx, `UPDATE page_public_tokens SET revoked_at = ?
		WHERE revoked_at IS NULL AND page_id IN (SELECT id FROM pages WHERE workspace_id = ?)`, now, workspaceID); err != nil {
		return nil, fmt.Errorf("revoke workspace public page links: %w", err)
	}
	if _, err := endClientLinks(ctx, tx, now, `workspace_id = ?`, workspaceID); err != nil {
		return nil, fmt.Errorf("revoke workspace client links: %w", err)
	}
	if _, err := endPublicLinks(ctx, tx, `workspace_id = ?`, workspaceID); err != nil {
		return nil, fmt.Errorf("turn off workspace public links: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE agents SET deleted_at = ? WHERE workspace_id = ? AND deleted_at IS NULL", now, workspaceID); err != nil {
		return nil, fmt.Errorf("cascade soft-delete agents: %w", err)
	}
	// No credential grant outlives its agent (#5529), here as in agent delete.
	if _, err := revokeDeletedAgentCredentialGrantsTx(ctx, tx, workspaceID,
		agentGrantScopeWorkspace, workspaceID, grantRevokeReasonWorkspaceDeleted, ""); err != nil {
		return nil, fmt.Errorf("cascade revoke agent credential grants: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM crew_members WHERE crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)", workspaceID); err != nil {
		return nil, fmt.Errorf("cascade delete crew_members: %w", err)
	}
	// Snapshot the crew ids about to be soft-deleted, fully drained and
	// closed before the next Exec on this tx connection.
	var crewIDs []string
	crewRows, err := tx.QueryContext(ctx,
		"SELECT id FROM crews WHERE workspace_id = ? AND deleted_at IS NULL", workspaceID)
	if err != nil {
		return nil, fmt.Errorf("snapshot crews for delete broadcast: %w", err)
	}
	for crewRows.Next() {
		var id string
		if err := crewRows.Scan(&id); err != nil {
			crewRows.Close()
			return nil, fmt.Errorf("scan crew id for delete broadcast: %w", err)
		}
		crewIDs = append(crewIDs, id)
	}
	crewRows.Close()
	if err := crewRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate crews for delete broadcast: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE crews SET deleted_at = ? WHERE workspace_id = ? AND deleted_at IS NULL", now, workspaceID); err != nil {
		return nil, fmt.Errorf("cascade soft-delete crews: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM workspace_members WHERE workspace_id = ?", workspaceID); err != nil {
		return nil, fmt.Errorf("cascade delete workspace_members: %w", err)
	}
	// The workspace's own skills go with it: no other workspace can see or
	// use them, and leaving them would keep their names taken for good.
	// One an agent of another live workspace still holds (a fork landed on
	// it) loses its owner instead, so it stays readable there and nobody
	// can change it.
	const heldElsewhere = `EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		 WHERE h.skill_id = skills.id AND a.deleted_at IS NULL AND a.workspace_id != ?)`
	if _, err := tx.ExecContext(ctx,
		`UPDATE skills SET workspace_id = NULL WHERE workspace_id = ? AND `+heldElsewhere, workspaceID, workspaceID); err != nil {
		return nil, fmt.Errorf("release shared workspace skills: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM skills WHERE workspace_id = ? AND source != 'BUNDLED'`, workspaceID); err != nil {
		return nil, fmt.Errorf("cascade delete workspace skills: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM artifact_addresses WHERE workspace_id = ?", workspaceID); err != nil {
		return nil, fmt.Errorf("cascade delete artifact addresses: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE workspaces SET deleted_at = ? WHERE id = ?", now, workspaceID); err != nil {
		return nil, fmt.Errorf("soft-delete workspace: %w", err)
	}
	return crewIDs, nil
}

func acknowledgeWorkspaceDeletion(ctx context.Context, tx *sql.Tx, workspace, now string, crews []string) error {
	var deleted sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM workspaces WHERE id=?`, workspace).Scan(&deleted); err != nil {
		return err
	}
	if !deleted.Valid || deleted.String != now {
		return errors.New("workspace deletion not acknowledged")
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM workspace_members WHERE workspace_id=?)+(SELECT COUNT(*) FROM crews WHERE workspace_id=? AND deleted_at IS NULL)+(SELECT COUNT(*) FROM agents WHERE workspace_id=? AND deleted_at IS NULL)+(SELECT COUNT(*) FROM crew_members WHERE crew_id IN (SELECT id FROM crews WHERE workspace_id=?))`, workspace, workspace, workspace, workspace).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return errors.New("workspace deletion cascade not acknowledged")
	}
	for _, id := range crews {
		var stamp string
		if err := tx.QueryRowContext(ctx, `SELECT deleted_at FROM crews WHERE id=? AND workspace_id=?`, id, workspace).Scan(&stamp); err != nil {
			return err
		}
		if stamp != now {
			return errors.New("workspace crew deletion not acknowledged")
		}
	}
	return nil
}
