package sidecar

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ipcClient is used for all IPC HTTP calls with a reasonable timeout
// to prevent indefinite blocking if crewshipd hangs.
// ipcClient speaks to crewshipd over the fixed IPC base URL. It refuses to
// follow redirects: net/http forwards every header but a short list of
// auth ones across a redirect, and X-Internal-Token is not on that list, so
// a redirected IPC call would hand the token to wherever the redirect
// pointed. The daemon never redirects IPC, so the last response is the
// answer.
var ipcClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type assignRequest struct {
	Target string `json:"target"`
	Task   string `json:"task"`
	// Crew names the target's crew by slug. Empty (the common case) means
	// this crew. A different crew is only dispatchable when the two are
	// linked — crewshipd checks that, and the workspace binding on the
	// crew id, on every request; the sidecar just stops pretending the
	// caller's own crew is the only possible destination.
	Crew string `json:"crew,omitempty"`
	// OperationKey names this hand-over within the caller's run. A repeated
	// call with the same key returns the assignment the first one created.
	OperationKey string `json:"operation_key,omitempty"`
}

// handleAssign handles POST /assign from an agent delegating work.
// It resolves the ACTING agent, validates the target slug, then forwards the
// assignment to crewshipd via the internal API so crewshipd can exec the
// sub-agent.
//
// Not "from lead agents" any more, and — the part worth stating plainly — it
// never was, in code. This handler used to check the target and the crew
// roster and nothing about the caller: no identity, not even a bearer token.
// "Only leads delegate" was true only because only a LEAD's system prompt
// carried the recipe (internal/orchestrator/lead.go), which is a fact about
// what agents are TOLD, not about what they may do (#1754).
//
// The identity resolved here is what crewshipd's delegation caps measure
// against — it finds the assignment the caller is executing and takes its depth
// — so getting it wrong is not an attribution nit: a sub-agent's dispatch filed
// under its lead reads as depth 1 on every hop, forever.
func (s *Server) handleAssign(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "assignment IPC not configured"})
		return
	}

	var req assignRequest
	if !decodeCappedJSON(w, r, &req) {
		return
	}

	// #812 identity contract, same shape as /report-confidence: a valid
	// per-agent token is authoritative, an unrecognized one is a forgery, and
	// an ABSENT one on a crew that issues tokens is a downgrade attempt — the
	// caller dropping the header to be taken for whoever booted this sidecar.
	// Only a fully token-less (legacy) deployment falls back to the boot agent.
	actorAgentID, ok := s.actingAgentID(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{
			"error": "unrecognized agent token — /assign requires the per-agent token in $CREWSHIP_AGENT_TOKEN",
		})
		return
	}
	if req.Target == "" || req.Task == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "target and task required"})
		return
	}

	sourceRunID, operationKey, sourceOK := s.issueOperationOrigin(w, r, req.OperationKey)
	if !sourceOK {
		return
	}

	// Unnamed and explicitly local crews use the bound crew ID. The host
	// validates current actor and target membership; a boot-time sidecar roster
	// cannot authorize revoked members or reject agents hired after startup.
	targetCrewID := s.ipc.CrewID
	if req.Crew != "" {
		resolved, err := s.resolveCrewIDBySlug(r.Context(), req.Crew)
		if err != nil {
			writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "failed to resolve target crew"})
			return
		}
		if resolved == "" {
			writeJSONResponse(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("crew %q not found", req.Crew),
			})
			return
		}
		targetCrewID = resolved
	}

	// The host resolves the target against CURRENT crew membership and checks
	// crew links there. The boot roster is a peer/legacy-identity snapshot:
	// it excludes the boot agent and cannot know about later hires, moves or
	// deletions. Never use it as delegation authority. Actor/run identity and
	// the bound workspace/crew are still forwarded for host-side validation.

	body := map[string]string{
		"target_slug":  req.Target,
		"task":         req.Task,
		"crew_id":      targetCrewID,
		"workspace_id": s.ipc.WorkspaceID,
		"chat_id":      s.requestChatID(r),
		// Who is dispatching, resolved above from the bearer token. chat_id
		// cannot answer that: the crew shares one sidecar and its IPC chat is
		// the boot agent's.
		"actor_agent_id": actorAgentID,
		"source_run_id":  sourceRunID,
	}
	if operationKey != "" {
		body["operation_key"] = operationKey
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to serialize request"})
		return
	}

	s.proxyIPCJSON(w, r, http.MethodPost, "/api/v1/internal/assignments", "assignment", bodyJSON)
}

// fenceAssignmentResult marks what the other agent wrote as data for the agent
// that reads it. Ids, the status and the times stay as they are.
func fenceAssignmentResult(raw json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	fenceObjectFieldsAs("assignment_result", obj, []string{"result_summary", "error_message"})
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// handleResults handles GET /results/{assignment_id} from lead agents.
// It proxies the request to the crewshipd internal API to retrieve assignment status and output.
// ?wait=<seconds> answers when the work ends; the server bounds the time.
func (s *Server) handleResults(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "assignment IPC not configured"})
		return
	}
	r, ok := s.routeCaller(w, r)
	if !ok {
		return
	}

	assignmentID := strings.TrimPrefix(r.URL.Path, "/results/")
	// Reject any character that could smuggle a query string or extra path
	// segment into the IPC URL (#1040) — otherwise the trusted ?workspace_id=
	// appended below could be overridden via the same %3F path-injection trick,
	// defeating the workspace scope. CUID assignment ids never contain these.
	if assignmentID == "" || strings.ContainsAny(assignmentID, "/?#&=%") || strings.Contains(assignmentID, "..") {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "assignment_id required"})
		return
	}

	// Scope the internal read to this sidecar's trusted workspace (#1040): the
	// internal AssignmentHandler.Get now requires workspace_id and filters on
	// it, closing the cross-workspace IDOR on the assignment row.
	q := url.Values{}
	q.Set("workspace_id", s.ipc.WorkspaceID)
	limit := 15 * time.Second
	if wait := r.URL.Query().Get("wait"); wait != "" {
		q.Set("wait_seconds", wait)
		limit = 28 * time.Second
	}
	s.proxyToAPIWithin(w, r, limit, http.MethodGet, "/api/v1/internal/assignments/"+url.PathEscape(assignmentID)+"?"+q.Encode(), fenceAssignmentResult)
}
