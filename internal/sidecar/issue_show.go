package sidecar

import (
	"encoding/json"
	"net/http"
	"net/url"
)

func (s *Server) handleIssueShow(w http.ResponseWriter, r *http.Request) {
	s.forwardIssueAction(w, r, "show")
}

// handleIssueStart hands an issue over to its assignee (POST /issue/<id>/start).
func (s *Server) handleIssueStart(w http.ResponseWriter, r *http.Request) {
	s.forwardIssueAction(w, r, "start")
}

// forwardIssueAction forwards an action that carries nothing but its key.
func (s *Server) forwardIssueAction(w http.ResponseWriter, r *http.Request, action string) {
	agentID, ok := s.issueActor(w, r)
	if !ok {
		return
	}
	ident, ok := issueIdentFromPath(w, r.URL.Path, "/"+action)
	if !ok {
		return
	}
	var req struct {
		OperationKey string `json:"operation_key"`
	}
	if !decodeCappedJSON(w, r, &req) {
		return
	}
	runID, key, ok := s.issueOperationOrigin(w, r, req.OperationKey)
	if !ok {
		return
	}
	body, err := json.Marshal(map[string]string{"workspace_id": s.ipc.WorkspaceID, "agent_id": agentID, "author_run_id": runID, "operation_key": key})
	if err != nil {
		writeJSONResponse(w, 500, map[string]string{"error": "request_unavailable"})
		return
	}
	s.proxyIPCJSON(w, r, http.MethodPost, "/api/v1/internal/issues/"+url.PathEscape(ident)+"/"+action, "issue "+action, body)
}
