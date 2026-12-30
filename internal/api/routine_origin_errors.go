package api

import (
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

func writeRoutineOriginError(w http.ResponseWriter, err error) bool {
	if writeVersionNotApproved(w, err) {
		return true
	}
	if errors.Is(err, runauthority.ErrUnavailable) || errors.Is(err, runauthority.ErrIdentityMismatch) || errors.Is(err, runauthority.ErrRequesterStale) {
		writeChatIssueError(w, err)
		return true
	}
	if errors.Is(err, pipeline.ErrOriginBindingCleared) {
		replyCode(w, http.StatusConflict, "origin_binding_cleared", pipeline.ErrOriginBindingCleared.Error())
		return true
	}
	return false
}

// writeStartCheckFailed answers a start for which nobody could tell whether the
// routine may run. Nothing started, so a client may send the 503 again.
func writeStartCheckFailed(w http.ResponseWriter, err error) bool {
	var failed *pipeline.StartCheckFailed
	if !errors.As(err, &failed) {
		return false
	}
	if failed.Temporary {
		w.Header().Set("Retry-After", "5")
		replyCode(w, http.StatusServiceUnavailable, "start_check_unavailable", "The database is busy, so Crewship could not check whether this may start. Nothing was started; try again in a moment.")
		return true
	}
	replyCode(w, http.StatusInternalServerError, "start_check_failed", "Crewship could not check whether this may start, so nothing was started. The server log has the reason.")
	return true
}

// writeVersionNotApproved answers a start of, or a trigger for, a routine
// version that may not run.
func writeVersionNotApproved(w http.ResponseWriter, err error) bool {
	if writeStartCheckFailed(w, err) {
		return true
	}
	switch {
	case errors.Is(err, pipeline.ErrRoutineChanged):
		return replyRoutineChanged(w, err)
	case errors.Is(err, pipeline.ErrVersionNotApproved):
		replyCode(w, http.StatusConflict, "version_not_approved", pipeline.ErrVersionNotApproved.Error())
	case errors.Is(err, pipeline.ErrVersionUnreadable):
		replyCode(w, http.StatusConflict, "version_unreadable", pipeline.ErrVersionUnreadable.Error())
	case errors.Is(err, pipeline.ErrPinnedVersionNotFound) && !errors.Is(err, pipeline.ErrInvalidTrigger):
		replyCode(w, http.StatusConflict, "version_missing", "This version of the routine no longer exists. Pick another version or follow the current one.")
	default:
		return false
	}
	return true
}

// writeForeignAuthorCrew answers a start refused because the stored routine
// names a crew of another workspace. Saving it with an own crew repairs it.
func writeForeignAuthorCrew(w http.ResponseWriter, err error) bool {
	if writeVersionNotApproved(w, err) {
		return true
	}
	if !errors.Is(err, pipeline.ErrAuthorCrewUnknown) {
		return false
	}
	replyError(w, http.StatusConflict, "This routine's crew is not in this workspace. Save the routine with one of this workspace's crews, then run it again.")
	return true
}
