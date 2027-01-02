package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// SetMissionStarter wires the engine that runs the work StartWork admits.
func (h *InternalIssueHandler) SetMissionStarter(m MissionStarter) { h.missionStarter = m }

// StartWork handles POST /api/v1/internal/issues/{identifier}/start: an agent
// hands an issue over to the agent it is assigned to. It is a delegation that
// runs through the board, so everything that bounds /assign bounds it: the
// requester's live rights, the crew connection and the depth and fan-out caps.
// Whatever refuses, the issue stays as it was.
func (h *InternalIssueHandler) StartWork(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkspaceID  string `json:"workspace_id"`
		AgentID      string `json:"agent_id"`
		AuthorRunID  string `json:"author_run_id"`
		OperationKey string `json:"operation_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeProblem(w, r, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	if req.WorkspaceID == "" || req.AgentID == "" {
		writeProblem(w, r, http.StatusBadRequest, "workspace_id and agent_id are required")
		return
	}
	if !assertInternalTokenWorkspace(w, r, req.WorkspaceID) || !h.assertAuthorAgentInWorkspace(w, r, req.WorkspaceID, req.AgentID) {
		return
	}
	ctx, ident := r.Context(), r.PathValue("identifier")
	var missionID, crewID string
	if err := h.db.QueryRowContext(ctx, `SELECT id,crew_id FROM missions WHERE identifier=? AND workspace_id=? AND mission_type='issue'`, ident, req.WorkspaceID).Scan(&missionID, &crewID); errors.Is(err, sql.ErrNoRows) {
		writeProblem(w, r, http.StatusNotFound, "Issue not found")
		return
	} else if err != nil {
		internalError(w, r, h.logger, "start issue: find", err)
		return
	}
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &crewID) {
		return
	}
	if req.AuthorRunID == "" {
		writeChatIssueError(w, runauthority.ErrUnavailable)
		return
	}
	// A start is stored as an update; the action keeps its key apart from one.
	intent := map[string]string{"action": "start"}
	if h.checkChatIssueReplay(w, r, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "updated", missionID, intent) {
		return
	}
	chatID, err := delegationExecutionChat(ctx, h.db, req.AuthorRunID, req.AgentID, req.WorkspaceID)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	scope, limits, err := enforceDelegationCaps(ctx, h.db, agentCaller(req.AgentID), req.WorkspaceID, chatID)
	if err != nil {
		h.writeDelegatedStartError(w, r, err)
		return
	}
	if err := h.delegateLoginProblem(r, req.WorkspaceID, missionID); err != nil {
		h.writeDelegatedStartError(w, r, err)
		return
	}

	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		internalError(w, r, h.logger, "start issue: begin", err)
		return
	}
	defer tx.Rollback() //nolint:errcheck
	op, replay, err := h.beginChatIssueOperation(ctx, tx, req.WorkspaceID, req.AgentID, req.AuthorRunID, req.OperationKey, "updated", missionID, intent)
	if err == nil && op == nil {
		// An autonomous run without a key could repeat the start unnoticed.
		writeProblem(w, r, http.StatusBadRequest, "operation_key_required")
		return
	}
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	if replay {
		_ = tx.Rollback()
		h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
		writeChatIssueReplay(w, op.operation)
		return
	}
	start := issueWorkStart{MissionID: missionID, Identifier: ident, WorkspaceID: req.WorkspaceID, Scope: scope, DelegatedBy: req.AgentID, DelegatedChatID: chatID}
	from, err := loadDelegatedStart(ctx, tx, &start, req.AuthorRunID, op.authority.HumanAuthority != nil)
	if err != nil {
		h.writeDelegatedStartError(w, r, err)
		return
	}
	var actorCrew, targetCrew string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT crew_id FROM agents WHERE id=?),''),COALESCE((SELECT crew_id FROM agents WHERE id=?),'')`, req.AgentID, start.DelegateAgentID).Scan(&actorCrew, &targetCrew); err != nil {
		internalError(w, r, h.logger, "start issue: crews", err)
		return
	}
	if !assertLiveDelegationMembers(w, r, tx, h.logger, req.WorkspaceID, req.AgentID, actorCrew, start.DelegateAgentID, targetCrew, false) {
		return
	}
	if actorCrew != targetCrew {
		connected, err := AreCrewsConnected(ctx, tx, actorCrew, targetCrew)
		if err != nil {
			internalError(w, r, h.logger, "start issue: crew connection", err)
			return
		}
		if !connected {
			writeProblem(w, r, http.StatusForbidden, "crews are not connected — create a crew connection first")
			return
		}
	}
	// Two starts at once each passed the check above; this transaction holds
	// the write lock, so the second one counts the first.
	if used, err := countDelegationSiblings(ctx, tx, scope, agentCaller(req.AgentID), chatID); err != nil {
		internalError(w, r, h.logger, "start issue: fan-out", err)
		return
	} else if used >= limits.MaxFanout {
		writeProblem(w, r, http.StatusForbidden, fmt.Sprintf("delegation refused: %d of a maximum %d sub-agent task(s) are already handed over (instance setting %s). Wait for one to finish.", used, limits.MaxFanout, SettingDelegationMaxFanout))
		return
	}
	if err := h.bindDelegatedOrigin(ctx, tx, op, req.WorkspaceID, missionID, req.AuthorRunID, req.AgentID); err != nil {
		if errors.Is(err, runauthority.ErrStartByPerson) {
			writeProblem(w, r, http.StatusForbidden, runauthority.ErrStartByPerson.Error())
			return
		}
		writeChatIssueError(w, err)
		return
	}
	if err := admitIssueWork(ctx, tx, h.logger, start); err != nil {
		writeIssueStartError(w, r, h.logger, err)
		return
	}
	if _, err := persistIssueActivityTx(ctx, tx, issueEvent{
		MissionID: missionID, ActorType: "agent", ActorID: req.AgentID, RunID: req.AuthorRunID,
		Action: actionStatusChanged, Details: from + " → IN_PROGRESS", From: from, To: "IN_PROGRESS",
	}); err != nil {
		internalError(w, r, h.logger, "start issue: activity", err)
		return
	}
	result := map[string]any{"status": "IN_PROGRESS", "id": missionID, "identifier": ident, "operation_id": op.operation.ID,
		"note": "The work is handed over. It may wait in the queue until the crew has a free place. Read the issue later for the result; do not start it again."}
	if err := completeChatIssueOperation(ctx, tx, op, missionID, result); err != nil {
		writeChatIssueError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		internalError(w, r, h.logger, "start issue: commit", err)
		return
	}
	if h.missionStarter != nil {
		finish := beginBackgroundWork()
		go func() {
			defer finish()
			if err := h.missionStarter.StartMission(context.Background(), missionID); err != nil {
				h.logger.Error("agent issue start: engine", "error", err, "issue", ident)
			}
		}()
	}
	if op.authority.HumanAuthority != nil {
		broadcastChatEntityRefsInvalidation(ctx, h.hub, op.authority.ChatID)
	}
	broadcastIssueCardInvalidations(ctx, h.db, h.hub, req.WorkspaceID, missionID, false)
	h.mutationDelivery().drainCommittedIssueMutation(req.WorkspaceID)
	broadcastWorkspaceEvent(h.hub, req.WorkspaceID, "issue.started", map[string]string{"id": missionID, "identifier": ident, "status": "IN_PROGRESS"})
	writeJSON(w, http.StatusOK, result)
}

