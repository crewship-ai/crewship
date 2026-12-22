package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/mooring"
)

const contentPreviewRetryAfterMS = 2000

type contentPreviewResponse struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	// Version is the version this reader sees, empty when the kind has no
	// preview yet.
	Version      string          `json:"version"`
	Renderer     string          `json:"renderer,omitempty"`
	RetryAfterMS int             `json:"retry_after_ms,omitempty"`
	Body         json.RawMessage `json:"body,omitempty"`
}

// contentPreview is GET /api/v1/pages/{slug}/preview. Every request checks the
// page as it is now and picks the version this reader may see; the digest of
// the content is never accepted from the caller and never sent. Every refusal
// is the same 404.
//
// It is one read transaction. The database opens an ordinary transaction as a
// writer (_txlock=immediate), and a gallery asks once per card, so ReadOnly
// here is what keeps previews from queueing with saves.
func (d *craftNativeDocumentsHTTP) contentPreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if d == nil || d.human == nil || d.human.pages == nil {
		replyError(w, 503, "previews unavailable")
		return
	}
	h := d.human.pages
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		replyInternalError(w, h.logger, "begin content preview", err)
		return
	}
	defer tx.Rollback()
	out, source, err := d.readContentPreview(r.Context(), tx, WorkspaceIDFromContext(r.Context()), r.PathValue("slug"))
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, errCraftNativeAccess), errors.Is(err, errContentCredentialNotCurrent), errors.Is(err, errContentCredentialScope):
		replyError(w, 404, "page not found")
		return
	case err != nil:
		replyInternalError(w, h.logger, "read content preview", err)
		return
	}
	if source != nil {
		d.previews.request(*source)
	}
	writeJSON(w, 200, out)
}

// readContentPreview answers for one reader. A returned source is content
// nobody has asked a preview of yet.
func (d *craftNativeDocumentsHTTP) readContentPreview(ctx context.Context, tx *sql.Tx, workspaceID, slug string) (contentPreviewResponse, *contentPreviewSource, error) {
	h := d.human.pages
	out := contentPreviewResponse{State: "unsupported"}
	source, err := craftNativeHuman(ctx)
	if err != nil {
		return out, nil, err
	}
	if _, err := validateOriginalHumanCredential(ctx, tx, source, "pages:read"); err != nil {
		return out, nil, err
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	rec, err := h.loadPageForRead(ctx, workspaceID, slug)
	if err != nil {
		return out, nil, err
	}
	role, err := h.liveContentHumanRole(ctx, workspaceID, source.UserID)
	if err != nil {
		return out, nil, err
	}
	latest := false
	if rec.NativeCraftApplication != "" {
		// The document's own read rule, for its shared version or more.
		proof, err := d.human.pageAuthorityForView(ctx, tx, source, mooring.EditLeaseScope{WorkspaceID: workspaceID, ArtifactID: rec.ID}, false, true)
		if err != nil {
			return out, nil, err
		}
		latest = proof.crewRead || proof.privateRead
		if proof.crewRead {
			role = "" // access of its own; no administrator right is used
		}
	} else {
		viewer, err := h.loadViewer(context.WithValue(ctx, ctxRole, role), workspaceID, source.UserID)
		if err != nil {
			return out, nil, err
		}
		panels, err := h.loadPanels(ctx, workspaceID, rec.ID)
		if err != nil {
			return out, nil, err
		}
		visible, err := h.canSeePage(ctx, workspaceID, rec, panels, viewer)
		if err != nil {
			return out, nil, err
		}
		if !visible {
			return out, nil, errCraftNativeAccess
		}
	}
	if workspaceArtifactReader(role) && rec.OwnerUserID != source.UserID {
		// An administrator's read of someone else's content is audited. A
		// gallery would record one per card, so a preview does not use the
		// administrator's right: it answers what the same person would get as
		// a plain member.
		if rec.PrivateAudience {
			return out, nil, errCraftNativeAccess
		}
		roleOnly, err := h.reachedOnlyByAdminRole(ctx, workspaceID, rec, source.UserID)
		if err != nil {
			return out, nil, err
		}
		if roleOnly {
			return out, nil, errCraftNativeAccess
		}
		latest = h.mayEditSpec(context.WithValue(ctx, ctxRole, "MEMBER"), workspaceID, source.UserID, "MEMBER", rec)
	}
	if out.Kind, err = contentPreviewKind(ctx, tx, workspaceID, rec); err != nil {
		return out, nil, err
	}
	if out.Kind == "app" {
		if d.previews == nil || !d.previews.enabled || !h.artifactProjectEnabled(ctx) {
			return out, nil, nil
		}
		if latest = rec.OwnerUserID == source.UserID; !latest {
			// The same person without an administrator's right.
			viewer, err := h.delegableViewer(ctx, workspaceID, source.UserID)
			if err != nil {
				return out, nil, err
			}
			latest = h.artifactProjectHumanEditor(ctx, artifacts.VersionKey{WorkspaceID: workspaceID, PageID: rec.ID}, rec, viewer)
		}
		return h.appPreview(ctx, tx, workspaceID, rec.ID, latest)
	}
	if out.Kind != "sheet" || !d.human.enabled || d.previews == nil || !d.previews.enabled {
		return out, nil, nil
	}

	var newest, version int64
	err = tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, workspaceID, rec.ID).Scan(&newest, &version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, nil, err
	}
	if latest {
		version = newest
	}
	switch {
	case version < 1 && latest:
		return out, nil, nil // a Sheet without a first version
	case version < 1:
		return out, nil, sql.ErrNoRows // nothing is shared with this reader
	}
	out.Version, out.Renderer = strconv.FormatInt(version, 10), contentpreview.SheetRenderer
	sha, err := sheetVersionSHA256(ctx, tx, workspaceID, rec.ID, version)
	if err != nil || sha == "" {
		return out, nil, err
	}
	var body string
	err = tx.QueryRowContext(ctx, `SELECT state,body FROM content_previews WHERE workspace_id=? AND source_sha256=? AND renderer=?`, workspaceID, sha, contentpreview.SheetRenderer).Scan(&out.State, &body)
	var missing *contentPreviewSource
	if errors.Is(err, sql.ErrNoRows) {
		out.State, missing = "pending", &contentPreviewSource{workspaceID: workspaceID, pageID: rec.ID, sha256: sha}
	} else if err != nil {
		return out, nil, err
	}
	switch out.State {
	case "ready":
		out.Body = json.RawMessage(body)
	case "pending":
		out.RetryAfterMS = contentPreviewRetryAfterMS
	}
	return out, missing, nil
}

