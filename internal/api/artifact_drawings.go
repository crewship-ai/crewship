package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Drawings: one background worker plots DXF files as PDF (cadcraft.Plot): those
// attached to an App, served by pages_artifact_drawing.go, and the versions of a
// CAD document, served by craft_native_view.go. It works like
// the content previews: a request only queues, one job runs at a time outside
// any transaction, and every state is recorded, so a restart continues.

const (
	// artifactDrawingPlot is raised when Plot draws or checks differently. The
	// engine's digest is the other half of a renderer's name.
	artifactDrawingPlot     = "plot/1"
	artifactDrawingTimeout  = time.Minute
	artifactDrawingPrepare  = 2 * time.Minute
	artifactDrawingAttempts = 3
	artifactDrawingRetry    = time.Minute
	artifactDrawingSweep    = time.Hour
	artifactDrawingQueue    = 64
	artifactDrawingSource   = 32 << 20
	// artifactDrawingSpace is what the plots of one workspace may take.
	artifactDrawingSpace = 256 << 20
	// artifactDrawingOutage is how long the engine may be out before people are
	// told, instead of being left waiting.
	artifactDrawingOutage = 10 * time.Minute
)

// Why there is no plot. A person who may change the artifact is told.
const (
	drawingUnreadable = "unreadable" // not a drawing that can be plotted
	drawingIncomplete = "incomplete" // something would be missing or cut off
	drawingDimension  = "dimension"  // a dimension would show another number
	drawingTooLarge   = "too_large"
	drawingTimeout    = "timeout"
	drawingEngine     = "engine" // the engine failed, or ended the process
	// drawingServer is said while the engine cannot be loaded or started. It is
	// not recorded: the drawing stays pending and is made once the engine is
	// back.
	drawingServer  = "server"
	drawingStorage = "storage" // the attached file could not be read
	drawingSpace   = "space"   // the workspace has no room for more plots
)

type drawingSource struct{ workspaceID, pageID, sha256 string }

type artifactDrawings struct {
	db     *sql.DB
	logger *slog.Logger
	// engine is the CAD engine now installed, or nil.
	engine func() craftengine.Engine
	// open reads an attached file from storage.
	open   func(drawingSource, int64) (io.ReadCloser, error)
	queue  chan drawingSource
	queued sync.Map
	// restUntil is when the engine is tried again after it could not be loaded.
	// Only the worker uses it.
	restUntil time.Time
	// outSince is when the engine could first not be used, in Unix nanoseconds,
	// or 0. The worker sets it and requests read it.
	outSince atomic.Int64
	// Replaced in tests.
	plot    func(context.Context, craftengine.Engine, []byte) (cadcraft.Plotted, error)
	timeout time.Duration
	space   int64
}

func newArtifactDrawings(h *PageHandler, engine func() craftengine.Engine) *artifactDrawings {
	return &artifactDrawings{
		db: h.db, logger: h.logger, engine: engine, queue: make(chan drawingSource, artifactDrawingQueue),
		plot: cadcraft.Plot, timeout: artifactDrawingTimeout, space: artifactDrawingSpace,
		open: func(s drawingSource, size int64) (io.ReadCloser, error) {
			return openArtifactFileBlob(h.storagePath, s.workspaceID, artifacts.AttachedFile{SHA256: s.sha256, Size: size})
		},
	}
}

// cadEngine is the engine of the installed CAD application, or nil.
func (d *craftNativeDocumentsHTTP) cadEngine() craftengine.Engine { return d.engineOf(craftapps.CAD) }

// engineOf is the engine of an installed application, or nil.
func (d *craftNativeDocumentsHTTP) engineOf(app string) craftengine.Engine {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if _, ok := d.applications[app]; !ok {
		return nil
	}
	return d.profiles[app].Engine
}

// renderer names what would plot a drawing now; empty when nothing can.
func (p *artifactDrawings) renderer() (string, craftengine.Engine) {
	if p == nil {
		return "", nil
	}
	e := p.engine()
	if e == nil {
		return "", nil
	}
	return artifactDrawingPlot + "+" + e.SHA256(), e
}

// request asks the worker for a plot. It never blocks.
func (p *artifactDrawings) request(s drawingSource) {
	if p == nil {
		return
	}
	if _, waiting := p.queued.LoadOrStore(s, true); waiting {
		return
	}
	select {
	case p.queue <- s:
	default: // the next request asks again
		p.queued.Delete(s)
	}
}

