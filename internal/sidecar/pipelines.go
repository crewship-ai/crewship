package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Sidecar pipeline handlers wrap main-API endpoints with author
// identity injected from the IPC config. The agent inside the
// container only knows about /pipelines/* on localhost:9119; the
// sidecar forwards to /api/v1/workspaces/{ws}/pipelines/* (or the
// internal save route) using the X-Internal-Token chain.
//
// Trust model: the agent cannot lie about which crew it belongs to.
// Crew + agent IDs come from s.ipc.{CrewID, AgentID}, never from the
// request body. This is the cross-crew reuse security gate — Crew B's
// agent calling /pipelines/save can never claim author_crew_id =
// crew_a, because the sidecar overwrites the field before forwarding.

// pipelinesSaveRequest mirrors the agent-facing body for /pipelines/save.
// Client supplies the DSL + a sample input set used for the test_run.
// Author identity is INJECTED by the sidecar from IPC config; any
// caller-supplied author_* fields are silently overwritten.
type pipelinesSaveRequest struct {
	Name string `json:"name"`
	// Pointer so an agent that omits the field is forwarded as an omission,
	// which the main API reads as "keep the stored description"; an explicit
	// "" is forwarded as "" and clears it (#2405). A plain string here sent
	// "" on every omission and erased human-written descriptions on re-save.
	Description  *string         `json:"description,omitempty"`
	Definition   json.RawMessage `json:"definition"`
	SampleInputs map[string]any  `json:"sample_inputs"`
	// Crew is the ONE identity field an agent may supply, and it is not a
	// claim about who the caller is — it names the crew the routine is being
	// built FOR. The API accepts it only from the onboarding setup crew (see
	// internal/api/internal_delegated_crew.go); every other caller gets a 403,
	// so forwarding it verbatim cannot widen anything. author_crew_id below
	// still carries the unforgeable caller identity from IPC.
	Crew string `json:"crew"`
	// Trigger + Activation are B8's atomic routine authoring (#2359): when
	// Trigger is set, the routine, its version and this trigger commit in
	// ONE transaction on the main API — never here, since the sidecar has
	// no DB access. Forwarded verbatim to /internal/pipelines/save.
	Trigger    *pipelinesTriggerInput `json:"trigger,omitempty"`
	Activation string                 `json:"activation,omitempty"`
}

// pipelinesTriggerInput mirrors internal/api's triggerRequestBody field for
// field — the sidecar cannot import internal/api (it would cycle back
// through the router), so this is a deliberate, small duplicate of the wire
// shape rather than a shared type. Kept in sync by the acceptance test that
// drives both the CLI and the sidecar's MCP tool against the same server.
type pipelinesTriggerInput struct {
	Kind                   string         `json:"kind"`
	CronExpr               string         `json:"cron"`
	Timezone               string         `json:"timezone"`
	CatchupPolicy          string         `json:"catchup_policy,omitempty"`
	MaxConsecutiveFailures int            `json:"max_consecutive_failures,omitempty"`
	Inputs                 map[string]any `json:"inputs,omitempty"`
}

// pipelinesRunRequest is the agent-facing body for /pipelines/{slug}/run.
type pipelinesRunRequest struct {
	Inputs map[string]any `json:"inputs"`
	DryRun bool           `json:"dry_run,omitempty"`
}

// handlePipelinesSave runs the test_run gate inline against the
// supplied DSL, then on success forwards to the main API's internal
// save endpoint with author identity injected from IPC.
//
// The two-step (test_run → save) flow runs entirely inside the
// crewshipd binary even though the agent only sees one HTTP call;
// the sidecar fans the request out so the agent's authoring loop
// is single-call, save-failed-on-bad-DSL is a single round-trip.
//
// POST /pipelines/save
//
// Body: { name, description, definition, sample_inputs? }
func (s *Server) handlePipelinesSave(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	var body pipelinesSaveRequest
	if !decodeCappedJSONLimit(w, r, &body, pipelineMaxBodyBytes) {
		return
	}
	// #812: attribute authorship to the ACTING agent (per-agent token),
	// not the boot agent of the shared sidecar. Forged token → 403.
	authorAgentID, ok := s.actingAgentID(r)
	if !ok {
		writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "unrecognized agent token"})
		return
	}
	ctx, ok := s.routineOrigin(w, r)
	if !ok {
		return
	}
	status, respBody := s.savePipeline(ctx, body, authorAgentID, s.requestChatID(r))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// savePipeline runs the test_run gate then the internal save for an