// appPreviewBody is the page an App opens on, as data: the client draws it in
// the viewer's sandbox, which removes the author's code. Nothing here is served
// as a document.
type appPreviewBody struct {
	Entrypoint string                `json:"entrypoint"`
	Files      []artifactProjectFile `json:"files"`
	Images     []appPreviewImage     `json:"images,omitempty"`
}

type appPreviewImage struct {
	Path      string `json:"path"`
	MediaType string `json:"media_type"`
	Content   []byte `json:"content"`
}

// appPreview reads the latest version for its owner or editor and the shared
// one for everybody else. Too large, or without a page, is an App with no
// preview and not an error.
func (h *PageHandler) appPreview(ctx context.Context, tx *sql.Tx, workspaceID, pageID string, latest bool) (contentPreviewResponse, *contentPreviewSource, error) {
	out := contentPreviewResponse{State: "unsupported", Kind: "app"}
	k := artifacts.VersionKey{WorkspaceID: workspaceID, PageID: pageID}
	var newest, version int64
	if err := tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, workspaceID, pageID).Scan(&newest, &version); errors.Is(err, sql.ErrNoRows) {
		return out, nil, nil // an older Page application, which has no versions
	} else if err != nil {
		return out, nil, err
	}
	if latest {
		version = newest
	}
	if version < 1 {
		return out, nil, sql.ErrNoRows // nothing is shared with this reader
	}
	out.Version = strconv.FormatInt(version, 10)
	page, err := artifacts.ReadOpeningPage(ctx, tx, k, version)
	if errors.Is(err, artifacts.ErrOpeningPageTooLarge) {
		return out, nil, nil
	}
	if err != nil {
		return out, nil, err
	}
	out.Kind = page.Kind
	if page.Path == "" {
		return out, nil, nil
	}
	body := appPreviewBody{Entrypoint: page.Path}
	for name, file := range page.Files {
		body.Files = append(body.Files, artifactProjectFile{name, string(file.Content), file.MediaType})
	}
	slices.SortFunc(body.Files, func(a, b artifactProjectFile) int { return strings.Compare(a.Path, b.Path) })
	for _, image := range page.Images {
		content, err := h.readAppPreviewImage(workspaceID, image)
		if err != nil {
			// The page is still worth showing; the viewer reports the file.
			h.logger.Warn("preview image missing from storage", "page_id", pageID, "sha256", image.SHA256, "error", err)
			continue
		}
		body.Images = append(body.Images, appPreviewImage{image.Path, image.MediaType, content})
	}
	if out.Body, err = json.Marshal(body); err != nil {
		return out, nil, err
	}
	out.State, out.Renderer = "ready", "app/1"
	return out, nil, nil
}

func (h *PageHandler) readAppPreviewImage(workspaceID string, image artifacts.AttachedFile) ([]byte, error) {
	blob, err := openArtifactFileBlob(h.storagePath, workspaceID, image)
	if err != nil {
		return nil, err
	}
	defer blob.Close()
	return io.ReadAll(io.LimitReader(blob, image.Size))
}

// contentPreviewKind is the outline a card draws when there is no content.
func contentPreviewKind(ctx context.Context, tx *sql.Tx, workspaceID string, rec *pageRecord) (string, error) {
	switch rec.NativeCraftApplication {
	case "gridcraft":
		return "sheet", nil
	case "wordcraft":
		return "word", nil
	}
	if rec.HasDocument || rec.HasSlides || rec.HasMooring || rec.HasCollaboration || rec.HasWorkbook {
		return "other", nil
	}
	var contentType string
	err := tx.QueryRowContext(ctx, `SELECT content_type FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, workspaceID, rec.ID).Scan(&contentType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	switch {
	case contentType == "artifact_project", contentType == "" && (rec.HasProject || rec.HasApplication):
		return "app", nil
	case contentType == "":
		return "dashboard", nil
	}
	return "other", nil
}
