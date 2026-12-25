package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/pagebuild"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type pageBuildCoordinator struct {
	resultCtx context.Context
	worker    pagebuild.Builder
	store     *pagebuild.Store
	slot      chan struct{}
}

// pageAppsNotEnabledMessage is the refusal clients show; the code beside it
// (pagebuild.CodeNotEnabled) is what they branch on.
const pageAppsNotEnabledMessage = "Pages Apps are not enabled. Run `" + pagebuild.EnableCommand + "` on the server host."

// replyBuildWorkerMissing answers for a handler with no build coordinator:
// either no project storage, or a worker the server refused to wire (an
// invalid CREWSHIP_PAGE_BUILD_IMAGE, or failed build recovery, both logged at
// startup). The leading sentence is kept for clients that matched it.
func (h *PageHandler) replyBuildWorkerMissing(w http.ResponseWriter) {
	msg := "Page build worker is not configured: see the server log for the Page build configuration error"
	if h.projectStore == nil {
		msg = "Page build worker is not configured: Page project storage (CREWSHIP_PAGE_PROJECTS_PATH) is not configured"
	}
	replyErrorCode(w, 503, msg, pagebuild.CodeNotEnabled, "")
}

// replyIfBuildsNotEnabled asks the worker whether a build could start now
// (for Docker: is a tools image installed) and answers 503 when not. It reports
// whether the caller may proceed. Workers without the check are always ready.
func (h *PageHandler) replyIfBuildsNotEnabled(w http.ResponseWriter, r *http.Request) bool {
	available, ok := h.builds.worker.(pagebuild.Availability)
	if !ok {
		return true
	}
	err := available.Available(r.Context())
	if err == nil {
		return true
	}
	msg := pageAppsNotEnabledMessage
	if errors.Is(err, pagebuild.ErrNotEnabled) {
		h.logger.Info("Page build refused: Pages Apps are not enabled", "error", err)
	} else {
		h.logger.Warn("Page build worker unavailable", "error", err)
		msg = "Page build worker is unavailable: " + err.Error()
	}
	replyErrorCode(w, 503, msg, pagebuild.CodeNotEnabled, "")
	return false
}

func (h *PageHandler) SetBuildWorker(worker pagebuild.Builder, store *pagebuild.Store) *PageHandler {
	h.pageArtifacts = store
	h.builds = &pageBuildCoordinator{resultCtx: context.Background(), worker: worker, store: store, slot: make(chan struct{}, 1)}
	return h
}

