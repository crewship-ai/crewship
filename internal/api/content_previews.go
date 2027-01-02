package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Content previews: one background worker turns the bytes of a stored version
// into the small data a card draws (internal/contentpreview), and
// content_preview_route.go serves it.
//
// A preview is made when somebody first asks for it or a person stops editing,
// not on every save: a Sheet edited live saves versions all the time and most of
// them are never drawn.
// The request itself never prepares and never writes. It hands the digest to
// the worker and answers "pending". The worker does one job at a time, holds no
// transaction while it works, and records every state, so a restart continues
// with what was pending.

const (
	contentPreviewsSwitch    = "CREWSHIP_CONTENT_PREVIEWS"
	contentPreviewJobTimeout = 10 * time.Second
	// An engine starts a process and lays out a whole document.
	contentPreviewEngineTimeout = 30 * time.Second
	contentPreviewEnginePrepare = 2 * time.Minute
	contentPreviewAttempts      = 3
	contentPreviewRetry         = time.Minute
	contentPreviewSweep         = time.Hour
	// What failed for the server's sake is tried again when it is asked for
	// after this long.
	contentPreviewAgain = time.Hour
	// A document that ran out of time in both rounds waits longer.
	contentPreviewSlow = 24 * time.Hour
	// An older preview is made again when it is next asked for.
	contentPreviewKeep = 90 * 24 * time.Hour
	// A full queue drops the request; the next one for the same card asks again.
	contentPreviewQueue = 256
)

// contentPreviewSlide is between a renderer and the number of the slide it drew.
const contentPreviewSlide = "/slide-"

// contentPreviewFailedHere are the failures that may pass: a read or an engine
// that failed, or no time left. The rest are final, "attempts" too: the server
// ended during the last one, and the file may be why. The arguments are
// contentPreviewSince's.
const contentPreviewFailedHere = `state='failed' AND (reason IN ('read','engine','timeout') AND updated_at<=? OR reason='slow' AND updated_at<=?)`

func contentPreviewSince(now time.Time) (failed, slow string) {
	return tsformat.Format(now.Add(-contentPreviewAgain)), tsformat.Format(now.Add(-contentPreviewSlow))
}

// contentPreviewSource names stored content: a digest the preview route
// resolved, the page it is read from, and what draws it.
type contentPreviewSource struct{ workspaceID, pageID, sha256, renderer string }

type contentPreviews struct {
	db      *sql.DB
	logger  *slog.Logger
	enabled bool
	queue   chan contentPreviewSource
	// edited are documents somebody just stopped editing.
	edited chan editedDocument
	// queued holds what is in the queue or being admitted, so that a gallery
	// asking again while the worker is busy does not fill it with repeats.
	queued sync.Map
	// kinds are what has a preview, in the order they are prepared.
	kinds []*contentPreviewMaker
	// engine is the engine of an installed application, or nil.
	engine func(app string) craftengine.Engine
}

// contentPreviewMaker makes the previews of one kind of Craft document.
type contentPreviewMaker struct {
	kind, app string
	// entries are the names a version stores the document under.
	entries []string
	version string // of the renderer, as "sheet/2"
	// noLast keeps the preview of an earlier version from standing in for a new
	// one. A PDF is redacted in its editor, which the server cannot tell from
	// any other save, and what was removed must not come back on the screen.
	noLast bool
	// render needs no engine; draw does, and its previews are made again when
	// the engine changes. One of them is set.
	render func(context.Context, []byte) ([]byte, error)
	draw   func(context.Context, craftengine.Engine, []byte) ([]byte, error)
	// slide draws one slide to read, from 1, beside the card's picture. Its
	// renderer is the card's with contentPreviewSlide and the number.
	slide   func(context.Context, craftengine.Engine, []byte, int) ([]byte, error)
	timeout time.Duration
	// restUntil is when its engine is tried again after it could not be loaded.
	// Only the worker uses it.
	restUntil time.Time
}

// maker is what prepares a kind, or nil.
func (p *contentPreviews) maker(kind string) *contentPreviewMaker {
	if p == nil || !p.enabled {
		return nil
	}
	for _, m := range p.kinds {
		if m.kind == kind {
			return m
		}
	}
	return nil
}

