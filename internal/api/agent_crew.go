package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// provenAgentCrew makes crewID the crew an agent's write to routines and
// schedules belongs to, or answers the request and returns false.
//
//   - A crew's token names the crew; the request can only repeat it.
//   - A workspace's token is issued only to an agent without a crew, so a crew
//     named beside it is a claim nobody can check. It is refused, and without
//     one the agent has only the routines without a crew.
//   - The master token is the server's own and may name a crew of the workspace.
func (h *PipelineHandler) provenAgentCrew(w http.ResponseWriter, r *http.Request, workspaceID string, crewID *string) bool {
	if InternalTokenCrewFromContext(r.Context()) != "" {
		return assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, crewID)
	}
	if *crewID == "" {
		return true
	}
	known := false
	if InternalTokenWorkspaceFromContext(r.Context()) == "" {
		var one int
		err := h.db.QueryRowContext(r.Context(), `SELECT 1 FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, *crewID, workspaceID).Scan(&one)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			h.logger.Error("read the crew of an internal request", "error", err)
			replyError(w, http.StatusInternalServerError, "Could not check the crew")
			return false
		}
		known = err == nil
	}
	if !known {
		h.logger.Warn("internal request for a crew it cannot prove refused", "path", r.URL.Path, "crew_id", *crewID)
		replyCode(w, http.StatusForbidden, pipeline.ScheduleKeptOtherCrew, "crew does not belong to this agent")
		return false
	}
	return true
}
