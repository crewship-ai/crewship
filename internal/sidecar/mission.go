package sidecar

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// missionIDInjectionChars are the characters that, if present in a mission id
// pulled from the URL path, could smuggle a query string or extra path segment
// into the internal IPC URL (#1045). An agent sending
// GET /mission/<id>%3Fworkspace_id=<ownWS>%26crew_id=%26 decodes to a `?…` that
// the trusted missionScopeQuery would then be appended AFTER — its `?` is
// swallowed as a bare `&`, so the injected empty crew_id wins and the mission
// of a sibling crew (same workspace) leaks. CUID mission ids never contain
// these; rejecting them (plus url.PathEscape belt-and-suspenders) closes it.
const missionIDInjectionChars = "/?#&=%"

// missionScopeQuery builds the ?workspace_id=&crew_id= query string the
// internal mission Start/Get endpoints now require, sourced from the trusted
// IPC identity (never the agent's request) so a compromised agent can't
// start/read a mission outside its own crew/workspace.
func (s *Server) missionScopeQuery() string {
	q := url.Values{}
	q.Set("workspace_id", s.ipc.WorkspaceID)
	if s.ipc.CrewID != "" {
		q.Set("crew_id", s.ipc.CrewID)
	}
	return "?" + q.Encode()
}

type missionCreateRequest struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Plan        string `json:"plan,omitempty"`
	CrewID      string `json:"crew_id,omitempty"` // SECURITY: ignored — the trusted IPC crew identity is always used. Kept for backward-compatible request parsing.
	Tasks       []struct {
		Title         string   `json:"title"`
		Description   string   `json:"description,omitempty"`
		AssignedTo    string   `json:"assigned_to"`    // Slug (same crew only)
		AssignedToID  string   `json:"assigned_to_id"` // Agent ID (cross-crew)
		TaskOrder     int      `json:"task_order"`
		DependsOn     []string `json:"depends_on,omitempty"`
		MaxIterations *int     `json:"max_iterations,omitempty"`
	} `json:"tasks,omitempty"`
}

// handleMissionCreate handles POST /mission/create from lead agents.
// Creates a mission with optional tasks, then optionally starts it.
func (s *Server) handleMissionCreate(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}

	var req missionCreateRequest
	if !decodeCappedJSON(w, r, &req) {
		return
	}
	if req.Title == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "title is required"})
		return
	}

	// Resolve assigned_to slugs to agent IDs
	memberMap := make(map[string]CrewMember)
	for _, m := range s.crewMembers {
		memberMap[m.Slug] = m
	}

	type internalTask struct {
		Title           string   `json:"title"`
		Description     *string  `json:"description,omitempty"`
		AssignedAgentID *string  `json:"assigned_agent_id,omitempty"`
		TaskOrder       int      `json:"task_order"`
		DependsOn       []string `json:"depends_on,omitempty"`
		MaxIterations   *int     `json:"max_iterations,omitempty"`
	}

	var tasks []internalTask
	for _, t := range req.Tasks {
		it := internalTask{
			Title:         t.Title,
			TaskOrder:     t.TaskOrder,
			DependsOn:     t.DependsOn,
			MaxIterations: t.MaxIterations,
		}
		if t.Description != "" {
			it.Description = &t.Description
		}
		// Support both slug-based (same crew) and ID-based (cross-crew) assignment
		if t.AssignedToID != "" {
			it.AssignedAgentID = &t.AssignedToID
		} else if t.AssignedTo != "" {
			if m, ok := memberMap[t.AssignedTo]; ok {
				it.AssignedAgentID = &m.ID
			} else {
				writeJSONResponse(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("agent %q not found in crew", t.AssignedTo),
				})
				return
			}
		}
		tasks = append(tasks, it)
	}

	// SECURITY: always use the trusted IPC crew identity. A request-supplied
	// crew_id is ignored — honoring it would let a compromised agent create a
	// mission in another crew with itself as lead (cross-crew override). This
	// matches the keeper_bridge.go pattern of deriving crew from s.ipc.
	crewID := s.ipc.CrewID
	if crewID == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{
			"error": "crew_id required (sidecar IPC crew identity not configured)",
		})
		return
	}

	// #812: attribute mission leadership to the ACTING agent (per-agent
	// token), not merely the boot agent of the shared sidecar. Forged token → 403.
	leadAgentID, ok := s.actingAgentID(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	sourceRunID, _, sourceOK := s.issueOperationOrigin(w, r, "")
	if !sourceOK {
		return
	}
	body := map[string]interface{}{
		"title":         req.Title,
		"lead_agent_id": leadAgentID,
		"source_run_id": sourceRunID,
		"crew_id":       crewID,
		"workspace_id":  s.ipc.WorkspaceID,
		"tasks":         tasks,
	}
	if req.Description != "" {
		body["description"] = req.Description
	}
	if req.Plan != "" {
		body["plan"] = req.Plan
	}

	bodyJSON, err := json.Marshal(body)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to serialize request"})
		return
	}

	s.proxyIPCJSON(w, r, http.MethodPost, "/api/v1/internal/missions", "mission create", bodyJSON)
}

// handleMissionStart handles POST /mission/{missionId}/start
// Transitions a PLANNING mission to IN_PROGRESS.
func (s *Server) handleMissionStart(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}

	missionID := strings.TrimPrefix(r.URL.Path, "/mission/")
	missionID = strings.TrimSuffix(missionID, "/start")
	if missionID == "" || strings.ContainsAny(missionID, missionIDInjectionChars) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "mission_id required"})
		return
	}

	actorID, ok := s.actingAgentID(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	sourceRunID, _, ok := s.issueOperationOrigin(w, r, "")
	if !ok {
		return
	}
	q, _ := url.ParseQuery(strings.TrimPrefix(s.missionScopeQuery(), "?"))
	q.Set("source_run_id", sourceRunID)
	q.Set("actor_agent_id", actorID)
	s.proxyIPCJSON(w, r, http.MethodPost, "/api/v1/internal/missions/"+url.PathEscape(missionID)+"/start?"+q.Encode(), "mission start", nil)
}

// handleMissionStatus handles GET /mission/{missionId}
// Returns mission details and task statuses.
func (s *Server) handleMissionStatus(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	r, ok := s.routeCaller(w, r)
	if !ok {
		return
	}

	missionID := strings.TrimPrefix(r.URL.Path, "/mission/")
	if missionID == "" || strings.ContainsAny(missionID, missionIDInjectionChars) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "mission_id required"})
		return
	}

	s.proxyIPCJSON(w, r, http.MethodGet, "/api/v1/internal/missions/"+url.PathEscape(missionID)+s.missionScopeQuery(), "mission status", nil)
}

// handleMissionTemplates handles GET /mission/templates
// Returns available workflow templates that lead agents can use.
func (s *Server) handleMissionTemplates(w http.ResponseWriter, _ *http.Request) {
	writeJSONResponse(w, http.StatusOK, orchestrator.ListTemplates())
}
