package api

// Agent update handler — applies field-level patches with role-based
// guards, schedule rebinding, and crew/role transition validation.
// Extracted from agents.go.

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/avatarstyle"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/scheduler"
	"github.com/crewship-ai/crewship/internal/triggerauthor"
)

func (h *AgentHandler) Update(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Patch M3: per-agent owner gate. OWNER/ADMIN edit anything;
	// MANAGER edits agents they created OR agents inside crews
	// where they hold ADMIN/OWNER role override (per-crew elevation
	// from Patch M1). MEMBER/VIEWER refused.
	ok, err := canEditAgent(r.Context(), h.db, callerUserID, role, agentID)
	if err != nil {
		h.logger.Error("agent edit gate query failed", "agent_id", agentID, "error", err)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !ok {
		replyForbidden(w, h.logger, callerUserID, role,
			"agent.update", "agent:"+agentID)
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

	var body map[string]interface{}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	// null clears the style; a string must be one the web app can draw.
	if s, ok := body["avatar_style"].(string); ok && !avatarstyle.Valid(s) {
		replyError(w, http.StatusBadRequest, avatarstyle.Problem(s))
		return
	}

	allowed := map[string]string{
		"name": "name", "slug": "slug", "description": "description",
		"role_title": "role_title", "agent_role": "agent_role",
		"lead_mode":   "lead_mode",
		"cli_adapter": "cli_adapter", "llm_provider": "llm_provider",
		"llm_model": "llm_model", "system_prompt": "system_prompt_legacy",
		"avatar_seed": "avatar_seed", "avatar_style": "avatar_style",
		"timeout_seconds": "timeout_seconds", "tool_profile": "tool_profile",
		"memory_enabled": "memory_enabled", "cli_tools": "cli_tools", "crew_id": "crew_id",
		"schedule_cron": "schedule_cron", "schedule_prompt": "schedule_prompt",
		"schedule_enabled":          "schedule_enabled",
		"mcp_config_json":           "mcp_config_json",
		"webhook_require_timestamp": "webhook_require_timestamp",
		"suggested_prompts":         "suggested_prompts",
		"ask_forms":                 "ask_forms",
	}

	// Validate slug format if being updated
	if slugVal, ok := body["slug"]; ok {
		if slugStr, ok := slugVal.(string); ok {
			if slugStr == "" || len(slugStr) < 2 || len(slugStr) > 50 {
				replyError(w, http.StatusBadRequest, "slug must be 2-50 characters")
				return
			}
			if !validSlugFormat(slugStr) {
				replyError(w, http.StatusBadRequest, "slug must contain only lowercase letters, numbers, underscores, and hyphens")
				return
			}
		}
	}

	// Renaming or moving onto a slug another agent of the target crew used
	// would hand this agent that agent's memory and output.
	_, slugChange := body["slug"]
	_, crewChange := body["crew_id"]
	if slugChange || crewChange {
		var curSlug string
		var curCrew sql.NullString
		if err := h.db.QueryRowContext(r.Context(),
			"SELECT slug, crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
			agentID, workspaceID).Scan(&curSlug, &curCrew); err == nil {
			newSlug, newCrew := curSlug, curCrew.String
			if v, ok := body["slug"].(string); ok {
				newSlug = v
			}
			if crewChange {
				newCrew, _ = body["crew_id"].(string)
			}
			if newCrew != "" && (newSlug != curSlug || newCrew != curCrew.String) {
				reserved, err := slugReservedFor(r.Context(), h.db, newCrew, newSlug, agentID)
				if err != nil {
					replyInternalError(w, h.logger, "check agent slug reservation", err)
					return
				}
				if reserved {
					replyErrorCode(w, http.StatusConflict, slugReservedMessage(newSlug), errCodeAgentSlugReserved, "slug")
					return
				}
			}
			// A rename onto a slug a live agent of this workspace holds used
			// to reach the UPDATE and fail its UNIQUE constraint as a 500.
			if newSlug != curSlug {
				var other string
				err := h.db.QueryRowContext(r.Context(),
					"SELECT id FROM agents WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL AND id != ?",
					workspaceID, newSlug, agentID).Scan(&other)
				if err == nil {
					replyErrorCode(w, http.StatusConflict, agentSlugTakenMessage, errCodeAgentSlugTaken, "slug")
					return
				}
				if err != sql.ErrNoRows {
					replyInternalError(w, h.logger, "check agent slug", err)
					return
				}
				// Same as create: a soft-deleted agent's slug must not block it.
				if err := freeDeletedAgentSlug(r.Context(), h.db, workspaceID, newSlug); err != nil {
					h.logger.Warn("free deleted agent slug", "slug", newSlug, "error", err)
				}
			}
		}
	}

	// Validate agent_role if being updated
	if roleVal, ok := body["agent_role"]; ok {
		roleStr, _ := roleVal.(string)
		if !validAgentRoles[roleStr] {
			replyError(w, http.StatusBadRequest, "agent_role must be AGENT or LEAD")
			return
		}

	}

	// Validate lead_mode if being updated. The presence of the key
	// alone is treated as a write intent — empty / non-string values
	// are rejected so a PATCH cannot persist a blank value via the
	// fall-through default.
	if modeVal, ok := body["lead_mode"]; ok {
		modeStr, isStr := modeVal.(string)
		if !isStr || !validLeadModes[modeStr] {
			replyError(w, http.StatusBadRequest, "lead_mode must be 'active' or 'passive'")
			return
		}
	}

	// Validate cli_adapter / llm_provider / tool_profile when present in the
	// update body. These are required enum columns — the create path rejects
	// empty/null, and an update that sends "" or null would silently clear
	// the column to a value the runtime dispatch can't handle (getAdapter
	// would fall back to a minimal `claude --print` for an empty
	// cli_adapter, etc.). Reject:
	//   - non-string types (numbers, objects, arrays, bool)
	//   - explicit nil  (key present, value json null)
	//   - empty string  (would blank a required column)
	//   - any string outside the validated enum set
	// The `ok` from the map lookup means "key present in body" — if the
	// caller wants to leave the column untouched they simply omit the key.
	if v, ok := body["cli_adapter"]; ok {
		s, isStr := v.(string)
		if !isStr || s == "" {
			replyError(w, http.StatusBadRequest, "cli_adapter must be CLAUDE_CODE, OPENCODE, CODEX_CLI, GEMINI_CLI, CURSOR_CLI, or FACTORY_DROID")
			return
		}
		if !validCLIAdapters[s] {
			replyError(w, http.StatusBadRequest, "cli_adapter must be CLAUDE_CODE, OPENCODE, CODEX_CLI, GEMINI_CLI, CURSOR_CLI, or FACTORY_DROID")
			return
		}
	}
	if v, ok := body["llm_provider"]; ok {
		s, isStr := v.(string)
		if !isStr || s == "" {
			replyError(w, http.StatusBadRequest, "llm_provider must be ANTHROPIC, OPENAI, GOOGLE, CURSOR, FACTORY, OLLAMA, OPENCODE, OPENCODE_GO, ZAI_CODING_PLAN, or AWS_BEDROCK")
			return
		}
		if !validLLMProviders[s] {
			replyError(w, http.StatusBadRequest, "llm_provider must be ANTHROPIC, OPENAI, GOOGLE, CURSOR, FACTORY, OLLAMA, OPENCODE, OPENCODE_GO, ZAI_CODING_PLAN, or AWS_BEDROCK")
			return
		}
	}
	if v, ok := body["tool_profile"]; ok {
		s, isStr := v.(string)
		if !isStr || s == "" {
			replyError(w, http.StatusBadRequest, "tool_profile must be MINIMAL, CODING, or FULL")
			return
		}
		if !validToolProfiles[s] {
			replyError(w, http.StatusBadRequest, "tool_profile must be MINIMAL, CODING, or FULL")
			return
		}
	}

	// llm_model is checked for shape, not for membership in a catalog. A
	// model released after the last catalog refresh, or a private deployment
	// name, must be usable by typing it in; whether the account can actually
	// run it is the runner's answer at first use, not ours (#5376).
	if modelVal, ok := body["llm_model"]; ok && modelVal != nil {
		modelStr, isStr := modelVal.(string)
		if !isStr {
			replyError(w, http.StatusBadRequest, "llm_model must be a string")
			return
		}
		if err := validateLLMModelID(modelStr); err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Validate crew_id if being updated. crew_id is a relational field —
	// without this check a PATCH could reassign an agent into a crew that
	// belongs to ANOTHER workspace (cross-tenant IDOR), since the update
	// builder applies it verbatim. Mirror the credentials_mutate.go
	// pattern: a present non-empty crew_id must exist in the CALLER's
	// workspace. An explicit empty string (detach from crew) is allowed;
	// null and non-string values are rejected (use "" to detach) so the
	// builder can never NULL-out crew_id and orphan the agent.
	if crewVal, ok := body["crew_id"]; ok {
		crewStr, isStr := crewVal.(string)
		if !isStr {
			replyError(w, http.StatusBadRequest, "Invalid crew_id")
			return
		}
		if crewStr != "" {
			crewFound, err := crewExists(r.Context(), h.db, crewStr, workspaceID)
			if err != nil {
				h.logger.Error("check crew exists for agent update", "crew_id", crewStr, "error", err)
				replyError(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if !crewFound {
				replyError(w, http.StatusBadRequest, "Invalid crew_id")
				return
			}
		}
	}

	// The rest of mcp_config_json is checked with the write, below.
	mcpConfig, setsMCPConfig := body["mcp_config_json"].(string)
	if body["mcp_config_json"] != nil && !setsMCPConfig {
		replyError(w, http.StatusBadRequest, "mcp_config_json must be a string")
		return
	}

	// Validate and canonicalise suggested_prompts before anything is written.
	// The stored form is LF-separated, trimmed and blank-line-free, and an
	// emptied textarea becomes NULL — see agents_suggested_prompts.go. The
	// error text names the offending prompt by position: a list of eight
	// short strings is not something "invalid input" helps anyone fix.
	suggestedPrompts, hasSuggestedPrompts := interface{}(nil), false
	if v, ok := body["suggested_prompts"]; ok {
		val, _, err := suggestedPromptsPatch(v)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		suggestedPrompts, hasSuggestedPrompts = val, true
	}

	// Same treatment for ask_forms, one step stricter: the value is a JSON
	// document, so it is parsed, fully validated and re-encoded canonically
	// before anything is written (internal/askforms). A template naming a
	// field that does not exist is refused HERE — while the author is still
	// authoring — rather than surprising a user mid-send (PRD §7 rule 1).
	askForms, hasAskForms := interface{}(nil), false
	if v, ok := body["ask_forms"]; ok {
		val, _, err := askFormsPatch(v)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		askForms, hasAskForms = val, true
	}

	ub := newUpdate()
	for jsonKey, col := range allowed {
		if val, ok := body[jsonKey]; ok {
			if col == "mcp_config_json" && setsMCPConfig {
				continue
			}
			if col == "suggested_prompts" && hasSuggestedPrompts {
				val = suggestedPrompts
			}
			if col == "ask_forms" && hasAskForms {
				val = askForms
			}
			if col == "memory_enabled" || col == "schedule_enabled" || col == "webhook_require_timestamp" {
				if b, ok := val.(bool); ok {
					if b {
						val = 1
					} else {
						val = 0
					}
				}
			}
			// "" detaches the agent from its crew (see the crew_id check
			// above). Stored as NULL: an empty string is not a crew, and the
			// foreign key refuses it.
			if col == "crew_id" && val == "" {
				val = nil
			}
			ub.Set(col, val)
		}
	}
	_, hasCron := body["schedule_cron"]
	_, hasEnabled := body["schedule_enabled"]
	promoteToLead := body["agent_role"] == "LEAD"

	// The stored avatar (#1297) is a render of (avatar_seed, avatar_style).
	// Repointing either one makes those bytes depict something the agent is
	// no longer configured to look like, so drop them and let the client
	// re-derive and back-fill.
	//
	// This compares VALUES, not key presence. The agent settings page sends
	// avatar_seed and avatar_style on every save whether or not the user
	// touched them (settings-page-client.tsx populates both from the loaded
	// agent and resubmits them verbatim), so a presence check would discard
	// the stored render every time somebody renamed an agent or changed its
	// model — quietly defeating the whole feature, since the client would
	// then re-render under whatever generator version happens to be
	// installed.
	changed, err := agentAvatarInputsChanged(r.Context(), h.db, agentID, workspaceID, body)
	if err != nil {
		replyInternalError(w, h.logger, "compare agent avatar inputs", err)
		return
	}
	if changed {
		ub.Set("avatar_svg", nil)
		ub.Set("avatar_svg_hash", nil)
	}

	if ub.Empty() && !setsMCPConfig {
		replyError(w, http.StatusBadRequest, "No fields to update")
		return
	}

	// The update, any lead demotion it causes and its chained audit are one
	// writer transaction (BEGIN IMMEDIATE): privileges are read as they are
	// immediately before and after the write, and an audit failure rolls the
	// change back. A schedule PATCH also needs the lock: two partial PATCHes
	// must not compute a due cursor against one another's stale
	// configuration, and the overdue sweep sees either the old whole row or
	// the new whole row, never an enabled schedule paired with the previous
	// due identity.
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		replyInternalError(w, h.logger, "begin agent update", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	previous, err := agentPrivileges(r.Context(), tx, workspaceID, agentID)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "read agent privileges", err)
		return
	}
	// Snapshot the two fields the rebuild hook compares, before the UPDATE.
	var beforeCrewID, beforeAdapter string
	{
		var c, a sql.NullString
		err := tx.QueryRowContext(r.Context(),
			"SELECT crew_id, cli_adapter FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
			agentID, workspaceID).Scan(&c, &a)
		if err != nil {
			replyInternalError(w, h.logger, "read agent crew", err)
			return
		}
		beforeCrewID, beforeAdapter = c.String, a.String
	}
	// Checked against the crew the agent ends up in.
	if setsMCPConfig {
		crewID, moves := body["crew_id"].(string)
		if !moves {
			crewID = beforeCrewID
		}
		stored, status, err := prepareMCPConfigWrite(r.Context(), tx, role, workspaceID, crewID, mcpConfig)
		if err != nil {
			replyMCPConfigWriteError(w, h.logger, status, err)
			return
		}
		body["mcp_config_json"] = stored
		ub.Set("mcp_config_json", stored)
	}
	_, hasPrompt := body["schedule_prompt"]
	if hasCron || hasPrompt {
		// Whoever saves when it runs or what it asks vouches for all of it.
		// Only turning it on or off changes nobody, as for routines.
		user, member, at, err := agentScheduleAuthorColumns(r, tx, workspaceID)
		if err != nil {
			replyInternalError(w, h.logger, "record agent schedule author", err)
			return
		}
		ub.Set("schedule_set_by_user_id", user)
		ub.Set("schedule_set_by_member_id", member)
		ub.Set("schedule_set_at", at)
	}
	if hasCron || hasEnabled {
		var storedCron, storedNext sql.NullString
		var storedEnabled int
		if err := tx.QueryRowContext(r.Context(),
			`SELECT schedule_cron, schedule_enabled, schedule_next_run FROM agents WHERE id=? AND workspace_id=?`,
			agentID, workspaceID).Scan(&storedCron, &storedEnabled, &storedNext); err != nil {
			replyInternalError(w, h.logger, "read agent schedule for update", err)
			return
		}
		cronExpr := storedCron.String
		if hasCron {
			switch v := body["schedule_cron"].(type) {
			case string:
				cronExpr = v
			case nil:
				cronExpr = ""
			default:
				replyError(w, http.StatusBadRequest, "schedule_cron must be a cron expression or null")
				return
			}
		}
		enabled := storedEnabled == 1
		if hasEnabled {
			v, ok := body["schedule_enabled"].(bool)
			if !ok {
				replyError(w, http.StatusBadRequest, "schedule_enabled must be a boolean")
				return
			}
			enabled = v
		}
		if !enabled || cronExpr == "" {
			ub.Set("schedule_next_run", nil)
		} else {
			next, err := scheduler.NextOccurrence(cronExpr, time.Now())
			if err != nil {
				replyError(w, http.StatusBadRequest, "Invalid schedule_cron: "+err.Error())
				return
			}
			// A repeated PATCH is not a new occurrence. Keep a due cursor
			// that durable acceptance has not yet advanced. Only a changed
			// plan, a disabled->enabled transition, or a missing cursor
			// establishes a new future identity.
			if storedEnabled != 1 || storedCron.String != cronExpr || !storedNext.Valid || storedNext.String == "" {
				ub.Set("schedule_next_run", next.UTC().Format(time.RFC3339))
			}
		}
	}
	var demoted []string
	if promoteToLead {
		var crewID sql.NullString
		if newCrew, changingCrew := body["crew_id"].(string); changingCrew {
			crewID = sql.NullString{String: newCrew, Valid: newCrew != ""}
		} else {
			if err := tx.QueryRowContext(r.Context(),
				"SELECT crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
				agentID, workspaceID).Scan(&crewID); err != nil {
				replyInternalError(w, h.logger, "query agent crew_id for promotion", err)
				return
			}
		}
		if !crewID.Valid || crewID.String == "" {
			replyError(w, http.StatusBadRequest, "LEAD role requires crew_id")
			return
		}
		// Taking the role from another agent is a change of that agent.
		var lead string
		err := tx.QueryRowContext(r.Context(),
			"SELECT id FROM agents WHERE crew_id = ? AND workspace_id = ? AND agent_role = 'LEAD' AND deleted_at IS NULL AND id != ? LIMIT 1",
			crewID.String, workspaceID, agentID).Scan(&lead)
		if err == nil {
			ok, err := canEditAgentIn(r.Context(), tx, callerUserID, role, lead)
			if err != nil {
				replyInternalError(w, h.logger, "check edit of existing lead", err)
				return
			}
			if !ok {
				replyForbidden(w, h.logger, callerUserID, role, "agent.update", "agent:"+lead)
				return
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			replyInternalError(w, h.logger, "load existing lead", err)
			return
		}
		// The demoted lead loses its role in this same change; the audit
		// names it so the role move is visible from both sides.
		rows, err := tx.QueryContext(r.Context(),
			"UPDATE agents SET agent_role = 'AGENT' WHERE crew_id = ? AND workspace_id = ? AND agent_role = 'LEAD' AND deleted_at IS NULL AND id != ? RETURNING id",
			crewID.String, workspaceID, agentID)
		if err == nil {
			for rows.Next() {
				var id string
				if err = rows.Scan(&id); err != nil {
					break
				}
				demoted = append(demoted, id)
			}
			err = errors.Join(err, rows.Err(), rows.Close())
		}
		if err != nil {
			replyInternalError(w, h.logger, "demote existing lead", err)
			return
		}
	}
	query, args := ub.Build("agents", "id = ? AND workspace_id = ? AND deleted_at IS NULL", agentID, workspaceID)
	if _, err := tx.ExecContext(r.Context(), query, args...); err != nil {
		if isUniqueConstraintErr(err) {
			replyAgentUniqueConflict(w, err)
			return
		}
		replyInternalError(w, h.logger, "update agent", err)
		return
	}
	// Crew triggers materialize defaults. Reapply explicitly supplied model
	// fields so validation sees the caller's intent, including an invalid ID.
	for _, field := range []string{"llm_model", "llm_provider", "cli_adapter"} {
		if value, provided := body[field]; provided {
			if _, err := tx.ExecContext(r.Context(), "UPDATE agents SET "+field+"=? WHERE id=? AND workspace_id=?", value, agentID, workspaceID); err != nil {
				replyInternalError(w, h.logger, "apply explicit model fields", err)
				return
			}
		}
	}
	_, providerChange := body["llm_provider"]
	_, adapterChange := body["cli_adapter"]
	_, modelChange := body["llm_model"]
	var validationErr error
	if modelChange || providerChange || adapterChange {
		validationErr = validateBedrockAgentModel(r.Context(), tx, workspaceID, agentID)
	} else if crewChange {
		// A move can attach the new crew's account: the agent's own Bedrock
		// model must be one that account permits.
		validationErr = validateAssignedBedrockModel(r.Context(), tx, workspaceID, agentID)
	}
	if validationErr != nil {
		if isBedrockPolicyError(validationErr) {
			replyError(w, http.StatusBadRequest, validationErr.Error())
		} else {
			replyInternalError(w, h.logger, "validate Bedrock agent model", validationErr)
		}
		return
	}
	if _, changed := body["llm_model"]; changed {
		// Model choice and account provenance are independent.
		if _, err := tx.ExecContext(r.Context(), `UPDATE credential_bindings SET bedrock_model_overridden=1 WHERE workspace_id=? AND agent_id=? AND scope='AGENT' AND slot='AWS_BEARER_TOKEN_BEDROCK'`, workspaceID, agentID); err != nil {
			replyInternalError(w, h.logger, "record individual model override", err)
			return
		}
	}

	if hasCron || hasPrompt {
		// The author vouches for the agent as it is now, with this change in.
		setup, err := pipeline.AgentSetup(r.Context(), tx, workspaceID, agentID)
		if err == nil {
			_, err = tx.ExecContext(r.Context(), `UPDATE agents SET schedule_set_config_sha256=CASE WHEN schedule_set_by_user_id IS NOT NULL THEN ? END WHERE id=? AND workspace_id=?`, setup, agentID, workspaceID)
		}
		if err != nil {
			replyInternalError(w, h.logger, "record agent schedule setup", err)
			return
		}
		if err := triggerauthor.Save(r.Context(), tx, triggerauthor.AgentSchedule, agentID, workspaceID, signedInSaver(r)); err != nil {
			replyInternalError(w, h.logger, "record who saved the agent schedule", err)
			return
		}
	}

	meta := agentUpdateAuditChanges(body, allowed)
	if privilegeFieldInBody(body) || len(demoted) > 0 {
		current, err := agentPrivileges(r.Context(), tx, workspaceID, agentID)
		if err != nil {
			replyInternalError(w, h.logger, "read updated agent privileges", err)
			return
		}
		meta["previous"], meta["current"] = previous, current
		if len(demoted) > 0 {
			meta["demoted_leads"] = demoted
		}
	}
	notify, err := appendAgentAudit(r.Context(), tx, h.journal, workspaceID, callerUserID, "update", agentID, meta)
	if err != nil {
		replyInternalError(w, h.logger, "audit agent update", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit agent update", err)
		return
	}
	if notify != nil {
		notify()
	}

	// An adapter change, or a move into another crew, may land the agent on
	// an image never verified for its CLI: rebuild (agents_adapter_rebuild.go).
	// Compared against the row as it was before the UPDATE, so a PATCH that
	// resends the same adapter does not enqueue a build.
	if _, adapterInBody := body["cli_adapter"]; adapterInBody || body["crew_id"] != nil {
		var crewID, adapter sql.NullString
		if err := h.db.QueryRowContext(r.Context(),
			"SELECT crew_id, cli_adapter FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
			agentID, workspaceID).Scan(&crewID, &adapter); err == nil && crewID.Valid && adapter.Valid &&
			(crewID.String != beforeCrewID || adapter.String != beforeAdapter) {
			h.ensureCrewImageHasAdapter(r.Context(), crewID.String, workspaceID, adapter.String)
		}
	}

	// Notify the in-process scheduler using the committed values. A partial
	// PATCH need not include the prompt or enabled flag, and the request body
	// is not an authoritative snapshot of the whole schedule.
	if h.scheduleUpdater != nil && (hasCron || hasEnabled) {
		var cronStr, promptStr sql.NullString
		var enabled int
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT schedule_cron, schedule_prompt, schedule_enabled FROM agents WHERE id=? AND workspace_id=?`,
			agentID, workspaceID).Scan(&cronStr, &promptStr, &enabled); err != nil {
			h.logger.Warn("read committed schedule", "agent_id", agentID, "error", err)
		} else if err := h.scheduleUpdater.UpdateSchedule(r.Context(), agentID, cronStr.String, promptStr.String, enabled == 1); err != nil {
			h.logger.Warn("schedule update callback failed", "agent_id", agentID, "error", err)
		}
	}

	h.Get(w, r)

	h.broadcastAgentEvent("agent.updated", workspaceID, map[string]string{"id": agentID})
}

// Delete soft-deletes an agent by setting deleted_at.
// DELETE /api/v1/agents/{agentId}

// Fields whose change alters what the agent may reach.
var agentPrivilegeFields = []string{"tool_profile", "mcp_config_json", "crew_id", "agent_role"}

func privilegeFieldInBody(body map[string]interface{}) bool {
	for _, key := range agentPrivilegeFields {
		if _, ok := body[key]; ok {
			return true
		}
	}
	return false
}

// agentUpdateAuditChanges is the request's patch as the audit records it.
// mcp_config_json is the one field that carries credentials by design (MCP
// servers commonly take API keys through env or headers), so it is reduced to
// mcpConfigAudit's names-only description and never stored verbatim.
func agentUpdateAuditChanges(body map[string]interface{}, allowed map[string]string) map[string]any {
	changes := map[string]any{}
	for jsonKey := range allowed {
		val, ok := body[jsonKey]
		if !ok {
			continue
		}
		if jsonKey == "mcp_config_json" {
			s, _ := val.(string)
			val = mcpConfigAudit(s)
		}
		changes[jsonKey] = val
	}
	return changes
}
