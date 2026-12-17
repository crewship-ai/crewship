package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/skills"
)

type agentSkillSkillData struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	DisplayName *string `json:"display_name"`
	Description *string `json:"description"`
	Category    *string `json:"category"`
	Source      string  `json:"source"`
	Icon        *string `json:"icon"`
	Version     *string `json:"version"`
	// NeedsCredentials is the skill's credential_requirements. Never null.
	NeedsCredentials []string `json:"needs_credentials"`
}

type agentSkillResponse struct {
	ID      string              `json:"id"`
	AgentID string              `json:"agent_id"`
	SkillID string              `json:"skill_id"`
	Enabled bool                `json:"enabled"`
	Config  *string             `json:"config"`
	Skill   agentSkillSkillData `json:"skill"`
	// MissingCredentials names the skill's requirements this agent is not
	// delivered at run start (#3032). Never null.
	MissingCredentials []string `json:"missing_credentials"`
}

// ListSkills returns all skills assigned to the specified agent.
// GET /api/v1/agents/{agentId}/skills
func (h *AgentHandler) ListSkills(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())

	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "check agent exists", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT as2.id, as2.agent_id, as2.skill_id, as2.enabled, as2.config,
			s.id, s.name, s.slug, s.display_name, s.description,
			s.category, s.source, s.icon, s.version, COALESCE(s.credential_requirements, '[]')
		FROM agent_skills as2
		JOIN skills s ON s.id = as2.skill_id
		WHERE as2.agent_id = ?
	`, agentID)
	if err != nil {
		replyInternalError(w, h.logger, "list agent skills", err)
		return
	}
	defer rows.Close()

	var result []agentSkillResponse
	for rows.Next() {
		var s agentSkillResponse
		var enabled int
		var credReqs string
		if err := rows.Scan(&s.ID, &s.AgentID, &s.SkillID, &enabled, &s.Config,
			&s.Skill.ID, &s.Skill.Name, &s.Skill.Slug, &s.Skill.DisplayName,
			&s.Skill.Description, &s.Skill.Category, &s.Skill.Source,
			&s.Skill.Icon, &s.Skill.Version, &credReqs); err != nil {
			replyInternalError(w, h.logger, "scan agent skill", err)
			return
		}
		s.Enabled = enabled == 1
		s.Skill.NeedsCredentials = decodeCredentialRequirements(credReqs)
		s.MissingCredentials = []string{}
		result = append(result, s)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (agent skills)", err)
		return
	}
	// Give the connection back before the credential lookup below takes one:
	// holding both lets a pool's worth of these requests wait on each other.
	rows.Close()
	var has map[string]bool
	hasLoaded := false
	for i := range result {
		needs := result[i].Skill.NeedsCredentials
		if len(needs) == 0 {
			continue
		}
		if !hasLoaded {
			var lerr error
			if has, lerr = deliveredEnvVars(r, h.db, agentID); lerr != nil {
				h.logger.Warn("skill credential readiness", "agent_id", agentID, "error", lerr)
			}
			hasLoaded = true
		}
		if has != nil {
			result[i].MissingCredentials = missingFrom(needs, has)
		}
	}
	if result == nil {
		result = []agentSkillResponse{}
	}
	writeJSON(w, http.StatusOK, result)
}

type addAgentSkillRequest struct {
	SkillID string  `json:"skill_id"`
	Config  *string `json:"config"`
}

// AddSkill assigns a skill to an agent.
// POST /api/v1/agents/{agentId}/skills
func (h *AgentHandler) AddSkill(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "check agent exists", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	var req addAgentSkillRequest
	if err := readJSON(r, &req); err != nil || req.SkillID == "" {
		replyError(w, http.StatusBadRequest, "skill_id is required")
		return
	}
	// Only a skill this workspace can see may be given to its agent: the
	// agent would otherwise read another workspace's skill content at run
	// start.
	var visible int
	err = h.db.QueryRowContext(r.Context(),
		"SELECT 1 FROM skills s WHERE s.id = ? AND "+skills.VisibleSQL,
		append([]any{req.SkillID}, skills.VisibleArgs(workspaceID)...)...).Scan(&visible)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Skill not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "check skill visible", err)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	id := generateCUID()

	// Idempotent assign: if the skill is already on this agent, don't
	// fail the second call. Earlier behaviour returned 409 on every
	// retry, which broke "fan out --to-crew" for crews with one
	// already-installed agent and forced CLI users to special-case
	// network retries. Distinguish a UNIQUE-constraint hit (treat as
	// success, return existing id) from any other DB error (real
	// failure).
	_, err = h.db.ExecContext(r.Context(),
		"INSERT INTO agent_skills (id, agent_id, skill_id, config, enabled, created_at) VALUES (?, ?, ?, ?, 1, ?)",
		id, agentID, req.SkillID, req.Config, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			var existingID string
			if qErr := h.db.QueryRowContext(r.Context(),
				"SELECT id FROM agent_skills WHERE agent_id = ? AND skill_id = ?",
				agentID, req.SkillID).Scan(&existingID); qErr == nil {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"id":               existingID,
					"already_assigned": true,
				})
				return
			}
			// Lookup itself failed — fall through to the conflict path
			// rather than returning a misleading "ok".
		}
		h.logger.Error("add agent skill", "error", err)
		replyError(w, http.StatusConflict, "Skill already assigned to agent")
		return
	}

	user := UserFromContext(r.Context())
	var actorID string
	if user != nil {
		actorID = user.ID
	}
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: workspaceID,
		AgentID:     agentID,
		Type:        journal.EntrySkillAssigned,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorUser,
		ActorID:     actorID,
		Summary:     "skill assigned to agent",
		Payload: map[string]any{
			"skill_id": req.SkillID,
		},
	}); jerr != nil {
		h.logger.Warn("skill assigned journal emit failed", "error", jerr)
	}
	// WS broadcast lets the Skills page (and any open agent detail
	// drawer) refresh the installed-on chips without polling. Cheap
	// (no payload beyond ids) and consistent with how credential
	// changes already announce themselves elsewhere.
	h.broadcastAgentEvent("agent.skill_assigned", workspaceID, map[string]string{
		"agent_id": agentID,
		"skill_id": req.SkillID,
	})

	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// RemoveSkill unassigns a skill from an agent.
// DELETE /api/v1/agents/{agentId}/skills/{skillId}
func (h *AgentHandler) RemoveSkill(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	skillID := r.PathValue("skillId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	found, err := agentExists(r.Context(), h.db, agentID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "check agent exists", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}

	res, err := h.db.ExecContext(r.Context(),
		"DELETE FROM agent_skills WHERE agent_id = ? AND skill_id = ?",
		agentID, skillID)
	if err != nil {
		replyInternalError(w, h.logger, "remove agent skill", err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		replyError(w, http.StatusNotFound, "Skill not assigned to agent")
		return
	}

	user := UserFromContext(r.Context())
	var actorID string
	if user != nil {
		actorID = user.ID
	}
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: workspaceID,
		AgentID:     agentID,
		Type:        journal.EntrySkillUnassigned,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorUser,
		ActorID:     actorID,
		Summary:     "skill unassigned from agent",
		Payload: map[string]any{
			"skill_id": skillID,
		},
	}); jerr != nil {
		h.logger.Warn("skill unassigned journal emit failed", "error", jerr)
	}
	h.broadcastAgentEvent("agent.skill_unassigned", workspaceID, map[string]string{
		"agent_id": agentID,
		"skill_id": skillID,
	})

	w.WriteHeader(http.StatusNoContent)
}
