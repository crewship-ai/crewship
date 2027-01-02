package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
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
	// Last is what the document looked like before, while the preview of the
	// version this reader sees is still being made. Only for ?last=1.
	Last *contentPreviewLast `json:"last,omitempty"`

	// app is the body of an App until its pictures are read, which happens
	// after the read transaction.
	app *appPreviewContent
}

type contentPreviewLast struct {
	Version string `json:"version"`
	// Body is left out when the reader said that they hold this version's.
	Body json.RawMessage `json:"body,omitempty"`
}

// lastLookAsk is what a reader asks about the last known look: whether they
// want it, and the version they already hold.
type lastLookAsk struct {
	want bool
	held string
}

type appPreviewContent struct {
	pageID string
	body   appPreviewBody
	images []artifacts.AttachedFile
}

// tag names everything this answer holds, so an answer with other rows, another
// picture or another version has another one. Pictures count by their digest:
// comparing needs no file.
func (out contentPreviewResponse) tag() (string, error) {
	parts := []any{out.Kind, out.Version, out.Renderer, out.Body}
	if out.app != nil {
		parts = append(parts, out.app.body)
		for _, image := range out.app.images {
			parts = append(parts, image.Path, image.MediaType, image.SHA256)
		}
	}
	raw, err := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(sum[:]) + `"`, err
}

