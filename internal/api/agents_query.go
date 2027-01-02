package api

// Agent read paths + Delete + Load — list, get, soft-delete, and the
// snapshot loader used by the agent canvas. Extracted from agents.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

func (h *AgentHandler) List(w http.ResponseWriter, r *http.Request) {
	if restrictedDirectory(h.db, w, r) {
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id is required")
		return
	}
	userID := ""
	if user := UserFromContext(r.Context()); user != nil {
		userID = user.ID
	}

	crewID := r.URL.Query().Get("crew_id")
	limit, offset := parsePagination(r, 100, 500)

	// The onboarding Guide lives in a crew of kind='setup'. GET /crews has
	// always hidden that crew (crews_query.go); this list did not hide its
	// agent, so every roster in the product — the chat column, the Agents
	// facet, the mention picker, routine reach — offered a "Crewship Guide"
	// nobody hired, and /chat opened on it because its seeded conversation
	// was the freshest. Hidden by default; `include_setup=1` is the explicit
	// opt-in for the one caller that means it (a deep link into the Guide's
	// own chat). Agents with no crew are not setup agents and stay.
	//
	// A subquery on the agent's crew rather than a predicate on the joined
	// crew row, so the same clause can sit in a COUNT that does not join and
	// the total and the page cannot disagree.
	setupWhere := " AND (a.crew_id IS NULL OR a.crew_id NOT IN (SELECT id FROM crews WHERE COALESCE(kind, '') = 'setup'))"
	if r.URL.Query().Get("include_setup") == "1" {
		setupWhere = ""
	}

	// Total before the window, same predicate as the page — search, crew
	// and the setup exclusion alike, so X-Total-Count cannot disagree with
	// the rows.
	searchSQL, searchArgs := listSearchClause(r, "a.name", "a.slug", "a.role_title")
	countQuery := `SELECT COUNT(*) FROM agents a WHERE a.workspace_id = ? AND a.deleted_at IS NULL` + searchSQL + setupWhere
	countArgs := append([]any{workspaceID}, searchArgs...)
	if crewID != "" {
		countQuery += " AND a.crew_id = ?"
		countArgs = append(countArgs, crewID)
	}
	total, err := countListRows(r.Context(), h.db, countQuery, countArgs...)
	if err != nil {
		replyInternalError(w, h.logger, "count agents", err)
		return
	}

	// Main query: no more per-row scalar COUNT subqueries. Those are batched
	// below in three GROUP BY queries keyed by agent_id so the cost is O(1)
	// extra round-trips instead of O(N) per-row scans.
	const listQuery = `
		SELECT a.id, a.crew_id, a.workspace_id, a.name, a.slug, a.description, a.role_title,
			a.agent_role, a.lead_mode, a.status, a.cli_adapter, a.llm_provider, a.llm_model,
			a.system_prompt_legacy, a.avatar_seed, a.avatar_style, a.avatar_svg_hash, a.timeout_seconds,
			a.tool_profile, a.memory_enabled, a.cli_tools,
			a.schedule_cron, a.schedule_prompt, a.schedule_enabled, a.schedule_last_run, a.schedule_next_run,
			(a.webhook_secret IS NOT NULL AND a.webhook_secret != ''),
			a.suggested_prompts,
			a.ask_forms,
			a.mcp_config_json,
			a.created_at, a.updated_at,
			a.created_by_user_id,
			c.name, c.slug, c.color, c.avatar_style,
			a.ephemeral, a.expires_at, a.expired_at, a.parent_lead_id, a.hire_reason, a.restricted_execution_profile
		FROM agents a
		LEFT JOIN crews c ON c.id = a.crew_id
		WHERE a.workspace_id = ? AND a.deleted_at IS NULL
	`

	var rows *sql.Rows

	// PR-D F5 order: live agents (expired_at IS NULL) come first;
	// ghosts (expired_at IS NOT NULL) fall to the end of the list.
	// Within each band we sort by COALESCE(expired_at, created_at)
	// DESC so:
	//
	//   * live agents are ordered by creation recency (matches the
	//     pre-F5 behaviour for callers that don't have ghosts yet),
	//   * ghosts are ordered by *when they ghosted* (recency of
	//     death) — operators rehiring will go for the most recent
	//     ghost first; a 3-month-old ghost shouldn't out-rank
	//     yesterday's because it was created earlier.
	//
	// a.id DESC remains the unique tiebreaker so LIMIT/OFFSET
	// windows on second-precision created_at can't drop/duplicate
	// rows on busy workspaces.
	const orderBy = ` ORDER BY
		CASE WHEN a.expired_at IS NULL THEN 0 ELSE 1 END,
		COALESCE(a.expired_at, a.created_at) DESC,
		a.id DESC
		LIMIT ? OFFSET ?`
	pageArgs := append([]any{workspaceID}, searchArgs...)
	if crewID != "" {
		rows, err = h.db.QueryContext(r.Context(),
			listQuery+searchSQL+setupWhere+" AND a.crew_id = ?"+orderBy,
			append(pageArgs, crewID, limit, offset)...)
	} else {
		rows, err = h.db.QueryContext(r.Context(),
			listQuery+searchSQL+setupWhere+orderBy,
			append(pageArgs, limit, offset)...)
	}

	if err != nil {
		replyInternalError(w, h.logger, "list agents", err)
		return
	}
	defer rows.Close()

	result := make([]agentResponse, 0, capacityHint(limit))
	for rows.Next() {
		var a agentResponse
		var memEnabled, schedEnabled, ephemeral, whSecretSet int
		var crewName, crewSlug, crewColor, crewAvatarStyle *string
		var createdByUserID sql.NullString
		var avatarSVGHash sql.NullString
		if err := rows.Scan(&a.ID, &a.CrewID, &a.WorkspaceID, &a.Name, &a.Slug,
			&a.Description, &a.RoleTitle, &a.AgentRole, &a.LeadMode, &a.Status, &a.CLIAdapter,
			&a.LLMProvider, &a.LLMModel, &a.SystemPrompt, &a.AvatarSeed, &a.AvatarStyle,
			&avatarSVGHash,
			&a.TimeoutSeconds, &a.ToolProfile, &memEnabled, &a.CLITools,
			&a.ScheduleCron, &a.SchedulePrompt, &schedEnabled, &a.ScheduleLastRun, &a.ScheduleNextRun,
			&whSecretSet,
			&a.SuggestedPrompts,
			&a.AskForms,
			&a.MCPConfigJSON,
			&a.CreatedAt, &a.UpdatedAt,
			&createdByUserID,
			&crewName, &crewSlug, &crewColor, &crewAvatarStyle,
			&ephemeral, &a.ExpiresAt, &a.ExpiredAt, &a.ParentLeadID, &a.HireReason, &a.RestrictedExecutionProfile); err != nil {
			replyInternalError(w, h.logger, "scan agent", err)
			return
		}
		a.MemoryEnabled = memEnabled == 1
		a.ScheduleEnabled = schedEnabled == 1
		secretSet := whSecretSet == 1
		a.WebhookSecretSet = &secretSet
		a.AvatarURL = agentAvatarURL(a.ID, avatarSVGHash.String, workspaceID)
		if createdByUserID.Valid {
			a.CreatedByUserID = createdByUserID.String
		}
		a.Ephemeral = ephemeral == 1
		if crewName != nil {
			a.Crew = &agentCrewInfo{Name: *crewName, Slug: *crewSlug, Color: crewColor, AvatarStyle: crewAvatarStyle}
		}
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (agents)", err)
		return
	}

	// Batch-load the three count buckets in one round-trip each.
	if len(result) > 0 {
		ids := make([]string, len(result))
		for i, a := range result {
			ids[i] = a.ID
		}
		byID := make(map[string]*agentResponse, len(result))
		for i := range result {
			byID[result[i].ID] = &result[i]
		}

		// loadCounts returns an error so the handler can fail the whole
		// request when a batch query fails. The old "log and continue"
		// shape masked query/schema regressions: a broken GROUP BY would
		// still return HTTP 200 with zeroed _count fields, and the UI
		// would quietly show "0 skills" for every agent until someone
		// eventually noticed. Failing loud is the same behavior the
		// original single-query List handler had.
		loadCounts := func(bucket, query string, assign func(*agentResponse, int), extraArgs ...any) error {
			counts, err := batchCountByAgentID(r.Context(), h.db, query, ids, extraArgs...)
			if err != nil {
				return fmt.Errorf("%s batch count: %w", bucket, err)
			}
			for id, n := range counts {
				if a, ok := byID[id]; ok {
					assign(a, n)
				}
			}
			return nil
		}

		for _, step := range []struct {
			bucket string
			query  string
			assign func(*agentResponse, int)
			args   []any
		}{
			{"skills",
				`SELECT agent_id, COUNT(*) FROM agent_skills WHERE agent_id IN (%s) GROUP BY agent_id`,
				func(a *agentResponse, n int) { a.Count.Skills = n }, nil},
			{"credentials",
				`SELECT agent_id, COUNT(*) FROM agent_credentials WHERE agent_id IN (%s) GROUP BY agent_id`,
				func(a *agentResponse, n int) { a.Count.Credentials = n }, nil},
			{"chats",
				`SELECT c.agent_id, COUNT(*) FROM chats c WHERE c.agent_id IN (%s) AND (` + chataudience.OversightVisibleSQL + `) GROUP BY c.agent_id`,
				func(a *agentResponse, n int) { a.Count.Chats = n }, chataudience.Args(userID)},
		} {
			if err := loadCounts(step.bucket, step.query, step.assign, step.args...); err != nil {
				h.logger.Error("batch count", "bucket", step.bucket, "error", err)
				replyError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
		}
	}

	shares, err := chatFileShareCrews(r, h.db)
	if err != nil {
		replyInternalError(w, h.logger, "check who may share files with a crew", err)
		return
	}
	for i := range result {
		can := shares(result[i].CrewID)
		result[i].CurrentUserCanShareFiles = &can
	}

	// mcp_config_json values only for OWNER / ADMIN (integration_secrets.go).
	for i := range result {
		result[i].MCPConfigJSON = redactMCPConfigBlob(RoleFromContext(r.Context()), result[i].MCPConfigJSON)
	}
	writeListMeta(w, total, limit, offset)
	writeJSON(w, http.StatusOK, result)
}

// batchCountByAgentID lives in agents_loaders.go — agent-specific
// batch helper kept out of the handler file.

func (h *AgentHandler) Get(w http.ResponseWriter, r *http.Request) {
	if restrictedDirectory(h.db, w, r) {
		return
	}
	agentID := r.PathValue("agentId")
	if agentID == "" {
		replyError(w, http.StatusBadRequest, "agentId is required")
		return
	}

	workspaceID := WorkspaceIDFromContext(r.Context())
	userID := ""
	if user := UserFromContext(r.Context()); user != nil {
		userID = user.ID
	}

	var a agentResponse
	var memEnabled, schedEnabled, whRequireTS, whSecretSet int
	var crewName, crewSlug, crewColor, crewAvatarStyle *string
	var createdByUserID sql.NullString
	var avatarSVGHash sql.NullString
	var ephemeral int
	err := h.db.QueryRowContext(r.Context(), `
		SELECT a.id, a.crew_id, a.workspace_id, a.name, a.slug, a.description, a.role_title,
			a.agent_role, a.lead_mode, a.status, a.cli_adapter, a.llm_provider, a.llm_model,
			a.system_prompt_legacy, a.avatar_seed, a.avatar_style, a.avatar_svg_hash, a.timeout_seconds,
			a.tool_profile, a.memory_enabled, a.cli_tools,
			a.schedule_cron, a.schedule_prompt, a.schedule_enabled, a.schedule_last_run, a.schedule_next_run,
			a.webhook_require_timestamp,
			(a.webhook_secret IS NOT NULL AND a.webhook_secret != ''),
			a.suggested_prompts,
			a.ask_forms,
			a.mcp_config_json,
			a.created_at, a.updated_at,
			a.created_by_user_id,
			c.name, c.slug, c.color, c.avatar_style,
			(SELECT COUNT(*) FROM agent_skills WHERE agent_id = a.id),
			(SELECT COUNT(*) FROM agent_credentials WHERE agent_id = a.id),
			(SELECT COUNT(*) FROM chats c WHERE c.agent_id = a.id AND (`+chataudience.OversightVisibleSQL+`)),
			a.ephemeral, a.expires_at, a.expired_at, a.parent_lead_id, a.hire_reason, a.restricted_execution_profile
		FROM agents a
		LEFT JOIN crews c ON c.id = a.crew_id
		WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL
	`, userID, userID, userID, agentID, workspaceID).Scan(&a.ID, &a.CrewID, &a.WorkspaceID, &a.Name, &a.Slug,
		&a.Description, &a.RoleTitle, &a.AgentRole, &a.LeadMode, &a.Status, &a.CLIAdapter,
		&a.LLMProvider, &a.LLMModel, &a.SystemPrompt, &a.AvatarSeed, &a.AvatarStyle,
		&avatarSVGHash,
		&a.TimeoutSeconds, &a.ToolProfile, &memEnabled, &a.CLITools,
		&a.ScheduleCron, &a.SchedulePrompt, &schedEnabled, &a.ScheduleLastRun, &a.ScheduleNextRun,
		&whRequireTS,
		&whSecretSet,
		&a.SuggestedPrompts,
		&a.AskForms,
		&a.MCPConfigJSON,
		&a.CreatedAt, &a.UpdatedAt,
		&createdByUserID,
		&crewName, &crewSlug, &crewColor, &crewAvatarStyle,
		&a.Count.Skills, &a.Count.Credentials, &a.Count.Chats,
		&ephemeral, &a.ExpiresAt, &a.ExpiredAt, &a.ParentLeadID, &a.HireReason, &a.RestrictedExecutionProfile)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Agent not found")
			return
		}
		replyInternalError(w, h.logger, "get agent", err)
		return
	}
	a.MemoryEnabled = memEnabled == 1
	a.ScheduleEnabled = schedEnabled == 1
	a.WebhookRequireTimestamp = whRequireTS == 1
	a.AvatarURL = agentAvatarURL(a.ID, avatarSVGHash.String, workspaceID)
	secretSet := whSecretSet == 1
	a.WebhookSecretSet = &secretSet
	if createdByUserID.Valid {
		a.CreatedByUserID = createdByUserID.String
	}
	a.Ephemeral = ephemeral == 1
	if crewName != nil {
		a.Crew = &agentCrewInfo{Name: *crewName, Slug: *crewSlug, Color: crewColor, AvatarStyle: crewAvatarStyle}
	}
	llmProvider := ""
	if a.LLMProvider != nil {
		llmProvider = *a.LLMProvider
	}
	if a.ScheduleCron != nil && *a.ScheduleCron != "" {
		a.ScheduleArtifactAccess, a.ScheduleStoppedReason = h.vouchedArtifactAccess(r, workspaceID, a.ID, readAgentScheduleAuthor)
	}
	if secretSet {
		a.WebhookArtifactAccess, a.WebhookStoppedReason = h.vouchedArtifactAccess(r, workspaceID, a.ID, readWebhookKeyIssuer)
	}
	a.PaysWith = loadAgentPaysWith(r.Context(), h.db, h.logger, a.ID, a.CLIAdapter, llmProvider)
	// Readiness is an advisory summary next to the agent, not the agent
	// itself: a failure to compute it omits the field (the dedicated
	// /credential-readiness endpoint still reports the error).
	if readiness, err := resolveAgentCredentialReadiness(r, h.db, workspaceID, a.ID); err != nil {
		h.logger.Warn("resolve agent credential readiness", "agent_id", a.ID, "error", err)
	} else {
		a.CredentialReadiness = readiness
	}

	shares, err := chatFileShareCrews(r, h.db)
	if err != nil {
		replyInternalError(w, h.logger, "check who may share files with a crew", err)
		return
	}
	can := shares(a.CrewID)
	a.CurrentUserCanShareFiles = &can

	a.HumanInboxEnabled = h.agentInboxEnabled != nil && h.agentInboxEnabled(workspaceID)
	a.MCPConfigJSON = redactMCPConfigBlob(RoleFromContext(r.Context()), a.MCPConfigJSON)
	writeJSON(w, http.StatusOK, a)
}