// StartArtifactDrawings starts the drawings worker; it ends with ctx.
func (r *Router) StartArtifactDrawings(ctx context.Context) {
	if r == nil || r.pages == nil || r.pages.drawings == nil {
		return
	}
	done := beginBackgroundWork()
	go func() {
		defer done()
		r.pages.drawings.run(ctx)
	}()
}

func (p *artifactDrawings) run(ctx context.Context) {
	sweep := time.NewTicker(artifactDrawingSweep)
	defer sweep.Stop()
	retry := time.NewTicker(artifactDrawingRetry)
	defer retry.Stop()
	p.pass(ctx, p.sweep)
	for {
		p.pass(ctx, p.drain)
		select {
		case <-ctx.Done():
			return
		case s := <-p.queue:
			p.pass(ctx, func(ctx context.Context) error { return p.admit(ctx, s) })
		case <-sweep.C:
			p.pass(ctx, p.sweep)
		case <-retry.C:
		}
	}
}

// pass runs one step outside an instance backup's quiet window.
func (p *artifactDrawings) pass(ctx context.Context, step func(context.Context) error) {
	if err := quiesce.Do(ctx, step); err != nil && ctx.Err() == nil {
		p.logger.Warn("artifact drawings", "error", err)
	}
}

// drawingHeld is true for a plot of an attached file some version holds, and of
// the version of a CAD document its readers see: each save makes another file.
const drawingHeld = `(EXISTS(SELECT 1 FROM artifact_version_files f WHERE f.sha256=artifact_drawings.source_sha256 AND f.workspace_id=artifact_drawings.workspace_id AND f.page_id=artifact_drawings.page_id)
	OR EXISTS(SELECT 1 FROM artifact_version_heads h JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version IN (h.latest_version,h.shared_version)
		WHERE h.workspace_id=artifact_drawings.workspace_id AND h.page_id=artifact_drawings.page_id AND h.content_type='` + craftapps.CAD + `' AND instr(v.manifest_json,artifact_drawings.source_sha256)>0))`

// sweep removes the plots nothing holds, and what another renderer left without
// a plot.
func (p *artifactDrawings) sweep(ctx context.Context) error {
	renderer, _ := p.renderer()
	_, err := p.db.ExecContext(ctx, `DELETE FROM artifact_drawings WHERE (state<>'ready' AND renderer<>?) OR NOT `+drawingHeld, renderer)
	return err
}

// admit records a pending plot unless this file has one. What failed for want
// of storage or space is tried again when it is asked for after a while.
func (p *artifactDrawings) admit(ctx context.Context, s drawingSource) error {
	defer p.queued.Delete(s)
	renderer, e := p.renderer()
	if e == nil {
		return nil
	}
	now := time.Now()
	// The page may be gone by now; then there is nothing to plot.
	_, err := p.db.ExecContext(ctx, `INSERT INTO artifact_drawings(workspace_id,page_id,source_sha256,renderer,created_at,updated_at)
		SELECT workspace_id,id,?,?,?,? FROM pages WHERE id=? AND workspace_id=?
		ON CONFLICT DO UPDATE SET state='pending',reason='',detail_json='[]',attempts=0,updated_at=excluded.updated_at
		WHERE state='refused' AND reason IN (?,?) AND updated_at<=?`,
		s.sha256, renderer, tsformat.Format(now), tsformat.Format(now), s.pageID, s.workspaceID,
		drawingStorage, drawingSpace, tsformat.Format(now.Add(-artifactDrawingSweep)))
	return err
}

// drain plots what is pending, one drawing after another. One that already
// failed waits artifactDrawingRetry since its last attempt.
func (p *artifactDrawings) drain(ctx context.Context) error {
	for {
		if err := quiesce.Yield(ctx); err != nil {
			return err
		}
		renderer, e := p.renderer()
		if e == nil || time.Now().Before(p.restUntil) {
			return nil
		}
		var job drawingSource
		var attempts int
		err := p.db.QueryRowContext(ctx, `SELECT workspace_id,page_id,source_sha256,attempts FROM artifact_drawings
			WHERE state='pending' AND renderer=? AND (attempts=0 OR updated_at<=?) ORDER BY updated_at LIMIT 1`,
			renderer, tsformat.Format(time.Now().Add(-artifactDrawingRetry))).Scan(&job.workspaceID, &job.pageID, &job.sha256, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return p.idle(ctx)
		}
		if err != nil {
			return err
		}
		if err := p.prepare(ctx, job, renderer, e, attempts); err != nil {
			return err
		}
	}
}

