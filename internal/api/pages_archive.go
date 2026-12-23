package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	auditActionPageArchived   = "artifact.archived"
	auditActionPageUnarchived = "artifact.unarchived"
)

type pageArchiveRequest struct {
	DryRun       bool   `json:"dry_run,omitempty"`
	Confirm      bool   `json:"confirm,omitempty"`
	PagesVersion *int64 `json:"pages_version"`
	ReviewToken  string `json:"review_token,omitempty"`
}

type pageArchiveState struct {
	Archived bool `json:"archived"`
}
type pageArchiveImpact struct {
	RemovedFromDefaultLists bool `json:"removed_from_default_lists"`
	AccessChanged           bool `json:"access_changed"`
	ContentDeleted          bool `json:"content_deleted"`
	// ClientLinks work now and stop until the App is restored, or start again
	// when it is.
	ClientLinks int `json:"client_links"`
}
type pageArchiveWire struct {
	DryRun       bool              `json:"dry_run"`
	PageID       string            `json:"page_id"`
	Page         string            `json:"page"`
	PagesVersion int64             `json:"pages_version"`
	Before       pageArchiveState  `json:"before"`
	After        pageArchiveState  `json:"after"`
	Impact       pageArchiveImpact `json:"impact"`
	Changed      bool              `json:"changed"`
	ReviewToken  string            `json:"review_token,omitempty"`
}

// ArchivePage changes only catalog discovery state, never content or the access
// of members. Clients without an account can't open an archived App.
func (h *PageHandler) ArchivePage(w http.ResponseWriter, r *http.Request) {
	h.setPageArchived(w, r, true)
}
func (h *PageHandler) UnarchivePage(w http.ResponseWriter, r *http.Request) {
	h.setPageArchived(w, r, false)
}