// Update modifies agent properties such as name, role, model, system prompt, and schedule.
// PATCH /api/v1/agents/{agentId}

func (h *AgentHandler) Delete(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Patch M3: agent delete uses the same per-agent owner gate as
	// update. OWNER/ADMIN delete anything; MANAGER deletes agents
	// they created OR agents in crews where they hold per-crew
	// ADMIN/OWNER. Pre-M3 the gate was canRole(manage) — workspace
	// ADMIN/OWNER only — which prevented MANAGER from cleaning up
	// their own throwaway agents.
	ok, err := canEditAgent(r.Context(), h.db, callerUserID, role, agentID)
	if err != nil {
		h.logger.Error("agent delete gate query failed", "agent_id", agentID, "error", err)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !ok {
		replyForbidden(w, h.logger, callerUserID, role,
			"agent.delete", "agent:"+agentID)
		return
	}

	if agentDeleteBeforeTx != nil {
		agentDeleteBeforeTx()
	}
	// Deleting removes the agent from its crew with every privilege it held:
	// the soft delete and its chained audit (with those privileges, MCP
	// configuration redacted) commit together.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin agent delete", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// The gate above read outside the writer lock. Re-decide it on the
	// transaction, against the caller's membership and the agent's crew and
	// creator as they stand now, so a concurrent demotion or move cannot let
	// a delete through on a stale answer.
	if ok, err := agentDeleteAllowedIn(r.Context(), tx, callerUserID, role, workspaceID, agentID); err != nil {
		replyInternalError(w, h.logger, "re-check agent delete authority", err)
		return
	} else if !ok {
		replyForbidden(w, h.logger, callerUserID, role, "agent.delete", "agent:"+agentID)
		return
	}
	previous, err := agentPrivileges(r.Context(), tx, workspaceID, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "read agent privileges", err)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(r.Context(),
		"UPDATE agents SET deleted_at = ? WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		now, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "delete agent", err)
		return
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	// The agent's explicit credential grants go with it, in this transaction
	// and audited per credential (#5529). Left behind they kept counting in
	// `credential list` and nothing could remove them: every agent lookup
	// answers "agent not found" for a tombstoned agent.
	revokedGrants, err := revokeDeletedAgentCredentialGrantsTx(r.Context(), tx, workspaceID,
		agentGrantScopeAgent, agentID, grantRevokeReasonAgentDeleted, clientIP(r))
	if err != nil {
		replyInternalError(w, h.logger, "revoke deleted agent credential grants", err)
		return
	}
	auditMeta := map[string]any{"previous": previous}
	if len(revokedGrants) > 0 {
		auditMeta["revoked_credential_grants"] = revokedGrants
	}
	notify, err := appendAgentAudit(r.Context(), tx, h.journal, workspaceID, callerUserID, "delete", agentID, auditMeta)
	if err != nil {
		replyInternalError(w, h.logger, "audit agent delete", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit agent delete", err)
		return
	}
	if notify != nil {
		notify()
	}

	// deleted_at is committed, so every entry point and the creation gate
	// already refuse new runs. Stop the runs already alive — this agent's
	// only; its crew runtime and other agents keep running.
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "runs": h.stopDeletedAgentRuns(r.Context(), agentID)})

	h.broadcastAgentEvent("agent.deleted", workspaceID, map[string]string{"id": agentID})
}

// Load handles GET /api/v1/agent-load — per-agent workload metrics.

func (h *AgentHandler) Load(w http.ResponseWriter, r *http.Request) {
	wsID := WorkspaceIDFromContext(r.Context())

	type agentLoadEntry struct {
		AgentID         string `json:"agent_id"`
		AgentName       string `json:"agent_name"`
		AgentSlug       string `json:"agent_slug"`
		AgentStatus     string `json:"agent_status"`
		ActiveTasks     int    `json:"active_tasks"`
		PendingTasks    int    `json:"pending_tasks"`
		CompletedToday  int    `json:"completed_today"`
		TokensUsedToday int    `json:"tokens_used_today"`
		TokenBudget     int    `json:"token_budget"`
	}

	cutoff := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	// Only join tasks that are currently active/pending OR were completed/failed in the 24h window.
	// This avoids scanning the full mission_tasks history for every agent.
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT
			a.id, a.name, a.slug, a.status,
			COALESCE(SUM(CASE WHEN mt.status = 'IN_PROGRESS' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN mt.status IN ('PENDING', 'BLOCKED') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN mt.status = 'COMPLETED' AND mt.completed_at >= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(COALESCE(mt.tokens_used, mt.token_count, 0)), 0),
			COALESCE(SUM(CASE WHEN mt.status IN ('IN_PROGRESS', 'PENDING', 'BLOCKED') THEN COALESCE(mt.token_budget, 0) ELSE 0 END), 0)
		FROM agents a
		LEFT JOIN mission_tasks mt ON mt.assigned_agent_id = a.id
			AND (mt.status IN ('IN_PROGRESS', 'PENDING', 'BLOCKED') OR mt.completed_at >= ?)
		WHERE a.workspace_id = ? AND a.deleted_at IS NULL
		GROUP BY a.id, a.name, a.slug, a.status
		ORDER BY 5 DESC, 6 DESC`,
		cutoff, cutoff, wsID)
	if err != nil {
		replyInternalError(w, h.logger, "agent load query", err)
		return
	}
	defer rows.Close()

	var result []agentLoadEntry
	for rows.Next() {
		var e agentLoadEntry
		if err := rows.Scan(&e.AgentID, &e.AgentName, &e.AgentSlug, &e.AgentStatus,
			&e.ActiveTasks, &e.PendingTasks, &e.CompletedToday,
			&e.TokensUsedToday, &e.TokenBudget); err != nil {
			replyInternalError(w, h.logger, "scan agent load", err)
			return
		}
		result = append(result, e)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (agent load)", err)
		return
	}

	if result == nil {
		result = []agentLoadEntry{}
	}
	writeJSON(w, http.StatusOK, result)
}

// agentRunsOutcome is the runs part of an agent DELETE response. "none": no
// live run; "stopped": every live run confirmed gone; "pending": at least one
// could not be confirmed yet and the server keeps retrying in the background.
type agentRunsOutcome struct {
	State   string `json:"state" yaml:"state"`
	Stopped int    `json:"stopped" yaml:"stopped"`
	Pending int    `json:"pending" yaml:"pending"`
	Error   string `json:"error,omitempty" yaml:"error,omitempty"`
}

func (h *AgentHandler) stopDeletedAgentRuns(ctx context.Context, agentID string) agentRunsOutcome {
	if h.runStopper == nil {
		return agentRunsOutcome{State: "pending", Error: "runtime stop is handled by the server's background pass"}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	stopped, pending, err := h.runStopper(ctx, agentID)
	out := agentRunsOutcome{Stopped: stopped, Pending: pending}
	switch {
	case pending > 0:
		out.State = "pending"
	case stopped > 0:
		out.State = "stopped"
	default:
		out.State = "none"
	}
	if err != nil {
		h.logger.Warn("deleted agent runs not all confirmed stopped", "agent_id", agentID, "error", err)
		out.Error = "not every run could be confirmed stopped; retrying in the background"
	}
	return out
}

// agentDeleteBeforeTx lets a test interleave a concurrent writer between the
// request's first authorization read and its writer transaction.
var agentDeleteBeforeTx func()

// agentDeleteAllowedIn re-runs the per-agent edit gate on tx. The role is the
// lower of the request's role (which may already be capped, e.g. by a token)
// and the caller's current workspace membership.
func agentDeleteAllowedIn(ctx context.Context, tx *sql.Tx, userID, requestRole, workspaceID, agentID string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	var member string
	err := tx.QueryRowContext(ctx, `SELECT m.role FROM workspace_members m JOIN users u ON u.id = m.user_id
		WHERE m.user_id = ? AND m.workspace_id = ? AND u.suspended_at IS NULL`, userID, workspaceID).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	role := requestRole
	if roleRank[member] < roleRank[role] {
		role = member
	}
	return canEditAgentIn(ctx, tx, userID, role, agentID)
}