// agent-authored pipeline, returning the upstream HTTP status + the raw
// JSON body. Author identity is always injected from IPC — any caller-
// supplied author_* fields in `body` are ignored.
//
// This is the single source of truth for the save flow: both the legacy
// HTTP handler (handlePipelinesSave) and the save_routine MCP tool
// (handleRoutinesMCP) call it, so the trust boundary and the two-step
// test_run→save sequence can never diverge between the two surfaces.
//
// Return contract:
//   - 200 + saved-routine JSON on success
//   - the upstream test_run status + body on a DSL/validation failure
//     (so the model gets the exact parse error to fix and retry)
//   - 422 + a structured hint when test_run ran but did not COMPLETE
//   - 4xx/5xx + an {"error": ...} JSON body for the local failure modes
//
// authorAgentID is the ACTING agent resolved from the per-agent bearer token
// by the calling handler (#812) — the shared sidecar's boot AgentID is only a
// fallback when no token was presented.
func (s *Server) savePipeline(ctx context.Context, body pipelinesSaveRequest, authorAgentID, authorChatID string) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	if body.Name == "" || len(body.Definition) == 0 {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": "name and definition required"})
	}

	// Slug is derived from the name to keep the agent-side API
	// minimal — agents emit a name, the platform decides the slug.
	// Same shape we use for skills.
	slug := slugifyForPipelines(body.Name)
	if slug == "" {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": "name does not produce a valid slug"})
	}

	// Step 1: forward to test_run on the public endpoint. The public
	// endpoint runs the DSL against the workspace's execution tier
	// using the wired AgentRunner. Passing test_run is mandatory for
	// step 2 to succeed (the store enforces the gate).
	// target_crew_slug rides on test_run too, and must: the save_token minted
	// here is signed over the AUTHORING crew, and the save step re-derives it
	// over the crew the routine actually lands on. Dry-running as the caller
	// and saving as the target would mint a token that never verifies.
	testRunBody, err := json.Marshal(map[string]any{
		"workspace_id":     s.ipc.WorkspaceID,
		"definition":       body.Definition,
		"author_crew_id":   s.ipc.CrewID,
		"sample_inputs":    body.SampleInputs,
		"target_crew_slug": body.Crew,
	})
	if err != nil {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "marshal test_run body"})
	}
	// Internal (X-Internal-Token) test_run: the public workspace test_run is
	// JWT-authed and rejected the sidecar's internal token (no_credentials),
	// so the agent-authoring save loop could never get past Step 1. The internal
	// endpoint dry-run-validates (fast, no agent execution).
	testRunPath := "/api/v1/internal/pipelines/test_run"
	testRes, err := s.ipcRequestJSON(ctx, http.MethodPost, testRunPath, testRunBody)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "test_run forward: " + err.Error()})
	}
	if testRes.status >= 400 {
		// Forward the test_run failure straight back so the agent
		// gets the parsing/validation error in its own retry loop.
		return testRes.status, testRes.body
	}
	// Decode test_run result to confirm passed=true and capture the
	// save_token the store gate will require at save time (#1371). The token
	// is the server's proof that THIS definition just passed the dry-run —
	// the save step no longer trusts a forgeable last_test_run_passed flag.
	var testRunResult struct {
		Status    string `json:"status"`
		SaveToken string `json:"save_token"`
	}
	_ = json.Unmarshal(testRes.body, &testRunResult)
	// The internal test_run dry-run-validates (fast, no agent execution), so
	// success is DRY_RUN_OK; COMPLETED is accepted too for forward-compat.
	if testRunResult.Status != "DRY_RUN_OK" && testRunResult.Status != "COMPLETED" {
		return http.StatusUnprocessableEntity, mustJSON(map[string]any{
			"error":    "routine validation did not pass; not saved",
			"test_run": json.RawMessage(testRes.body),
			"hint":     "fix the DSL or sample_inputs and retry",
			"status":   testRunResult.Status,
		})
	}

	// Step 2: forward to internal save with author injected from IPC. The
	// save_token minted by the internal test_run above is the store gate's
	// proof-of-test — InternalSave no longer trusts a body-supplied
	// last_test_run_passed flag (#1371). If the test_run minted no token
	// (secret unwired), the save fails the gate closed, which is correct.
	saveFields := map[string]any{
		"workspace_id":     s.ipc.WorkspaceID,
		"slug":             slug,
		"name":             body.Name,
		"definition":       body.Definition,
		"author_crew_id":   s.ipc.CrewID,
		"author_agent_id":  authorAgentID,
		"author_chat_id":   authorChatID,
		"save_token":       testRunResult.SaveToken,
		"source_run_id":    routineSourceRun(ctx),
		"target_crew_slug": body.Crew,
		// B8 (#2359): forwarded verbatim. The main API's InternalSave does
		// the validation and the atomic routine+version+trigger transaction
		// — the sidecar only relays what the agent asked for.
		"trigger":    body.Trigger,
		"activation": body.Activation,
	}
	// Only relay description when the agent sent it: the key's absence is
	// the "preserve" signal on the far side (#2405).
	if body.Description != nil {
		saveFields["description"] = *body.Description
	}
	saveBody, err := json.Marshal(saveFields)
	if err != nil {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "marshal save body"})
	}
	saveRes, err := s.ipcRequestJSON(ctx, http.MethodPost, "/api/v1/internal/pipelines/save", saveBody)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "pipeline-save request failed: " + err.Error()})
	}
	return saveRes.status, saveRes.body
}

