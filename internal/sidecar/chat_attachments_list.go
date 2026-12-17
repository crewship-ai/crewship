package sidecar

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// chat_attachments_list.go — GET /attachments: a run lists the files of its own
// chat that it may read (minimal metadata, never content).
//
// The agent-facing command is `crewship agent attachment list`. Like the read
// route, the sidecar only proves who is asking: the acting agent and run come
// from the caller's verified run token, the workspace from the IPC identity,
// and the token is forwarded as X-Crewship-Run-Token. The server takes the
// chat from the run's recorded start and decides the scope
// (internal/api/chat_attachments_list_internal.go). Of the caller's query only
// q, limit and offset are forwarded, checked for shape here.
func (s *Server) handleChatAttachmentList(w http.ResponseWriter, r *http.Request) {
	_, q, proof, ok := s.chatAttachmentRunRequest(w, r, "list")
	if !ok {
		return
	}
	in := r.URL.Query()
	if v := strings.TrimSpace(in.Get("q")); v != "" {
		if len(v) > 200 || !utf8.ValidString(v) {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid search"})
			return
		}
		q.Set("q", v)
	}
	for _, name := range []string{"limit", "offset"} {
		if v := in.Get(name); v != "" {
			if n, err := strconv.Atoi(v); err != nil || n < 0 {
				writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid " + name})
				return
			}
			q.Set(name, v)
		}
	}
	ctx := context.WithValue(r.Context(), routineSourceTokenKey{}, proof)
	res, err := s.ipcRequestJSON(ctx, http.MethodGet, "/api/v1/internal/agent-attachments?"+q.Encode(), nil)
	if err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "attachments unavailable"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}