func (h *InternalIssueHandler) writeDelegatedStartError(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *delegationRefusal
	if errors.As(err, &refusal) {
		writeProblem(w, r, http.StatusForbidden, refusal.Error())
		return
	}
	writeIssueStartError(w, r, h.logger, err)
}

// delegateLoginProblem refuses a hand-over to an agent that cannot reach its
// model. An unknown verdict starts: the run itself then tells.
func (h *InternalIssueHandler) delegateLoginProblem(r *http.Request, workspaceID, missionID string) error {
	var agentID, slug string
	err := h.db.QueryRowContext(r.Context(), `SELECT a.id,a.slug FROM missions m JOIN agents a ON a.id=m.delegate_agent_id AND a.workspace_id=m.workspace_id AND a.deleted_at IS NULL WHERE m.id=?`, missionID).Scan(&agentID, &slug)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // loadDelegatedStart says what is wrong with the assignee
	}
	if err != nil {
		return err
	}
	ready, err := resolveAgentCredentialReadiness(r, h.db, workspaceID, agentID)
	if err != nil {
		return err
	}
	login := ready.ModelCredential
	if login.State == string(orchestrator.ModelCredentialMissing) || (login.State == string(orchestrator.ModelCredentialReady) && login.LoginExpired) {
		return &issueStartRefusal{http.StatusConflict, "The agent " + slug + " has no working login to its model. Nothing was started. Tell the person to add or renew it in Vault."}
	}
	return nil
}