// listPipelines fetches the workspace-visible pipelines and returns the
// upstream status + raw JSON body. Shared by the legacy HTTP list handler
// path and the list_routines MCP tool so both see the same surface a user
// sees in the UI.
func (s *Server) listPipelines(ctx context.Context, rawQuery string) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	// The INTERNAL read route, not the public one.
	//
	// This forwarded to /api/v1/workspaces/{ws}/pipelines — public and
	// JWT-authed — while ipcRequestJSON carries only X-Internal-Token,
	// a header extractToken never reads. Every call answered 401, so
	// list_routines was dead for in-container agents and an agent
	// asked to author a routine could not see what already existed
	// (#1763). Same handler on the far side; different door.
	path := "/api/v1/internal/pipelines?workspace_id=" + url.QueryEscape(s.ipc.WorkspaceID)
	if rawQuery != "" {
		path += "&" + rawQuery
	}
	res, err := s.ipcRequestJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "pipeline-list request failed: " + err.Error()})
	}
	return res.status, res.body
}

// crewCapabilities forwards the one-shot authoring dump for the sidecar's OWN
// crew so an in-container agent has the same discovery surface as `crewship
// routine capabilities`. Crew + workspace come from IPC, never the caller —
// an agent can only introspect its own crew's capabilities.
// targetCrew, when set, asks about the crew this agent is authoring FOR
// rather than its own — the read counterpart of save_routine's `crew`, and
// necessary for the same reason: a page's producer refs have to name the
// target crew's agents, so answering with the caller's roster would send the
// model straight into an unresolvable reference. Only the onboarding setup
// crew is allowed to ask; the API refuses everyone else.
func (s *Server) crewCapabilities(ctx context.Context, targetCrew string) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	if s.ipc.CrewID == "" {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": "no crew context for capabilities"})
	}
	// Internal route, for the same reason as the list above: the public
	// crews capabilities endpoint is JWT-authed and refuses the sidecar's
	// credential, so discover_capabilities answered 401 and the agent
	// authored blind (#1763).
	path := "/api/v1/internal/crews/" + url.PathEscape(s.ipc.CrewID) +
		"/capabilities?workspace_id=" + url.QueryEscape(s.ipc.WorkspaceID)
	if targetCrew != "" {
		path += "&target_crew_slug=" + url.QueryEscape(targetCrew)
	}
	res, err := s.ipcRequestJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "capabilities request failed: " + err.Error()})
	}
	return res.status, res.body
}

// workspaceOverview forwards the read-only workspace bundle behind the
// workspace_overview tool. Workspace comes from IPC, never the caller — an
// agent can only read the workspace its crew belongs to.
func (s *Server) workspaceOverview(ctx context.Context) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	path := "/api/v1/internal/workspace/overview?workspace_id=" + url.QueryEscape(s.ipc.WorkspaceID)
	res, err := s.ipcRequestJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "workspace-overview request failed: " + err.Error()})
	}
	return res.status, res.body
}

// routineRunRequest is the agent-facing body for the run_routine MCP tool:
// the routine slug + its inputs. Workspace + invoker identity are injected by
// the sidecar from IPC, never the caller — same trust boundary as save_routine.
type routineRunRequest struct {
	Slug       string         `json:"slug"`
	Inputs     map[string]any `json:"inputs"`
	RunID      *string        `json:"run_id"`
	AgainAfter *string        `json:"again_after"`
}

