package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
)

// Drawings of an approved release. An approval copies the PDF of every drawing
// block into the release, and clients are given only that copy: what the
// server plots later, or loses, never changes what the owner approved.

// clientDrawing is a drawing as the owner sees it, before and after approval.
type clientDrawing struct {
	Path string `json:"path"`
	// Title is what the App calls it; empty in the approved release.
	Title string `json:"title,omitempty"`
	// State is pending, ready, refused or unavailable. Only a ready one can be
	// approved.
	State      string                    `json:"state"`
	Reason     string                    `json:"reason,omitempty"`
	Dimensions []cadcraft.WrongDimension `json:"dimensions,omitempty"`
	// Unchecked counts the dimensions that could not be verified, and Missing
	// what the PDF does not show, by kind.
	Unchecked int                 `json:"unchecked_dimensions"`
	Missing   map[string]int      `json:"missing"`
	PDF       *artifactDrawingPDF `json:"pdf,omitempty"`
}

// clientAppDrawing is a drawing as a client gets it.
type clientAppDrawing struct {
	Path string `json:"path"`
	artifactDrawingPDF
	// Unchecked: the client is told to have these dimensions confirmed.
	Unchecked int            `json:"unchecked_dimensions"`
	Missing   map[string]int `json:"missing"`
	// URL is for the reader of this response only.
	URL string `json:"url"`
}

// clientDrawingsError names the drawings that keep a version from approval.
type clientDrawingsError struct{ drawings []clientDrawing }

func (e *clientDrawingsError) Error() string {
	said := make([]string, len(e.drawings))
	for i, d := range e.drawings {
		said[i] = "“" + d.Title + "” " + clientDrawingProblem(d)
	}
	return "Clients can't get this version yet. " + strings.Join(said, " ") + " Nothing was approved."
}

func clientDrawingProblem(d clientDrawing) string {
	switch d.State {
	case "pending":
		return "is still being prepared. Try again in a moment."
	case "unavailable":
		return "needs the CAD application, which this server does not have. Attach a PDF instead."
	}
	switch d.Reason {
	case drawingUnreadable:
		return "is not a readable DXF drawing. Save the DXF again and replace the file."
	case drawingIncomplete:
		return "would lack a part in the PDF. Attach a PDF from the CAD program instead."
	case drawingDimension:
		return "would show another number than the drawing. Update the dimensions in the CAD program and save the DXF again, or attach a PDF."
	case drawingTooLarge:
		return "is too large. Simplify the drawing, or attach a PDF."
	case drawingTimeout:
		return "took too long to prepare. Simplify the drawing, or attach a PDF."
	case drawingServer:
		return "can't be prepared by the server right now. It keeps trying. Try again later, or attach a PDF."
	case drawingStorage:
		return "could not be read on the server. Attach the file again."
	case drawingSpace:
		return "does not fit in this workspace. Delete Apps with drawings you no longer need, or attach a PDF."
	}
	return "could not be prepared. Save the DXF again in the CAD program, or attach a PDF."
}

// clientDrawings says how far the drawings an App shows are, and asks for the
// plots that are missing. A file the version does not have is left out: the
// App says so itself, and such a version cannot be shared.
func (h *PageHandler) clientDrawings(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, use appkit.Use, attached []artifacts.AttachedFile) ([]clientDrawing, error) {
	out := []clientDrawing{}
	digests := map[string]string{}
	for _, file := range attached {
		digests[file.Path] = file.SHA256
	}
	for _, drawing := range use.Drawings {
		digest := digests[drawing.File]
		if digest == "" {
			continue
		}
		delete(digests, drawing.File) // shown twice, copied once
		state, err := h.drawingState(ctx, tx, drawingSource{workspaceID: k.WorkspaceID, pageID: k.PageID, sha256: digest})
		if err != nil {
			return nil, err
		}
		d := clientDrawing{Path: drawing.File, Title: drawing.Title, State: state.State, Reason: state.Reason, Dimensions: state.Dimensions, Unchecked: state.Unchecked, Missing: state.Missing, PDF: state.PDF}
		if d.Missing == nil {
			d.Missing = map[string]int{}
		}
		out = append(out, d)
	}
	return out, nil
}

