package sidecar

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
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
	id, q, proof, ok := s.chatAttachmentRunRequest(w, r, strings.TrimPrefix(r.URL.Path, "/attachment/"))
	if !ok {
		return
	}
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

// chatAttachmentRunRequest checks the attachment id and the caller's own run
// identity, shared by the read and the content routes. On refusal it has
// written the answer.
func (s *Server) chatAttachmentRunRequest(w http.ResponseWriter, r *http.Request, id string) (string, url.Values, string, bool) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return "", nil, "", false
	}
	if id == "" || strings.ContainsAny(id, issueIdentInjectionChars+"/\\") || id == "." || id == ".." {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid attachment id"})
		return "", nil, "", false
	}
	q, proof, ok := s.chatAttachmentRunIdentity(w, r)
	if !ok {
		return "", nil, "", false
	}
	return id, q, proof, true
}

// chatAttachmentRunIdentity is the identity part of every chat attachment
// route (read, content and list): the acting agent and run from the caller's
// verified run token, the workspace from the IPC identity, as the server's
// query, and the token itself as the proof to forward. On a refusal it has
// written the answer and returns ok=false.
func (s *Server) chatAttachmentRunIdentity(w http.ResponseWriter, r *http.Request) (url.Values, string, bool) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return nil, "", false
	}
	agent, _, run, present, ok := s.actingRunIdentity(r)
	proof := s.liveRunToken(r)
	if !present || !ok || run == "" || proof == "" {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "current agent run token required"})
		return nil, "", false
	}
	q := url.Values{}
	// The upload instead of the file's latest saved version; nothing else
	// from the caller's query is forwarded.
	if r.URL.Query().Get("version") == "original" {
		q.Set("version", "original")
	}
	q.Set("workspace_id", s.ipc.WorkspaceID)
	q.Set("agent_id", agent)
	q.Set("run_id", run)
	return q, proof, true
}

// chatAttachmentStreamTimeout bounds one whole-file transfer. The IPC JSON
// helpers stop at 15 s and 10 MiB because they buffer; this route streams, so
// it gets its own deadline. (crewshipd's IPC listener has a 30 s write
// timeout of its own, far above what a local stream of the largest
// attachment takes.)
const chatAttachmentStreamTimeout = 5 * time.Minute

// handleChatAttachmentContent serves GET /attachment/{id}/content: the exact
// bytes of one chat attachment, streamed from the server to the caller, for
// `crewship agent attachment save`. Same identity and proof as the read; the
// server applies the same rule. Only the headers the CLI needs to check the
// file are forwarded.
func (s *Server) handleChatAttachmentContent(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/attachment/")
	id, q, proof, ok := s.chatAttachmentRunRequest(w, r, strings.TrimSuffix(rest, "/content"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), chatAttachmentStreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.ipc.BaseURL+"/api/v1/internal/agent-attachments/"+url.PathEscape(id)+"/content?"+q.Encode(), nil)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "attachment unavailable"})
		return
	}
	req.Header.Set("X-Internal-Token", s.ipc.Token)
	req.Header.Set("X-Crewship-Run-Token", proof)
	resp, err := s.ipc.client(chatAttachmentStreamClient).Do(req)
	if err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "attachment unavailable"})
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 64<<10))
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length", "X-Crewship-Attachment-Size", "X-Crewship-Attachment-Sha256", "X-Crewship-Attachment-Source", "X-Crewship-Attachment-Version", "X-Crewship-Attachment-Warning"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}

// chatAttachmentStreamClient is ipcClient without its 30 s whole-request
// timeout, which would cut a large file; the request context carries the
// deadline instead. It refuses redirects for the same reason ipcClient does.
var chatAttachmentStreamClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}
