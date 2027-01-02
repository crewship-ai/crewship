package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// errPageWriteRefused: the caller may no longer make this change. Every page
// write decides its authority twice: once before it reads the request, so a
// stranger is refused cheaply, and once here, in the transaction that writes.
// Between the two the role, the crew or the grant may be gone.
var errPageWriteRefused = errors.New("page write is no longer allowed")

// livePageAuthority reads the page and the caller's workspace role through tx.
// The returned context carries both the transaction and that role, so every
// rule evaluated with it (mayEditSpec, isPageOwner, panel visibility) sees the
// state this transaction commits against. A caller who left the workspace, was
// suspended, or a page that is gone or no longer theirs to load, is refused.
func (h *PageHandler) livePageAuthority(r *http.Request, tx *sql.Tx, pageID string) (context.Context, *pageRecord, string, error) {
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	workspace := WorkspaceIDFromContext(ctx)
	role := ""
	if user := UserFromContext(ctx); user != nil {
		live, err := h.liveContentHumanRole(ctx, workspace, user.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return ctx, nil, "", errPageWriteRefused
		}
		if err != nil {
			return ctx, nil, "", err
		}
		role = live
		ctx = context.WithValue(ctx, ctxRole, role)
	} else if projectAgentFrom(ctx) == nil {
		return ctx, nil, "", errPageWriteRefused
	}
	rec, err := h.loadPage(ctx, workspace, "@"+pageID)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, "", errPageWriteRefused
	}
	if actor := projectAgentFrom(ctx); actor != nil && err == nil {
		// The people the agent works for may have lost Edit since the call began.
		if allowed, err := h.projectAgentMay(ctx, actor, rec); err != nil {
			return ctx, nil, "", err
		} else if !allowed {
			return ctx, nil, "", errPageWriteRefused
		}
	}
	return ctx, rec, role, err
}

// pageEditAuthority repeats the `write` decision of PATCH, rollback and the
// project saves inside their write transaction. definitions are the documents
// the change replaces or stores: the caller must still see every panel in them.
func (h *PageHandler) pageEditAuthority(r *http.Request, tx *sql.Tx, pageID string, definitions ...*pages.Document) (context.Context, *pageRecord, error) {
	ctx, rec, role, err := h.livePageAuthority(r, tx, pageID)
	if err != nil {
		return ctx, nil, err
	}
	workspace := WorkspaceIDFromContext(ctx)
	if actor := projectAgentFrom(ctx); actor != nil {
		if actor.WorkspaceID != workspace || actor.OwnerCrewID == "" || rec.OwnerCrewID != actor.OwnerCrewID {
			return ctx, nil, errPageWriteRefused
		}
	} else {
		user := UserFromContext(ctx)
		if !h.mayEditSpec(ctx, workspace, user.ID, role, rec) || !workbookPageOwnerOnly(rec, user.ID) {
			return ctx, nil, errPageWriteRefused
		}
	}
	visible, err := h.projectDefinitionsVisible(ctx, definitions...)
	if err != nil {
		return ctx, nil, err
	}
	if !visible {
		return ctx, nil, errPageWriteRefused
	}
	return ctx, rec, nil
}

// replyPageWriteRefused ends the transaction before it answers: the refusal is
// journalled on another connection.
func (h *PageHandler) replyPageWriteRefused(w http.ResponseWriter, r *http.Request, tx *sql.Tx, rec *pageRecord, err error, forbidden string) {
	_ = tx.Rollback()
	if errors.Is(err, errPageWriteRefused) {
		h.refusePageAction(w, r, rec, forbidden, "")
		return
	}
	replyInternalError(w, h.logger, "authorize page write", err)
}

// auditActionWorkspaceAdminArtifactDelete records a page deleted by a
// workspace OWNER or ADMIN who does not own it.
const auditActionWorkspaceAdminArtifactDelete = "artifact.workspace_admin_deleted"

const (
	pageEditRefusal     = "only the page owner or somebody with Edit may edit this page; a workspace admin reads it and can give themselves Edit in its access settings"
	pageRollbackRefusal = "only the page owner or somebody with Edit may roll this page back; a workspace admin reads it and can give themselves Edit in its access settings"
	pageProjectRefusal  = "reading or editing project sources requires page edit permission"
)

const pageDeleteRefusal = "only the page owner or a workspace admin may delete this page"