// contentPreview is GET /api/v1/pages/{slug}/preview[?slide=N]. Every request checks the
// page as it is now and picks the version this reader may see. Every refusal is
// the same 404.
//
// A reader who still holds this answer says so with If-None-Match and gets 304
// without content. The tag is compared only after all the checks, with what
// this reader would get now; it never selects content.
//
// last=1 asks for the last known look while the preview is being made: the
// preview of an earlier version, for those who may read the whole document and
// so its history too, while the workspace shows version history, and never for
// a PDF (contentPreviewMaker.noLast). held names the version whose look the
// reader has: every answer says again whether they may keep it.
//
// slide asks for one slide of a presentation to read, for those who may read
// the whole document. Hidden slides are not counted.
//
// It is one read transaction. The database opens an ordinary transaction as a
// writer (_txlock=immediate), and a gallery asks once per card, so ReadOnly
// here is what keeps previews from queueing with saves. It ends before files
// are read and before the answer is sent: there are few connections.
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
	out, source, err := d.readContentPreview(r.Context(), tx, WorkspaceIDFromContext(r.Context()), r.PathValue("slug"), r.URL.Query().Get("slide"), lastLookAsk{r.URL.Query().Get("last") == "1", r.URL.Query().Get("held")})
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
	_ = tx.Rollback() // the reading is over
	if out.State != "ready" {
		writeJSON(w, 200, out)
		return
	}
	tag, err := out.tag()
	if err != nil {
		replyInternalError(w, h.logger, "tag content preview", err)
		return
	}
	if holdsPreview(r.Header.Values("If-None-Match"), tag) {
		w.Header().Set("ETag", tag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	whole := true
	if out.app != nil {
		whole = h.addAppPreviewImages(r.Context(), WorkspaceIDFromContext(r.Context()), out.app)
		if out.Body, err = json.Marshal(out.app.body); err != nil {
			replyInternalError(w, h.logger, "write content preview", err)
			return
		}
	}
	if whole { // an answer that lacks a picture is not one to keep
		w.Header().Set("ETag", tag)
	}
	writeJSON(w, 200, out)
}

// holdsPreview reports whether one of the tags is this one. A proxy that
// compresses the answer makes its tag weak (nginx) or puts the encoding behind
// it, as in "tag-gzip" (Apache, Caddy); the content is the same. "*" names no
// content, so it confirms nothing.
func holdsPreview(headers []string, tag string) bool {
	for _, header := range headers {
		for held := range strings.SplitSeq(header, ",") {
			held = strings.Trim(strings.TrimPrefix(strings.TrimSpace(held), "W/"), `"`)
			if held, _, _ = strings.Cut(held, "-"); held == strings.Trim(tag, `"`) {
				return true
			}
		}
	}
	return false
}

// previewReader checks that this person may read the page as it is now, and
// says whether they see its latest version or the shared one. ctx is to be used
// from then on. An administrator's right is not used (errCraftNativeAccess).
func (d *craftNativeDocumentsHTTP) previewReader(ctx context.Context, tx *sql.Tx, workspaceID, slug string) (_ context.Context, rec *pageRecord, latest bool, err error) {
	h := d.human.pages
	refuse := func(err error) (context.Context, *pageRecord, bool, error) { return ctx, nil, false, err }
	source, err := craftNativeHuman(ctx)
	if err != nil {
		return refuse(err)
	}
	if _, err := validateOriginalHumanCredential(ctx, tx, source, "pages:read"); err != nil {
		return refuse(err)
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	rec, err = h.loadPageForRead(ctx, workspaceID, slug)
	if err != nil {
		return refuse(err)
	}
	role, err := h.liveContentHumanRole(ctx, workspaceID, source.UserID)
	if err != nil {
		return refuse(err)
	}
	if rec.NativeCraftApplication != "" {
		// The document's own read rule, for its shared version or more.
		proof, err := d.human.pageAuthorityForView(ctx, tx, source, mooring.EditLeaseScope{WorkspaceID: workspaceID, ArtifactID: rec.ID}, false, true)
		if err != nil {
			return refuse(err)
		}
		latest = proof.crewRead || proof.privateRead
		if proof.crewRead {
			role = "" // access of its own; no administrator right is used
		}
	} else {
		viewer, err := h.loadViewer(context.WithValue(ctx, ctxRole, role), workspaceID, source.UserID)
		if err != nil {
			return refuse(err)
		}
		panels, err := h.loadPanels(ctx, workspaceID, rec.ID)
		if err != nil {
			return refuse(err)
		}
		visible, err := h.canSeePage(ctx, workspaceID, rec, panels, viewer)
		if err != nil {
			return refuse(err)
		}
		if !visible {
			return refuse(errCraftNativeAccess)
		}
	}
	if workspaceArtifactReader(role) && rec.OwnerUserID != source.UserID {
		// An administrator's read of someone else's content is audited. A
		// gallery would record one per card, so a preview does not use the
		// administrator's right: it answers what the same person would get as
		// a plain member.
		if rec.PrivateAudience {
			return refuse(errCraftNativeAccess)
		}
		roleOnly, err := h.reachedOnlyByAdminRole(ctx, workspaceID, rec, source.UserID)
		if err != nil {
			return refuse(err)
		}
		if roleOnly {
			return refuse(errCraftNativeAccess)
		}
		latest = h.mayEditSpec(context.WithValue(ctx, ctxRole, "MEMBER"), workspaceID, source.UserID, "MEMBER", rec)
	}
	return ctx, rec, latest, nil
}

// previewVersion is the version of a document its reader sees. It is 0 for a
// document without a first version, and sql.ErrNoRows when nothing is shared.
func previewVersion(ctx context.Context, tx *sql.Tx, workspaceID, pageID string, latest bool) (int64, error) {
	var newest, shared int64
	err := tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, workspaceID, pageID).Scan(&newest, &shared)
	switch {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, err
	case latest:
		return newest, nil
	case shared < 1:
		return 0, sql.ErrNoRows
	}
	return shared, nil
}

// readContentPreview answers for one reader. A returned source is content
// whose preview is to be made.
func (d *craftNativeDocumentsHTTP) readContentPreview(ctx context.Context, tx *sql.Tx, workspaceID, slug, slide string, last lastLookAsk) (contentPreviewResponse, *contentPreviewSource, error) {
	h := d.human.pages
	out := contentPreviewResponse{State: "unsupported"}
	ctx, rec, latest, err := d.previewReader(ctx, tx, workspaceID, slug)
	if err != nil {
		return out, nil, err
	}
	if out.Kind, err = contentPreviewKind(ctx, tx, workspaceID, rec); err != nil {
		return out, nil, err
	}
	maker := d.previews.maker(out.Kind)
	number := 0
	if slide != "" {
		if number, err = strconv.Atoi(slide); err != nil || number < 1 || number > contentpreview.MaxSlides || !latest || maker == nil || maker.slide == nil {
			return out, nil, nil
		}
	}
	if out.Kind == "app" {
		source, err := craftNativeHuman(ctx)
		if err != nil {
			return out, nil, err
		}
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
	if maker == nil || rec.NativeCraftApplication != maker.app || !d.human.enabled {
		return out, nil, nil
	}
	renderer, _ := d.previews.renderer(maker)
	if renderer == "" {
		return out, nil, nil // its application is not installed
	}

	version, err := previewVersion(ctx, tx, workspaceID, rec.ID, latest)
	if err != nil || version < 1 {
		return out, nil, err
	}
	out.Version, out.Renderer = strconv.FormatInt(version, 10), renderer
	sha, err := maker.versionSHA256(ctx, tx, workspaceID, rec.ID, version)
	if err != nil || sha == "" {
		return out, nil, err
	}
	stored := func(renderer string) (*contentPreviewSource, error) {
		var body string
		var again bool
		failed, slow := contentPreviewSince(time.Now())
		out.Renderer, out.Body, out.RetryAfterMS = renderer, nil, 0
		err := tx.QueryRowContext(ctx, `SELECT state,body,`+contentPreviewFailedHere+` FROM content_previews WHERE workspace_id=? AND source_sha256=? AND renderer=?`,
			failed, slow, workspaceID, sha, renderer).Scan(&out.State, &body, &again)
		var missing *contentPreviewSource
		if errors.Is(err, sql.ErrNoRows) || err == nil && again {
			out.State, missing = "pending", &contentPreviewSource{workspaceID: workspaceID, pageID: rec.ID, sha256: sha, renderer: renderer}
		} else if err != nil {
			return nil, err
		}
		switch out.State {
		case "ready":
			out.Body = json.RawMessage(body)
		case "pending":
			out.RetryAfterMS = contentPreviewRetryAfterMS
		}
		return missing, nil
	}
	if number == 0 {
		missing, err := stored(renderer)
		if err == nil && last.want && latest && !maker.noLast && out.State == "pending" {
			var history bool
			if history, err = featureflags.IsEnabledWith(ctx, tx, workspaceID, CraftVersionHistoryFlag); err == nil && history {
				out.Last, err = lastPreview(ctx, tx, maker, workspaceID, rec.ID, renderer, version)
			}
			if out.Last != nil && out.Last.Version == last.held {
				out.Last.Body = nil
			}
		}
		return out, missing, err
	}
	// The first slide says how many there are, so no other is asked for before.
	missing, err := stored(renderer + contentPreviewSlide + "1")
	if err != nil || number == 1 || out.State != "ready" {
		return out, missing, err
	}
	var first contentpreview.Slide
	if err := json.Unmarshal(out.Body, &first); err != nil {
		return out, nil, err
	}
	if number > first.Slides {
		out.State, out.Body = "unsupported", nil
		return out, nil, nil
	}
	missing, err = stored(renderer + contentPreviewSlide + strconv.Itoa(number))
	return out, missing, err
}

// contentPreviewLastVersions is how far back lastPreview looks.
const contentPreviewLastVersions = 200

// lastPreviewQuery walks the versions back by the primary key and looks each
// one's own document up by the previews' primary key.
const lastPreviewQuery = `SELECT d.version,p.source_sha256,p.body FROM (
		SELECT v.version,v.workspace_id,(SELECT json_extract(f.value,'$.hash') FROM json_each(v.manifest_json,'$.files') f WHERE f.key=json_extract(v.manifest_json,'$.entry_point')) AS sha
		FROM artifact_versions v WHERE v.workspace_id=? AND v.page_id=? AND v.version<? AND v.version>=? ORDER BY v.version DESC) d
	CROSS JOIN content_previews p ON p.workspace_id=d.workspace_id AND p.source_sha256=d.sha AND p.renderer=? AND p.state='ready'
	ORDER BY d.version DESC LIMIT 1`

// lastPreview is the newest prepared preview of a version before this one, or
// nil. The caller has checked that the reader may read every version.
func lastPreview(ctx context.Context, tx *sql.Tx, maker *contentPreviewMaker, workspaceID, pageID, renderer string, before int64) (*contentPreviewLast, error) {
	var version int64
	var previewSHA, body string
	err := tx.QueryRowContext(ctx, lastPreviewQuery, workspaceID, pageID, before, before-contentPreviewLastVersions, renderer).Scan(&version, &previewSHA, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The preview must match the document as read by the version parser.
	if sha, err := maker.versionSHA256(ctx, tx, workspaceID, pageID, version); err != nil || sha == "" || sha != previewSHA {
		return nil, err
	}
	return &contentPreviewLast{strconv.FormatInt(version, 10), json.RawMessage(body)}, nil
}

// appPreviewBody is the page an App opens on, as data: the client draws it in
// the viewer's sandbox, which removes the author's code. Nothing here is served
// as a document.
type appPreviewBody struct {
	Entrypoint string                `json:"entrypoint"`
	Files      []artifactProjectFile `json:"files"`
	Images     []appPreviewImage     `json:"images,omitempty"`
	// Data are the rows an App made of blocks shows on its opening screen.
	Data []appPreviewData `json:"data,omitempty"`
}

type appPreviewImage struct {
	Path      string `json:"path"`
	MediaType string `json:"media_type"`
	Content   []byte `json:"content"`
	// Width and Height are the original's when Content is a smaller copy.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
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
	body := appPreviewBody{Entrypoint: page.Path}
	if page.Blocks {
		body.Entrypoint = appkit.EntryPoint
		ok, err := h.appBlocksPreview(ctx, tx, k, &page, &body)
		if err != nil || !ok {
			return out, nil, err
		}
	} else if page.Path == "" {
		return out, nil, nil
	}
	for name, file := range page.Files {
		body.Files = append(body.Files, artifactProjectFile{name, string(file.Content), file.MediaType})
	}
	slices.SortFunc(body.Files, func(a, b artifactProjectFile) int { return strings.Compare(a.Path, b.Path) })
	out.State, out.Renderer = "ready", "app/1"
	out.app = &appPreviewContent{pageID, body, page.Images}
	return out, nil, nil
}

// addAppPreviewImages reads the pictures of an App in the size of a card, and
// reports whether it has them all as they should be. Without one the page is
// still worth showing, and where there is no small copy the original goes.
func (h *PageHandler) addAppPreviewImages(ctx context.Context, workspaceID string, app *appPreviewContent) bool {
	ctx, cancel := context.WithTimeout(ctx, cardPictureWait)
	defer cancel()
	whole := true
	for _, image := range app.images {
		small, final := h.cardPicture(ctx, workspaceID, image)
		whole = whole && final
		if len(small.Content) > 0 {
			small.Path = image.Path
			app.body.Images = append(app.body.Images, small)
			continue
		}
		content, err := h.readAppPreviewImage(workspaceID, image)
		if err != nil {
			h.logger.Warn("preview image missing from storage", "page_id", app.pageID, "sha256", image.SHA256, "error", err)
			continue
		}
		app.body.Images = append(app.body.Images, appPreviewImage{Path: image.Path, MediaType: image.MediaType, Content: content})
	}
	return whole && len(app.body.Images) == len(app.images)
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
	case craftapps.Sheet:
		return "sheet", nil
	case craftapps.Word:
		return "word", nil
	case craftapps.PDF:
		return "pdf", nil
	case craftapps.CAD:
		return "cad", nil
	case craftapps.Fig:
		return "fig", nil
	case craftapps.Deck:
		return "presentation", nil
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
