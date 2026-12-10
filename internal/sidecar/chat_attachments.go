package sidecar

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// chat_attachments.go — GET /attachment/{id}: a run reads one chat attachment
// that is stored outside the container (attachments.storage = 'blob').
//
// The agent-facing command is `crewship agent attachment read <id>`. The
// sidecar only proves who is asking: the acting agent and run come from the
// caller's verified run token, the workspace from the IPC identity, and the
// token itself is forwarded as X-Crewship-Run-Token so the server verifies the
// run cryptographically rather than trusting this process. The server takes
// the run's chat from the run's recorded start and decides whether this run
// may read this attachment (internal/api/chat_attachments_internal.go).
//
// The answer is forwarded as it is: the content is already fenced (text) or
// base64 (anything else), and nothing is written anywhere.
func (s *Server) handleChatAttachmentRead(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/attachment/")
	if id == "" || strings.ContainsAny(id, issueIdentInjectionChars+"/\\") || id == "." || id == ".." {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid attachment id"})
		return
	}
	agent, _, run, present, ok := s.actingRunIdentity(r)
	proof := s.liveRunToken(r)
	if !present || !ok || run == "" || proof == "" {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "current agent run token required"})
		return
	}
	q := url.Values{}
	q.Set("workspace_id", s.ipc.WorkspaceID)
	q.Set("agent_id", agent)
	q.Set("run_id", run)
	ctx := context.WithValue(r.Context(), routineSourceTokenKey{}, proof)
	res, err := s.ipcRequestJSON(ctx, http.MethodGet, "/api/v1/internal/agent-attachments/"+url.PathEscape(id)+"?"+q.Encode(), nil)
	if err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "attachment unavailable"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}