// loadDelegatedStart reads the issue and answers whether an agent may start it
// now. It returns the status the issue is in.
func loadDelegatedStart(ctx context.Context, tx *sql.Tx, in *issueWorkStart, runID string, human bool) (string, error) {
	refuse := func(format string, args ...any) error {
		return &issueStartRefusal{http.StatusConflict, fmt.Sprintf(format, args...)}
	}
	var status, routine, delegateSlug string
	var held, working, part bool
	err := tx.QueryRowContext(ctx, `SELECT m.status,m.title,COALESCE(m.description,''),m.lead_agent_id,COALESCE(m.delegate_agent_id,''),COALESCE(m.routine_id,''),
		COALESCE((SELECT slug FROM agents WHERE id=m.delegate_agent_id),''),
		EXISTS(SELECT 1 FROM issue_work WHERE mission_id=m.id AND mode='human'),
		EXISTS(SELECT 1 FROM issue_executions WHERE mission_id=m.id AND stage IN ('working','reviewing'))
			OR EXISTS(SELECT 1 FROM assignments a WHERE (a.mission_id=m.id OR a.chat_id=m.id OR a.group_id=m.id) AND a.status NOT IN ('COMPLETED','FAILED','CANCELLED')
				AND NOT (a.assigned_to_id=?2 AND a.issue_execution_id IS NULL)),
		EXISTS(SELECT 1 FROM assignments a WHERE a.mission_id=m.id AND a.assigned_to_id=?2 AND a.issue_execution_id IS NOT NULL AND a.status IN ('PENDING','QUEUED','RUNNING'))
		FROM missions m WHERE m.id=?1`, in.MissionID, in.DelegatedBy).Scan(
		&status, &in.Title, &in.Description, &in.LeadAgentID, &in.DelegateAgentID, &routine, &delegateSlug, &held, &working, &part)
	if err != nil {
		return "", fmt.Errorf("load: %w", err)
	}
	switch {
	case held:
		return "", refuse("A person works on %s themselves. Comment there if you have something for them.", in.Identifier)
	case part:
		// Otherwise a review could restart its own subject without end.
		return "", refuse("You are working on %s yourself. Finish with your result or your review decision; it cannot be started from inside.", in.Identifier)
	case working:
		return "", refuse("Work on %s is already running. Nothing was started again; read the issue for its result.", in.Identifier)
	case status != "BACKLOG" && status != "TODO":
		return "", refuse("%s is %s. Only an issue in BACKLOG or TODO can be started.", in.Identifier, status)
	case in.DelegateAgentID == "":
		return "", refuse("%s is not assigned to an agent. Assign it first with update_issue.", in.Identifier)
	case in.DelegateAgentID == in.DelegatedBy:
		return "", refuse("%s is assigned to you. Do the work and report it there, or assign it to somebody else first.", in.Identifier)
	case routine != "":
		return "", refuse("%s runs a routine, which a person starts.", in.Identifier)
	}
	if err := refuseBlockedStart(ctx, tx, in.MissionID, in.Identifier); err != nil {
		return "", err
	}
	stopped, err := stoppedByPerson(ctx, tx, in, runID, human)
	if err == nil && !stopped {
		stopped, err = agentStoppedAtWork(ctx, tx, in, runID, human)
	}
	if err != nil {
		return "", err
	}
	if stopped {
		return "", refuse("A person stopped the work on %s. Only a person can start it again, or ask you to in a new message.", in.Identifier)
	}
	return status, nil
}

