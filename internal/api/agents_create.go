package api

// Agent creation handler — large enough on its own to deserve a file.
// Owns createAgentRequest type. Extracted from agents.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/avatarstyle"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
)

type createAgentRequest struct {
	SuggestedPrompts *string `json:"suggested_prompts"`
	AskForms         *string `json:"ask_forms"`
	Name             string  `json:"name"`
	Slug             string  `json:"slug"`
	CrewID           *string `json:"crew_id"`
	Description      *string `json:"description"`
	RoleTitle        *string `json:"role_title"`
	AgentRole        string  `json:"agent_role"`
	LeadMode         *string `json:"lead_mode"`
	CLIAdapter       string  `json:"cli_adapter"`
	LLMProvider      *string `json:"llm_provider"`
	LLMModel         *string `json:"llm_model"`
	// Deprecated: see agentResponse.SystemPrompt in agents.go — PR-Z
	// Z.3 / PR-E migrate this to the PERSONA.md memory tier. Accepted
	// in create requests for now; new clients should set PERSONA via
	// memory.write once F1 ships.
	SystemPrompt   *string `json:"system_prompt"`
	AvatarSeed     *string `json:"avatar_seed"`
	AvatarStyle    *string `json:"avatar_style"`
	TimeoutSeconds int     `json:"timeout_seconds"`
	ToolProfile    string  `json:"tool_profile"`
	MemoryEnabled  bool    `json:"memory_enabled"`
	// AssignCredentials asks for the matching workspace credentials the way
	// a template deploy assigns them. The New crew dialog sends it for the
	// agents it creates; the Create Agent dialog and a plain API call leave
	// it false and assign credentials by hand.
	AssignCredentials bool `json:"assign_credentials"`
}

// Create provisions a new agent in the workspace, optionally assigning it to a crew.
// POST /api/v1/agents

