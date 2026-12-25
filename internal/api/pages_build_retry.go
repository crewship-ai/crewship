package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
)

// The primary key is the durable receipt until build history expires.
// Keep the revision out of the key so a changed request conflicts.
func pageBuildRequestID(r *http.Request, pageID, key string) string {
	ctx := r.Context()
	scope := []string{WorkspaceIDFromContext(ctx), pageID, key}
	if agent := projectAgentFrom(ctx); agent != nil {
		scope = append(scope, "agent", agent.CrewID, agent.AgentID)
	} else {
		scope = append(scope, "user", UserFromContext(ctx).ID)
	}
	raw, _ := json.Marshal(scope)
	sum := sha256.Sum256(raw)
	return "build_" + hex.EncodeToString(sum[:])
}

// Only requests for the same receipt wait for each other. Every caller
// checks its own edit authority, including callers that had to wait.
func (h *PageHandler) claimBuildRequest(ctx context.Context, id string) (func(), error) {
	done := make(chan struct{})
	for {
		current, loaded := h.buildAdmission.LoadOrStore(id, done)
		if !loaded {
			return func() { h.buildAdmission.Delete(id); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-current.(chan struct{}):
		}
	}
}

func (h *PageHandler) replayPageBuild(w http.ResponseWriter, r *http.Request, rec *pageRecord, id string, revision int64) func() {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return func() { replyInternalError(w, h.logger, "begin Page build lookup", err) }
	}
	defer tx.Rollback()
	var job pageBuildRecord
	err = tx.QueryRowContext(r.Context(), `SELECT id,source_revision,source_digest,state,COALESCE(artifact_digest,''),error,created_at,COALESCE(completed_at,'')
 FROM page_project_builds WHERE id=? AND page_id=?`, id, rec.ID).Scan(&job.ID, &job.SourceRevision, &job.SourceDigest, &job.State, &job.ArtifactDigest, &job.Error, &job.CreatedAt, &job.CompletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return func() { replyInternalError(w, h.logger, "read Page build receipt", err) }
	}
	if _, _, err := h.pageEditAuthority(r, tx, rec.ID); err != nil {
		return func() { h.replyPageWriteRefused(w, r, tx, rec, err, pageProjectRefusal) }
	}
	if job.SourceRevision != revision {
		return func() { replyError(w, 409, "Idempotency-Key already used for a different source revision") }
	}
	return func() {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusAccepted, job)
	}
}
