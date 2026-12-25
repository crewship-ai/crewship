package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
)

// craftNativeViewResponse says how to read the saved version of a PDF or CAD
// document without its editor.
type craftNativeViewResponse struct {
	// State is ready, pending while a drawing is plotted, or unsupported: then
	// only the editor shows the document.
	State        string `json:"state"`
	Version      string `json:"version,omitempty"`
	RetryAfterMS int    `json:"retry_after_ms,omitempty"`
	// PDF is fetched from the same address with pdf=<sha256>.
	PDF string `json:"pdf,omitempty"`
	// Missing counts what the drawing has and the PDF does not show, by kind.
	Missing map[string]int `json:"missing,omitempty"`
	// Unchecked counts the dimensions whose number the file gives nothing to
	// compare with. Only those who see the latest version are told.
	Unchecked int `json:"unchecked_dimensions,omitempty"`
}

// view is GET /api/v1/pages/{slug}/craft/view[?pdf=SHA256]. A PDF document is
// its own file, a drawing the PDF plotted from it. Every request, the one for
// the bytes too, checks the page as it is now and picks the version this reader
// may see, as contentPreview does; a digest only confirms that version, it
// never selects another. It opens no session and takes no edit lease.
func (d *craftNativeDocumentsHTTP) view(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if d == nil || d.human == nil || d.human.pages == nil {
		replyError(w, 503, "native documents unavailable")
		return
	}
	h := d.human.pages
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		replyInternalError(w, h.logger, "begin document view", err)
		return
	}
	defer tx.Rollback()
	out, pdf, err := d.readView(r.Context(), tx, WorkspaceIDFromContext(r.Context()), r.PathValue("slug"), r.URL.Query().Get("pdf"))
	_ = tx.Rollback() // the reading is over
	switch {
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, errCraftNativeAccess), errors.Is(err, errContentCredentialNotCurrent), errors.Is(err, errContentCredentialScope):
		replyError(w, 404, "page not found")
	case err != nil:
		replyInternalError(w, h.logger, "read document view", err)
	case pdf != nil:
		serveDrawingPDF(w, r, *pdf, cacheChecked)
	default:
		writeJSON(w, 200, out)
	}
}

func (d *craftNativeDocumentsHTTP) readView(ctx context.Context, tx *sql.Tx, workspaceID, slug, digest string) (craftNativeViewResponse, *drawingPDF, error) {
	out := craftNativeViewResponse{State: "unsupported"}
	none := func(err error) (craftNativeViewResponse, *drawingPDF, error) {
		if err == nil && digest != "" {
			err = sql.ErrNoRows // there are no such bytes
		}
		return out, nil, err
	}
	ctx, rec, latest, err := d.previewReader(ctx, tx, workspaceID, slug)
	if err != nil {
		return none(err)
	}
	kind, err := contentPreviewKind(ctx, tx, workspaceID, rec)
	if err != nil || kind != "pdf" && kind != "cad" || !d.human.enabled {
		return none(err)
	}
	maker := d.previews.maker(kind)
	if maker == nil {
		return none(nil)
	}
	version, err := previewVersion(ctx, tx, workspaceID, rec.ID, latest)
	if err != nil || version < 1 {
		return none(err)
	}
	source, err := maker.versionSHA256(ctx, tx, workspaceID, rec.ID, version)
	if err != nil || source == "" {
		return none(err)
	}
	out.Version = strconv.FormatInt(version, 10)
	if kind == "pdf" {
		if digest == "" {
			out.State, out.PDF = "ready", source
			return out, nil, nil
		}
		if digest != source {
			return none(nil)
		}
		file := drawingPDF{path: maker.entries[0], sha256: source}
		err = tx.QueryRowContext(ctx, `SELECT content FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`, workspaceID, rec.ID, source).Scan(&file.body)
		return out, &file, err
	}
	if digest != "" {
		file := drawingPDF{path: maker.entries[0], sha256: digest}
		err = tx.QueryRowContext(ctx, `SELECT pdf FROM artifact_drawings WHERE workspace_id=? AND page_id=? AND source_sha256=? AND state='ready' AND pdf_sha256=? LIMIT 1`,
			workspaceID, rec.ID, source, digest).Scan(&file.body)
		return out, &file, err
	}
	drawing, err := d.human.pages.drawingState(ctx, tx, drawingSource{workspaceID: workspaceID, pageID: rec.ID, sha256: source})
	if err != nil {
		return none(err)
	}
	switch drawing.State {
	case "ready":
		out.State, out.PDF, out.Missing = "ready", drawing.PDF.SHA256, drawing.Missing
		if latest {
			out.Unchecked = drawing.Unchecked
		}
	case "pending":
		out.State, out.RetryAfterMS = "pending", drawing.RetryAfterMS
	}
	return out, nil, nil
}