// runPipeline invokes a saved routine by slug and returns the upstream HTTP
// status + raw JSON body. Shared by the run_routine MCP tool so the run path
// reuses the exact author-identity-from-IPC trust boundary as save: workspace
// + invoking crew/agent come from s.ipc, and the forward targets the internal
// run endpoint (the public run route is JWT-authed and rejects the internal
// token, exactly as it does for save's test_run/save steps).
// invokingAgentID is the ACTING agent resolved from the per-agent bearer
// token by the calling handler (#812), falling back to the boot AgentID.
func (s *Server) runPipeline(ctx context.Context, body routineRunRequest, invokingAgentID string) (int, []byte) {
	if s.ipc == nil {
		return http.StatusServiceUnavailable, mustJSON(map[string]string{"error": "IPC not configured"})
	}
	if body.Slug == "" {
		return http.StatusBadRequest, mustJSON(map[string]string{"error": "slug required"})
	}
	request := map[string]any{
		"workspace_id":      s.ipc.WorkspaceID,
		"slug":              body.Slug,
		"inputs":            body.Inputs,
		"invoking_crew_id":  s.ipc.CrewID,
		"invoking_agent_id": invokingAgentID,
		"source_run_id":     routineSourceRun(ctx),
	}
	if body.RunID != nil {
		request["run_id"] = *body.RunID
	}
	if body.AgainAfter != nil {
		request["again_after"] = *body.AgainAfter
	}
	runBody, err := json.Marshal(request)
	if err != nil {
		return http.StatusInternalServerError, mustJSON(map[string]string{"error": "marshal run body"})
	}
	res, err := s.ipcRequestJSON(ctx, http.MethodPost, "/api/v1/internal/pipelines/run", runBody)
	if err != nil {
		return http.StatusBadGateway, mustJSON(map[string]string{"error": "routine-run request failed: " + err.Error()})
	}
	return res.status, res.body
}

// mustJSON marshals v, returning a minimal error envelope on the (near-
// impossible) failure path so callers can always write a JSON body.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":"failed to marshal response"}`)
	}
	return b
}

// handlePipelinesList returns workspace-visible pipelines for the
// agent's workspace. Forwarded straight to the public list endpoint
// since the result is the same surface a user sees in the UI.
func (s *Server) handlePipelinesList(w http.ResponseWriter, r *http.Request) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	r, ok := s.routeCaller(w, r)
	if !ok {
		return
	}
	path := "/api/v1/workspaces/" + s.ipc.WorkspaceID + "/pipelines"
	if q := r.URL.RawQuery; q != "" {
		path += "?" + q
	}
	s.proxyIPCJSON(w, r, http.MethodGet, path, "pipeline-list", nil)
}

// pipelineServerPath builds the server path of one pipeline. The slug comes
// from the agent; anything that is not a single plain path segment is refused,
// because it would name another path or add a query to a request that carries
// the crew token.
func (s *Server) pipelineServerPath(w http.ResponseWriter, slug, suffix string) (string, bool) {
	if slug == "" || slug == "." || slug == ".." || strings.ContainsAny(slug, `/\?#%`) {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid pipeline slug"})
		return "", false
	}
	return "/api/v1/workspaces/" + s.ipc.WorkspaceID + "/pipelines/" + url.PathEscape(slug) + suffix, true
}

// handlePipelinesGet returns one pipeline by slug. URL shape:
//
//	/pipelines/{slug}
func (s *Server) handlePipelinesGet(w http.ResponseWriter, r *http.Request, slug string) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	r, ok := s.routeCaller(w, r)
	if !ok {
		return
	}
	path, ok := s.pipelineServerPath(w, slug, "")
	if !ok {
		return
	}
	s.proxyIPCJSON(w, r, http.MethodGet, path, "pipeline-get", nil)
}

// handlePipelinesRun invokes the same attributed internal run path as the
// run_routine MCP tool. Source run/agent identity is verified server-side.
// Dry runs use the public read-only planning route through trusted sidecar IPC.
//
// POST /pipelines/{slug}/run
func (s *Server) handlePipelinesRun(w http.ResponseWriter, r *http.Request, slug string) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	var body pipelinesRunRequest
	if r.ContentLength > 0 {
		if !decodeCappedJSONLimit(w, r, &body, pipelineMaxBodyBytes) {
			return
		}
	}
	bodyJSON, err := json.Marshal(map[string]any{"inputs": body.Inputs})
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "marshal body"})
		return
	}
	// #812: refuse forged per-agent tokens before either execution or dry run.
	agentID, ok := s.actingAgentID(r)
	if !ok {
		writeJSONResponse(w, 403, map[string]string{"error": "unrecognized agent token"})
		return
	}
	if !body.DryRun {
		ctx, ok := s.routineOrigin(w, r)
		if !ok {
			return
		}
		status, result := s.runPipeline(ctx, routineRunRequest{Slug: slug, Inputs: body.Inputs}, agentID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(result)
		return
	}

	path, ok := s.pipelineServerPath(w, slug, "/dry_run")
	if !ok {
		return
	}
	s.proxyIPCJSON(w, r, http.MethodPost, path, "pipeline-run", bodyJSON)
}