// renderer names what would prepare a preview now, and its engine if it has
// one. The name is empty while the application is not installed.
func (p *contentPreviews) renderer(m *contentPreviewMaker) (string, craftengine.Engine) {
	if m.draw == nil {
		return m.version, nil
	}
	if p.engine == nil {
		return "", nil
	}
	e := p.engine(m.app)
	if e == nil {
		return "", nil
	}
	return m.version + "+" + e.SHA256()[:12], e
}

func newContentPreviews(db *sql.DB, logger *slog.Logger, engine func(app string) craftengine.Engine) *contentPreviews {
	return &contentPreviews{
		db: db, logger: logger, enabled: os.Getenv(contentPreviewsSwitch) != "0",
		queue: make(chan contentPreviewSource, contentPreviewQueue), edited: make(chan editedDocument, contentPreviewQueue), engine: engine,
		kinds: []*contentPreviewMaker{
			{kind: "sheet", app: craftapps.Sheet, entries: []string{"workbook.xlsx", "workbook.xlsm"}, version: contentpreview.SheetRenderer, render: contentpreview.RenderSheet, timeout: contentPreviewJobTimeout},
			{kind: "fig", app: craftapps.Fig, entries: []string{"document.figcraft"}, version: contentpreview.FigRenderer, render: contentpreview.RenderFig, timeout: contentPreviewJobTimeout},
			{kind: "pdf", app: craftapps.PDF, entries: []string{"document.pdf"}, version: contentpreview.PDFRenderer, noLast: true, draw: contentpreview.RenderPDF, timeout: contentPreviewEngineTimeout},
			{kind: "word", app: craftapps.Word, entries: []string{"document.json"}, version: contentpreview.WordRenderer, draw: contentpreview.RenderWord, timeout: contentPreviewEngineTimeout},
			{kind: "presentation", app: craftapps.Deck, entries: []string{"document.pptx"}, version: contentpreview.PresentationRenderer, draw: contentpreview.RenderPresentation, slide: contentpreview.RenderSlide, timeout: contentPreviewEngineTimeout},
			{kind: "cad", app: craftapps.CAD, entries: []string{"document.dxf"}, version: contentpreview.CADRenderer, draw: contentpreview.RenderCAD, timeout: contentPreviewEngineTimeout},
		},
	}
}

// request asks the worker for a preview. It never blocks.
func (p *contentPreviews) request(s contentPreviewSource) {
	if p == nil || !p.enabled {
		return
	}
	if _, waiting := p.queued.LoadOrStore(s, true); waiting {
		return
	}
	select {
	case p.queue <- s:
	default:
		p.queued.Delete(s)
	}
}

// editedDocument is a document a person stopped editing.
type editedDocument struct{ workspaceID, pageID, app string }

// editingEnded has the preview of the last saved version made soon, once for
// all the saves before, so whoever opens the document next finds it. It only
// leaves a note for the worker: giving the edit lease back waits for nothing.
func (p *contentPreviews) editingEnded(scope mooring.EditLeaseScope, app string) {
	if p == nil || !p.enabled {
		return
	}
	select {
	case p.edited <- editedDocument{scope.WorkspaceID, scope.ArtifactID, app}:
	default: // the first opening asks for it, as without this
	}
}

// admitEdited is the worker's part of editingEnded. It decides nothing about
// access: reading the preview does.
func (p *contentPreviews) admitEdited(ctx context.Context, doc editedDocument) error {
	for _, maker := range p.kinds {
		if maker.app != doc.app {
			continue
		}
		renderer, _ := p.renderer(maker)
		if renderer == "" {
			return nil
		}
		var version int64
		err := p.db.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, doc.workspaceID, doc.pageID).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		sha, err := maker.versionSHA256(ctx, p.db, doc.workspaceID, doc.pageID, version)
		if err != nil || sha == "" {
			return err
		}
		return p.admit(ctx, contentPreviewSource{workspaceID: doc.workspaceID, pageID: doc.pageID, sha256: sha, renderer: renderer})
	}
	return nil
}

