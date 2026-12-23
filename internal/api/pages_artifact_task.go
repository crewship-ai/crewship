package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/pages"
)

/*
 * Ticking off a task of an App. The tasks are rows somebody else keeps, often
 * an agent; whether one is done is a row of the same ID in a second
 * collection, so rewriting the list never undoes what a person ticked. The
 * right is that of a form, and an agent run writes the row with the data batch.
 */

const (
	artifactTaskSetsPerHour = 600
	artifactTaskSetsBurst   = 60
	artifactTaskMaxBody     = 1 << 10
)

const auditActionArtifactTaskSet = "artifact.task_set"

type artifactTaskResponse struct {
	Done bool `json:"done"`
	// Changed is false when the task was so before.
	Changed bool `json:"changed"`
}

// SetArtifactTask marks one task of a tasks block as done or not done.
func (h *PageHandler) SetArtifactTask(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	var body struct {
		// Version is the code version the person has on screen.
		Version int64 `json:"version"`
		Done    *bool `json:"done"`
	}
	if !decodeArtifactProjectToolJSON(w, r, &body, artifactTaskMaxBody) {
		return
	}
	if body.Version < 1 || body.Version > artifacts.MaxDataVersion || body.Done == nil {
		replyError(w, http.StatusBadRequest, "version and done are required")
		return
	}
	if user := UserFromContext(r.Context()); user != nil {
		if allowed, wait := h.taskSets.Allow(h.clock.Now(), user.ID); !allowed {
			w.Header().Set("Retry-After", fmt.Sprint(pages.RetryAfterSeconds(wait)))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many changes at once. Wait a moment and try again; nothing was saved.", "code": "task_limit"})
			return
		}
	}
	block, task := r.PathValue("block"), r.PathValue("task")
	read := func(app []byte) (artifacts.TaskCollections, error) {
		list, ok := appkit.FindTasks(app, block)
		if !ok {
			return artifacts.TaskCollections{}, artifacts.ErrVersionNotFound
		}
		return artifacts.TaskCollections{Tasks: list.Source.Collection, Done: list.Done}, nil
	}
	audit := func(ctx context.Context, tx *sql.Tx, actor string) error {
		return h.auditArtifactChange(ctx, tx, k, actor, auditActionArtifactTaskSet, map[string]any{"block": block, "document": task, "done": *body.Done, "version": body.Version})
	}
	changed, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).SetTask(r.Context(), k, body.Version, task, *body.Done, h.artifactFormAuthority(r, k, body.Version), read, audit)
	switch {
	case errors.Is(err, artifacts.ErrVersionConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This version of the App is no longer in use. Open the current one; nothing was saved.", "code": "task_changed"})
	case err != nil:
		artifactDataError(w, err)
	default:
		writeJSON(w, http.StatusOK, artifactTaskResponse{Done: *body.Done, Changed: changed})
	}
}