func (h *PageHandler) setPageArchived(w http.ResponseWriter, r *http.Request, archived bool) {
	// Reject agent/internal credentials before beginning a writer or parsing input.
	if _, ok := h.catalogReviewViewer(w, r); !ok {
		return
	}
	var req pageArchiveRequest
	if !decodePageCatalogReview(w, r, &req, "dry_run", "confirm", "pages_version", "review_token") {
		return
	}
	if req.PagesVersion == nil || *req.PagesVersion < 0 || *req.PagesVersion >= 9007199254740991 || (req.DryRun && (req.Confirm || req.ReviewToken != "")) || (!req.DryRun && (!req.Confirm || req.ReviewToken == "")) {
		replyError(w, 400, "pages_version and either dry_run or confirm with review_token are required")
		return
	}
	// Preview and mutation both use one current, fenced authorization snapshot.
	r, read, err := h.startMetadataRead(r, true)
	if err != nil {
		replyInternalError(w, h.logger, "begin archive", err)
		return
	}
	defer read.tx.Rollback()
	viewer, ok := h.catalogReviewViewer(w, r)
	if !ok {
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	rec, ok := h.folderPageOrNotFound(w, r, wsID, viewer, r.PathValue("slug"))
	if !ok {
		return
	}
	if !h.mayAdministerGrants(r.Context(), wsID, viewer.UserID, viewer.Role, rec) || !workbookPageOwnerOnly(rec, viewer.UserID) {
		replyError(w, 403, "archiving is initiated by the page owner or an authorized workspace admin")
		return
	}
	if rec.PagesVersion != *req.PagesVersion {
		replyError(w, 409, "pages_version changed; preview again")
		return
	}
	epoch, err := h.catalogReviewEpoch(r, rec.ID)
	if err != nil {
		replyError(w, 404, "page not found")
		return
	}
	out := pageArchiveWire{DryRun: req.DryRun, PageID: rec.ID, Page: rec.Slug, PagesVersion: rec.PagesVersion, Before: pageArchiveState{Archived: rec.ArchivedAt != ""}, After: pageArchiveState{Archived: archived}, Impact: pageArchiveImpact{RemovedFromDefaultLists: archived}}
	if out.Before.Archived != archived {
		if out.Impact.ClientLinks, err = h.liveClientLinks(r.Context(), read.tx, rec.ID); err != nil {
			replyInternalError(w, h.logger, "count client links", err)
			return
		}
		out.Impact.AccessChanged = out.Impact.ClientLinks > 0
	}
	token, err := pageReviewToken(struct {
		Actor, Workspace string
		Page             *pageRecord
		Epoch            pageCatalogEpoch
		Archived         bool
	}{viewer.UserID, wsID, rec, epoch, archived})
	if err != nil {
		replyInternalError(w, h.logger, "prepare archive review", err)
		return
	}
	var notify func()
	if req.DryRun {
		out.ReviewToken = token
	} else {
		if !validPageReviewToken(req.ReviewToken, token) {
			replyError(w, 409, "review is stale; preview again")
			return
		}
		if out.Before.Archived != archived {
			var timestamp any
			if archived {
				timestamp = tsformat.Format(time.Now())
			}
			res, err := read.tx.ExecContext(r.Context(), `UPDATE pages SET archived_at=?,pages_version=pages_version+1 WHERE workspace_id=? AND id=? AND pages_version=?`, timestamp, wsID, rec.ID, rec.PagesVersion)
			if err != nil {
				replyInternalError(w, h.logger, "archive Page", err)
				return
			}
			if n, _ := res.RowsAffected(); n != 1 {
				replyError(w, 409, "page changed; preview again")
				return
			}
			current, err := h.loadPage(r.Context(), wsID, "@"+rec.ID)
			finalEpoch, eerr := h.catalogReviewEpoch(r, rec.ID)
			if err != nil || eerr != nil || current.PagesVersion != rec.PagesVersion+1 || (current.ArchivedAt != "") != archived || finalEpoch != epoch || !h.mayAdministerGrants(r.Context(), wsID, viewer.UserID, viewer.Role, current) {
				replyError(w, 409, "page authority changed; preview again")
				return
			}
			if notify, err = h.auditPageArchive(r.Context(), read.tx, wsID, viewer, current, archived); err != nil {
				replyInternalError(w, h.logger, "record archive", err)
				return
			}
			out.PagesVersion++
			out.Changed = true
		}
	}
	if !h.finishMetadataRead(w, r, read) {
		return
	}
	if notify != nil {
		notify()
	}
	writeJSON(w, 200, out)
}

// auditPageArchive records who archived or restored the page, in the
// transaction that changes it. Like a deletion, a private page stays out of the
// journal, which every member reads.
func (h *PageHandler) auditPageArchive(ctx context.Context, tx *sql.Tx, workspace string, viewer *pageViewer, rec *pageRecord, archived bool) (func(), error) {
	action, summary := auditActionPageUnarchived, "Artifact restored from the archive"
	if archived {
		action, summary = auditActionPageArchived, "Artifact archived"
	}
	fields := map[string]any{"owner_user_id": rec.OwnerUserID, "owner_crew_id": rec.OwnerCrewID, "actor_role": viewer.Role, "private_audience": rec.PrivateAudience, "pages_version": rec.PagesVersion}
	metadata, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if err := execOneRow(ctx, tx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		generateCUID(), workspace, viewer.UserID, action, "page", rec.ID, string(metadata), tsformat.Format(time.Now())); err != nil {
		return nil, err
	}
	if rec.PrivateAudience {
		return nil, nil
	}
	return appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{
		WorkspaceID: workspace, Type: classifyAuditAction(action), Severity: journal.SeverityNotice,
		ActorType: journal.ActorUser, ActorID: viewer.UserID,
		Summary: summary,
		Payload: map[string]any{"action": action, "entity_type": "page", "entity_id": rec.ID, "metadata": fields},
		Refs:    map[string]any{"entity_type": "page", "entity_id": rec.ID},
	})
}