// StartContentPreviews starts the preview worker; it ends with ctx.
func (r *Router) StartContentPreviews(ctx context.Context) {
	if r == nil || r.craftNativeDocuments == nil {
		return
	}
	p := r.craftNativeDocuments.previews
	if p == nil || !p.enabled {
		return
	}
	done := beginBackgroundWork()
	go func() {
		defer done()
		p.run(ctx)
	}()
}

func (p *contentPreviews) run(ctx context.Context) {
	sweep := time.NewTicker(contentPreviewSweep)
	defer sweep.Stop()
	retry := time.NewTicker(contentPreviewRetry)
	defer retry.Stop()
	p.pass(ctx, p.sweep)
	for {
		p.pass(ctx, p.drain)
		select {
		case <-ctx.Done():
			return
		case s := <-p.queue:
			p.pass(ctx, func(ctx context.Context) error { return p.admit(ctx, s) })
		case doc := <-p.edited:
			p.pass(ctx, func(ctx context.Context) error { return p.admitEdited(ctx, doc) })
		case <-sweep.C:
			p.pass(ctx, p.sweep)
		case <-retry.C:
		}
	}
}

// pass runs one step outside an instance backup's quiet window.
func (p *contentPreviews) pass(ctx context.Context, step func(context.Context) error) {
	if err := quiesce.Do(ctx, step); err != nil && ctx.Err() == nil {
		p.logger.Warn("content previews", "error", err)
	}
}