func refuseBlockedStart(ctx context.Context, tx *sql.Tx, missionID, identifier string) error {
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(b.identifier,b.id) FROM mission_relations rel
		JOIN missions b ON b.id=CASE WHEN rel.relation_type='blocks' THEN rel.source_id ELSE rel.target_id END
		WHERE ((rel.relation_type='blocks' AND rel.target_id=?1) OR (rel.relation_type='blocked_by' AND rel.source_id=?1))
		AND b.status NOT IN `+issueClosedStatuses+` ORDER BY 1`, missionID)
	if err != nil {
		return fmt.Errorf("blockers: %w", err)
	}
	defer rows.Close()
	var open []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		open = append(open, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(open) > 0 {
		return &issueStartRefusal{http.StatusConflict, identifier + " waits for " + strings.Join(open, ", ") + ". Nothing was started."}
	}
	return nil
}

// stoppedByPerson: the last thing a person did with the issue's status was to
// cancel it, and the run that asks is not the answer to a message written after
// that. What agents did with the status meanwhile does not lift the stop.
func stoppedByPerson(ctx context.Context, tx *sql.Tx, in *issueWorkStart, runID string, human bool) (bool, error) {
	var seq int
	var cancelled bool
	var stoppedAt string
	// A bulk change is written with "->". A review moves the issue as well.
	// Anybody's stop counts, also of one who has become a guest since; only a
	// trusted member of now may lift it.
	err := tx.QueryRowContext(ctx, `SELECT seq,cancelled,created_at FROM (
			SELECT COALESCE(seq,0) AS seq,actor_id,created_at,action='status_changed' AND (details LIKE '%→ CANCELLED%' OR details LIKE '%-> CANCELLED%') AS cancelled
			FROM mission_activity WHERE mission_id=? AND actor_type='user' AND action IN ('status_changed','review_approved','review_changes_requested')) a
		WHERE cancelled OR EXISTS(SELECT 1 FROM workspace_members m WHERE m.workspace_id=? AND m.user_id=a.actor_id AND COALESCE(m.access_mode,'')<>'restricted')
		ORDER BY seq DESC LIMIT 1`, in.MissionID, in.WorkspaceID).Scan(&seq, &cancelled, &stoppedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if cancelled {
		// A person's own start is no status change in the history; its round is.
		// Later rounds of one start are the lead's corrections, not a person.
		var restarted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_executions WHERE mission_id=? AND delegated_by_agent_id='' AND attempt=0 AND created_at>?)`, in.MissionID, stoppedAt).Scan(&restarted); err != nil || restarted {
			return false, err
		}
	} else {
		// Stops of older versions left no entry: only the reopening shows them.
		stoppedAt = ""
		var unrecorded bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT actor_type='agent' AND seq>?2 FROM mission_activity WHERE mission_id=?1 AND action='status_changed' AND details LIKE 'CANCELLED → %' ORDER BY seq DESC LIMIT 1),0)
			AND NOT EXISTS(SELECT 1 FROM mission_activity WHERE mission_id=?1 AND action='status_changed' AND details LIKE '%→ CANCELLED%' AND seq>?2)`, in.MissionID, seq).Scan(&unrecorded); err != nil || !unrecorded {
			return false, err
		}
	}
	if stoppedAt == "" && human && in.Scope.ParentID == "" {
		return false, nil // stopped before stops were recorded
	}
	return stopHolds(ctx, tx, in, runID, human, stoppedAt)
}

// agentStoppedAtWork: a person stopped an agent in the middle of the last round
// of this issue, which then waits for a person. A start by a person is a new
// round, so only the message of one can lift the stop besides. A change of the
// status does not: agents move the issue too.
//
// The ledger names the stop on the attempt. After a restart the request can be
// missing there, and the stored result of the run has the origin instead.
func agentStoppedAtWork(ctx context.Context, tx *sql.Tx, in *issueWorkStart, runID string, human bool) (bool, error) {
	var stoppedAt string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(a.cancel_requested_at,''),NULLIF(a.ended_at,''),w.updated_at) AS stopped_at
		FROM assignments s
		JOIN work_items w ON w.source='assignment' AND w.domain_kind='assignment' AND w.domain_id=s.id AND w.workspace_id=s.workspace_id
		JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
		WHERE s.issue_execution_id=(SELECT id FROM issue_executions WHERE mission_id=? ORDER BY created_at DESC,rowid DESC LIMIT 1) AND s.status<>'COMPLETED'
		AND (a.cancel_requested_by='agent_stop' OR CASE WHEN json_valid(a.run_result_json) THEN json_extract(a.run_result_json,'$.metadata.stop_origin') IS 'agent_stop' ELSE 0 END)
		ORDER BY stopped_at DESC LIMIT 1`, in.MissionID).Scan(&stoppedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stopped agent: %w", err)
	}
	return stopHolds(ctx, tx, in, runID, human, stoppedAt)
}

