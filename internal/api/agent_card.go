package api

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"sort"
)

// Agent card (Chat v5 V3): what the chat's agent card shows in one read —
// the runtime and the version that last answered, the tools, a memory
// summary and the skills. Read-only. Every part is something a workspace
// member can already read on its own route (the agent, its runs, its
// resolved integrations, its memory inventory, its skills); this only puts
// them together and leaves out contents: no memory text, no tool
// configuration, no credential names.

type agentCardTool struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Scope       string `json:"scope"`
}

type agentCardSkill struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Slug        string `json:"slug"`
	Enabled     bool   `json:"enabled"`
}

type agentCardMemory struct {
	// State is available, empty or unavailable (storage not readable).
	State         string  `json:"state"`
	Count         int     `json:"count"`
	LastUpdatedAt *string `json:"last_updated_at"`
}

type agentCardResponse struct {
	AgentID  string `json:"agent_id"`
	Adapter  string `json:"adapter"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// RuntimeVersion is the CLI version the agent's last finished run
	// reported (null before any run reported one); RuntimeVersionAt is when.
	RuntimeVersion   *string          `json:"runtime_version"`
	RuntimeVersionAt *string          `json:"runtime_version_at"`
	ToolProfile      *string          `json:"tool_profile"`
	Tools            []agentCardTool  `json:"tools"`
	Memory           agentCardMemory  `json:"memory"`
	Skills           []agentCardSkill `json:"skills"`
}

// AgentCardHandler serves GET /api/v1/agents/{agentId}/card.
type AgentCardHandler struct {
	db           *sql.DB
	logger       *slog.Logger
	persona      *PersonaHandler
	integrations *IntegrationHandler
}

func NewAgentCardHandler(db *sql.DB, logger *slog.Logger, persona *PersonaHandler, integrations *IntegrationHandler) *AgentCardHandler {
	return &AgentCardHandler{db: db, logger: logger, persona: persona, integrations: integrations}
}

func (h *AgentCardHandler) Card(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(ctx)
	out := agentCardResponse{AgentID: agentID, Tools: []agentCardTool{}, Skills: []agentCardSkill{}}
	var crewID, toolProfile sql.NullString
	err := h.db.QueryRowContext(ctx, `SELECT COALESCE(cli_adapter,''), COALESCE(llm_model,''), COALESCE(llm_provider,''), tool_profile, crew_id
		FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, agentID, workspaceID).
		Scan(&out.Adapter, &out.Model, &out.Provider, &toolProfile, &crewID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "agent card: load agent", err)
		return
	}
	if toolProfile.Valid && toolProfile.String != "" {
		out.ToolProfile = &toolProfile.String
	}

	// The version the CLI reported on the agent's last finished run
	// (journal terminal metadata, as GET /runs reads it).
	var version, at sql.NullString
	err = h.db.QueryRowContext(ctx, `SELECT json_extract(payload, '$.metadata.cli_version'), ts FROM journal_entries
		WHERE agent_id = ? AND workspace_id = ? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')
		  AND COALESCE(json_extract(payload, '$.metadata.cli_version'), '') <> ''
		ORDER BY ts DESC LIMIT 1`, agentID, workspaceID).Scan(&version, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, h.logger, "agent card: runtime version", err)
		return
	}
	if version.Valid {
		out.RuntimeVersion, out.RuntimeVersionAt = &version.String, &at.String
	}

	if h.integrations != nil {
		resolved, err := h.integrations.resolveIntegrations(ctx, workspaceID, crewID, agentID)
		if err != nil {
			replyInternalError(w, h.logger, "agent card: tools", err)
			return
		}
		for _, s := range resolved {
			out.Tools = append(out.Tools, agentCardTool{Name: s.Name, DisplayName: s.DisplayName, Scope: s.Scope})
		}
		sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Name < out.Tools[j].Name })
	}

	rows, err := h.db.QueryContext(ctx, `SELECT s.name, COALESCE(s.display_name, s.name), COALESCE(s.slug, ''), as2.enabled
		FROM agent_skills as2 JOIN skills s ON s.id = as2.skill_id WHERE as2.agent_id = ? ORDER BY s.name`, agentID)
	if err != nil {
		replyInternalError(w, h.logger, "agent card: skills", err)
		return
	}
	for rows.Next() {
		var s agentCardSkill
		var enabled int
		if err := rows.Scan(&s.Name, &s.DisplayName, &s.Slug, &enabled); err != nil {
			_ = rows.Close()
			replyInternalError(w, h.logger, "agent card: skills", err)
			return
		}
		s.Enabled = enabled == 1
		out.Skills = append(out.Skills, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		replyInternalError(w, h.logger, "agent card: skills", err)
		return
	}
	if err := rows.Close(); err != nil {
		replyInternalError(w, h.logger, "agent card: skills", err)
		return
	}

	out.Memory = h.memorySummary(r, agentID)
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, out)
}

// memorySummary counts the agent's own memory documents (the agent scope of
// GET /agents/{id}/memory) and reports the newest change. No contents leave.
func (h *AgentCardHandler) memorySummary(r *http.Request, agentID string) agentCardMemory {
	m := agentCardMemory{State: "unavailable"}
	if h.persona == nil || h.persona.outputBasePath == "" {
		return m
	}
	paths, _, slug, _, _, err := h.persona.resolveAgentPaths(r, agentID)
	if err != nil || paths.AgentDir == "" {
		return m
	}
	docs, state := currentKnowledge(h.persona.outputBasePath, paths.AgentDir, "agent", "agent:"+slug+"/")
	m.State = state
	for _, d := range docs {
		m.Count++
		if d.UpdatedAt != "" && (m.LastUpdatedAt == nil || d.UpdatedAt > *m.LastUpdatedAt) {
			at := d.UpdatedAt
			m.LastUpdatedAt = &at
		}
	}
	return m
}