func (h *AgentHandler) Create(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	var req createAgentRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	var suggested, forms any
	if req.SuggestedPrompts != nil {
		var err error
		suggested, _, err = suggestedPromptsPatch(*req.SuggestedPrompts)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.AskForms != nil {
		var err error
		forms, _, err = askFormsPatch(*req.AskForms)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Patch M5: per-crew role elevation gate. The pre-M5 check was just
	// canRole(role, "create") which read the workspace role from
	// RoleFromContext — a workspace MEMBER promoted to MANAGER inside a
	// specific crew (via crew_members.role from Patch M1) would still
	// see 403 here because the elevation was data-layer only.
	//
	// Now: when the request includes a crew_id, compute the effective
	// role against THAT crew (max of workspace role + per-crew role)
	// and gate on it. When no crew_id is given, fall back to the
	// workspace role only — crewless agents stay workspace-admin
	// concerns. Same semantics as canEditAgent (Patch M3) which
	// already composed M1 + workspace role; M5 brings Create to
	// parity with Update/Delete.
	effective := role
	if req.CrewID != nil && *req.CrewID != "" {
		// Foreign-workspace guard, mirrors the crewExists check
		// agents_update.go already runs before touching crew_id: a
		// crew_id that doesn't belong to the caller's workspace must
		// be rejected here, before it's used for the per-crew RBAC
		// lookup below, the license check, the LEAD uniqueness query,
		// or the INSERT. Without this, CrewRoleFromDB's "" (caller
		// isn't a member of the crew's workspace) falls through to
		// the caller's own workspace role, canRole passes, and the
		// rest of the handler happily writes a row where workspace_id
		// (caller's) and crew_id (foreign) disagree.
		crewFound, existsErr := crewExists(r.Context(), h.db, *req.CrewID, workspaceID)
		if existsErr != nil {
			h.logger.Error("agent.create: crew exists check", "error", existsErr,
				"crew_id", *req.CrewID, "user_id", callerUserID)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if !crewFound {
			replyError(w, http.StatusBadRequest, "Invalid crew_id")
			return
		}

		crewRole, crewErr := CrewRoleFromDB(r.Context(), h.db, callerUserID, *req.CrewID)
		if crewErr != nil {
			h.logger.Error("agent.create: crew role lookup", "error", crewErr,
				"crew_id", *req.CrewID, "user_id", callerUserID)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		// CrewRoleFromDB returns "" when the user isn't a member of
		// the crew's workspace. Don't let that "" leak through and
		// outrank a real workspace role — fall back to workspace.
		if crewRole != "" {
			effective = crewRole
		}
	}
	if !canRole(effective, "create") {
		replyForbidden(w, h.logger, callerUserID, effective,
			"agent.create", "workspace:"+workspaceID)
		return
	}

	if req.Name == "" || len(req.Name) < agentNameMinLen || len(req.Name) > agentNameMaxLen {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("name must be %d-%d characters", agentNameMinLen, agentNameMaxLen))
		return
	}
	if req.Slug == "" || len(req.Slug) < agentSlugMinLen || len(req.Slug) > agentSlugMaxLen {
		replyError(w, http.StatusBadRequest, fmt.Sprintf("slug must be %d-%d characters", agentSlugMinLen, agentSlugMaxLen))
		return
	}
	// V-17: Validate slug format to prevent injection via container names / file paths
	if !validSlugFormat(req.Slug) {
		replyError(w, http.StatusBadRequest, "slug must contain only lowercase letters, numbers, and hyphens")
		return
	}

	if req.AgentRole == "" {
		req.AgentRole = "AGENT"
	}
	if !validAgentRoles[req.AgentRole] {
		replyError(w, http.StatusBadRequest, "agent_role must be AGENT or LEAD")
		return
	}

	// LEAD requires crew_id
	if req.AgentRole == "LEAD" && (req.CrewID == nil || *req.CrewID == "") {
		replyError(w, http.StatusBadRequest, "LEAD role requires crew_id")
		return
	}

	// License: check agent-per-crew limit
	if h.license != nil && req.CrewID != nil && *req.CrewID != "" {
		if err := h.license.CheckAgentLimit(r.Context(), h.db, *req.CrewID); err != nil {
			if license.IsLimitError(err) {
				replyError(w, http.StatusPaymentRequired, err.Error())
				return
			}
			replyInternalError(w, h.logger, "check agent limit", err)
			return
		}
	}

	// Max 1 LEAD per crew
	if req.AgentRole == "LEAD" && req.CrewID != nil {
		var existingLeadID string
		err := h.db.QueryRowContext(r.Context(),
			"SELECT id FROM agents WHERE crew_id = ? AND agent_role = 'LEAD' AND deleted_at IS NULL",
			*req.CrewID).Scan(&existingLeadID)
		if err == nil {
			replyErrorCode(w, http.StatusConflict, "Crew already has a lead agent", errCodeCrewLeadExists, "agent_role")
			return
		}
		if err != sql.ErrNoRows {
			replyInternalError(w, h.logger, "check existing lead", err)
			return
		}
	}

	// Validate lead_mode
	if req.LeadMode != nil && *req.LeadMode != "" {
		if !validLeadModes[*req.LeadMode] {
			replyError(w, http.StatusBadRequest, "lead_mode must be 'active' or 'passive'")
			return
		}
	}

	if req.CLIAdapter == "" {
		req.CLIAdapter = "CLAUDE_CODE"
	}
	if !validCLIAdapters[req.CLIAdapter] {
		replyError(w, http.StatusBadRequest, "cli_adapter must be CLAUDE_CODE, OPENCODE, CODEX_CLI, GEMINI_CLI, CURSOR_CLI, or FACTORY_DROID")
		return
	}
	if req.LLMProvider != nil && *req.LLMProvider != "" && !validLLMProviders[*req.LLMProvider] {
		replyError(w, http.StatusBadRequest, "llm_provider must be ANTHROPIC, OPENAI, GOOGLE, CURSOR, FACTORY, OLLAMA, OPENCODE, OPENCODE_GO, ZAI_CODING_PLAN, or AWS_BEDROCK")
		return
	}
	if req.LLMModel != nil {
		if err := validateLLMModelID(*req.LLMModel); err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.ToolProfile == "" {
		req.ToolProfile = "CODING"
	}
	if !validToolProfiles[req.ToolProfile] {
		replyError(w, http.StatusBadRequest, "tool_profile must be MINIMAL, CODING, or FULL")
		return
	}
	if req.AvatarStyle != nil && !avatarstyle.Valid(*req.AvatarStyle) {
		replyError(w, http.StatusBadRequest, avatarstyle.Problem(*req.AvatarStyle))
		return
	}
	// The web dialog always sends a seed; an agent created without one (CLI,
	// API) gets its slug. The style stays NULL unless chosen: NULL follows the
	// crew (#3051).
	req.AvatarSeed = avatarstyle.Seed(req.AvatarSeed, req.Slug)
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = 1800
	}

	var existingID string
	err := h.db.QueryRowContext(r.Context(),
		"SELECT id FROM agents WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL", workspaceID, req.Slug).Scan(&existingID)
	if err == nil {
		replyErrorCode(w, http.StatusConflict, agentSlugTakenMessage, errCodeAgentSlugTaken, "slug")
		return
	}
	if err != sql.ErrNoRows {
		replyInternalError(w, h.logger, "check agent slug", err)
		return
	}

	// A slug another agent of this crew used (deleted, renamed or moved away)
	// still names that agent's memory and output; taking it would inherit them.
	if req.CrewID != nil && *req.CrewID != "" {
		reserved, err := slugReservedFor(r.Context(), h.db, *req.CrewID, req.Slug, "")
		if err != nil {
			replyInternalError(w, h.logger, "check agent slug reservation", err)
			return
		}
		if reserved {
			replyErrorCode(w, http.StatusConflict, slugReservedMessage(req.Slug), errCodeAgentSlugReserved, "slug")
			return
		}
	}

	selection, ready := h.codex.prepare(w, r, workspaceID, derefStr(req.CrewID), req.CLIAdapter, req.ToolProfile)
	if !ready {
		return
	}

	// Free slug from soft-deleted agents so the UNIQUE constraint doesn't block re-creation.
	if err := freeDeletedAgentSlug(r.Context(), h.db, workspaceID, req.Slug); err != nil {
		h.logger.Warn("free deleted agent slug", "slug", req.Slug, "error", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	agentID := generateCUID()
	memEnabled := 0
	if req.MemoryEnabled {
		memEnabled = 1
	}

	// Default lead_mode for LEAD
	leadMode := req.LeadMode
	if req.AgentRole == "LEAD" && (leadMode == nil || *leadMode == "") {
		defaultMode := "active"
		leadMode = &defaultMode
	}

	// Patch M3: stamp created_by_user_id so the per-agent edit gate
	// can let a MANAGER edit agents they made without blanket rights
	// over peers' agents. NULL when called from a code path that
	// doesn't carry a user (legacy internal flows); the gate then
	// degrades to workspace-role-only for that agent.
	var createdByUserID sql.NullString
	if callerUserID != "" {
		createdByUserID = sql.NullString{String: callerUserID, Valid: true}
	}

	// The new agent's crew, role and tool profile are what it may reach: the
	// insert and its chained audit commit together.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin agent create", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if !selection.current(w, r, tx) {
		return
	}
	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO agents (id, crew_id, workspace_id, name, slug, description, role_title,
			agent_role, lead_mode, status, cli_adapter, llm_provider, llm_model, system_prompt_legacy,
			avatar_seed, avatar_style, timeout_seconds, tool_profile, memory_enabled,
			created_by_user_id, created_at, updated_at, suggested_prompts, ask_forms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'IDLE', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		agentID, req.CrewID, workspaceID, req.Name, req.Slug, req.Description, req.RoleTitle,
		req.AgentRole, leadMode, req.CLIAdapter, req.LLMProvider, req.LLMModel, req.SystemPrompt,
		req.AvatarSeed, req.AvatarStyle, req.TimeoutSeconds, req.ToolProfile, memEnabled,
		createdByUserID, now, now, suggested, forms)
	if err != nil {
		// A UNIQUE violation here is one of two concurrency races that
		// slipped past the check-then-act SELECTs above:
		//   - idx_agents_one_lead_per_crew (v110): a second LEAD raced
		//     into the same crew between our existing-lead SELECT and
		//     this INSERT.
		//   - the slug UNIQUE constraint: a duplicate slug landed between
		//     our slug SELECT and this INSERT.
		// Both are caller-correctable conflicts, not server faults —
		// surface 409 (matching workflow_templates_handler.go).
		if isUniqueConstraintErr(err) {
			replyAgentUniqueConflict(w, err)
			return
		}
		replyInternalError(w, h.logger, "insert agent", err)
		return
	}

	if err := bundled.AssignDefaultCraftSkill(r.Context(), tx, agentID); err != nil {
		replyInternalError(w, h.logger, "assign default Craft skill", err)
		return
	}

	// A persistent crew account rule materializes its payer/model at INSERT.
	// Return and provision the stored runner rather than stale request defaults.
	if err := tx.QueryRowContext(r.Context(), `SELECT cli_adapter,llm_provider,llm_model FROM agents WHERE id=? AND workspace_id=?`, agentID, workspaceID).Scan(&req.CLIAdapter, &req.LLMProvider, &req.LLMModel); err != nil {
		replyInternalError(w, h.logger, "read created agent model", err)
		return
	}
	if err := validateAssignedBedrockModel(r.Context(), tx, workspaceID, agentID); err != nil {
		if isBedrockPolicyError(err) {
			replyError(w, http.StatusBadRequest, err.Error())
		} else {
			replyInternalError(w, h.logger, "validate created Bedrock agent model", err)
		}
		return
	}
	current, err := agentPrivileges(r.Context(), tx, workspaceID, agentID)
	if err != nil {
		replyInternalError(w, h.logger, "read created agent privileges", err)
		return
	}
	notify, err := appendAgentAudit(r.Context(), tx, h.journal, workspaceID, callerUserID, "create", agentID, map[string]any{
		"name": req.Name, "slug": req.Slug, "cli_adapter": req.CLIAdapter, "current": current,
	})
	if err != nil {
		replyInternalError(w, h.logger, "audit agent create", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit agent create", err)
		return
	}
	if notify != nil {
		notify()
	}
	// The crew's image must be able to run this agent: rebuild it when it
	// was not verified for the adapter's CLI (agents_adapter_rebuild.go).
	if req.CrewID != nil && *req.CrewID != "" {
		h.ensureCrewImageHasAdapter(r.Context(), *req.CrewID, workspaceID, req.CLIAdapter)
	}

	// Assigning a credential by hand needs a workspace OWNER or ADMIN
	// (agent_credentials.go). The flag follows the same rule, so a crew
	// MANAGER cannot hand their agent credentials they could not assign
	// themselves; for them it is ignored and an admin assigns later.
	if req.AssignCredentials && canRole(role, "manage") {
		autoAssignCredentials(r.Context(), h.db, h.logger, h.journal, workspaceID, agentID, now)
	}

	// CLI/UI-created agents require explicit credential assignment per
	// CLAUDE.md policy ("Agents created via CLI/UI assign credentials
	// manually") unless they ask with assign_credentials, as the New crew
	// dialog does. The Create Agent dialog does NOT surface a follow-up
	// prompt after the 201 — it toasts, closes, and routes to the new
	// agent's canvas (create-agent-dialog.tsx submit handler). What flags
	// the gap instead is the agent overview's Credentials cell, which warns
	// when the agent has no credential of its own and none inherited from
	// its crew (agent-canvas-tabs/overview-tab.tsx); the CLI equivalent is
	// `crewship credential assign`. Auto-assign is reserved for
	// template, Captain, and internal-API flows (see autoAssignCredentials
	// callers in crew_templates.go, captain_tools_mutate.go, internal_status.go).

	writeJSON(w, http.StatusCreated, agentResponse{
		ID: agentID,
		// The insert leaves this to the column default.
		RestrictedExecutionProfile: "disabled",
		CrewID:                     req.CrewID,
		WorkspaceID:                workspaceID,
		Name:                       req.Name,
		Slug:                       req.Slug,
		Description:                req.Description,
		RoleTitle:                  req.RoleTitle,
		AgentRole:                  req.AgentRole,
		LeadMode:                   leadMode,
		Status:                     "IDLE",
		CLIAdapter:                 req.CLIAdapter,
		LLMProvider:                req.LLMProvider,
		LLMModel:                   req.LLMModel,
		SystemPrompt:               req.SystemPrompt,
		AvatarSeed:                 req.AvatarSeed,
		AvatarStyle:                req.AvatarStyle,
		TimeoutSeconds:             req.TimeoutSeconds,
		ToolProfile:                req.ToolProfile,
		MemoryEnabled:              req.MemoryEnabled,
		CreatedAt:                  now,
		UpdatedAt:                  now,
	})

	h.broadcastAgentEvent("agent.created", workspaceID, map[string]string{
		"id": agentID, "name": req.Name, "slug": req.Slug, "status": "IDLE",
	})
}

// Get returns a single agent by ID with full details including crew info and counts.
// GET /api/v1/agents/{agentId}

// slugReservedFor reports whether (crew, slug) is reserved for an agent other
// than agentID. Agent durable data is keyed by slug inside the crew, so a
// reserved slug would hand its previous holder's memory and output to whoever
// takes it. The agent_slug_reservations triggers enforce the same rule for
// every insert path; this check only turns it into a clear 409.
func slugReservedFor(ctx context.Context, db *sql.DB, crewID, slug, agentID string) (bool, error) {
	var holder string
	err := db.QueryRowContext(ctx, `SELECT agent_id FROM agent_slug_reservations WHERE crew_id = ? AND slug = ?`, crewID, slug).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return holder != agentID, nil
}

const agentSlugTakenMessage = "Agent slug already taken in this workspace"

// replyAgentUniqueConflict answers a UNIQUE violation that slipped past the
// check-then-act SELECTs on agent create or update with the same sentence and
// code the SELECT path gives: a second LEAD in the crew
// (idx_agents_one_lead_per_crew) or a slug taken in the workspace.
//
// SQLite names the columns of a violated UNIQUE index, not the index:
// "UNIQUE constraint failed: agents.crew_id" for the one-lead index, and
// "... agents.workspace_id, agents.slug" for the slug. The index name was
// matched before and never appeared, so a LEAD race read as a taken slug.
func replyAgentUniqueConflict(w http.ResponseWriter, err error) {
	if msg := err.Error(); strings.Contains(msg, "agents.crew_id") || strings.Contains(msg, "one_lead_per_crew") {
		replyErrorCode(w, http.StatusConflict, "Crew already has a lead agent", errCodeCrewLeadExists, "agent_role")
		return
	}
	replyErrorCode(w, http.StatusConflict, agentSlugTakenMessage, errCodeAgentSlugTaken, "slug")
}

func slugReservedMessage(slug string) string {
	return fmt.Sprintf("Slug %q was used by another agent in this crew, and that agent's memory and output are still stored under it. Choose a different slug.", slug)
}
