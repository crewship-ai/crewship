package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/costvis"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// ProxyHandler proxies requests from the UI to the crewshipd sidecar over the Unix socket.
type ProxyHandler struct {
	db     *sql.DB
	logger *slog.Logger
	client *http.Client
	// restrictedRuns is the router's restricted run registry; the restricted
	// history reads its run state from it. Nil in handler-only tests.
	restrictedRuns *restrictedRunRegistry
	// storagePath is the storage root chat attachment blobs live under
	// (<root>/attachments/<workspace>/…). Empty means no storage provider was
	// wired: chat uploads then fail with a 503 rather than falling back to
	// the agent's output tree.
	storagePath string
	// chatDocumentExport writes a chat file's saved native document (Word) as
	// its file for the download (chat_attachment_current.go). Nil: such a
	// version cannot be downloaded and says so.
	chatDocumentExport chatDocumentExporter
	// sheetFile says whether the formula results of a chat file opened as a
	// Sheet can be used (chat_attachment_sheet.go).
	sheetFile chatSheetFile
}

// SetStoragePath points the chat attachment surface at the storage root.
func (h *ProxyHandler) SetStoragePath(p string) { h.storagePath = p }

// NewProxyHandler creates a ProxyHandler that communicates with the sidecar via the given Unix socket path.
func NewProxyHandler(db *sql.DB, logger *slog.Logger, socketPath string) *ProxyHandler {
	return &ProxyHandler{
		db:     db,
		logger: logger,
		client: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return net.Dial("unix", socketPath)
				},
			},
		},
	}
}

func (h *ProxyHandler) ipcGet(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://crewshipd"+path, nil)
	if err != nil {
		return nil, err
	}
	return h.client.Do(req)
}

func (h *ProxyHandler) ipcPost(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://crewshipd"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return h.client.Do(req)
}

func (h *ProxyHandler) ipcPut(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "PUT", "http://crewshipd"+path, body)
	if err != nil {
		return nil, err
	}
	return h.client.Do(req)
}

func (h *ProxyHandler) ipcDelete(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "DELETE", "http://crewshipd"+path, nil)
	if err != nil {
		return nil, err
	}
	return h.client.Do(req)
}

func (h *ProxyHandler) proxyJSON(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		h.logger.Debug("proxy JSON stream error", "error", err)
	}
}

// CrewshipdHealth checks the health of the crewshipd sidecar process.
func (h *ProxyHandler) CrewshipdHealth(w http.ResponseWriter, r *http.Request) {
	resp, err := h.ipcGet(r.Context(), "/health")
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unreachable"})
		return
	}
	h.proxyJSON(w, resp)
}

const agentLogsForbidden = "Only owners and admins can read agent logs, because they can repeat private conversations."

