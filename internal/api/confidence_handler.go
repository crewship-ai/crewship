package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// ReportConfidence handles POST /api/v1/internal/report-confidence.
func (h *QueryHandler) ReportConfidence(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentID     string  `json:"agent_id"`
		CrewID      string  `json:"crew_id"`
		WorkspaceID string  `json:"workspace_id"`
		ChatID      string  `json:"chat_id"`
		Confidence  float64 `json:"confidence"`
		Reason      string  `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.AgentID == "" || body.CrewID == "" || body.Confidence < 0 || body.Confidence > 1 {
		replyError(w, http.StatusBadRequest, "agent_id and crew_id required, confidence must be 0-1")
		return
	}
	// #1186: crew_id is body-carried, so requireInternal's ?crew_id gate
	// never sees it. A crew-bound (crwv1) token may only report confidence
	// for its OWN crew's tasks (and escalate into its own crew); a
	// workspace-bound token's crew must resolve to the bound workspace.
	// The resolved-workspace re-check below stays as the layered defense.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &body.CrewID) {
		return
	}

	// Resolve task, workspace and chat from DB instead of trusting request body.
	var taskID, missionID, resolvedWsID string
	var resolvedChatID sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		`SELECT mt.id, mt.mission_id, m.workspace_id, ch.id
		 FROM mission_tasks mt
		 JOIN missions m ON m.id = mt.mission_id
		 LEFT JOIN chats ch ON ch.id = m.id
		 WHERE mt.assigned_agent_id = ? AND mt.status = 'IN_PROGRESS'
		   AND m.crew_id = ? AND m.status = 'IN_PROGRESS'
		 ORDER BY mt.updated_at DESC LIMIT 1`,
		body.AgentID, body.CrewID).Scan(&taskID, &missionID, &resolvedWsID, &resolvedChatID)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "no active task found for agent")
			return
		}
		h.logger.Error("lookup active task for confidence report", "error", err)
		replyError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	// PR-F24 F-4: the owning workspace is resolved from the DB (agent +
	// crew), not trusted from the body — so a bound ws-A token could
	// otherwise pass an agent/crew that resolves into ws-B and write a
	// foreign task's confidence. Enforce the binding against the resolved
	// workspace. 404 (matching the "no active task" path) so we don't
	// confirm the cross-tenant task exists.
	if scope := InternalTokenWorkspaceFromContext(r.Context()); scope != "" && scope != resolvedWsID {
		replyError(w, http.StatusNotFound, "no active task found for agent")
		return
	}

	if _, err := h.db.ExecContext(r.Context(),
		`UPDATE mission_tasks SET confidence = ? WHERE id = ?`,
		body.Confidence, taskID); err != nil {
		h.logger.Error("update task confidence", "error", err, "task_id", taskID)
		replyError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	var configJSON sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT c.escalation_config FROM crews c JOIN missions m ON m.crew_id = c.id WHERE m.id = ?`,
		missionID).Scan(&configJSON); err != nil && err != sql.ErrNoRows {
		h.logger.Error("load escalation config for confidence", "error", err, "mission_id", missionID)
		replyError(w, http.StatusInternalServerError, "failed to load escalation config")
		return
	}

	action := "none"
	if configJSON.Valid && configJSON.String != "" {
		var cfg orchestrator.EscalationConfig
		if err := json.Unmarshal([]byte(configJSON.String), &cfg); err == nil {
			if cfg.RequireApprovalBelow > 0 && body.Confidence < cfg.RequireApprovalBelow {
				action = "escalated"
				chatID := ""
				if resolvedChatID.Valid {
					chatID = resolvedChatID.String
				}
				h.autoEscalateForConfidence(r, body.AgentID, body.CrewID, resolvedWsID, chatID,
					taskID, body.Confidence, body.Reason)
			} else if cfg.NotifyThreshold > 0 && body.Confidence < cfg.NotifyThreshold {
				action = "notified"
				broadcastWorkspaceEvent(h.hub, resolvedWsID, "confidence.low",
					map[string]interface{}{
						"task_id": taskID, "mission_id": missionID,
						"confidence": body.Confidence, "reason": body.Reason,
					})
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"task_id": taskID, "confidence": body.Confidence, "action": action,
	})
}

func (h *QueryHandler) autoEscalateForConfidence(r *http.Request, agentID, crewID, workspaceID, chatID, taskID string, confidence float64, reason string) {
	// NOTE: json_extract is SQLite-specific. Crewship uses modernc.org/sqlite exclusively.
	var existing int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT 1 FROM escalations
		 WHERE crew_id = ? AND status = 'PENDING'
		   AND json_extract(metadata, '$.task_id') = ?
		   AND json_extract(metadata, '$.source') = 'auto_confidence_gate'`,
		crewID, taskID).Scan(&existing)
	if err == nil {
		return // already escalated
	}
	if err != sql.ErrNoRows {
		h.logger.Error("dedup check for auto-escalation failed", "error", err, "task_id", taskID)
		return // on DB error, skip escalation rather than risk duplicates
	}

	escalationID := generateCUID()
	if reason == "" {
		reason = "Low confidence reported"
	}
	metadata, _ := json.Marshal(map[string]string{"task_id": taskID, "source": "auto_confidence_gate"})

	_, err = h.db.ExecContext(r.Context(),
		`INSERT INTO escalations (id, workspace_id, crew_id, chat_id, from_agent_id, reason, context, type, metadata, status, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'TEXT', ?, 'PENDING', ?)`,
		escalationID, workspaceID, crewID, chatID, agentID,
		reason, fmt.Sprintf("Auto-escalated: confidence %.0f%% below threshold", confidence*100),
		string(metadata), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		h.logger.Error("create auto-escalation", "error", err, "task_id", taskID)
		return
	}

	// reason is agent-supplied (ReportConfidence's body.Reason) and this is a
	// workspace-wide broadcast reaching every connected member, so it gets the
	// same redaction CreateEscalation applies to its own escalation.created
	// broadcast (#2238) — this is the same event name, and until now it was
	// the one call site the changelog's claim about that broadcast forgot.
	broadcastWorkspaceEvent(h.hub, workspaceID, "escalation.created", map[string]string{"id": escalationID, "task_id": taskID, "reason": inbox.RedactSecrets(reason)})
}
