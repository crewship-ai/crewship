package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
)

var (
	errPageNotArchived  = errors.New("the page is not in the archive; archive it first")
	errPageChangedSince = errors.New("the page changed since the preview; preview again")
)

// archivedPageDelete narrows a deletion to a page that is still in the archive, as
// it was previewed. It adds a condition to the ordinary deletion and never a
// right: who may delete, the audit and the cascade are the ones of Delete.
type archivedPageDelete struct {
	dryRun      bool
	version     int64  // the previewed pages_version; -1 in a dry run without one
	content     string // the previewed content state; empty in a dry run without one
	clientLinks int    // links that work now
}

// pageDeletePreviewWire is what a dry run answers.
type pageDeletePreviewWire struct {
	DryRun       bool   `json:"dry_run"`
	PageID       string `json:"page_id"`
	Page         string `json:"page"`
	PagesVersion int64  `json:"pages_version"`
	// ContentState changes with everything saved in the page; pages_version does not.
	ContentState string `json:"content_state"`
	// ClientLinks work now or again after a restore; deletion ends them.
	ClientLinks int `json:"client_links"`
}

type pageArchiveDeleteRequest struct {
	DryRun       bool   `json:"dry_run,omitempty"`
	Confirm      bool   `json:"confirm,omitempty"`
	PagesVersion *int64 `json:"pages_version"`
	ContentState string `json:"content_state,omitempty"`
}

// DeleteArchivedPage deletes a page for good, only while it is in the archive.
// It is a route of its own, not a parameter of DELETE: a server without it
// answers 404, where an ignored parameter would delete the page.
func (h *PageHandler) DeleteArchivedPage(w http.ResponseWriter, r *http.Request) {
	if UserFromContext(r.Context()) == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req pageArchiveDeleteRequest
	if !decodePageCatalogReview(w, r, &req, "dry_run", "confirm", "pages_version", "content_state") {
		return
	}
	if req.DryRun == req.Confirm || (req.Confirm && (req.PagesVersion == nil || req.ContentState == "")) || (req.PagesVersion != nil && *req.PagesVersion < 0) {
		replyError(w, http.StatusBadRequest, "either dry_run, or confirm with the pages_version and content_state of the preview, is required")
		return
	}
	archive := &archivedPageDelete{dryRun: req.DryRun, version: -1, content: req.ContentState}
	if req.PagesVersion != nil {
		archive.version = *req.PagesVersion
	}
	h.deletePage(w, r, archive)
}

// check runs inside the transaction that deletes the page.
func (d *archivedPageDelete) check(ctx context.Context, h *PageHandler, tx *sql.Tx, workspace, pageID string) error {
	if d == nil {
		return nil
	}
	var archived bool
	var version int64
	if err := tx.QueryRowContext(ctx, `SELECT archived_at IS NOT NULL, pages_version FROM pages WHERE id=? AND workspace_id=?`, pageID, workspace).Scan(&archived, &version); err != nil {
		return err
	}
	if !archived {
		return errPageNotArchived
	}
	if d.version >= 0 && d.version != version {
		return errPageChangedSince
	}
	content, err := pageContentState(ctx, tx, pageID)
	if err != nil {
		return err
	}
	if d.content != "" && d.content != content {
		return errPageChangedSince
	}
	d.version, d.content = version, content
	if !d.dryRun {
		return nil
	}
	d.clientLinks, err = h.liveClientLinks(ctx, tx, pageID)
	return err
}

// previewOnly reports that the deletion must be rolled back: a dry run does
// everything the deletion does, so it cannot promise what would be refused.
func (d *archivedPageDelete) previewOnly() bool { return d != nil && d.dryRun }