// AgentDebug returns debug information for a running agent (container state, process info).
func (h *ProxyHandler) AgentDebug(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var agentName, slug, cliAdapter, status, crewID sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		"SELECT name, slug, cli_adapter, status, crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		agentID, workspaceID).Scan(&agentName, &slug, &cliAdapter, &status, &crewID)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Agent not found")
			return
		}
		replyInternalError(w, h.logger, "get agent for debug", err)
		return
	}

	debug := map[string]interface{}{
		"agent": map[string]interface{}{
			"id": agentID, "name": agentName.String,
			"cli_adapter": cliAdapter.String, "db_status": status.String,
		},
		"crewshipd_reachable": false,
	}

	if resp, err := h.ipcGet(r.Context(), "/debug/info"); err == nil {
		defer resp.Body.Close()
		var data map[string]interface{}
		if json.NewDecoder(resp.Body).Decode(&data) == nil {
			debug["crewshipd"] = data
			debug["crewshipd_reachable"] = true
		}
	}

	if resp, err := h.ipcGet(r.Context(), fmt.Sprintf("/agents/%s/status", url.PathEscape(agentID))); err == nil {
		defer resp.Body.Close()
		var data interface{}
		if json.NewDecoder(resp.Body).Decode(&data) == nil {
			debug["runtime"] = data
		}
	} else {
		debug["runtime"] = map[string]string{"status": "unreachable"}
	}

	if resp, err := h.ipcGet(r.Context(), fmt.Sprintf("/debug/logs?limit=200&agent_id=%s", url.QueryEscape(agentID))); err == nil {
		defer resp.Body.Close()
		var data map[string]interface{}
		if json.NewDecoder(resp.Body).Decode(&data) == nil {
			debug["service_logs"] = data["logs"]
		}
	} else {
		debug["service_logs"] = []interface{}{}
	}

	if crewID.Valid {
		// The log is stored under the agent's slug, as AgentLogs reads it.
		path := fmt.Sprintf("/agents/%s/logs?crew_id=%s&limit=50", url.PathEscape(slug.String), url.QueryEscape(crewID.String))
		if resp, err := h.ipcGet(r.Context(), path); err == nil {
			defer resp.Body.Close()
			var data map[string]interface{}
			if json.NewDecoder(resp.Body).Decode(&data) == nil {
				debug["agent_logs"] = data["logs"]
			}
		}
	} else {
		debug["agent_logs"] = []interface{}{}
	}

	if !h.allowPrivateArtifactDiagnostics(w, r, agentID, workspaceID) {
		return
	}
	writeJSON(w, http.StatusOK, debug)
}

// AgentFiles lists files in an agent's working directory via the sidecar.

func (h *ProxyHandler) AgentLogs(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())

	// Audit M13: agent logs are sensitive (may contain prompts,
	// partial responses, secrets that escaped lookout.Redact). A line does
	// not name its conversation, so it cannot be shown to the readers of that
	// conversation alone, nor can such a read be recorded for each of them. The
	// same rule as AgentDebug, which returns the same lines.
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, agentLogsForbidden)
		return
	}

	limitInt, offsetInt := parsePagination(r, 100, 500)

	var crewID sql.NullString
	var slug string
	err := h.db.QueryRowContext(r.Context(),
		"SELECT crew_id, slug FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		agentID, workspaceID).Scan(&crewID, &slug)
	if err != nil {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if !crewID.Valid {
		writeJSON(w, http.StatusOK, []interface{}{})
		return
	}

	path := fmt.Sprintf("/agents/%s/logs?crew_id=%s&limit=%d", url.PathEscape(slug), url.QueryEscape(crewID.String), limitInt)
	// Only a caller that asked for an offset pages from the beginning of the
	// log; the others get its newest lines.
	if r.URL.Query().Get("offset") != "" {
		path += "&offset=" + strconv.Itoa(offsetInt)
	}
	resp, err := h.ipcGet(r.Context(), path)
	if err != nil {
		writeJSON(w, http.StatusOK, []interface{}{})
		return
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	decoded := json.NewDecoder(resp.Body).Decode(&data) == nil
	if !h.allowPrivateArtifactDiagnostics(w, r, agentID, workspaceID) {
		return
	}
	if decoded {
		if logs, ok := data["logs"]; ok {
			writeJSON(w, http.StatusOK, logs)
			return
		}
	}
	writeJSON(w, http.StatusOK, []interface{}{})
}

// AgentStop reports STOPPED only after the daemon confirms the agent is not
// running: outcome "stopped" (it ended something), "stopped_command_may_finish"
// (so it did, but a command the agent had started goes on) or "already_stopped" (it
// established nothing was running, #2879). A refusal is 502 with a stable code.
func (h *ProxyHandler) AgentStop(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "agent exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	resp, err := h.ipcPost(r.Context(), fmt.Sprintf("/agents/%s/stop", url.PathEscape(agentID)), nil)
	if err != nil {
		replyAgentStopRefusal(w, orchestrator.AgentStopCodeRuntimeUnavailable)
		return
	}
	defer resp.Body.Close()
	var confirmed struct {
		AgentID string `json:"agent_id"`
		Status  string `json:"status"`
		Outcome string `json:"outcome"`
		Code    string `json:"code"`
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4097))
	decodeErr := json.Unmarshal(body, &confirmed)
	if resp.StatusCode != http.StatusOK {
		// Only the daemon's own codes are forwarded as such; anything else may
		// mean a live process.
		code := orchestrator.AgentStopCodeNotConfirmed
		if decodeErr == nil {
			switch confirmed.Code {
			case orchestrator.AgentStopCodeRuntimeUnavailable, orchestrator.AgentStopCodeRefused, orchestrator.AgentStopCodeUnsupported:
				code = confirmed.Code
			}
		}
		replyAgentStopRefusal(w, code)
		return
	}
	// A daemon predating #2879 omits outcome; its 200 always meant stopped.
	if confirmed.Outcome == "" {
		confirmed.Outcome = string(orchestrator.AgentStopStopped)
	}
	knownOutcome := false
	switch orchestrator.AgentStopOutcome(confirmed.Outcome) {
	case orchestrator.AgentStopStopped, orchestrator.AgentStopCommandMayFinish, orchestrator.AgentStopAlreadyStopped:
		knownOutcome = true
	}
	if readErr != nil || len(body) > 4096 || decodeErr != nil || confirmed.AgentID != agentID || confirmed.Status != "stopped" || !knownOutcome {
		replyAgentStopRefusal(w, orchestrator.AgentStopCodeNotConfirmed)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	res, err := h.db.ExecContext(r.Context(),
		"UPDATE agents SET status = 'STOPPED', updated_at = ? WHERE id = ? AND workspace_id = ?",
		now, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "update agent status to STOPPED", err)
		return
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"id": agentID, "status": "STOPPED", "outcome": confirmed.Outcome})
}