// sweep removes previews of an older renderer, old ones, and those whose
// content is gone.
func (p *contentPreviews) sweep(ctx context.Context) error {
	for _, m := range p.kinds {
		// Without its application a kind keeps what it has: it may only not be
		// installed yet.
		renderer, _ := p.renderer(m)
		if renderer == "" {
			continue
		}
		if _, err := p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE renderer LIKE ? AND renderer<>? AND renderer NOT LIKE ?`, m.kind+"/%", renderer, renderer+contentPreviewSlide+"%"); err != nil {
			return err
		}
	}
	// A presentation to read is many pictures, so only the version its readers
	// see keeps them.
	if _, err := p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE renderer LIKE ? AND NOT EXISTS(
		SELECT 1 FROM artifact_version_heads h JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=h.latest_version
		WHERE h.workspace_id=content_previews.workspace_id AND h.page_id=content_previews.page_id AND instr(v.manifest_json,content_previews.source_sha256)>0)`, "%"+contentPreviewSlide+"%"); err != nil {
		return err
	}
	_, err := p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE updated_at<? OR NOT EXISTS(
		SELECT 1 FROM artifact_version_blobs b WHERE b.workspace_id=content_previews.workspace_id AND b.page_id=content_previews.page_id AND b.hash=content_previews.source_sha256)`, tsformat.Format(time.Now().Add(-contentPreviewKeep)))
	return err
}

// admit records a pending preview unless this content already has one, or had
// one that failed for the server's sake a while ago.
func (p *contentPreviews) admit(ctx context.Context, s contentPreviewSource) error {
	defer p.queued.Delete(s)
	now := tsformat.Format(time.Now())
	failed, slow := contentPreviewSince(time.Now())
	// The page may be gone by now; then there is nothing to prepare.
	_, err := p.db.ExecContext(ctx, `INSERT INTO content_previews(workspace_id,source_sha256,renderer,page_id,created_at,updated_at)
		SELECT workspace_id,?,?,id,?,? FROM pages WHERE id=? AND workspace_id=?
		ON CONFLICT DO UPDATE SET state='pending',reason=CASE WHEN reason IN ('timeout','slow') THEN 'timeout' ELSE '' END,attempts=0,page_id=excluded.page_id,updated_at=excluded.updated_at WHERE `+contentPreviewFailedHere,
		s.sha256, s.renderer, now, now, s.pageID, s.workspaceID, failed, slow)
	return err
}

// drain prepares what is pending, one job after another. A job that already
// failed once waits contentPreviewRetry since its last attempt. After every job
// it starts over from the first kind, so a Sheet waits for one drawing at most.
// Slides to read come after every card.
func (p *contentPreviews) drain(ctx context.Context) error {
	for {
		if err := quiesce.Yield(ctx); err != nil {
			return err
		}
		var job contentPreviewSource
		var attempts int
		var maker *contentPreviewMaker
		var engine craftengine.Engine
		err := sql.ErrNoRows
	next:
		for _, slides := range []bool{false, true} {
			for _, maker = range p.kinds {
				var renderer string
				if renderer, engine = p.renderer(maker); renderer == "" || time.Now().Before(maker.restUntil) || slides && maker.slide == nil {
					continue
				}
				if slides {
					renderer += contentPreviewSlide + "%"
				}
				// No renderer's name has a character LIKE treats as any other.
				err = p.db.QueryRowContext(ctx, `SELECT workspace_id,page_id,source_sha256,renderer,attempts FROM content_previews
					WHERE state='pending' AND renderer LIKE ? AND (attempts=0 OR updated_at<=?) ORDER BY updated_at,rowid LIMIT 1`,
					renderer, tsformat.Format(time.Now().Add(-contentPreviewRetry))).Scan(&job.workspaceID, &job.pageID, &job.sha256, &job.renderer, &attempts)
				if !errors.Is(err, sql.ErrNoRows) {
					break next
				}
			}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := p.prepare(ctx, job, maker, engine, attempts); err != nil {
			return err
		}
	}
}

func (p *contentPreviews) prepare(ctx context.Context, job contentPreviewSource, maker *contentPreviewMaker, engine craftengine.Engine, attempts int) error {
	if attempts >= contentPreviewAttempts {
		// The last attempt never came back: the process ended during it.
		return p.finish(ctx, job, "failed", "attempts", nil)
	}
	if engine != nil {
		done, err := engineTurn(ctx, engine)
		if err != nil {
			return err
		}
		defer done()
	}
	// Counted before the work, so an input that ends the process is counted too.
	if _, err := p.db.ExecContext(ctx, `UPDATE content_previews SET attempts=attempts+1,updated_at=? WHERE workspace_id=? AND source_sha256=? AND renderer=? AND state='pending'`,
		tsformat.Format(time.Now()), job.workspaceID, job.sha256, job.renderer); err != nil {
		return err
	}
	// Loading the engine is not the document's fault, so it has its own clock.
	var loading error
	if e, ok := engine.(craftengine.Preparer); ok {
		if err := prepareEngine(ctx, e, contentPreviewEnginePrepare, &loading); err != nil {
			return err
		}
	}
	jobCtx, cancel := context.WithTimeout(ctx, maker.timeout)
	defer cancel()
	var body []byte
	err := loading
	if err == nil {
		body, err = p.produce(jobCtx, job, maker, engine)
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // stopping; the row stays pending
	case loading != nil, errors.Is(err, craftengine.ErrUnavailable):
		// No file is to blame, so none loses an attempt and the kind waits.
		maker.restUntil = time.Now().Add(contentPreviewRetry)
		p.logger.Warn("content previews wait for their engine", "kind", maker.kind, "error", err)
		_, err = p.db.ExecContext(ctx, `UPDATE content_previews SET attempts=attempts-1 WHERE workspace_id=? AND source_sha256=? AND renderer=? AND state='pending'`, job.workspaceID, job.sha256, job.renderer)
		return err
	case err == nil && json.Valid(body) && len(body) <= contentpreview.MaxBody:
		return p.finish(ctx, job, "ready", "", body)
	case err == nil:
		return p.finish(ctx, job, "failed", "invalid", nil)
	case errors.Is(err, sql.ErrNoRows):
		_, err = p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE workspace_id=? AND source_sha256=? AND renderer=?`, job.workspaceID, job.sha256, job.renderer)
		return err
	case errors.Is(err, contentpreview.ErrUnsupported):
		return p.finish(ctx, job, "unsupported", "content", nil)
	case errors.Is(err, contentpreview.ErrTooLarge):
		return p.finish(ctx, job, "unsupported", "too_large", nil)
	case errors.Is(err, contentpreview.ErrInvalid):
		return p.finish(ctx, job, "failed", "invalid", nil)
	case errors.Is(err, errContentPreviewPanic):
		p.logger.Error("content preview", "page", job.pageID, "error", err)
		return p.finish(ctx, job, "failed", "invalid", nil)
	case attempts+1 >= contentPreviewAttempts:
		reason := "read"
		if engine != nil {
			reason = "engine"
		}
		if jobCtx.Err() != nil { // the driver may report its own "interrupted"
			reason = "timeout"
		}
		return p.finish(ctx, job, "failed", reason, nil)
	}
	p.logger.Warn("content preview will be tried again", "page", job.pageID, "error", err)
	return nil
}