// clientDrawingsReady refuses a version with a drawing that has no PDF.
func clientDrawingsReady(drawings []clientDrawing) error {
	var not []clientDrawing
	for _, d := range drawings {
		if d.State != "ready" {
			not = append(not, d)
		}
	}
	if len(not) > 0 {
		return &clientDrawingsError{not}
	}
	return nil
}

// copyClientDrawings puts the PDFs into the release, in place of the earlier
// one's. The storage limits of the workspace are applied by the database.
func copyClientDrawings(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, release, version int64, drawings []clientDrawing) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_client_release_drawings WHERE page_id=?`, k.PageID); err != nil {
		return err
	}
	for _, d := range drawings {
		ready, err := readyArtifactDrawing(ctx, tx, k, version, d.Path, d.PDF.SHA256)
		if err != nil {
			return err
		}
		missing, err := json.Marshal(d.Missing)
		if err != nil {
			return err
		}
		if err = execOneRow(ctx, tx, `INSERT INTO artifact_client_release_drawings(page_id,workspace_id,release,path,sha256,pages,missing_json,unchecked,content) VALUES(?,?,?,?,?,?,?,?,?)`,
			k.PageID, k.WorkspaceID, release, d.Path, ready.SHA256, ready.Pages, string(missing), d.Unchecked, ready.Body); err != nil {
			return artifacts.StorageBudgetError(err)
		}
	}
	return nil
}

// releasedDrawings are the drawings the release holds.
func releasedDrawings(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, release int64) ([]clientDrawing, error) {
	rows, err := tx.QueryContext(ctx, `SELECT path,sha256,length(content),pages,missing_json,unchecked FROM artifact_client_release_drawings WHERE page_id=? AND workspace_id=? AND release=? ORDER BY path`, k.PageID, k.WorkspaceID, release)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []clientDrawing{}
	for rows.Next() {
		d := clientDrawing{State: "ready", PDF: &artifactDrawingPDF{}}
		var missing string
		if err := rows.Scan(&d.Path, &d.PDF.SHA256, &d.PDF.Size, &d.PDF.Pages, &missing, &d.Unchecked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(missing), &d.Missing); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// drawingPDF is a PDF to send: the name of its drawing and its bytes.
type drawingPDF struct {
	path, sha256 string
	body         []byte
}

// releasedDrawing finds the copy with this digest in the release of a client;
// nil when there is none. Its bytes are read only when admit agrees.
func releasedDrawing(ctx context.Context, tx *sql.Tx, a clientAccess, sha256 string, admit func() error) (*drawingPDF, error) {
	out := drawingPDF{sha256: sha256}
	without, err := json.Marshal(append([]string{}, a.without...))
	if err != nil {
		return nil, err
	}
	const where = ` FROM artifact_client_release_drawings WHERE page_id=? AND workspace_id=? AND release=? AND sha256=? AND path NOT IN (SELECT value FROM json_each(?)) ORDER BY path LIMIT 1`
	args := []any{a.k.PageID, a.k.WorkspaceID, a.release, sha256, string(without)}
	err = tx.QueryRowContext(ctx, `SELECT path`+where, args...).Scan(&out.path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil {
		err = admit()
	}
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT content`+where, args...).Scan(&out.body)
	}
	return &out, err
}

// previewedDrawing finds the plot with this digest among the drawings that
// version shows, for the owner who has not approved it yet.
func previewedDrawing(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, version int64, sha256 string) (*drawingPDF, error) {
	manifest, err := artifacts.ReadVersionTx(ctx, tx, k, version)
	if err != nil || manifest.EntryPoint != appkit.EntryPoint {
		return nil, err
	}
	for _, drawing := range appkit.UseOf(manifest.Files[appkit.EntryPoint].Content).Drawings {
		ready, err := readyArtifactDrawing(ctx, tx, k, version, drawing.File, sha256)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return &drawingPDF{drawing.File, sha256, ready.Body}, err
	}
	return nil, nil
}