// deleteOrdinaryPage deletes a page that holds no workbook, or says why not.
// The right to delete, the audit of an administrator deleting someone else's
// page and the DELETE are one transaction: without the audit nothing is
// deleted. Content attached after the page was loaded is never deleted here.
func (h *PageHandler) deleteOrdinaryPage(r *http.Request, pageID string, archive *archivedPageDelete) (string, error) {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	ctx, rec, role, err := h.livePageAuthority(r, tx, pageID)
	if errors.Is(err, errPageWriteRefused) {
		return pageDeleteRefusal, nil
	}
	if err != nil {
		return "", err
	}
	workspace, user := WorkspaceIDFromContext(ctx), UserFromContext(ctx)
	owner := h.isPageOwner(ctx, workspace, user.ID, rec)
	if !owner && !canRole(role, "manage") {
		return pageDeleteRefusal, nil
	}
	var collaboration, workbook bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mooring_collab_documents WHERE page_id=?),EXISTS(SELECT 1 FROM gridcraft_heads WHERE page_id=?)`, rec.ID, rec.ID).Scan(&collaboration, &workbook); err != nil {
		return "", err
	}
	if collaboration {
		return "collaboration documents cannot be deleted yet", nil
	}
	if workbook {
		return workbookPageRefusal, nil
	}
	if err := archive.check(ctx, h, tx, workspace, rec.ID); err != nil {
		return "", err
	}
	var notify func()
	if !owner {
		if notify, err = h.auditAdminPageDelete(ctx, tx, workspace, user.ID, role, rec); err != nil {
			return "", err
		}
	}
	if err := execOneRow(ctx, tx, `DELETE FROM pages WHERE id = ? AND workspace_id = ?`, rec.ID, workspace); err != nil {
		return "", err
	}
	if archive.previewOnly() {
		return "", nil
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if notify != nil {
		notify()
	}
	return "", nil
}

// auditAdminPageDelete writes the deletion to the audit log, and to the
// journal when the page was not private: every member reads the journal, so a
// private page, its owner and its deletion stay in the audit log.
func (h *PageHandler) auditAdminPageDelete(ctx context.Context, tx *sql.Tx, workspace, userID, role string, rec *pageRecord) (func(), error) {
	fields := map[string]any{"owner_user_id": rec.OwnerUserID, "owner_crew_id": rec.OwnerCrewID, "actor_role": role, "private_audience": rec.PrivateAudience}
	metadata, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if err := execOneRow(ctx, tx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		generateCUID(), workspace, userID, auditActionWorkspaceAdminArtifactDelete, "page", rec.ID, string(metadata), tsformat.Format(time.Now())); err != nil {
		return nil, err
	}
	if rec.PrivateAudience {
		return nil, nil
	}
	return appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{
		WorkspaceID: workspace, Type: classifyAuditAction(auditActionWorkspaceAdminArtifactDelete), Severity: journal.SeverityNotice,
		ActorType: journal.ActorUser, ActorID: userID,
		Summary: "Workspace administrator deleted an artifact",
		Payload: map[string]any{"action": auditActionWorkspaceAdminArtifactDelete, "entity_type": "page", "entity_id": rec.ID, "metadata": fields},
		Refs:    map[string]any{"entity_type": "page", "entity_id": rec.ID},
	})
}

// requestMayEditPage tells the web whether to offer editing. It is the answer
// PATCH and rollback would give now; they decide again when they write.
func (h *PageHandler) requestMayEditPage(ctx context.Context, rec *pageRecord) bool {
	user := UserFromContext(ctx)
	if user == nil || projectAgentFrom(ctx) != nil {
		return false
	}
	return h.mayEditSpec(ctx, WorkspaceIDFromContext(ctx), user.ID, RoleFromContext(ctx), rec) && workbookPageOwnerOnly(rec, user.ID)
}

// requestMayPublishPage tells the web whether to offer publishing and
// withdrawing. Both need the authority over the page and Edit: an
// administrator who only reads is refused.
func (h *PageHandler) requestMayPublishPage(ctx context.Context, rec *pageRecord) bool {
	return h.requestMayEditPage(ctx, rec) &&
		h.mayAdministerGrants(ctx, WorkspaceIDFromContext(ctx), UserFromContext(ctx).ID, RoleFromContext(ctx), rec)
}
