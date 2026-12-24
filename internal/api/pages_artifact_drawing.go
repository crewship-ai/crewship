package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const artifactDrawingRetryAfterMS = 2000

type artifactDrawingPDF struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Pages  int    `json:"pages"`
}

type artifactDrawingResponse struct {
	Version int64  `json:"version"`
	Path    string `json:"path"`
	// State is pending, ready, refused, or unavailable when this server has no
	// CAD application.
	State string `json:"state"`
	// Reason says why a drawing was refused, only to people who may change the
	// artifact.
	Reason string `json:"reason,omitempty"`
	// Dimensions names the first dimensions that would show another number.
	// Unchecked counts those the file gives nothing to compare with. Both are
	// only for people who may change the artifact.
	Dimensions   []cadcraft.WrongDimension `json:"dimensions,omitempty"`
	Unchecked    int                       `json:"unchecked_dimensions,omitempty"`
	RetryAfterMS int                       `json:"retry_after_ms,omitempty"`
	PDF          *artifactDrawingPDF       `json:"pdf,omitempty"`
	// Missing counts what the file has and the PDF does not show, by kind.
	Missing map[string]int `json:"missing,omitempty"`
}

// readyDrawing is the plot of a drawing attached to a version, with its bytes.
type readyDrawing struct {
	artifactDrawingPDF
	Missing map[string]int
	Body    []byte
}

// readyArtifactDrawing finds the plot of the drawing at file in one version.
// It decides nothing about rights: the caller has already checked that its
// reader may see this version. With a digest it returns exactly that plot and
// never another one; without it the oldest, which a new renderer does not
// replace. sql.ErrNoRows means there is none.
func readyArtifactDrawing(ctx context.Context, q pageAuthQueryer, k artifacts.VersionKey, version int64, file, pdfSHA256 string) (out readyDrawing, err error) {
	var missing string
	err = q.QueryRowContext(ctx, `SELECT d.pdf_sha256,d.pdf_bytes,d.pages,d.missing_json,d.pdf FROM artifact_version_files f
		JOIN artifact_drawings d ON d.workspace_id=f.workspace_id AND d.page_id=f.page_id AND d.source_sha256=f.sha256 AND d.state='ready'
		WHERE f.workspace_id=? AND f.page_id=? AND f.version=? AND f.path=? AND (?='' OR d.pdf_sha256=?) ORDER BY d.created_at,d.renderer LIMIT 1`,
		k.WorkspaceID, k.PageID, version, file, pdfSHA256, pdfSHA256).Scan(&out.SHA256, &out.Size, &out.Pages, &missing, &out.Body)
	if err == nil {
		err = json.Unmarshal([]byte(missing), &out.Missing)
	}
	return out, err
}

// GetArtifactDrawing says how far the PDF of an attached DXF drawing is, and
// with pdf=<sha256> serves it. The rights are those of the attached file
// itself, decided on every request (GetArtifactFile). The request never plots:
// it asks the worker and answers.
//
// GET /api/v1/pages/{slug}/artifact/drawing?path=P[&version=N][&pdf=SHA256]
func (h *PageHandler) GetArtifactDrawing(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	version, err := artifactVersionQuery(r, "version")
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	name, pdf := r.URL.Query().Get("path"), r.URL.Query().Get("pdf")
	if !strings.EqualFold(path.Ext(name), ".dxf") {
		replyError(w, http.StatusBadRequest, "path must name an attached DXF drawing")
		return
	}
	r, audit := withArtifactReadAudit(ensureDesignAdminAuditRequest(r, false))
	var reader artifactProjectReader
	view, err := h.artifactFilesReadStore(r).ViewFiles(r.Context(), k, 0, h.artifactProjectView(r, k, version, &reader))
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	if err = audit.commit(h, r, k, view.Version); err != nil {
		artifactProjectError(w, err)
		return
	}
	source := drawingSource{workspaceID: k.WorkspaceID, pageID: k.PageID}
	for _, f := range view.Files {
		if f.Path == name {
			source.sha256 = f.SHA256
		}
	}
	if source.sha256 == "" {
		artifactProjectError(w, artifacts.ErrVersionNotFound)
		return
	}
	if pdf != "" {
		ready, err := readyArtifactDrawing(r.Context(), h.db, k, view.Version, name, pdf)
		if err != nil {
			artifactProjectError(w, err)
			return
		}
		serveDrawingPDF(w, r, drawingPDF{name, ready.SHA256, ready.Body}, cacheChecked)
		return
	}
	out, err := h.drawingState(r.Context(), h.db, source)
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	out.Version, out.Path = view.Version, name
	if !reader.owner && !reader.editor && !reader.canWrite {
		if out.Reason == drawingServer {
			// It still comes, and a reader can do nothing but wait.
			out.State, out.RetryAfterMS = "pending", artifactDrawingRetryAfterMS
		}
		out.Reason, out.Dimensions, out.Unchecked = "", nil, 0
	}
	writeJSON(w, http.StatusOK, out)
}

// serveDrawingPDF sends the PDF of a drawing the caller may read. Every way to
// one answers through it, so all have the same headers.
func serveDrawingPDF(w http.ResponseWriter, r *http.Request, pdf drawingPDF, cache string) {
	header := w.Header()
	header.Set("Content-Type", "application/pdf")
	header.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": strings.TrimSuffix(path.Base(pdf.path), path.Ext(pdf.path)) + ".pdf"}))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", cache)
	header.Set("ETag", `"`+pdf.sha256+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(pdf.body))
}

// drawingState reads what is known about a drawing and asks for a plot when
// there is none. A plot made by an earlier renderer is as good as a new one.
func (h *PageHandler) drawingState(ctx context.Context, q pageAuthQueryer, s drawingSource) (artifactDrawingResponse, error) {
	renderer, engine := h.drawings.renderer()
	var out artifactDrawingResponse
	var pdf artifactDrawingPDF
	var missing, detail, updated string
	err := q.QueryRowContext(ctx, `SELECT state,reason,detail_json,unchecked,updated_at,missing_json,pdf_sha256,pdf_bytes,pages FROM artifact_drawings
		WHERE workspace_id=? AND page_id=? AND source_sha256=? AND (state='ready' OR renderer=?) ORDER BY state='ready' DESC,created_at,renderer LIMIT 1`,
		s.workspaceID, s.pageID, s.sha256, renderer).Scan(&out.State, &out.Reason, &detail, &out.Unchecked, &updated, &missing, &pdf.SHA256, &pdf.Size, &pdf.Pages)
	switch {
	case errors.Is(err, sql.ErrNoRows) && engine == nil:
		out.State = "unavailable"
		return out, nil
	case errors.Is(err, sql.ErrNoRows):
		h.drawings.request(s)
		out.State = "pending"
	case err != nil:
		return out, err
	}
	switch out.State {
	case "ready":
		out.PDF = &pdf
		if err := json.Unmarshal([]byte(missing), &out.Missing); err != nil {
			return out, err
		}
	case "pending":
		if h.drawings.out() {
			// The worker keeps trying; asking again later finds the drawing.
			out.State, out.Reason = "refused", drawingServer
			break
		}
		out.RetryAfterMS = artifactDrawingRetryAfterMS
	case "refused":
		if err := json.Unmarshal([]byte(detail), &out.Dimensions); err != nil {
			return out, err
		}
		// The worker decides again whether it is worth another try.
		if (out.Reason == drawingStorage || out.Reason == drawingSpace) && updated <= tsformat.Format(time.Now().Add(-artifactDrawingSweep)) {
			h.drawings.request(s)
		}
	}
	return out, nil
}