// A server restart cannot certify the output of an interrupted worker. Its
// independent container deadline bounds orphan lifetime; a new build is explicit.
func (h *PageHandler) recoverPageBuilds(ctx context.Context) error {
	rows, err := h.db.QueryContext(ctx, `SELECT id FROM page_project_builds WHERE state='running'`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	// Only IDs observed at startup belong to this sweep. One bad row must
	// neither roll back the others nor disable new builds.
	completed := tsformat.Format(time.Now())
	recoverRows := func(ctx context.Context, pending []string) []string {
		failed := pending[:0]
		for _, id := range pending {
			if ctx.Err() != nil {
				break
			}
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := h.db.ExecContext(writeCtx, `UPDATE page_project_builds SET state='interrupted',error='Server restarted during build; start a new preview build',completed_at=? WHERE id=? AND state='running'`, completed, id)
			cancel()
			if err != nil {
				h.logger.Warn("recover interrupted Page build", "build_id", id, "error", err)
				failed = append(failed, id)
			}
		}
		return failed
	}
	pending := recoverRows(ctx, ids)
	if len(pending) > 0 && h.builds != nil && h.builds.resultCtx.Done() != nil {
		lifetime := h.builds.resultCtx
		finish := beginBackgroundWork()
		go func() {
			defer finish()
			for len(pending) > 0 {
				select {
				case <-lifetime.Done():
					return
				case <-time.After(30 * time.Second):
					pending = recoverRows(lifetime, pending)
				}
			}
		}()
	}
	return ctx.Err()
}

type pageBuildRecord struct {
	ID             string `json:"id"`
	SourceRevision int64  `json:"source_revision"`
	SourceDigest   string `json:"source_digest"`
	State          string `json:"state"`
	ArtifactDigest string `json:"artifact_digest,omitempty"`
	Error          string `json:"error,omitempty"`
	CreatedAt      string `json:"created_at"`
	CompletedAt    string `json:"completed_at,omitempty"`
}

func (h *PageHandler) BuildProject(w http.ResponseWriter, r *http.Request) {
	rec, ok := h.projectPage(w, r)
	if !ok {
		return
	}
	if !h.prepareProjectWrite(w, r) {
		return
	}
	release, leased := h.pageLease(w, r)
	if !leased {
		return
	}
	defer release()
	if h.builds == nil {
		h.replyBuildWorkerMissing(w)
		return
	}
	// Before reading the request or recording a row: a server that is not
	// enabled refuses without leaving a failed build behind.
	if !h.replyIfBuildsNotEnabled(w, r) {
		return
	}
	body, ok := readCapped(w, r, 1024, "Page build request")
	if !ok {
		return
	}
	var req struct {
		ExpectedRevision int64 `json:"expected_revision" yaml:"expected_revision"`
	}
	if err := pages.DecodeProjectJSON(body, &req); err != nil || req.ExpectedRevision < 1 {
		replyError(w, 400, "expected_revision is required")
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) > 1 || (len(keys) == 1 && !validIdempotencyKey(keys[0])) {
		replyError(w, 400, "Invalid Idempotency-Key")
		return
	}
	respond := h.admitPageBuild(w, r, rec, r.Header.Get("Idempotency-Key"), req.ExpectedRevision)
	respond()
}

// Return the response separately so neither a slow reader nor a lost
// acknowledgement can hold the admission gate or a database transaction.
func (h *PageHandler) admitPageBuild(w http.ResponseWriter, r *http.Request, rec *pageRecord, key string, revision int64) func() {
	id := generateCUID()
	if key != "" {
		id = pageBuildRequestID(r, rec.ID, key)
		release, err := h.claimBuildRequest(r.Context(), id)
		if err != nil {
			return func() { replyError(w, 408, "Page build request cancelled") }
		}
		defer release()
		// The same receipt survives both a busy compiler and a pending result write.
		if respond := h.replayPageBuild(w, r, rec, id, revision); respond != nil {
			return respond
		}
	}
	// Admit before decoding the stored source so concurrent callers fail cheaply.
	coordinator := h.builds
	select {
	case coordinator.slot <- struct{}{}:
	default:
		return func() {
			w.Header().Set("Retry-After", "5")
			replyError(w, 429, "A Page build is already running; retry when it finishes")
		}
	}
	started := false
	defer func() {
		if !started {
			<-coordinator.slot
		}
	}()
	draft, err := h.loadProject(r, rec)
	if errors.Is(err, sql.ErrNoRows) {
		return func() { replyError(w, 404, "page has no project draft") }
	}
	if err != nil {
		return func() { replyInternalError(w, h.logger, "load build source", err) }
	}
	if draft.Revision != revision {
		return func() { replyError(w, 409, "project revision changed; reload before building") }
	}
	ws := WorkspaceIDFromContext(r.Context())
	var count, pending int
	if err := h.db.QueryRowContext(r.Context(), `SELECT count(*), count(*) FILTER (WHERE b.page_id=? AND b.state='running') FROM page_project_builds b JOIN pages p ON p.id=b.page_id WHERE p.workspace_id=?`, rec.ID, ws).Scan(&count, &pending); err != nil {
		return func() { replyInternalError(w, h.logger, "count Page builds", err) }
	}
	if pending > 0 {
		return func() {
			w.Header().Set("Retry-After", "5")
			replyError(w, 429, "The previous build result for this page is still being saved")
		}
	}
	if count >= 512 {
		return func() { replyError(w, 507, "Page build history quota reached") }
	}
	job := pageBuildRecord{ID: id, SourceRevision: draft.Revision, SourceDigest: draft.Digest, State: "running", CreatedAt: tsformat.Format(time.Now())}
	actorUser, _, actorJSON := projectAuthor(r)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return func() { replyInternalError(w, h.logger, "begin Page build", err) }
	}
	defer tx.Rollback()
	if _, _, err := h.pageEditAuthority(r, tx, rec.ID); err != nil {
		return func() { h.replyPageWriteRefused(w, r, tx, rec, err, pageProjectRefusal) }
	}
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO page_project_builds(id,page_id,source_revision,source_digest,state,requested_by,created_at,actor_json) VALUES(?,?,?,?,?,NULLIF(?,''),?,?)`, job.ID, rec.ID, job.SourceRevision, job.SourceDigest, job.State, actorUser, job.CreatedAt, actorJSON); err != nil {
		return func() { replyInternalError(w, h.logger, "create Page build", err) }
	}
	if err := tx.Commit(); err != nil {
		return func() { replyInternalError(w, h.logger, "commit Page build", err) }
	}
	started = true
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		h.runPageBuild(coordinator, ws, rec.Slug, job.ID, draft.Project)
	}()
	return func() {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 202, job)
	}
}

func (h *PageHandler) runPageBuild(c *pageBuildCoordinator, ws, slug, id string, p *pages.SourceProject) {
	holdingSlot := true
	defer func() {
		if holdingSlot {
			<-c.slot
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	artifact, buildErr := c.worker.Build(ctx, p)
	cancel()
	var release func()
	digest, state, message := "", "ready", ""
	if buildErr != nil {
		// Compiler diagnostics are authoritative; maintenance must not overwrite them.
		state, message = "failed", buildErr.Error()
	} else {
		persistCtx, stopPersist := context.WithTimeout(context.Background(), 2*time.Minute)
		var persistErr error
		for persistCtx.Err() == nil {
			release, persistErr = h.projectStore.Lease(persistCtx, ws, false)
			if persistErr == nil || !errors.Is(persistErr, context.DeadlineExceeded) {
				break
			}
		}
		if release != nil {
			digest, persistErr = c.store.Put(persistCtx, ws, artifact)
		}
		stopPersist()
		if persistErr != nil {
			state, message = "interrupted", "Build completed but its artifact could not be saved; retry the build after storage recovers: "+persistErr.Error()
		}
	}
	if len(message) > 64<<10 {
		message = message[:64<<10]
	}
	// The first attempt inherits the lease from Put. Between attempts
	// retention can reclaim the unreferenced artifact, so verify its digest
	// under a fresh lease before committing a pointer to it.
	completed := tsformat.Format(time.Now())
	save := func(ctx context.Context) (sql.Result, error) {
		if release != nil {
			defer release()
			release = nil
		} else if state == "ready" {
			unlock, err := h.projectStore.Lease(ctx, ws, false)
			if err != nil {
				return nil, err
			}
			defer unlock()
			if _, err := c.store.Get(ctx, ws, digest); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				h.logger.Warn("verify pending Page artifact", "build_id", id, "error", err)
				state, digest, message = "failed", "", "The build artifact is no longer available. Run the build again."
			}
		}
		return h.db.ExecContext(ctx, `UPDATE page_project_builds SET state=?,artifact_digest=NULLIF(?,''),error=?,completed_at=? WHERE id=? AND state='running'`, state, digest, message, completed, id)
	}
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 10*time.Second) {
		saveCtx, stop := context.WithTimeout(c.resultCtx, 10*time.Second)
		result, err := save(saveCtx)
		stop()
		if err == nil {
			if n, rowErr := result.RowsAffected(); rowErr != nil || n != 0 {
				broadcastWorkspaceEvent(h.hub, ws, "page.updated", map[string]any{"slug": slug})
			}
			return
		}
		if holdingSlot {
			<-c.slot
			holdingSlot = false
		}
		h.logger.Warn("retry Page build result write", "build_id", id, "delay", delay, "error", err)
		select {
		case <-c.resultCtx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// GetProjectPreview returns only an editor-authorized candidate. No public asset
// URL is introduced: the host fetches JSON and boots an opaque sandbox frame.
func (h *PageHandler) GetProjectPreview(w http.ResponseWriter, r *http.Request) {
	rec, ok := h.projectPage(w, r)
	if !ok {
		return
	}
	release, leased := h.pageLease(w, r)
	if !leased {
		return
	}
	defer release()
	if h.builds == nil {
		h.replyBuildWorkerMissing(w)
		return
	}
	var revision int64
	err := h.db.QueryRowContext(r.Context(), `SELECT revision FROM page_project_drafts WHERE page_id=?`, rec.ID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		// Studio reads this 404 as "an application can be added here", so it
		// must not be given while builds are not enabled. A Page that already
		// has a draft keeps reading its builds below either way.
		if !h.replyIfBuildsNotEnabled(w, r) {
			return
		}
		replyError(w, 404, "page has no project draft")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "read preview revision", err)
		return
	}
	var job pageBuildRecord
	err = h.db.QueryRowContext(r.Context(), `SELECT id,source_revision,source_digest,state,COALESCE(artifact_digest,''),error,created_at,COALESCE(completed_at,'') FROM page_project_builds WHERE page_id=? ORDER BY created_at DESC,id DESC LIMIT 1`, rec.ID).Scan(&job.ID, &job.SourceRevision, &job.SourceDigest, &job.State, &job.ArtifactDigest, &job.Error, &job.CreatedAt, &job.CompletedAt)
	runtimeURL := ""
	if h.runtimeOriginFor(r) != "" {
		// Also check the actual API host: a reverse-proxy alias must not silently
		// put the runtime back on the Studio site validated in configuration.
		scheme := "http://"
		if strings.HasPrefix(h.pageRuntimeOrigin, "https://") {
			scheme = "https://"
		}
		if err := pagebuild.ValidateRuntimeOriginForDevelopment(h.pageRuntimeOrigin, scheme+r.Host, h.pageRuntimeDevelopmentSameOrigin); err != nil {
			replyError(w, 503, "Page preview domain does not isolate this Studio host")
			return
		}
		runtimeURL = strings.TrimSuffix(h.pageRuntimeOrigin, "/") + pagebuild.RuntimePath
	}
	result := map[string]any{"revision": revision, "build": nil, "runtime_url": runtimeURL, "development_same_origin": h.pageRuntimeDevelopmentSameOrigin}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "read Page build", err)
		return
	}
	if err == nil {
		result["build"] = job
		if job.State == "ready" && projectAgentFrom(r.Context()) == nil {
			artifact, err := h.builds.store.Get(r.Context(), WorkspaceIDFromContext(r.Context()), job.ArtifactDigest)
			if err != nil {
				replyInternalError(w, h.logger, "read Page preview artifact", err)
				return
			}
			result["artifact"] = artifact
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, result)
}

// PageRuntime exposes only fixed bootstrap HTML, never project code or data.
func (h *PageHandler) PageRuntime(w http.ResponseWriter, r *http.Request) {
	if h.pageRuntimeOrigin == "" || !pagebuild.RuntimeMatchesHost(h.pageRuntimeOrigin, r.Host) {
		replyError(w, 404, "Page runtime is not served on this host")
		return
	}
	pagebuild.ServeRuntime(w, h.pageStudioOrigin)
}