// idle forgets an outage once no drawing waits: the engine is not tried then,
// so nobody would notice that it is back.
func (p *artifactDrawings) idle(ctx context.Context) error {
	if p.outSince.Load() == 0 {
		return nil
	}
	var waiting bool
	err := p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_drawings WHERE state='pending')`).Scan(&waiting)
	if err == nil && !waiting {
		p.outSince.Store(0)
	}
	return err
}

// out reports whether the engine has been out for so long that people are told.
func (p *artifactDrawings) out() bool {
	if p == nil {
		return false
	}
	since := p.outSince.Load()
	return since != 0 && time.Since(time.Unix(0, since)) >= artifactDrawingOutage
}

// wait keeps the drawing for when the engine can be used. No drawing is to
// blame, so none loses an attempt and all wait.
func (p *artifactDrawings) wait(ctx context.Context, job drawingSource, renderer string, cause error) error {
	p.restUntil = time.Now().Add(artifactDrawingRetry)
	p.outSince.CompareAndSwap(0, time.Now().UnixNano())
	p.logger.Warn("artifact drawings wait for their engine", "error", cause)
	_, err := p.db.ExecContext(ctx, `UPDATE artifact_drawings SET attempts=attempts-1`+drawingPending, job.workspaceID, job.pageID, job.sha256, renderer)
	return err
}

const drawingPending = ` WHERE workspace_id=? AND page_id=? AND source_sha256=? AND renderer=? AND state='pending'`

func (p *artifactDrawings) prepare(ctx context.Context, job drawingSource, renderer string, e craftengine.Engine, attempts int) error {
	if attempts >= artifactDrawingAttempts {
		// The last attempt never came back: the process ended during it.
		return p.refuse(ctx, job, renderer, drawingEngine)
	}
	done, err := engineTurn(ctx, e)
	if err != nil {
		return err
	}
	defer done()
	// Counted before the work, so an input that ends the process is counted too.
	if _, err := p.db.ExecContext(ctx, `UPDATE artifact_drawings SET attempts=attempts+1,updated_at=?`+drawingPending,
		tsformat.Format(time.Now()), job.workspaceID, job.pageID, job.sha256, renderer); err != nil {
		return err
	}
	// Loading the engine is not the drawing's fault, so it has its own clock.
	if pr, ok := e.(craftengine.Preparer); ok {
		var failed error
		if err := prepareEngine(ctx, pr, artifactDrawingPrepare, &failed); err != nil {
			return err
		}
		if failed != nil {
			return p.wait(ctx, job, renderer, failed)
		}
	}
	working, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	plotted, err := p.produce(working, job, e)
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // stopping; the row stays pending
	case errors.Is(err, craftengine.ErrUnavailable):
		return p.wait(ctx, job, renderer, err)
	}
	p.outSince.Store(0)
	switch {
	case err == nil:
		return p.keep(ctx, job, renderer, plotted)
	case errors.Is(err, sql.ErrNoRows): // no version holds the file any more
		_, err = p.db.ExecContext(ctx, `DELETE FROM artifact_drawings`+drawingPending, job.workspaceID, job.pageID, job.sha256, renderer)
		return err
	case errors.Is(err, cadcraft.ErrPlotSource):
		return p.refuse(ctx, job, renderer, drawingUnreadable)
	case errors.Is(err, cadcraft.ErrPlotIncomplete):
		return p.refuse(ctx, job, renderer, drawingIncomplete)
	case errors.Is(err, cadcraft.ErrPlotDimension):
		var wrong *cadcraft.DimensionError
		errors.As(err, &wrong)
		return p.refuseWith(ctx, job, renderer, drawingDimension, wrong)
	case errors.Is(err, cadcraft.ErrPlotTooLarge):
		return p.refuse(ctx, job, renderer, drawingTooLarge)
	case working.Err() != nil:
		return p.again(ctx, job, renderer, attempts, drawingTimeout, err)
	case errors.Is(err, errDrawingStorage):
		return p.again(ctx, job, renderer, attempts, drawingStorage, err)
	}
	return p.again(ctx, job, renderer, attempts, drawingEngine, err)
}

// again leaves the drawing pending until its attempts run out.
func (p *artifactDrawings) again(ctx context.Context, job drawingSource, renderer string, attempts int, reason string, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.logger.Warn("artifact drawing", "page", job.pageID, "attempt", attempts+1, "reason", reason, "error", cause)
	if attempts+1 < artifactDrawingAttempts {
		return nil
	}
	return p.refuse(ctx, job, renderer, reason)
}

func (p *artifactDrawings) refuse(ctx context.Context, job drawingSource, renderer, reason string) error {
	return p.refuseWith(ctx, job, renderer, reason, nil)
}

func (p *artifactDrawings) refuseWith(ctx context.Context, job drawingSource, renderer, reason string, wrong *cadcraft.DimensionError) error {
	detail := []byte("[]")
	if wrong != nil {
		var err error
		if detail, err = json.Marshal(wrong.Dimensions); err != nil {
			return err
		}
	}
	_, err := p.db.ExecContext(ctx, `UPDATE artifact_drawings SET state='refused',reason=?,detail_json=?,updated_at=?`+drawingPending,
		reason, string(detail), tsformat.Format(time.Now()), job.workspaceID, job.pageID, job.sha256, renderer)
	return err
}

// keep stores a plot if the workspace has room for it.
func (p *artifactDrawings) keep(ctx context.Context, job drawingSource, renderer string, plotted cadcraft.Plotted) error {
	missing, err := json.Marshal(plotted.Missing)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(plotted.PDF)
	// The plots of a document's earlier versions make room first.
	if _, err := p.db.ExecContext(ctx, `DELETE FROM artifact_drawings WHERE workspace_id=? AND page_id=? AND source_sha256<>? AND state<>'pending' AND NOT `+drawingHeld, job.workspaceID, job.pageID, job.sha256); err != nil {
		return err
	}
	done, err := p.db.ExecContext(ctx, `UPDATE artifact_drawings SET state='ready',pages=?,missing_json=?,unchecked=?,pdf_sha256=?,pdf_bytes=?,pdf=?,updated_at=?`+drawingPending+`
		AND (SELECT COALESCE(SUM(pdf_bytes),0) FROM artifact_drawings WHERE workspace_id=?)+?<=?`,
		plotted.Pages, string(missing), plotted.Unchecked, hex.EncodeToString(digest[:]), len(plotted.PDF), plotted.PDF, tsformat.Format(time.Now()),
		job.workspaceID, job.pageID, job.sha256, renderer, job.workspaceID, len(plotted.PDF), p.space)
	if err != nil {
		return err
	}
	if n, err := done.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return p.refuse(ctx, job, renderer, drawingSpace)
}

var errDrawingStorage = errors.New("the attached file cannot be read")

func (p *artifactDrawings) produce(ctx context.Context, job drawingSource, e craftengine.Engine) (out cadcraft.Plotted, err error) {
	defer func() {
		if v := recover(); v != nil {
			out, err = cadcraft.Plotted{}, fmt.Errorf("plotting panicked: %v", v)
		}
	}()
	var size int64
	err = p.db.QueryRowContext(ctx, `SELECT b.size_bytes FROM artifact_file_blobs b WHERE b.workspace_id=? AND b.page_id=? AND b.sha256=?`, job.workspaceID, job.pageID, job.sha256).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		dxf, err := p.document(ctx, job)
		if err != nil {
			return out, err
		}
		return p.plot(craftengine.Background(ctx), e, dxf)
	}
	if err != nil {
		return out, err
	}
	if size > artifactDrawingSource {
		return out, cadcraft.ErrPlotTooLarge
	}
	file, err := p.open(job, size)
	if err != nil {
		return out, fmt.Errorf("%w: %w", errDrawingStorage, err)
	}
	defer file.Close()
	dxf, err := io.ReadAll(io.LimitReader(file, size+1))
	if err == nil {
		if digest := sha256.Sum256(dxf); hex.EncodeToString(digest[:]) != job.sha256 {
			err = errors.New("its bytes have changed")
		}
	}
	if err != nil {
		return out, fmt.Errorf("%w: %w", errDrawingStorage, err)
	}
	return p.plot(craftengine.Background(ctx), e, dxf)
}

// document reads a version of a CAD document, which the database keeps itself.
func (p *artifactDrawings) document(ctx context.Context, job drawingSource) (dxf []byte, err error) {
	const where = ` FROM artifact_version_blobs WHERE workspace_id=? AND page_id=? AND hash=?`
	var size int64
	if err := p.db.QueryRowContext(ctx, `SELECT length(content)`+where, job.workspaceID, job.pageID, job.sha256).Scan(&size); err != nil {
		return nil, err
	}
	if size > artifactDrawingSource {
		return nil, cadcraft.ErrPlotTooLarge
	}
	err = p.db.QueryRowContext(ctx, `SELECT content`+where, job.workspaceID, job.pageID, job.sha256).Scan(&dxf)
	return dxf, err
}
