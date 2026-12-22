package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Content previews: one background worker turns the bytes of a stored version
// into the small data a card draws (internal/contentpreview), and
// content_preview_route.go serves it.
//
// A preview is made when somebody first asks for it, not on every save: a Sheet
// edited live saves versions all the time and most of them are never drawn.
// The request itself never prepares and never writes. It hands the digest to
// the worker and answers "pending". The worker does one job at a time, holds no
// transaction while it works, and records every state, so a restart continues
// with what was pending.

const (
	contentPreviewsSwitch    = "CREWSHIP_CONTENT_PREVIEWS"
	contentPreviewJobTimeout = 10 * time.Second
	contentPreviewAttempts   = 3
	contentPreviewRetry      = time.Minute
	contentPreviewSweep      = time.Hour
	// An older preview is made again when it is next asked for.
	contentPreviewKeep = 90 * 24 * time.Hour
	// A full queue drops the request; the next one for the same card asks again.
	contentPreviewQueue = 256
)

// contentPreviewSource names stored content: a digest the preview route
// resolved, and the page it is read from.
type contentPreviewSource struct{ workspaceID, pageID, sha256 string }

type contentPreviews struct {
	db      *sql.DB
	logger  *slog.Logger
	enabled bool
	queue   chan contentPreviewSource
	// queued holds what is in the queue or being admitted, so that a gallery
	// asking again while the worker is busy does not fill it with repeats.
	queued sync.Map
	// render and timeout are replaced in tests.
	render  func(context.Context, []byte) ([]byte, error)
	timeout time.Duration
}

func newContentPreviews(db *sql.DB, logger *slog.Logger) *contentPreviews {
	return &contentPreviews{
		db: db, logger: logger, enabled: os.Getenv(contentPreviewsSwitch) != "0",
		queue: make(chan contentPreviewSource, contentPreviewQueue), render: contentpreview.RenderSheet, timeout: contentPreviewJobTimeout,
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
	_, err := p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE renderer<>? OR updated_at<? OR NOT EXISTS(
		SELECT 1 FROM artifact_version_blobs b WHERE b.workspace_id=content_previews.workspace_id AND b.page_id=content_previews.page_id AND b.hash=content_previews.source_sha256)`, contentpreview.SheetRenderer, tsformat.Format(time.Now().Add(-contentPreviewKeep)))
	return err
}

// admit records a pending preview unless this content already has one.
func (p *contentPreviews) admit(ctx context.Context, s contentPreviewSource) error {
	defer p.queued.Delete(s)
	now := tsformat.Format(time.Now())
	// The page may be gone by now; then there is nothing to prepare.
	_, err := p.db.ExecContext(ctx, `INSERT INTO content_previews(workspace_id,source_sha256,renderer,page_id,created_at,updated_at)
		SELECT workspace_id,?,?,id,?,? FROM pages WHERE id=? AND workspace_id=? ON CONFLICT DO NOTHING`,
		s.sha256, contentpreview.SheetRenderer, now, now, s.pageID, s.workspaceID)
	return err
}

// drain prepares what is pending, one job after another. A job that already
// failed once waits contentPreviewRetry since its last attempt.
func (p *contentPreviews) drain(ctx context.Context) error {
	for {
		if err := quiesce.Yield(ctx); err != nil {
			return err
		}
		var job contentPreviewSource
		var attempts int
		err := p.db.QueryRowContext(ctx, `SELECT workspace_id,page_id,source_sha256,attempts FROM content_previews
			WHERE state='pending' AND renderer=? AND (attempts=0 OR updated_at<=?) ORDER BY updated_at LIMIT 1`,
			contentpreview.SheetRenderer, tsformat.Format(time.Now().Add(-contentPreviewRetry))).Scan(&job.workspaceID, &job.pageID, &job.sha256, &attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := p.prepare(ctx, job, attempts); err != nil {
			return err
		}
	}
}

func (p *contentPreviews) prepare(ctx context.Context, job contentPreviewSource, attempts int) error {
	if attempts >= contentPreviewAttempts {
		// The last attempt never came back: the process ended during it.
		return p.finish(ctx, job, "failed", "attempts", nil)
	}
	// Counted before the work, so an input that ends the process is counted too.
	if _, err := p.db.ExecContext(ctx, `UPDATE content_previews SET attempts=attempts+1,updated_at=? WHERE workspace_id=? AND source_sha256=? AND renderer=? AND state='pending'`,
		tsformat.Format(time.Now()), job.workspaceID, job.sha256, contentpreview.SheetRenderer); err != nil {
		return err
	}
	jobCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	body, err := p.produce(jobCtx, job)
	switch {
	case ctx.Err() != nil:
		return ctx.Err() // stopping; the row stays pending
	case err == nil && json.Valid(body):
		return p.finish(ctx, job, "ready", "", body)
	case err == nil:
		return p.finish(ctx, job, "failed", "invalid", nil)
	case errors.Is(err, sql.ErrNoRows):
		_, err = p.db.ExecContext(ctx, `DELETE FROM content_previews WHERE workspace_id=? AND source_sha256=? AND renderer=?`, job.workspaceID, job.sha256, contentpreview.SheetRenderer)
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
		if jobCtx.Err() != nil { // the driver may report its own "interrupted"
			reason = "timeout"
		}
		return p.finish(ctx, job, "failed", reason, nil)
	}
	p.logger.Warn("content preview will be tried again", "page", job.pageID, "error", err)
	return nil
}

func (p *contentPreviews) finish(ctx context.Context, job contentPreviewSource, state, reason string, body []byte) error {
	_, err := p.db.ExecContext(ctx, `UPDATE content_previews SET state=?,reason=?,body=?,updated_at=? WHERE workspace_id=? AND source_sha256=? AND renderer=? AND state='pending'`,
		state, reason, string(body), tsformat.Format(time.Now()), job.workspaceID, job.sha256, contentpreview.SheetRenderer)
	return err
}

var errContentPreviewPanic = errors.New("renderer panicked")

// produce reads the stored bytes and renders them. The size is asked before
// the content is read into memory.
func (p *contentPreviews) produce(ctx context.Context, job contentPreviewSource) (body []byte, err error) {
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
	return p.render(ctx, content)
}

// sheetVersionSHA256 is the digest of a Sheet version's workbook file. It is
// empty for anything else, a Sheet from before workbook files included.
func sheetVersionSHA256(ctx context.Context, q pageAuthQueryer, workspaceID, pageID string, version int64) (string, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT v.manifest_json FROM artifact_versions v JOIN artifact_version_heads h ON h.workspace_id=v.workspace_id AND h.page_id=v.page_id AND h.content_type='gridcraft'
		WHERE v.workspace_id=? AND v.page_id=? AND v.version=?`, workspaceID, pageID, version).Scan(&raw)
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
	if manifest.EntryPoint != "workbook.xlsx" && manifest.EntryPoint != "workbook.xlsm" {
		return "", nil
	}
	return manifest.Files[manifest.EntryPoint].Hash, nil
}
