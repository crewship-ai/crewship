package api

import (
	"database/sql"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// AgentInboxHandler serves GET /api/v1/agents/{agentId}/inbox — a
// consolidated "what's waiting on this agent" payload used by the Crews
// preview panel (Phase 10). One round-trip instead of four parallel
// fetches from the client.
type AgentInboxHandler struct {
	db     *sql.DB
	logger *slog.Logger
}

func NewAgentInboxHandler(db *sql.DB, logger *slog.Logger) *AgentInboxHandler {
	return &AgentInboxHandler{db: db, logger: logger}
}

type agentInboxResponse struct {
	Unavailable         []string         `json:"unavailable,omitempty"`
	ApprovalsPending    int              `json:"approvals_pending"`
	AssignmentsOpen     int              `json:"assignments_open"`
	EscalationsOpen     int              `json:"escalations_open"`
	PeerMessages        []peerMessageRow `json:"peer_messages"`
	CostUSDThisMonth    float64          `json:"cost_usd_this_month"`
	LLMCallsThisMonth   int              `json:"llm_calls_this_month"`
	TokensUsedThisMonth int64            `json:"tokens_used_this_month"`
}

type peerMessageRow struct {
	ID            string  `json:"id"`
	FromAgentName string  `json:"from_agent_name"`
	FromAgentSlug string  `json:"from_agent_slug"`
	ToAgentName   *string `json:"to_agent_name,omitempty"`
	ToAgentSlug   *string `json:"to_agent_slug,omitempty"`
	Question      string  `json:"question"`
	Response      *string `json:"response,omitempty"`
	Escalated     bool    `json:"escalated"`
	DurationMs    *int64  `json:"duration_ms,omitempty"`
	Status        string  `json:"status"`
	CreatedAt     string  `json:"created_at"`
	Direction     string  `json:"direction"` // "incoming" or "outgoing"
}

// Handle serves the consolidated inbox. Agent must belong to the caller's
// workspace; cross-tenant reads return 404 (indistinguishable from
// "agent doesn't exist").
func (h *AgentInboxHandler) Handle(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusUnauthorized, "workspace required")
		return
	}
	agentID := r.PathValue("agentId")
	if agentID == "" {
		replyError(w, http.StatusBadRequest, "agentId required")
		return
	}

	var crewID sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		`SELECT crew_id FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		agentID, workspaceID).Scan(&crewID)
	if err == sql.ErrNoRows {
		replyError(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		h.logger.Error("inbox: lookup agent", "err", err, "agent_id", agentID)
		replyError(w, http.StatusInternalServerError, "lookup failed")
		return
	}

	resp := agentInboxResponse{PeerMessages: []peerMessageRow{}}

	// Approvals pending
	approvalViewer := ""
	if user := UserFromContext(r.Context()); user != nil {
		approvalViewer = user.ID
	}
	approvalArgs := append([]any{workspaceID, agentID}, chataudience.VerifiedRunApprovalReadArgs(approvalViewer)...)
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM approvals_queue aq WHERE workspace_id=? AND agent_id=? AND status='pending' AND (`+chataudience.RunApprovalVisibilitySQL+`)`,
		approvalArgs...).Scan(&resp.ApprovalsPending); err != nil {
		h.logger.Warn("inbox: approvals count", "err", err, "agent_id", agentID)
		resp.Unavailable = append(resp.Unavailable, "approvals")
	}

	// Writers use PENDING/RUNNING; retain legacy lowercase queued rows too. The
	// counts hold what the person finds in the lists.
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM assignments a WHERE a.workspace_id = ? AND a.assigned_to_id = ? AND UPPER(a.status) IN ('PENDING', 'QUEUED', 'RUNNING') AND `+chataudience.AssignmentReadSQL("a"),
		append([]any{workspaceID, agentID}, chataudience.HandedWorkReadArgs(approvalViewer)...)...).Scan(&resp.AssignmentsOpen); err != nil {
		h.logger.Warn("inbox: assignments count", "err", err, "agent_id", agentID)
		resp.Unavailable = append(resp.Unavailable, "assignments")
	}

	// Escalations: this agent raised them, not yet finished with.
	//
	// NOT IN over the TERMINAL statuses, matching countPendingEscalations in
	// crewship_escalation_cap.go. Two reasons, and the second is why this
	// counted nothing at all until now:
	//
	//   · Direction. A status added to the vocabulary later reads as
	//     OUTSTANDING and appears in the badge, rather than disappearing from
	//     an IN list nobody remembered to extend. EXPIRED and CANCELLED are
	//     exactly that case, added after this query was written.
	//   · Casing. The IN list here was ('pending', 'open') — lowercase, against
	//     a column that stores PENDING / RESOLVED / EXPIRED / CANCELLED
	//     (escalation_lifecycle.go; the schema default is 'PENDING'). 'open'
	//     was never a status at all. The count was structurally zero, so the
	//     Crews preview panel showed an empty badge for a full queue.
	//
	// The constants rather than literals, so a rename moves this with them.
	viewerID := ""
	if user := UserFromContext(r.Context()); user != nil {
		viewerID = user.ID
	}
	escalationArgs := []any{workspaceID, agentID, escalationStatusResolved, escalationStatusExpired, escalationStatusCancelled}
	escalationArgs = append(escalationArgs, chataudience.EscalationReadArgs(viewerID)...)
	if err := h.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM escalations e WHERE e.workspace_id=? AND e.from_agent_id=? AND e.status NOT IN (?,?,?) AND `+chataudience.EscalationReadSQL+``, escalationArgs...).Scan(&resp.EscalationsOpen); err != nil {
		h.logger.Warn("inbox: escalations count", "err", err, "agent_id", agentID)
		resp.Unavailable = append(resp.Unavailable, "escalations")
	}

	// Peer messages involving this agent (either direction), 20 most recent
	if crewID.Valid && crewID.String != "" {
		rows, err := h.db.QueryContext(r.Context(), `
			SELECT pc.id,
			       from_a.name, from_a.slug,
			       to_a.name, to_a.slug,
			       pc.question, pc.response, pc.status, pc.created_at,
			       pc.from_agent_id, pc.escalated, pc.duration_ms
			FROM peer_conversations pc
			JOIN agents from_a ON from_a.id = pc.from_agent_id
			LEFT JOIN agents to_a ON to_a.id = pc.to_agent_id
			WHERE pc.workspace_id = ? AND pc.crew_id = ?
			  AND (pc.from_agent_id = ? OR pc.to_agent_id = ?)
			  AND `+chataudience.PeerConversationReadSQL("pc")+`
			ORDER BY pc.created_at DESC
			LIMIT 20
		`, append([]any{workspaceID, crewID.String, agentID, agentID}, chataudience.HandedWorkReadArgs(viewerID)...)...)
		if err != nil {
			h.logger.Warn("inbox: peer messages", "err", err, "agent_id", agentID)
			resp.Unavailable = append(resp.Unavailable, "peers")
		} else {
			defer rows.Close()
			for rows.Next() {
				var pm peerMessageRow
				var fromID string
				var escalated sql.NullInt64
				var duration sql.NullInt64
				var response sql.NullString
				if err := rows.Scan(&pm.ID, &pm.FromAgentName, &pm.FromAgentSlug,
					&pm.ToAgentName, &pm.ToAgentSlug,
					&pm.Question, &response, &pm.Status, &pm.CreatedAt,
					&fromID, &escalated, &duration); err != nil {
					h.logger.Warn("inbox: peer messages scan", "err", err, "agent_id", agentID)
					resp.Unavailable = append(resp.Unavailable, "peers")
					continue
				}
				if fromID == agentID {
					pm.Direction = "outgoing"
				} else {
					pm.Direction = "incoming"
				}
				if response.Valid && response.String != "" {
					s := response.String
					pm.Response = &s
				}
				pm.Escalated = escalated.Valid && escalated.Int64 != 0
				if duration.Valid {
					d := duration.Int64
					pm.DurationMs = &d
				}
				resp.PeerMessages = append(resp.PeerMessages, pm)
			}
			if err := rows.Err(); err != nil {
				h.logger.Warn("inbox: peer messages iteration", "err", err, "agent_id", agentID)
				resp.Unavailable = append(resp.Unavailable, "peers")
			}
		}
	}

	// Cost aggregation for the current calendar month (paymaster ledger).
	// SUM over cost_ledger rows where agent_id matches. Table may not exist
	// in older workspaces — tolerate the failure silently rather than 500
	// the whole inbox.
	monthStart := time.Now().UTC().Format("2006-01") + "-01T00:00:00.000Z"
	var costUSD sql.NullFloat64
	var callCount sql.NullInt64
	var tokenTotal sql.NullInt64
	if err := h.db.QueryRowContext(r.Context(), `
		SELECT COALESCE(SUM(cost_usd), 0), COUNT(*), COALESCE(SUM(input_tokens + output_tokens), 0)
		FROM cost_ledger
		WHERE workspace_id = ? AND agent_id = ? AND ts >= ?
	`, workspaceID, agentID, monthStart).Scan(&costUSD, &callCount, &tokenTotal); err != nil {
		h.logger.Debug("inbox: cost ledger (may be missing table)", "err", err, "agent_id", agentID)
		resp.Unavailable = append(resp.Unavailable, "cost")
	} else {
		resp.CostUSDThisMonth = costUSD.Float64
		resp.LLMCallsThisMonth = int(callCount.Int64)
		resp.TokensUsedThisMonth = tokenTotal.Int64
	}

	writeCostAwareJSON(w, r, http.StatusOK, resp)
}