// engineTurn waits for e while another worker uses it (craftengine.Turn). An
// instance backup does not wait along.
func engineTurn(ctx context.Context, e craftengine.Engine) (done func(), err error) {
	if left := quiesce.Outside(ctx, func() { done, err = craftengine.Turn(ctx, e) }); left != nil && err == nil {
		done()
		return nil, left
	}
	return done, err
}

// prepareEngine loads an engine for a background worker. A compile writes
// nothing an instance backup copies and does not stop when its time is up, so
// the backup does not wait for it. The returned error is ctx's.
func prepareEngine(ctx context.Context, e craftengine.Preparer, most time.Duration, failed *error) error {
	return quiesce.Outside(ctx, func() {
		loading, cancel := context.WithTimeout(ctx, most)
		defer cancel()
		// Without a compile cache each run compiles the module on its own.
		if err := e.Prepare(craftengine.Background(loading)); !errors.Is(err, craftengine.ErrNotCompiled) {
			*failed = err
		}
	})
}

// finish ends a job. One that ran out of time in its last round too is "slow".
func (p *contentPreviews) finish(ctx context.Context, job contentPreviewSource, state, reason string, body []byte) error {
	_, err := p.db.ExecContext(ctx, `UPDATE content_previews SET state=?,reason=CASE WHEN reason='timeout' AND ?='timeout' THEN 'slow' ELSE ? END,body=?,updated_at=? WHERE workspace_id=? AND source_sha256=? AND renderer=? AND state='pending'`,
		state, reason, reason, string(body), tsformat.Format(time.Now()), job.workspaceID, job.sha256, job.renderer)
	return err
}

var errContentPreviewPanic = errors.New("renderer panicked")

// produce reads the stored bytes and renders them. The size is asked before
// the content is read into memory.
func (p *contentPreviews) produce(ctx context.Context, job contentPreviewSource, maker *contentPreviewMaker, engine craftengine.Engine) (body []byte, err error) {
	defer func() {
		if v := recover(); v != nil {
			body, err = nil, fmt.Errorf("%w: %v", errContentPreviewPanic, v)
		}
	}()
	const where = ` FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`
	var size int64
	if err := p.db.QueryRowContext(ctx, `SELECT length(content)`+where, job.workspaceID, job.pageID, job.sha256).Scan(&size); err != nil {
		return nil, err
	}
	if size > contentpreview.MaxSource {
		return nil, contentpreview.ErrTooLarge
	}
	var content []byte
	if err := p.db.QueryRowContext(ctx, `SELECT content`+where, job.workspaceID, job.pageID, job.sha256).Scan(&content); err != nil {
		return nil, err
	}
	if _, number, ok := strings.Cut(job.renderer, contentPreviewSlide); ok && maker.slide != nil {
		n, err := strconv.Atoi(number)
		if err != nil {
			return nil, contentpreview.ErrUnsupported
		}
		return maker.slide(craftengine.Background(ctx), engine, content, n)
	}
	if maker.draw != nil {
		return maker.draw(craftengine.Background(ctx), engine, content)
	}
	return maker.render(ctx, content)
}

// versionSHA256 is the digest of the document one version stores. It is empty
// for anything else, a Sheet from before workbook files included.
func (m *contentPreviewMaker) versionSHA256(ctx context.Context, q pageAuthQueryer, workspaceID, pageID string, version int64) (string, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT v.manifest_json FROM artifact_versions v JOIN artifact_version_heads h ON h.workspace_id=v.workspace_id AND h.page_id=v.page_id AND h.content_type=?
		WHERE v.workspace_id=? AND v.page_id=? AND v.version=?`, m.app, workspaceID, pageID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var manifest struct {
		EntryPoint string `json:"entry_point"`
		Files      map[string]struct {
			Hash string `json:"hash"`
		} `json:"files"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", err
	}
	if !slices.Contains(m.entries, manifest.EntryPoint) {
		return "", nil
	}
	return manifest.Files[manifest.EntryPoint].Hash, nil
}
