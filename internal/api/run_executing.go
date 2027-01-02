package api

import "net/http"

// runExecuting answers a sidecar that holds GitHub tokens: is this run being
// executed now? Unlike the run status it covers runs outside the work ledger.
// A run of another workspace or crew is answered like one that does not exist.
func (r *Router) runExecuting(w http.ResponseWriter, req *http.Request) {
	workspaceID := InternalTokenWorkspaceFromContext(req.Context())
	if workspaceID == "" {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if r.orch == nil {
		replyError(w, http.StatusServiceUnavailable, "Run state is unavailable")
		return
	}
	runID := req.PathValue("runId")
	writeJSON(w, http.StatusOK, runStatusResponse{RunID: runID, Active: r.orch.RunIsExecuting(workspaceID, InternalTokenCrewFromContext(req.Context()), runID)})
}