// handlePipelinesDryRun is the explicit dry-run endpoint. The
// /pipelines/{slug}/run endpoint also accepts dry_run=true in body,
// but a dedicated path matches the standard "dry-run as a separate
// verb" convention so agents can guess the URL.
//
// POST /pipelines/{slug}/dry_run
func (s *Server) handlePipelinesDryRun(w http.ResponseWriter, r *http.Request, slug string) {
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}
	r, ok := s.routeCaller(w, r)
	if !ok {
		return
	}
	var body pipelinesRunRequest
	if r.ContentLength > 0 {
		if !decodeCappedJSONLimit(w, r, &body, pipelineMaxBodyBytes) {
			return
		}
	}
	bodyJSON, _ := json.Marshal(map[string]any{"inputs": body.Inputs})
	path, ok := s.pipelineServerPath(w, slug, "/dry_run")
	if !ok {
		return
	}
	s.proxyIPCJSON(w, r, http.MethodPost, path, "pipeline-dry-run", bodyJSON)
}

// slugifyForPipelines converts an agent-supplied name into a
// pipelines.slug. Mirrors the kebab-case rules in
// internal/pipeline/dsl.go (slugRE) so a slug accepted here passes
// the DSL validator on the other end.
func slugifyForPipelines(name string) string {
	var out []rune
	prevHyphen := true // true at start so leading punctuation drops
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z':
			out = append(out, r)
			prevHyphen = false
		case r >= '0' && r <= '9':
			out = append(out, r)
			prevHyphen = false
		case r == '-' || r == '_':
			out = append(out, r)
			prevHyphen = true
		case r == ' ' || r == '.' || r == '/' || r == ':':
			if !prevHyphen {
				out = append(out, '-')
				prevHyphen = true
			}
		default:
			// drop other punctuation
		}
	}
	// trim trailing hyphens
	for len(out) > 0 && (out[len(out)-1] == '-' || out[len(out)-1] == '_') {
		out = out[:len(out)-1]
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return string(out)
}

// ipcResponse is the result of an internal request via the IPC
// channel. We use a custom helper here (rather than reusing
// proxyIPCJSON) because handlePipelinesSave needs to inspect the
// test_run response body before forwarding to save — the public
// proxyIPCJSON streams the response straight to the client.
type ipcResponse struct {
	status int
	body   []byte
}

// ipcRequestJSON makes an internal API call and returns the raw
// response body + status. Mirrors proxyIPCJSON but does NOT write
// to the client — callers can inspect the response and choose
// whether to forward, retry, or fan-out to a follow-up call.
//
// 15-second timeout matches proxyIPCJSON; pipeline test runs that
// exceed it surface as "test_run forward: context deadline" to the
// agent, which is correct (the agent should split the pipeline).
func (s *Server) ipcRequestJSON(ctx context.Context, method, path string, body []byte) (*ipcResponse, error) {
	return s.ipcRequestJSONWithRun(ctx, method, path, body, "")
}

// ipcRequestJSONWithRun is ipcRequestJSON that also forwards the agent run
// token as the Authorization bearer, as the artifact tools do, when one is
// given.
func (s *Server) ipcRequestJSONWithRun(ctx context.Context, method, path string, body []byte, runToken string) (*ipcResponse, error) {
	if s.ipc == nil {
		return nil, fmt.Errorf("IPC not configured")
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(rctx, method, s.ipc.BaseURL+path, reqBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Internal-Token", s.ipc.Token)
	if runToken != "" {
		req.Header.Set("Authorization", "Bearer "+runToken)
	}
	if token := routineSourceToken(ctx); token != "" {
		req.Header.Set("X-Crewship-Run-Token", token)
	}

	resp, err := s.ipc.client(ipcClient).Do(req)
	if err != nil {
		return nil, fmt.Errorf("call: %w", err)
	}
	defer resp.Body.Close()

	// Bound the read: internal IPC payloads are small structured JSON;
	// 10 MiB is well above anything legitimate but caps a runaway peer.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	return &ipcResponse{status: resp.StatusCode, body: respBody}, nil
}