// stopHolds reports whether a stop still binds the run that asks. Only a run
// that answers a person's message written after the stop is free of it.
func stopHolds(ctx context.Context, tx *sql.Tx, in *issueWorkStart, runID string, human bool, stoppedAt string) (bool, error) {
	if !human || in.Scope.ParentID != "" {
		return true, nil
	}
	var started string
	if err := tx.QueryRowContext(ctx, `SELECT ts FROM journal_entries WHERE trace_id=? AND workspace_id=? AND entry_type='run.started'`, runID, in.WorkspaceID).Scan(&started); err != nil {
		return true, err
	}
	stop, err := time.Parse(time.RFC3339Nano, stoppedAt)
	if err != nil {
		return true, err
	}
	begun, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return true, err
	}
	// The stop is stored in whole seconds.
	return begun.Before(stop.Truncate(time.Second).Add(time.Second)), nil
}

// bindDelegatedOrigin lets the work act for the person whose run hands it
// over, and for nobody when the run has none. The questions about pages that
// the issue already carries stay.
func (h *InternalIssueHandler) bindDelegatedOrigin(ctx context.Context, tx *sql.Tx, op *chatIssueOperation, workspaceID, missionID, runID, agentID string) error {
	origin, err := issueWorkOrigin(ctx, tx, op, workspaceID, runID, agentID)
	if err != nil {
		return err
	}
	if origin != "" {
		origin, err = withIssueQuestion(ctx, tx, workspaceID, missionID, origin)
	} else {
		var bound string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM missions WHERE id=?`, missionID).Scan(&bound); err != nil {
			return err
		}
		if asked, err := runauthority.IsPageQuestion(ctx, tx, bound, workspaceID); err != nil {
			return err
		} else if asked {
			return runauthority.ErrStartByPerson
		}
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE missions SET chat_origin_id=NULLIF(?,'') WHERE id=? AND workspace_id=?`, origin, missionID, workspaceID)
	return err
}

// refuseIdleHandover stops a status change that would show work nobody does:
// IN_PROGRESS on an issue of another agent, with nothing running on it.
func refuseIdleHandover(ctx context.Context, tx *sql.Tx, missionID, identifier, actorID string) error {
	var delegate string
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT slug FROM agents WHERE id=m.delegate_agent_id AND id<>?2),''),
		EXISTS(SELECT 1 FROM assignments a WHERE (a.mission_id=m.id OR a.chat_id=m.id OR a.group_id=m.id) AND a.status NOT IN ('COMPLETED','FAILED','CANCELLED'))
		OR EXISTS(SELECT 1 FROM issue_executions x WHERE x.mission_id=m.id AND x.stage IN ('working','reviewing'))
		FROM missions m WHERE m.id=?1`, missionID, actorID).Scan(&delegate, &live); err != nil {
		return fmt.Errorf("idle hand-over: %w", err)
	}
	if delegate == "" || live {
		return nil
	}
	return &issueStartRefusal{http.StatusConflict, fmt.Sprintf("%s is assigned to %s and nobody works on it. A status change starts no work, so nothing was changed. Use start_issue to hand the work over.", identifier, delegate)}
}
