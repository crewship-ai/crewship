package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Edit a person hands to themselves is recorded as such. The record of the
// change that did it (a page grant, a folder permission, a page moved into a
// folder, an ownership transfer) carries actor_gains_edit, and actor_edit_via says through what: their
// own name, a crew they belong to, everyone in the workspace, the folder, or
// the transfer.
const (
	auditActorGainsEdit  = "actor_gains_edit"
	auditActorEditVia    = "actor_edit_via"
	actorEditViaFolder   = "folder"
	actorEditViaTransfer = "transfer"
)

// actorCoveredBy says whether access given to this subject is access given to
// the person: through is the subject type that covers them.
func (h *PageHandler) actorCoveredBy(ctx context.Context, workspace, actor, subjectType, subjectID string) (through string, err error) {
	switch subjectType {
	case pageSubjectUser:
		if subjectID == actor {
			return subjectType, nil
		}
	case pageSubjectWorkspace:
		return subjectType, nil
	case pageSubjectCrew:
		viewer, err := h.loadViewer(ctx, workspace, actor)
		if err != nil {
			return "", err
		}
		if viewer.Crews[subjectID] {
			return subjectType, nil
		}
	}
	return "", nil
}

// markActorGainsEdit marks the record of a change that gives `write` to a
// subject covering the actor. had is whether that subject already held it.
func (h *PageHandler) markActorGainsEdit(ctx context.Context, payload map[string]any, workspace, actor, subjectType, subjectID string, had bool) error {
	if had {
		return nil
	}
	through, err := h.actorCoveredBy(ctx, workspace, actor, subjectType, subjectID)
	if err != nil || through == "" {
		return err
	}
	payload[auditActorGainsEdit], payload[auditActorEditVia] = true, through
	return nil
}

// folderMove is one page moved into, or taken out of, a folder. The right to
// move it, the move and its record are one transaction.
type folderMove struct {
	rec      *pageRecord
	op       string
	from, to string
}

// folderMoveAuthority decides the move again in its transaction. It answers
// what the person could do with the page before it, for the record.
func (h *PageHandler) folderMoveAuthority(r *http.Request, tx *sql.Tx, pageID string, f *pageFolderRecord, adding bool) (ctx context.Context, edited bool, err error) {
	ctx, rec, role, err := h.livePageAuthority(r, tx, pageID)
	if err != nil {
		return ctx, false, err
	}
	workspace, user := WorkspaceIDFromContext(ctx), UserFromContext(ctx)
	if user == nil {
		return ctx, false, errPageWriteRefused
	}
	viewer, err := h.loadViewer(ctx, workspace, user.ID)
	if err != nil {
		return ctx, false, err
	}
	viewer.Role = role
	acl, err := h.loadFolderACL(ctx, f.ID)
	if err != nil {
		return ctx, false, err
	}
	initiates := h.isPageOwner(ctx, workspace, user.ID, rec) || canRole(role, "manage")
	if adding && (!initiates || !mayArrangeFolder(viewer, f, acl)) ||
		!adding && !initiates && !folderACLReach(acl, viewer).write {
		return ctx, false, errPageWriteRefused
	}
	return ctx, h.mayEditSpec(ctx, workspace, user.ID, role, rec), nil
}

const folderMoveRevoked = "you may no longer move this page; nothing was moved"

// recordFolderMove writes the move's record in its transaction, after the
// move. publish announces it and is called once the transaction is committed.
func (h *PageHandler) recordFolderMove(ctx context.Context, tx *sql.Tx, workspace string, actor *AuthUser, m folderMove, edited bool) (publish func(), err error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	public := h.folderMembershipPublic(ctx, workspace, m.rec)
	entry := folderMembershipEntry(workspace, actor, m.rec, m.op, m.from, m.to, public)
	if m.to != "" && !edited {
		moved, err := h.loadPage(ctx, workspace, "@"+m.rec.ID)
		if err != nil {
			return nil, fmt.Errorf("read moved page: %w", err)
		}
		role, err := h.liveContentHumanRole(ctx, workspace, actor.ID)
		if err != nil {
			return nil, fmt.Errorf("read moving person: %w", err)
		}
		if h.mayEditSpec(ctx, workspace, actor.ID, role, moved) {
			entry.Payload[auditActorGainsEdit], entry.Payload[auditActorEditVia] = true, actorEditViaFolder
		}
	}
	notify, err := appendAuthorizationAudit(ctx, tx, h.journal, entry)
	if err != nil {
		return nil, fmt.Errorf("record folder move: %w", err)
	}
	return func() {
		if notify != nil {
			notify()
		}
		broadcastWorkspaceEvent(h.hub, workspace, "page.updated", public)
	}, nil
}

// folderMembershipEntry is the canonical record of a move. What a feed may
// show of it is decided by its two classification fields.
func folderMembershipEntry(workspace string, actor *AuthUser, rec *pageRecord, op, from, to string, public map[string]any) journal.Entry {
	summary := fmt.Sprintf("%s moved page %s into folder %s", actor.Email, rec.Slug, to)
	if op == "removed" {
		summary = fmt.Sprintf("%s removed page %s from folder %s", actor.Email, rec.Slug, from)
	} else if from != "" {
		summary = fmt.Sprintf("%s moved page %s from folder %s into folder %s", actor.Email, rec.Slug, from, to)
	}
	_, publicID := public["page_id"]
	_, publicSlug := public["slug"]
	return journal.Entry{
		WorkspaceID: workspace,
		Type:        entryPageFolderMembershipChanged,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorUser,
		ActorID:     actor.ID,
		Summary:     summary,
		Payload: map[string]any{
			"page": rec.Slug, "page_id": rec.ID, "op": op, "from": from, "to": to,
			"pages_version": rec.PagesVersion, "actor_user_id": actor.ID,
			"private_audience": !publicID, "private_output_metadata": !publicSlug,
		},
	}
}
