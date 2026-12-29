package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/statuses"
)

// ── Create — POST /api/v1/issues ────────────────────────────────────────────

func (h *IssueHandler) Create(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	wsID := WorkspaceIDFromContext(r.Context())
	// Layered gate: MANAGER+ passes (legacy); MEMBER with
	// issue.create capability also passes (slash command UX).
	// PRD-SLASH-CAPABILITIES-2026 §6.
	role := RoleFromContext(r.Context())
	caller := UserFromContext(r.Context())
	callerID := ""
	if caller != nil {
		callerID = caller.ID
	}
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		wsID, callerID, role,
		CapabilityIssueCreate, "issue.create", "crew:"+crewID,
		"create") {
		return
	}

	inboxWrite := r.Header.Get(featureflags.AgentInboxRequestHeader) == "1"
	if inboxWrite && !requireHumanInboxWrite(w, wsID, h.agentInboxEnabled) {
		return
	}

	var req struct {
		Title       string  `json:"title"`
		Description *string `json:"description"`
		// Status is the starting status. Empty means the default BACKLOG;
		// anything else must be a legal transition FROM BACKLOG — the same
		// rule Update applies — so a caller cannot mint an issue directly
		// in DONE and skip the review path (#2426: the manifest's
		// `status: todo` used to be ignored and land as BACKLOG).
		Status       string  `json:"status"`
		Priority     string  `json:"priority"`
		AssigneeType *string `json:"assignee_type"`
		AssigneeID   *string `json:"assignee_id"`
		// OwnerUserID and DelegateAgentID set the two slots independently, so
		// one create can name the accountable person and the agent doing the
		// work. They replace the single assignee pair and cannot be mixed
		// with it.
		OwnerUserID     *string  `json:"owner_user_id"`
		DelegateAgentID *string  `json:"delegate_agent_id"`
		DueDate         *string  `json:"due_date"`
		ProjectID       *string  `json:"project_id"`
		Estimate        *int     `json:"estimate"`
		ParentIssueID   *string  `json:"parent_issue_id"`
		MilestoneID     *string  `json:"milestone_id"`
		Labels          []string `json:"labels"`
		// RoutineID binds the issue to a saved routine (pipeline). When
		// set, /run-routine on this issue invokes the bound pipeline
		// with RoutineInputs as the inputs payload. Stored as the
		// pipeline_id (UUID, not slug) so renames don't break the
		// link. Optional — most issues won't have one.
		RoutineID     *string                `json:"routine_id"`
		RoutineInputs map[string]interface{} `json:"routine_inputs"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.Title == "" {
		writeProblem(w, r, http.StatusBadRequest, "title is required")
		return
	}
	if req.Priority == "" {
		req.Priority = "none"
	}
	if req.Status == "" {
		req.Status = "BACKLOG"
	}
	if req.Status != "BACKLOG" && !h.validateStatusTransition("BACKLOG", req.Status) {
		writeProblem(w, r, http.StatusBadRequest,
			"status must be BACKLOG or one step from it: "+
				strings.Join(statuses.AllowedFrom(validIssueTransitions, "BACKLOG"), ", "))
		return
	}
	// A terminal starting status carries completed_at, as it would on PATCH.
	var completedAt *string
	if req.Status == "DONE" || req.Status == "CANCELLED" || req.Status == "DUPLICATE" {
		ts := time.Now().UTC().Format(time.RFC3339)
		completedAt = &ts
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		internalError(w, r, h.logger, "begin tx", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck

	// Resolve the crew's prefix and take the next number in that prefix's
	// workspace-wide sequence. Shared with insertIssueTx (the agent-tool and
	// recurring-issue path) — this used to be a second, hand-copied generator,
	// which is how the two drifted (#1797).
	identifier, issueNumber, err := nextIssueIdentifierTx(r.Context(), tx, wsID, crewID)
	if err != nil {
		if errors.Is(err, errIssueCrewNotFound) {
			writeProblem(w, r, http.StatusNotFound, "Crew not found")
			return
		}
		internalError(w, r, h.logger, "allocate issue identifier", err)
		return
	}

	// Find lead agent for the crew
	var leadAgentID string
	err = tx.QueryRowContext(r.Context(),
		`SELECT id FROM agents WHERE crew_id = ? AND agent_role = 'LEAD' AND deleted_at IS NULL LIMIT 1`,
		crewID).Scan(&leadAgentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusBadRequest, "Crew has no lead agent")
			return
		}
		internalError(w, r, h.logger, "find lead agent", err)
		return
	}

	id := generateCUID()
	traceID := "issue-" + generateCUID()
	now := time.Now().UTC().Format(time.RFC3339)

	// If a routine binding was supplied, validate the pipeline_id exists
	// in this workspace before INSERT. Catching it here gives the user
	// a 400 instead of a foreign-key-style failure later when /run-routine
	// is hit. routine_inputs piggybacks on the same null-check: an empty
	// inputs map serializes to '{}', matching the column default.
	//
	// We split the err vs. not-found cases — a bad SQL state shouldn't
	// be reported to the user as "routine doesn't exist."
	var routineInputsJSON sql.NullString
	// Normalize empty string to nil so a UI that posts "" doesn't
	// trip the existence check.
	if req.RoutineID != nil && *req.RoutineID == "" {
		req.RoutineID = nil
	}
	// Reject orphan inputs — the SQL COALESCE would silently swallow
	// them when routine_id is NULL, and storing inputs without a
	// routine to drive them is meaningless. Surface the mistake so
	// callers don't think their inputs landed.
	if req.RoutineID == nil && req.RoutineInputs != nil {
		writeProblem(w, r, http.StatusBadRequest, "routine_inputs provided without routine_id")
		return
	}
	if req.RoutineID != nil {
		var exists int
		err = tx.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM pipelines WHERE id = ? AND workspace_id = ?`,
			*req.RoutineID, wsID).Scan(&exists)
		if err != nil {
			internalError(w, r, h.logger, "validate routine_id", err)
			return
		}
		if exists == 0 {
			writeProblem(w, r, http.StatusBadRequest, "routine_id does not exist in this workspace")
			return
		}
		if req.RoutineInputs == nil {
			routineInputsJSON = sql.NullString{String: "{}", Valid: true}
		} else {
			b, mErr := json.Marshal(req.RoutineInputs)
			if mErr != nil {
				writeProblem(w, r, http.StatusBadRequest, "routine_inputs is not valid JSON")
				return
			}
			routineInputsJSON = sql.NullString{String: string(b), Valid: true}
		}
	}

	// owner_user_id / delegate_agent_id: validated in this workspace, then
	// folded into the legacy pair (the delegate is the assignee when there is
	// one, as the agent holds the work) so every older reader still works.
	var explicitOwner, explicitDelegate *string
	if (req.OwnerUserID != nil && *req.OwnerUserID != "") || (req.DelegateAgentID != nil && *req.DelegateAgentID != "") {
		if req.AssigneeID != nil && *req.AssigneeID != "" {
			writeProblem(w, r, http.StatusBadRequest, "owner_user_id and delegate_agent_id cannot be combined with assignee_id")
			return
		}
		if req.OwnerUserID != nil && *req.OwnerUserID != "" {
			ok, vErr := validateAssigneeWorkspace(r.Context(), tx, "user", *req.OwnerUserID, wsID)
			if vErr != nil {
				internalError(w, r, h.logger, "validate owner_user_id", vErr)
				return
			}
			if !ok {
				writeProblem(w, r, http.StatusBadRequest, "owner_user_id does not exist in this workspace")
				return
			}
			explicitOwner = req.OwnerUserID
		}
		if req.DelegateAgentID != nil && *req.DelegateAgentID != "" {
			ok, vErr := validateAssigneeWorkspace(r.Context(), tx, "agent", *req.DelegateAgentID, wsID)
			if vErr != nil {
				internalError(w, r, h.logger, "validate delegate_agent_id", vErr)
				return
			}
			if !ok {
				writeProblem(w, r, http.StatusBadRequest, "delegate_agent_id does not exist in this workspace")
				return
			}
			explicitDelegate = req.DelegateAgentID
		}
		legacyType, legacyID := "user", explicitOwner
		if explicitDelegate != nil {
			legacyType, legacyID = "agent", explicitDelegate
		}
		req.AssigneeType, req.AssigneeID = &legacyType, legacyID
	}

	// Same workspace-scoping for assignee_id as the parent_issue_id / routine_id
	// checks: pre-fix the field went into the INSERT verbatim, so a
	// workspace-A caller could assign a new issue to a guessed or enumerated
	// workspace-B user or agent ID. The read path (issueSelectQuery) resolves
	// assignee_id to a display name for anyone viewing the issue, so an
	// unvalidated cross-workspace assignee_id was a direct information
	// disclosure, not just a dangling reference.
	if req.AssigneeID != nil && *req.AssigneeID != "" {
		assigneeType := ""
		if req.AssigneeType != nil {
			assigneeType = *req.AssigneeType
		}
		if assigneeType != "user" && assigneeType != "agent" {
			writeProblem(w, r, http.StatusBadRequest, "assignee_type must be 'user' or 'agent' when assignee_id is set")
			return
		}
		ok, vErr := validateAssigneeWorkspace(r.Context(), tx, assigneeType, *req.AssigneeID, wsID)
		if vErr != nil {
			internalError(w, r, h.logger, "validate assignee_id", vErr)
			return
		}
		if !ok {
			writeProblem(w, r, http.StatusBadRequest, "assignee_id does not exist in this workspace")
			return
		}
	}

	// Same workspace-scoping for parent_issue_id. Pre-fix the field was
	// inserted verbatim from the request — a workspace-A user could
	// POST a new issue under their own crew with parent_issue_id pointing
	// at a workspace-B issue, silently linking unrelated tenants together.
	// Either side reading the parent later would hit the wrong row or get
	// a confusing 403 because the referenced issue wasn't in their visible
	// set. We reject the cross-workspace parent at insert time.
	if req.ParentIssueID != nil && *req.ParentIssueID != "" {
		var parentExists int
		err = tx.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM missions WHERE id = ? AND workspace_id = ?`,
			*req.ParentIssueID, wsID).Scan(&parentExists)
		if err != nil {
			internalError(w, r, h.logger, "validate parent_issue_id", err)
			return
		}
		if parentExists == 0 {
			writeProblem(w, r, http.StatusBadRequest, "parent_issue_id does not exist in this workspace")
			return
		}
	}

	// project_id and milestone_id had no such guard, though they are the same
	// shape as parent_issue_id twenty lines up: an id the caller supplies that
	// the read path later resolves to a name. A workspace-A member could file
	// an issue into a workspace-B project, and every issue listing that joins
	// projects would then render B's project name to A. The fence matrix found
	// both live (POST and PATCH).
	for _, fk := range []struct {
		field string
		table string
		value *string
	}{
		{"project_id", "projects", req.ProjectID},
		{"milestone_id", "milestones", req.MilestoneID},
	} {
		if fk.value == nil || *fk.value == "" {
			continue
		}
		// tx, not h.db: the INSERT below runs in this transaction, and the
		// neighbouring parent_issue_id / routine_id checks already validate
		// against it. Reading from h.db here would guard a different snapshot
		// than the one being written.
		if !fkInWorkspaceOrReject(w, r, tx, h.logger, fk.table, fk.field, *fk.value, wsID) {
			return
		}
	}

	// Creator attribution (v129): this handler is only reachable with an
	// authenticated user (JWT middleware + the role/capability gate above),
	// so the caller IS the creator. Slash-command creates flow through this
	// same handler and get stamped identically. NULL-safe for the
	// theoretical no-user case rather than storing an empty string.
	var createdByUserID sql.NullString
	if callerID != "" {
		createdByUserID = sql.NullString{String: callerID, Valid: true}
	}

	// A10 (I5): the typed owner/delegate columns, derived from the same
	// assignee_type/assignee_id the caller sent — an agent assignee is a
	// delegate, a user assignee is the human owner. Legacy pair kept as the
	// compatibility projection for the migration window.
	ownerUserID, delegateAgentID := ownerDelegateInsertValues(req.AssigneeType, req.AssigneeID)
	if explicitOwner != nil || explicitDelegate != nil {
		ownerUserID, delegateAgentID = explicitOwner, explicitDelegate
	}

	var op *chatentities.Operation
	// Keep the legacy behaviour for unmarked clients that already send
	// Idempotency-Key. The issue form opts into the same atomic receipt.
	if inboxWrite || r.Header.Get("X-Crewship-Issue-Form") == "1" {
		var handled bool
		op, handled = h.beginHumanIssueCreate(w, r, tx, crewID, req)
		if handled {
			return
		}
	}
	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id,
		    title, description, status, number, identifier, priority,
		    assignee_type, assignee_id, owner_user_id, delegate_agent_id, due_date, project_id, estimate,
		    parent_issue_id, milestone_id, sort_order, mission_type,
		    routine_id, routine_inputs_json,
		    created_by_user_id, authored_via,
		    completed_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 'issue', ?, COALESCE(?, '{}'), ?, 'user_api', ?, ?, ?)`,
		id, wsID, crewID, leadAgentID, traceID,
		req.Title, req.Description, req.Status, issueNumber, identifier, req.Priority,
		req.AssigneeType, req.AssigneeID, ownerUserID, delegateAgentID, req.DueDate, req.ProjectID,
		req.Estimate, req.ParentIssueID, req.MilestoneID,
		req.RoutineID, routineInputsJSON,
		createdByUserID,
		completedAt, now, now)
	if err != nil {
		internalError(w, r, h.logger, "insert issue", err)
		return
	}

	originID, originErr := captureHumanIssueOrigin(r.Context(), tx, r, id)
	if originErr != nil {
		writeChatIssueError(w, originErr)
		return
	}
	if _, err = tx.ExecContext(r.Context(), `UPDATE missions SET chat_origin_id=NULLIF(?,'') WHERE id=? AND workspace_id=?`, originID, id, wsID); err != nil {
		internalError(w, r, h.logger, "persist issue authority", err)
		return
	}

	// Insert label associations
	for _, labelID := range req.Labels {
		_, err = tx.ExecContext(r.Context(),
			`INSERT OR IGNORE INTO mission_labels (mission_id, label_id) VALUES (?, ?)`,
			id, labelID)
		if err != nil {
			internalError(w, r, h.logger, "insert mission label", err)
			return
		}
	}

	if _, err = persistIssueActivityTx(r.Context(), tx, issueEvent{MissionID: id, ActorType: "user", ActorID: callerID, Action: actionCreated, Details: req.Title}); err != nil {
		internalError(w, r, h.logger, "persist issue creation activity", err)
		return
	}
	var creatorLookup featureflags.RowQuerier = tx
	if op == nil {
		if err := tx.Commit(); err != nil {
			internalError(w, r, h.logger, "commit issue", err)
			return
		}
		creatorLookup = h.db
	}
	resp := issueResponse{
		ID:            id,
		WorkspaceID:   wsID,
		CrewID:        crewID,
		Number:        &issueNumber,
		Identifier:    &identifier,
		Title:         req.Title,
		Description:   req.Description,
		Status:        req.Status,
		Priority:      req.Priority,
		AssigneeType:  req.AssigneeType,
		AssigneeID:    req.AssigneeID,
		Owner:         issueOwnerFromID(ownerUserID),
		Delegate:      issueDelegateFromID(delegateAgentID),
		DueDate:       req.DueDate,
		SortOrder:     0,
		MissionType:   "issue",
		LeadAgentID:   leadAgentID,
		Estimate:      req.Estimate,
		ParentIssueID: req.ParentIssueID,
		MilestoneID:   req.MilestoneID,
		// Surface the binding back so the client doesn't have to
		// re-fetch immediately. Slug+name come from the next Get
		// (handlers that JOIN pipelines); for the create path the
		// client typically already has the routine in its picker
		// list and can resolve them locally.
		RoutineID:   req.RoutineID,
		CreatedAt:   now,
		UpdatedAt:   now,
		CompletedAt: completedAt,
		Labels:      []labelResponse{},
	}
	if callerID != "" {
		// Resolve the display name the same way reads do (users.full_name);
		// best-effort — the attribution object is still returned without a
		// name if the lookup fails.
		var creatorName sql.NullString
		_ = creatorLookup.QueryRowContext(r.Context(),
			`SELECT full_name FROM users WHERE id = ?`, callerID).Scan(&creatorName)
		resp.CreatedBy = &issueCreatorResponse{Type: "user", ID: callerID, Name: creatorName.String}
		via := "user_api"
		resp.AuthoredVia = &via
	}

	if op != nil {
		if err := completeHumanIssueOperation(r, tx, op, id, resp); err != nil {
			writeChatIssueError(w, err)
			return
		}
		if err := tx.Commit(); err != nil {
			internalError(w, r, h.logger, "commit issue", err)
			return
		}
	}

	// Record the creation on the journal (via the shared activity chokepoint)
	// so it is visible on the Activity timeline and can reach a notification
	// channel. Until now an issue appearing left no journal trace at all —
	// only a mission_activity row and a WebSocket event that nothing outside
	// an open browser tab could see.
	h.drainCommittedIssueMutation(wsID)

	h.broadcastIssueEvent(wsID, "issue.created", map[string]string{"id": id, "crew_id": crewID})

	writeJSON(w, http.StatusCreated, resp)
}

// ── 3. Get — GET /api/v1/crews/{crewId}/issues/{identifier} ────────────────