// replyAgentStopRefusal is AgentStop's 502: the agent may still be running.
// code is one of the orchestrator.AgentStopCode* values.
func replyAgentStopRefusal(w http.ResponseWriter, code string) {
	msg := "runtime stop not confirmed"
	if code == orchestrator.AgentStopCodeRuntimeUnavailable {
		msg = "runtime stop unavailable"
	}
	if code == orchestrator.AgentStopCodeRefused || code == orchestrator.AgentStopCodeUnsupported {
		msg = "runtime stop refused"
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg, "code": code})
}

// ChatMessages returns the conversation message history for a chat session.
func (h *ProxyHandler) ChatMessages(w http.ResponseWriter, r *http.Request) {
	chatID := r.PathValue("chatId")
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	// Audit #495 follow-up: read-tier gate. The existing workspace_member
	// lookup tests *membership* but not *role* -- canRole(role, "read")
	// fails closed on empty / unmapped role.
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	allowed, err := chataudience.CanOversee(r.Context(), h.db, chatID, user.ID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "check chat audience", err)
		return
	}
	if !allowed {
		replyError(w, http.StatusNotFound, "Chat not found")
		return
	}

	if restrictedChatHistory(h.db, h.restrictedRuns, w, r) {
		return
	}

	if r.URL.Query().Has("projection") {
		h.chatSourceMessages(w, r)
		return
	}

	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	path := fmt.Sprintf("/chats/%s/messages?offset=%d&limit=%d", url.PathEscape(chatID), offset, limit)
	// Chat v5: versions=1 also returns replaced answers, flagged superseded;
	// versions=superseded returns only those. Without it (older clients) they
	// stay hidden.
	switch r.URL.Query().Get("versions") {
	case "1":
		path += "&versions=1"
	case "superseded":
		path += "&versions=superseded"
	}
	resp, err := h.ipcGet(r.Context(), path)
	if err != nil {
		replyHistoryUnavailable(w, h.logger, http.StatusBadGateway, chatID, err)
		return
	}
	defer resp.Body.Close()
	// Have the answer before asking again: one that breaks off was not read.
	page, rest, err := chatPage(r.Context(), resp)
	if err != nil {
		h.logger.Error("read chat history", "error", err, "chat_id", chatID)
		replyError(w, http.StatusBadGateway, "Failed to fetch messages")
		return
	}
	// The IPC read may outlive the initial authorization. Recheck the current
	// artifact-context seal and require the record of an overseeing read before
	// any transcript bytes are released to this human. An error has none.
	if resp.StatusCode == http.StatusOK {
		allowed, err = chataudience.ReadConversation(r.Context(), h.db, chatID, user.ID, WorkspaceIDFromContext(r.Context()), chataudience.SurfaceMessages, false)
	} else {
		allowed, err = chataudience.CanOversee(r.Context(), h.db, chatID, user.ID, WorkspaceIDFromContext(r.Context()))
	}
	if err != nil {
		replyInternalError(w, h.logger, "authorize private conversation output", err)
		return
	}
	if !allowed {
		replyError(w, http.StatusNotFound, "Chat not found")
		return
	}
	if resp.StatusCode == http.StatusOK {
		var incomplete bool
		if err := h.db.QueryRowContext(r.Context(), `SELECT EXISTS (
			SELECT 1 FROM chat_run_audits WHERE chat_id = ? AND status IN ('incomplete', 'staged')
		)`, chatID).Scan(&incomplete); err != nil {
			h.logger.Debug("read chat audit status", "error", err)
		} else if incomplete {
			w.Header().Set("X-Crewship-Chat-Audit-Incomplete", "true")
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(page)
	if _, err := io.Copy(w, rest); err != nil {
		h.logger.Debug("chat history broke off", "error", err, "chat_id", chatID)
	}
}

// chatHeadBytes is how much of a conversation is read before the read is recorded.
// Nearly every conversation fits, and then one that breaks off leaves no record. It
// limits only that beginning, not the memory the whole request takes.
const chatHeadBytes = 1 << 20

// chatPage reads the beginning of the answer about a chat and returns what is left
// of a long one, which is passed on as it comes. Message metadata carries the run's
// total_cost_usd / model_usage (#3590), so for people who may not read costs the
// whole answer is read, those fields are removed, and a body that is not JSON is
// refused rather than passed on.
func chatPage(ctx context.Context, resp *http.Response) ([]byte, io.Reader, error) {
	if canReadCosts(ctx) {
		head, err := io.ReadAll(io.LimitReader(resp.Body, chatHeadBytes))
		return head, resp.Body, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, nil, err
	}
	raw, err = costvis.RedactJSON(raw)
	return raw, http.NoBody, err
}

// AgentContainerFiles lists files inside the agent's running container.

func (h *ProxyHandler) AgentGitLog(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit #495 follow-up: read-tier gate matches the AgentFiles trio.
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	var slug, crewID sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		"SELECT slug, crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		agentID, workspaceID).Scan(&slug, &crewID)
	if err != nil || !crewID.Valid {
		replyError(w, http.StatusNotFound, "Agent not found or not assigned to a crew")
		return
	}
	if !requireCrewReach(w, r, h.db, crewID.String) {
		return
	}

	ipcPath := fmt.Sprintf("/crews/%s/git-log", url.PathEscape(crewID.String))
	if slug.Valid {
		ipcPath += "?agent_slug=" + url.QueryEscape(slug.String)
	}
	resp, err := h.ipcGet(r.Context(), ipcPath)
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to fetch git log")
		return
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	if json.NewDecoder(resp.Body).Decode(&data) == nil {
		if commits, ok := data["commits"]; ok {
			writeJSON(w, http.StatusOK, commits)
			return
		}
	}
	writeJSON(w, http.StatusOK, []interface{}{})
}

// CrewGitDiff proxies the crew container's base-branch git diff to the
// dashboard's Changes tab. Crew-scoped (the diff is the whole crew
// workspace's change set) — GET /api/v1/crews/{crewId}/git-diff.
func (h *ProxyHandler) CrewGitDiff(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Confirm the crew exists in this workspace before reaching into its
	// container — masks cross-tenant probes as 404.
	var exists int
	err := h.db.QueryRowContext(r.Context(),
		"SELECT 1 FROM crews WHERE id = ? AND workspace_id = ?", crewID, workspaceID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to resolve crew")
		return
	}
	// The diff carries the crew's file contents: members only, like its files.
	if !requireCrewReach(w, r, h.db, crewID) {
		return
	}

	ipcPath := fmt.Sprintf("/crews/%s/git-diff", url.PathEscape(crewID))
	if slug := r.URL.Query().Get("agent_slug"); slug != "" {
		ipcPath += "?agent_slug=" + url.QueryEscape(slug)
	}
	resp, err := h.ipcGet(r.Context(), ipcPath)
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to compute diff")
		return
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	if json.NewDecoder(resp.Body).Decode(&data) != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false})
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// RunGitDiff resolves a pipeline run to its crew and returns that crew
// container's base-branch diff — the change set the run produced. Powers
// the Activity dock's Changes tab.
// GET /api/v1/workspaces/{workspaceId}/pipeline-runs/{runId}/changes.
//
// Crew resolution: the run's invoking_crew_id, falling back to the
// pipeline's author_crew_id. A run with no resolvable crew (e.g. a
// workspace-level pipeline) degrades to is_repo:false rather than erroring.
func (h *ProxyHandler) RunGitDiff(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if readable, err := chataudience.CanReadRoutineRun(r.Context(), h.db, workspaceID, runID, runViewer(r)); err != nil {
		h.logger.Error("run audience", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Failed to resolve run")
		return
	} else if !readable {
		replyError(w, http.StatusForbidden, runWithheldText)
		return
	}

	var crewID sql.NullString
	err := h.db.QueryRowContext(r.Context(), `
		SELECT COALESCE(NULLIF(pr.invoking_crew_id, ''), p.author_crew_id)
		FROM pipeline_runs pr
		LEFT JOIN pipelines p ON pr.pipeline_id = p.id AND p.workspace_id = pr.workspace_id
		WHERE pr.id = ? AND pr.workspace_id = ?`, runID, workspaceID).Scan(&crewID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Run not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to resolve run")
		return
	}
	if !crewID.Valid || crewID.String == "" {
		// No crew bound to this run — nothing to diff against a container.
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false})
		return
	}

	// SECURITY: re-validate the resolved crew belongs to THIS workspace
	// before reaching into its container. author_crew_id is just a column
	// value and is never re-checked otherwise — a cross-workspace reference
	// (template copy / migration bug) would otherwise leak a foreign crew's
	// diff. The IPC handler resolves the crew by id only, so this is the sole
	// tenant guard.
	var ck int
	if cerr := h.db.QueryRowContext(r.Context(),
		"SELECT 1 FROM crews WHERE id = ? AND workspace_id = ?", crewID.String, workspaceID).Scan(&ck); cerr != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false})
		return
	}
	// The diff carries the crew's file contents: only people who reach the
	// crew may read it, like its own diff and the run's files.
	reach, err := callerReachesCrew(r, h.db, crewID.String)
	if err != nil {
		h.logger.Error("run changes: crew access", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Failed to check crew access")
		return
	}
	if !reach {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false})
		return
	}

	resp, err := h.ipcGet(r.Context(), fmt.Sprintf("/crews/%s/git-diff", url.PathEscape(crewID.String)))
	if err != nil {
		replyError(w, http.StatusBadGateway, "Failed to compute diff")
		return
	}
	defer resp.Body.Close()

	var data map[string]interface{}
	if json.NewDecoder(resp.Body).Decode(&data) != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false})
		return
	}
	if err := chataudience.RecordRunReads(r.Context(), h.db, workspaceID, runViewer(r), []string{runID}); err != nil {
		h.logger.Error("record reading runs", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Failed to resolve run")
		return
	}
	writeJSON(w, http.StatusOK, data)
}
