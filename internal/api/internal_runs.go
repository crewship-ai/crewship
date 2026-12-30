package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/runverdict"
	"github.com/crewship-ai/crewship/internal/work"
)

// runVerdictFlagKey is the feature_flags row seeded by migration v164
// (migrate_consts_v164_run_verdict_flag.go) — gates the post-run
// outcome verdict (#1403) per workspace.
const runVerdictFlagKey = "run_verdict_summaries"

// CreateRun records a new agent run started by the sidecar.
// POST /api/v1/internal/runs
func (h *InternalHandler) CreateRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID                         string                     `json:"id"`
		AgentID                    string                     `json:"agent_id"`
		ChatID                     string                     `json:"chat_id"`
		WorkspaceID                string                     `json:"workspace_id"`
		TriggerType                string                     `json:"trigger_type"`
		Metadata                   json.RawMessage            `json:"metadata"`
		HostChatWork               bool                       `json:"host_chat_work,omitempty"`
		HumanAuthority             *chataudience.Receipt      `json:"human_authority"`
		NetworkContinuationQueueID string                     `json:"network_continuation_queue_id"`
		TriggerMessageID           string                     `json:"trigger_message_id"`
		ChatOriginID               string                     `json:"chat_origin_id"`
		DocumentCreationIntent     *documents.CreationIntent  `json:"document_creation_intent"`
		DocumentIterationIntent    *documents.IterationIntent `json:"document_iteration_intent"`
		ArtifactProjectIntent      *artifacts.ProjectIntent   `json:"artifact_project_intent"`
	}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	if body.ID == "" || body.AgentID == "" || body.WorkspaceID == "" {
		replyError(w, http.StatusBadRequest, "id, agent_id, workspace_id required")
		return
	}
	if body.TriggerType == "" {
		body.TriggerType = "USER"
	}

	if body.ArtifactProjectIntent != nil {
		if body.DocumentCreationIntent != nil || body.DocumentIterationIntent != nil || body.ArtifactProjectIntent.Validate() != nil {
			replyError(w, 400, "one explicit artifact project purpose required")
			return
		}
		if body.TriggerType != "USER" || body.ChatOriginID != "" || body.HumanAuthority == nil || body.TriggerMessageID == "" || InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
			replyError(w, 403, "host human artifact project admission required")
			return
		}
	}
	if body.DocumentCreationIntent != nil && body.DocumentIterationIntent != nil {
		replyError(w, http.StatusBadRequest, "one Document purpose required")
		return
	}
	if body.DocumentCreationIntent != nil || body.DocumentIterationIntent != nil {
		if !h.documentCreationEnabled {
			replyError(w, http.StatusServiceUnavailable, "Document creation unavailable")
			return
		}
		if body.TriggerType != "USER" || body.ChatOriginID != "" || body.HumanAuthority == nil || body.TriggerMessageID == "" || InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
			replyError(w, http.StatusForbidden, "host human document creation admission required")
			return
		}
	}

	if scope := InternalTokenWorkspaceFromContext(r.Context()); scope != "" && scope != body.WorkspaceID {
		replyError(w, http.StatusForbidden, "workspace does not match internal token")
		return
	}
	// Bind the agent to the authenticated crew before journaling or changing
	// status. The workspace in the body is not an authorization boundary.
	query := "SELECT workspace_id, COALESCE(crew_id, '') FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL"
	args := []any{body.AgentID, body.WorkspaceID}
	if crew := InternalTokenCrewFromContext(r.Context()); crew != "" {
		query += " AND crew_id = ?"
		args = append(args, crew)
	}
	var agentWorkspaceID, agentCrewID string
	switch err := h.db.QueryRowContext(r.Context(), query, args...).Scan(&agentWorkspaceID, &agentCrewID); {
	case err == sql.ErrNoRows:
		replyError(w, http.StatusNotFound, "Agent not found in workspace")
		return
	case err != nil:
		replyInternalError(w, h.logger, "create run: agent scope check", err)
		return
	}
	if body.ChatID != "" {
		var chatID string
		err := h.db.QueryRowContext(r.Context(), `SELECT id FROM chats WHERE id = ? AND agent_id = ? AND workspace_id = ?`, body.ChatID, body.AgentID, body.WorkspaceID).Scan(&chatID)
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Chat not found for agent")
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "create run: chat scope check", err)
			return
		}
	}

	if body.ChatOriginID != "" {
		if InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" || body.HumanAuthority != nil || body.TriggerMessageID != "" {
			replyError(w, 403, "human_origin_requires_host")
			return
		}
		if _, err := runauthority.ValidateOrigin(r.Context(), h.db, body.ChatOriginID, body.AgentID, body.WorkspaceID); err != nil {
			writeChatIssueError(w, err)
			return
		}
	}
	if body.HumanAuthority != nil || body.TriggerMessageID != "" {
		// Only host dispatch may assert a human. Container/crew tokens cannot
		// forge a receipt, even if its IDs and epochs happen to be current.
		if InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
			replyError(w, http.StatusForbidden, "Human authority requires host authentication")
			return
		}
		receipt := body.HumanAuthority
		if receipt == nil || body.TriggerMessageID == "" || body.ChatID == "" || receipt.ChatID != body.ChatID || receipt.AgentID != body.AgentID || receipt.WorkspaceID != body.WorkspaceID {
			replyError(w, http.StatusForbidden, "run_identity_mismatch")
			return
		}
		live, err := chataudience.CaptureTrusted(r.Context(), h.db, body.ChatID, receipt.UserID, receipt)
		if err != nil {
			replyInternalError(w, h.logger, "create run: validate human authority", err)
			return
		}
		if live == nil {
			replyError(w, http.StatusForbidden, "requester_authority_stale")
			return
		}
	}

	if body.HostChatWork && (body.HumanAuthority == nil || body.TriggerType != "USER" || body.ChatOriginID != "" || InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "") {
		replyError(w, 403, "host human chat execution required")
		return
	}
	if body.NetworkContinuationQueueID != "" && (!body.HostChatWork ||
		body.TriggerMessageID != conversation.NetworkContinuationMessageID(body.NetworkContinuationQueueID)) {
		replyError(w, 403, "host network continuation admission required")
		return
	}

	if h.rejectRecoveredStopWrite(w, r, body.WorkspaceID, body.AgentID, body.ID) {
		return
	}

	// A current host-human turn must hold the same fenced ledger attempt as
	// other legitimate executors before the acknowledgement permits launch.
	var hostChatManaged, hostChatFresh bool
	startCommitted := false
	if body.HostChatWork {
		var ok bool
		hostChatManaged, hostChatFresh, ok = h.beginHostChatWork(w, r, work.HostChatRequest{
			RunID: body.ID, WorkspaceID: body.WorkspaceID, AgentID: body.AgentID, CrewID: agentCrewID,
			ChatID: body.ChatID, UserID: body.HumanAuthority.UserID, TriggerMessageID: body.TriggerMessageID,
			NetworkContinuationQueueID: body.NetworkContinuationQueueID, NetworkContinuationAuthority: body.HumanAuthority,
		})
		if !ok {
			return
		}
		defer func() {
			if hostChatFresh && !startCommitted {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				message := "host run start was not acknowledged"
				if err := work.NewStore(h.db).FinishHostChat(cleanup, body.ID, work.HostChatResult{Status: "FAILED", Result: work.RunResult{ErrorMessage: &message}}); err != nil {
					h.logger.Error("retain unconfirmed chat admission", "run_id", body.ID, "error", err)
				}
			}
		}()
	}
	now := time.Now().UTC().Format(time.RFC3339)

	// Persist run.started FIRST — this is the source of truth for runs
	// (post-J migration). The IPC acknowledgement permits the caller to
	// launch an agent, so an asynchronous journal enqueue is insufficient:
	// a process crash could leave an executed run with no durable identity.
	// If the journal cannot commit, do not flip the agent to RUNNING.
	{
		synchronous, ok := h.journal.(journal.SyncEmitter)
		if !ok && body.DocumentCreationIntent == nil && body.DocumentIterationIntent == nil && body.ArtifactProjectIntent == nil {
			replyError(w, http.StatusServiceUnavailable, "Durable run journal unavailable")
			return
		}
		payload := map[string]any{"trigger_type": body.TriggerType, "host_admitted": InternalTokenWorkspaceFromContext(r.Context()) == "" && InternalTokenCrewFromContext(r.Context()) == ""}
		if body.ChatOriginID != "" {
			payload["chat_origin_id"] = body.ChatOriginID
		}
		if body.HumanAuthority != nil {
			payload["human_authority"] = body.HumanAuthority
			payload["trigger_message_id"] = body.TriggerMessageID
		}
		if body.ChatID != "" {
			payload["chat_id"] = body.ChatID
		}
		if body.Metadata != nil {
			var md map[string]any
			metadataDecoder := json.NewDecoder(bytes.NewReader(body.Metadata))
			metadataDecoder.UseNumber()
			if err := metadataDecoder.Decode(&md); err == nil && md != nil {
				payload["metadata"] = md
			}
		}
		if body.ArtifactProjectIntent != nil {
			payload["artifact_project_intent"] = body.ArtifactProjectIntent
		}
		if body.DocumentCreationIntent != nil {
			payload["document_creation_intent"] = body.DocumentCreationIntent
		}
		if body.DocumentIterationIntent != nil {
			payload["document_iteration_intent"] = body.DocumentIterationIntent
		}
		entry := journal.Entry{
			ID:          "run-start:" + body.ID,
			WorkspaceID: body.WorkspaceID,
			// The agent's crew at run time: crew-scoped run insights read
			// recorded ownership, so a run without it belongs to no crew.
			CrewID:    agentCrewID,
			AgentID:   body.AgentID,
			Type:      journal.EntryRunStarted,
			Severity:  journal.SeverityInfo,
			ActorType: journal.ActorSidecar,
			Summary:   fmt.Sprintf("run %s started", shortRunID(body.ID)),
			Payload:   payload,
			TraceID:   body.ID,
		}
		if body.ArtifactProjectIntent != nil {
			if status, err := h.admitArtifactProjectStart(r, entry, body.HumanAuthority, body.TriggerMessageID, *body.ArtifactProjectIntent); err != nil {
				replyError(w, status, "artifact project admission refused")
				return
			}
		} else if body.DocumentCreationIntent != nil {
			if status, err := h.admitDocumentCreationStart(r, entry, body.HumanAuthority, body.TriggerMessageID, *body.DocumentCreationIntent); err != nil {
				if status == http.StatusInternalServerError {
					replyInternalError(w, h.logger, "create document run admission", err)
				} else {
					replyError(w, status, err.Error())
				}
				return
			}
		} else if body.DocumentIterationIntent != nil {
			if status, err := h.admitDocumentIterationStart(r, entry, body.HumanAuthority, body.TriggerMessageID, *body.DocumentIterationIntent); err != nil {
				if status == http.StatusInternalServerError {
					replyInternalError(w, h.logger, "admit targeted Document run", err)
				} else {
					replyError(w, status, "Document update admission refused")
				}
				return
			}
		} else if admitted, status, err := h.admitArtifactRefsRun(r, entry, body.TriggerType, body.ChatOriginID, body.HumanAuthority, body.WorkspaceID, body.TriggerMessageID); err != nil {
			if status == http.StatusInternalServerError {
				replyInternalError(w, h.logger, "create run: artifact reference admission", err)
			} else {
				replyError(w, status, "artifact reference admission refused")
			}
			return
		} else if admitted {
			// A human message with structured artifact references admitted its
			// run scope through the host's human receipt (#5317).
		} else {
			matched, err := h.matchRunStart(r.Context(), entry)
			if err != nil {
				if errors.Is(err, errRunStartIdentityConflict) || errors.Is(err, errRunAlreadyTerminal) {
					replyError(w, http.StatusConflict, err.Error())
				} else {
					replyInternalError(w, h.logger, "create run: match run.started", err)
				}
				return
			}
			if !matched {
				if _, err := synchronous.EmitSync(r.Context(), entry); err != nil {
					// A concurrent identical admission may win the stable journal ID.
					// Compare its committed identity rather than appending another start.
					replayed, matchErr := h.matchRunStart(r.Context(), entry)
					if matchErr != nil || !replayed {
						if errors.Is(matchErr, errRunStartIdentityConflict) || errors.Is(matchErr, errRunAlreadyTerminal) {
							replyError(w, http.StatusConflict, matchErr.Error())
						} else if errors.Is(err, journal.ErrRecoveredStopConflict) {
							replyError(w, http.StatusConflict, "Run was stopped during recovery without a recorded start")
						} else {
							replyInternalError(w, h.logger, "create run: emit run.started", err)
						}
						return
					}
				}
			}
		}
	}

	startCommitted = true

	// Now flip the agent to RUNNING. Failure is debug-only because the
	// run trace already exists — recoverOrphanedRuns will clean up.
	if _, err := h.db.ExecContext(r.Context(),
		"UPDATE agents SET status = 'RUNNING', updated_at = ? WHERE id = ? AND workspace_id = ?", now, body.AgentID, body.WorkspaceID); err != nil {
		h.logger.Debug("update agent status on run create", "error", err, "agent_id", body.AgentID)
	}

	// Broadcast real-time events
	if h.hub != nil {
		var agentName string
		if err := h.db.QueryRowContext(r.Context(), "SELECT name FROM agents WHERE id = ?", body.AgentID).Scan(&agentName); err != nil {
			h.logger.Debug("fetch agent name for broadcast", "error", err, "agent_id", body.AgentID)
		}

		broadcastWorkspaceEvent(h.hub, body.WorkspaceID, "run.started",
			map[string]string{
				"run_id":     body.ID,
				"agent_id":   body.AgentID,
				"agent_name": agentName,
				"status":     "RUNNING",
			})
		broadcastWorkspaceEvent(h.hub, body.WorkspaceID, "agent.status",
			map[string]string{
				"agent_id":   body.AgentID,
				"agent_name": agentName,
				"status":     "RUNNING",
			})
	}

	receipt := map[string]string{"id": body.ID, "status": "RUNNING"}
	if body.HostChatWork {
		if hostChatManaged {
			receipt["host_chat_work"] = "v1"
		} else {
			receipt["host_chat_work"] = "external"
		}
	}
	writeJSON(w, http.StatusCreated, receipt)
}

