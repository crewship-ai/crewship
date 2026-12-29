package api

import (
	"context"
	"database/sql"
	"errors"
)

// stoppableAttempts bounds how many attempts of one job an edit may stop. The
// remaining attempts run to the end, so a series of quick edits cannot use up
// the job's attempts without completing a single build.
const stoppableAttempts = 4

// stopWhenSuperseded returns a context for the image build that is cancelled
// once the crew no longer matches the definition being built. Without it the
// build runs to the end only to be refused at publication, and the build a
// person is waiting for starts after it. The definition is read when a request
// joins the job, and once at the start for requests that came before.
func (h *ProvisioningHandler) stopWhenSuperseded(ctx context.Context, crewID, workspaceID string, expected provisionDefinition, job *ProvisionJob) (context.Context, func()) {
	buildCtx, cancel := context.WithCancelCause(ctx)
	recheck := make(chan struct{}, 1)
	recheck <- struct{}{}
	h.mu.Lock()
	job.recheck = recheck
	h.mu.Unlock()
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		for {
			select {
			case <-buildCtx.Done():
				return
			case <-recheck:
			}
			// Only a definition known to differ stops the build. A failed read
			// leaves the decision to the check at publication.
			if h.definitionChanged(buildCtx, crewID, workspaceID, expected) {
				h.logger.Info("stopping a build its crew no longer needs", "crew_id", crewID)
				cancel(errBuildDefinitionChanged)
				return
			}
		}
	}()
	return buildCtx, func() {
		h.mu.Lock()
		if job.recheck == recheck {
			job.recheck = nil
		}
		h.mu.Unlock()
		cancel(nil)
	}
}

func (h *ProvisioningHandler) definitionChanged(ctx context.Context, crewID, workspaceID string, expected provisionDefinition) bool {
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()
	_, err = checkProvisionDefinition(ctx, tx, crewID, workspaceID, expected)
	return errors.Is(err, errBuildDefinitionChanged)
}

func supersededBuild(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errBuildDefinitionChanged)
}