// UpdateRun records the terminal state of an agent run by emitting
// the matching run.* journal entry. Also refreshes the agent's status
// and broadcasts real-time events for the dashboard.
// PATCH /api/v1/internal/runs/{runId}
//
// Post Phase J of unified-journal: there is no agent_runs row to UPDATE;
// the run is fully reconstructed from journal entries grouped by
// trace_id (== runID). Workspace + agent context is read from the
// run.started entry that was previously emitted by CreateRun.
func (h *InternalHandler) UpdateRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runId")
	var body struct {
		CompletedAt   string            `json:"completed_at,omitempty"`
		Status        string            `json:"status"`
		ExitCode      *int              `json:"exit_code"`
		ErrorMessage  *string           `json:"error_message"`
		Metadata      json.RawMessage   `json:"metadata"`
		HostChatProof *hostChatRunProof `json:"host_chat_proof,omitempty"`
	}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	validStatuses := map[string]bool{
		"RUNNING": true, "COMPLETED": true, "FAILED": true, "CANCELLED": true, "TIMEOUT": true,
	}
	if !validStatuses[body.Status] {
		replyError(w, http.StatusBadRequest, "Invalid status")
		return
	}

	terminal := map[string]bool{"COMPLETED": true, "FAILED": true, "CANCELLED": true, "TIMEOUT": true}

	// Look up workspace_id + agent_id from the run.started journal entry
	// belonging to this trace. Without this we can't broadcast events.
	var agentID, workspaceID string
	var startedTS string
	var agentName, agentCrew sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT je.workspace_id, je.agent_id, a.name, a.crew_id, je.ts
		 FROM journal_entries je
		 LEFT JOIN agents a ON a.id = je.agent_id AND a.workspace_id = je.workspace_id
		 WHERE je.trace_id = ? AND je.entry_type = 'run.started'
		 LIMIT 1`, runID,
	).Scan(&workspaceID, &agentID, &agentName, &agentCrew, &startedTS); err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "run not found")
			return
		}
		h.logger.Error("update run: lookup", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Tenant scope (PR-F24 F-5). The run's owning workspace comes from
	// its run.started journal entry, not from the request. A bound token
	// may only finalize runs in its own workspace; otherwise an agent
	// that enumerated a run id could flip a foreign tenant's run status
	// (and trip its consolidator / dashboard events). Master-token
	// (host-side) callers have an empty scope and are unaffected. 404,
	// not 403, so we don't confirm the run exists in another tenant.
	if scope := InternalTokenWorkspaceFromContext(r.Context()); scope != "" && scope != workspaceID {
		replyError(w, http.StatusNotFound, "run not found")
		return
	}

	if crew := InternalTokenCrewFromContext(r.Context()); crew != "" && crew != agentCrew.String {
		replyError(w, http.StatusNotFound, "run not found")
		return
	}

	if h.rejectRecoveredStopWrite(w, r, workspaceID, agentID, runID) {
		return
	}

	if h.applyHostChatWorkProof(w, r, runID, body.Status, startedTS, body.CompletedAt, body.ExitCode, body.ErrorMessage, body.Metadata, body.HostChatProof) {
		return
	}

	if !terminal[body.Status] {
		// Non-terminal updates (i.e. status=RUNNING) are no-ops post-J:
		// the run is already RUNNING from CreateRun's run.started entry.
		writeJSON(w, http.StatusOK, map[string]string{"id": runID, "status": body.Status})
		return
	}

	// A durable work attempt has one settlement owner. Ignore caller-supplied
	// terminal status/output and project only its fenced, persisted outcome.
	projection, workOwned, projectionErr := work.NewStore(h.db).RunProjection(r.Context(), runID)
	if projectionErr != nil {
		h.logger.Error("update run: read work outcome", "run_id", runID, "error", projectionErr)
		replyError(w, http.StatusInternalServerError, "Could not read work outcome")
		return
	}
	if workOwned {
		if projection.WorkspaceID != workspaceID || projection.AgentID != agentID || (projection.CrewID != "" && projection.CrewID != agentCrew.String) {
			replyError(w, http.StatusConflict, "Work outcome is not confirmed")
			return
		}
		if projection.Ready {
			body.CompletedAt = projection.Result.CompletedAt
			body.Status = projection.Status
			body.ExitCode = projection.Result.ExitCode
			body.ErrorMessage = projection.Result.ErrorMessage
			body.Metadata, _ = json.Marshal(projection.Result.Metadata)
		}
	}

	// Idempotency guard: if a terminal run.* entry already exists for this
	// trace, treat the call as a no-op success. Sidecar retries (network
	// blip, 503 retry) would otherwise append duplicate run.completed/
	// run.failed/... rows, polluting the timeline and double-counting the
	// run in KPIs.
	var existingTerminal sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT entry_type FROM journal_entries
		 WHERE trace_id = ? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')
		 LIMIT 1`, runID,
	).Scan(&existingTerminal); err == nil && existingTerminal.Valid {
		// Already terminal — acknowledge with the already-recorded status
		// rather than the new one, so retries don't appear to "succeed"
		// at flipping a finished run.
		statusFromEntry := strings.ToUpper(strings.TrimPrefix(existingTerminal.String, "run."))
		if workOwned && projection.Ready && statusFromEntry != body.Status {
			replyError(w, http.StatusConflict, "Run history disagrees with confirmed work outcome")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": runID, "status": statusFromEntry})
		return
	} else if err != nil && err != sql.ErrNoRows {
		h.logger.Error("update run: terminal-exists check", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Older attempts have no staged result. Their existing terminal event is
	// still an idempotent acknowledgement above; without one they must wait
	// for an authoritative result, never accept a caller's invented terminal.
	if workOwned && !projection.Ready {
		replyError(w, http.StatusConflict, "Work outcome is not confirmed")
		return
	}

	// Emit the terminal journal entry. This is the source-of-truth write.
	entryType := terminalEntryType(body.Status)
	severity := journal.SeverityInfo
	if body.Status == "FAILED" || body.Status == "TIMEOUT" {
		severity = journal.SeverityError
	}
	payload := map[string]any{}
	if body.ExitCode != nil {
		payload["exit_code"] = *body.ExitCode
	}
	if body.ErrorMessage != nil && *body.ErrorMessage != "" {
		payload["error_message"] = *body.ErrorMessage
	}
	if body.Metadata != nil {
		var md map[string]any
		if err := json.Unmarshal(body.Metadata, &md); err == nil && md != nil {
			payload["metadata"] = md
		}
	}
	emit := h.journal.Emit
	entryID := "run-terminal:" + runID
	if workOwned {
		synchronous, ok := h.journal.(journal.SyncEmitter)
		if !ok {
			replyError(w, http.StatusServiceUnavailable, "Durable run journal unavailable")
			return
		}
		emit = synchronous.EmitSync
		// Stable identity prevents two concurrent projectors from appending
		// duplicate terminal entries, including across server processes.
		entryID = "work-terminal:" + runID
	}
	if replay, ok := h.journal.(journal.ReplaySyncEmitter); ok {
		started, err := time.Parse(time.RFC3339Nano, startedTS)
		if err != nil {
			replyError(w, http.StatusInternalServerError, "Invalid original run timestamp")
			return
		}
		var metadata map[string]any
		if body.Metadata != nil {
			decoder := json.NewDecoder(bytes.NewReader(body.Metadata))
			decoder.UseNumber()
			_ = decoder.Decode(&metadata)
		}
		eventTime, err := journal.RunTerminalEventTime(started, body.CompletedAt)
		if err != nil {
			replyError(w, http.StatusBadRequest, "Invalid captured completion timestamp")
			return
		}
		entry := journal.RunTerminalReplay(runID, workspaceID, agentID, eventTime, entryType, workOwned, body.ExitCode, body.ErrorMessage, metadata)
		emit = func(ctx context.Context, _ journal.Entry) (string, error) {
			id, _, err := replay.EmitReplaySync(ctx, entry)
			return id, err
		}
	}
	if _, err := emit(r.Context(), journal.Entry{
		ID:          entryID,
		WorkspaceID: workspaceID,
		AgentID:     agentID,
		Type:        entryType,
		Severity:    severity,
		ActorType:   journal.ActorSidecar,
		Summary:     fmt.Sprintf("run %s %s", shortRunID(runID), entryType[len("run."):]),
		Payload:     payload,
		TraceID:     runID,
	}); err != nil {
		h.logger.Error("update run: emit terminal", "error", err, "run_id", runID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if body.Status == "FAILED" {
		md, _ := payload["metadata"].(map[string]any)
		h.noteRunCredentialRejection(r.Context(), agentID, runID, startedTS, md)
	}

	// Post-run outcome verdict (#1403): fire-and-forget, same pattern as
	// the sleep-time consolidator trigger below — never blocks the
	// response, never fails the run it narrates. Skipped for CANCELLED
	// (a user-aborted run has no goal outcome to assess) and whenever
	// the run_summary aux slot has no buildable provider (SetRunVerdict
	// wired nil) or the workspace has the feature flag off.
	// A run in a chat that worked with artifacts (artifactLearningBlocked) feeds no learning
	// (verdict summaries and consolidation read it later); an unanswerable lookup feeds none either.
	blocked, scopeErr := artifactLearningBlocked(r.Context(), h.db, runID)
	learns := scopeErr == nil && !blocked
	if scopeErr != nil {
		h.logger.Warn("run artifact scope lookup failed; no verdict or consolidation for this run", "run_id", runID, "error", scopeErr)
	}
	if learns && body.Status != "CANCELLED" && h.runVerdict != nil {
		h.verdictWG.Add(1)
		finish := beginBackgroundWork()
		go func() {
			defer finish()
			defer h.verdictWG.Done()
			h.generateRunVerdict(context.Background(), workspaceID, agentID, runID)
		}()
	}

	// Refresh the agent's atomic status. RUNNING when another run for
	// the same agent is still active (no terminal yet for that trace),
	// IDLE / ERROR otherwise. The subquery counts active runs in the
	// journal: traces with a run.started but no terminal entry.
	now := time.Now().UTC().Format(time.RFC3339)
	failedStatus := "IDLE"
	if body.Status == "FAILED" || body.Status == "TIMEOUT" {
		failedStatus = "ERROR"
	}
	if body.Status == "CANCELLED" {
		var stopMeta struct {
			Origin string `json:"stop_origin"`
		}
		if json.Unmarshal(body.Metadata, &stopMeta) == nil && stopMeta.Origin == "agent_stop" {
			failedStatus = "STOPPED"
		}
	}
	agentStatus := failedStatus
	if agentID != "" {
		if _, err := h.db.ExecContext(r.Context(), `
			UPDATE agents SET status = CASE
				WHEN (
					SELECT COUNT(DISTINCT je1.trace_id)
					FROM journal_entries je1
					WHERE je1.workspace_id = ?
					  AND je1.agent_id = ?
					  AND je1.entry_type = 'run.started'
					  AND je1.trace_id != ?
					  AND NOT EXISTS (
					    SELECT 1 FROM journal_entries je2
					    WHERE je2.workspace_id = je1.workspace_id
					      AND je2.trace_id = je1.trace_id
					      AND je2.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (je2.entry_type<>'run.recovered_stop' OR je2.agent_id=je1.agent_id)
					  )
				) > 0 THEN 'RUNNING'
				ELSE ?
			END, updated_at = ? WHERE id = ?`,
			workspaceID, agentID, runID, failedStatus, now, agentID); err != nil {
			h.logger.Debug("update agent status on run completion", "error", err, "agent_id", agentID)
		}
		var readBack string
		if err := h.db.QueryRowContext(r.Context(), "SELECT status FROM agents WHERE id = ?", agentID).Scan(&readBack); err == nil {
			agentStatus = readBack
		}
	}

	// Sleep-time trigger: when an agent run completes successfully,
	// notify the post-run consolidator trigger so it can fire the
	// extraction pass while the agent is between tasks (PRD §8.1).
	// Only on COMPLETED — failed / cancelled / timeout runs don't
	// produce stable signal for consolidation, and triggering on
	// them would just generate noisy proposals.
	//
	// The trigger does its own per-(workspace, crew) debouncing and
	// fires the consolidation pass asynchronously, so this call
	// never blocks the response. agentID → crew_id lookup is a tiny
	// extra SELECT, but only happens once per run completion.
	if learns && body.Status == "COMPLETED" && h.postRunTrigger != nil && agentID != "" {
		var crewID, crewSlug sql.NullString
		if err := h.db.QueryRowContext(r.Context(), `
			SELECT c.id, c.slug
			FROM agents a
			LEFT JOIN crews c ON c.id = a.crew_id
			WHERE a.id = ?`, agentID).Scan(&crewID, &crewSlug); err != nil {
			h.logger.Debug("post-run trigger: agent → crew lookup",
				"error", err, "agent_id", agentID)
		} else if crewID.Valid && crewSlug.Valid {
			// Fire on a fresh background context so the trigger
			// outlives the HTTP request that birthed it; the
			// trigger itself spawns a goroutine for the actual
			// consolidator run.
			h.postRunTrigger.OnRunCompleted(context.Background(),
				workspaceID, crewID.String, crewSlug.String)
		}
	}

	// Broadcast — same event names and payloads the dashboard already
	// listens to, so frontends don't need rewiring.
	eventType := "run.completed"
	if body.Status == "FAILED" || body.Status == "CANCELLED" || body.Status == "TIMEOUT" {
		eventType = "run.failed"
	}
	runEvent := map[string]string{
		"run_id":     runID,
		"agent_id":   agentID,
		"agent_name": agentName.String,
		"status":     body.Status,
	}
	var runMeta struct {
		DocumentTask bool `json:"native_runtime_stopped"`
	}
	if json.Unmarshal(body.Metadata, &runMeta) == nil && runMeta.DocumentTask {
		// Its reason is in the document, for the person who asked; Activity
		// has none.
		runEvent["document_task"] = "true"
	}
	broadcastWorkspaceEvent(h.hub, workspaceID, eventType, runEvent)
	broadcastWorkspaceEvent(h.hub, workspaceID, "agent.status",
		map[string]string{
			"agent_id":   agentID,
			"agent_name": agentName.String,
			"status":     agentStatus,
		})

	writeJSON(w, http.StatusOK, map[string]string{"id": runID, "status": body.Status})
}

// generateRunVerdict fetches the run's journal entries and asks
// runverdict to produce+emit an outcome verdict (#1403). Called on a
// background context (outlives the HTTP request that spawned it, same
// pattern as OnRunCompleted below); swallows its own errors at Debug
// level since a verdict is a best-effort narrative aid, never allowed
// to surface as a caller-visible failure.
func (h *InternalHandler) generateRunVerdict(ctx context.Context, workspaceID, agentID, runID string) {
	if h.runVerdict == nil {
		return
	}
	enabled, err := featureflags.IsEnabled(ctx, h.db, workspaceID, runVerdictFlagKey)
	if err != nil {
		h.logger.Debug("run verdict: feature flag check", "error", err, "run_id", runID)
		return
	}
	if !enabled {
		return
	}

	// Emit queues entries for async background write (internal/journal
	// emit.go's Writer.Emit returns as soon as the entry is queued, not
	// once it's durable). The terminal entry this goroutine was spawned
	// right after may not have hit h.db yet — force the drain before
	// reading it back, or the entry count check below can under-count
	// and skip a run that genuinely has activity.
	if err := h.journal.Flush(ctx); err != nil {
		h.logger.Debug("run verdict: flush before read", "error", err, "run_id", runID)
	}

	// The verdict is written from what was said in the run's chat, so it keeps
	// that chat's audience. Without the chat there is no telling who may read it.
	var chatID string
	if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(json_extract(payload,'$.chat_id')),'') FROM journal_entries
		WHERE workspace_id=? AND trace_id=? AND entry_type='run.started' AND json_valid(payload)`, workspaceID, runID).Scan(&chatID); err != nil {
		h.logger.Debug("run verdict: source chat", "error", err, "run_id", runID)
		return
	}

	entries, _, err := journal.List(ctx, h.db, journal.Query{WorkspaceID: workspaceID, TraceID: runID, Limit: 500})
	if err != nil {
		h.logger.Debug("run verdict: fetch entries", "error", err, "run_id", runID)
		return
	}

	var crewID sql.NullString
	if agentID != "" {
		if err := h.db.QueryRowContext(ctx, "SELECT crew_id FROM agents WHERE id = ?", agentID).Scan(&crewID); err != nil {
			h.logger.Debug("run verdict: crew lookup", "error", err, "agent_id", agentID)
		}
	}

	base := journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID.String,
		AgentID:     agentID,
		TraceID:     runID,
	}
	if chatID != "" {
		base.Payload = map[string]any{"chat_id": chatID}
	}
	// Resolved here rather than held on the handler: an aux-slot edit made
	// while the server was up must reach THIS verdict (#1556) — including
	// the slot's per-call budget, which bounds the model call below. ctx is
	// a background context (this runs after the request that spawned it has
	// returned), so without that budget nothing here has a deadline (#1615).
	provider, model, budget := h.runVerdict()
	if err := runverdict.GenerateAndEmit(ctx, h.journal, provider, model, budget, base, entries); err != nil {
		h.logger.Debug("run verdict: generate", "error", err, "run_id", runID)
	}
	// Same async-queue caveat as above: drain the verdict entry itself
	// so it's immediately visible to readers (UI polling right after
	// this goroutine completes, tests reading h.db directly).
	if err := h.journal.Flush(ctx); err != nil {
		h.logger.Debug("run verdict: flush after emit", "error", err, "run_id", runID)
	}
}

// shortRunID returns the first 8 characters of a run id for use in
// human-readable summaries; falls back to the full id when shorter.
func shortRunID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// terminalEntryType maps an agent_runs.status (legacy enum) to the
// equivalent journal EntryType. Caller is expected to have already
// checked the status is terminal.
func terminalEntryType(status string) journal.EntryType {
	switch status {
	case "COMPLETED":
		return journal.EntryRunCompleted
	case "FAILED":
		return journal.EntryRunFailed
	case "CANCELLED":
		return journal.EntryRunCancelled
	case "TIMEOUT":
		return journal.EntryRunTimeout
	default:
		return journal.EntryRunFailed
	}
}

// A recovered stop is audit-only. Late sidecar messages cannot turn it into
// a normal run, produce an outcome, or launch follow-up work.
func (h *InternalHandler) rejectRecoveredStopWrite(w http.ResponseWriter, r *http.Request, workspace, agent, run string) bool {
	stopped, err := journal.HasRecoveredStop(r.Context(), h.db, workspace, agent, run)
	if err != nil {
		replyInternalError(w, h.logger, "check recovered stop", err)
		return true
	}
	if stopped {
		replyError(w, http.StatusConflict, "Run was stopped during recovery without a recorded start")
		return true
	}
	return false
}
