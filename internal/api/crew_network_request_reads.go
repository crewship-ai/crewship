package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type networkRequestCard struct {
	ID         string   `json:"id"`
	CrewID     string   `json:"crew_id"`
	CrewName   string   `json:"crew_name"`
	Host       string   `json:"host"`
	Port       int      `json:"port"`
	State      string   `json:"state"`
	CanApprove bool     `json:"can_approve"`
	Recipients []string `json:"recipients"`
	Reasons    []string `json:"reasons,omitempty"`
	AgentName  string   `json:"agent_name,omitempty"`
	AgentSlug  string   `json:"agent_slug,omitempty"`
	Attempts   int      `json:"attempts"`
	CreatedAt  string   `json:"created_at"`
	LastAt     string   `json:"last_requested_at"`
	ApprovedAt string   `json:"approved_at,omitempty"`
	ApprovedBy string   `json:"approved_by_name,omitempty"`
}

func (h *CrewHandler) listNetworkRequests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	workspace := WorkspaceIDFromContext(ctx)
	actor := UserFromContext(ctx)
	if actor == nil {
		replyError(w, 403, "Forbidden")
		return
	}
	chat, crew := r.PathValue("chatId"), r.PathValue("crewId")
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		replyInternalError(w, h.logger, "begin network request read", err)
		return
	}
	defer tx.Rollback()
	if chat != "" {
		if err := networkRequestChatAudience(ctx, tx, actor.ID, workspace, chat); err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, access.ErrDenied) {
				replyError(w, 404, "Chat not found")
			} else {
				replyInternalError(w, h.logger, "read chat audience", err)
			}
			return
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT q.id,c.id,c.name,q.host,q.port,q.state,
        COALESCE((SELECT a.name||char(31)||a.slug FROM crew_network_request_runs o JOIN agents a ON a.id=o.agent_id AND a.deleted_at IS NULL WHERE o.request_id=q.id AND (?='' OR o.chat_id=?) ORDER BY o.rowid DESC LIMIT 1),''),
        q.attempts,q.created_at,q.last_requested_at,COALESCE(q.approved_at,''),
        COALESCE((SELECT NULLIF(u.full_name,'') FROM users u WHERE u.id=q.approved_by),''),
        (SELECT json_group_array(reason) FROM (SELECT f.reason FROM crew_network_request_feedback f WHERE f.request_id=q.id AND f.reason<>'' AND (?='' OR f.chat_id=?) ORDER BY f.updated_at DESC LIMIT 10))
        FROM crew_network_requests q
        JOIN crews c ON c.id=q.crew_id AND c.deleted_at IS NULL
        WHERE c.workspace_id=? AND (?='' OR c.id=?) AND q.state<>'revoked'
        AND (?='' OR EXISTS(SELECT 1 FROM crew_network_request_runs origin WHERE origin.request_id=q.id AND origin.chat_id=?))
        ORDER BY q.last_requested_at DESC,q.id`, chat, chat, chat, chat, workspace, crew, crew, chat, chat)
	if err != nil {
		replyInternalError(w, h.logger, "read network requests", err)
		return
	}
	var cards []networkRequestCard
	for rows.Next() {
		var card networkRequestCard
		var reasons, agent string
		if err := rows.Scan(&card.ID, &card.CrewID, &card.CrewName, &card.Host, &card.Port, &card.State, &agent,
			&card.Attempts, &card.CreatedAt, &card.LastAt, &card.ApprovedAt, &card.ApprovedBy, &reasons); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "scan network request", err)
			return
		}
		card.AgentName, card.AgentSlug, _ = strings.Cut(agent, "\x1f")
		if err := json.Unmarshal([]byte(reasons), &card.Reasons); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "read request reasons", err)
			return
		}
		cards = append(cards, card)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		replyInternalError(w, h.logger, "read network requests", err)
		return
	}
	allowed := map[string]bool{}
	visible := []networkRequestCard{}
	for _, card := range cards {
		can, known := allowed[card.CrewID]
		if !known {
			err = h.authorizeNetworkExpansion(r, tx, card.CrewID, networkSpecificHost)
			if err != nil && !errors.Is(err, access.ErrDenied) && !errors.Is(err, sql.ErrNoRows) {
				replyInternalError(w, h.logger, "read network approval authority", err)
				return
			}
			can = err == nil
			allowed[card.CrewID] = can
		}
		if chat == "" && !can {
			continue
		}
		card.CanApprove = can && card.State == "pending_approval"
		card.Recipients = []string{"Workspace owners and admins", "Managers with access to manage " + card.CrewName}
		visible = append(visible, card)
	}
	writeJSON(w, 200, visible)
}

func networkRequestChatAudience(ctx context.Context, tx *sql.Tx, user, workspace, chat string) error {
	var agent string
	var restricted bool
	args := []any{user, chat, workspace}
	args = append(args, chataudience.Args(user)...)
	if err := tx.QueryRowContext(ctx, `SELECT a.id,EXISTS(SELECT 1 FROM workspace_members WHERE user_id=? AND access_mode='restricted')
    FROM chats c JOIN agents a ON a.id=c.agent_id AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL
    WHERE c.id=? AND c.workspace_id=? AND `+chataudience.VisibleSQL, args...).Scan(&agent, &restricted); err != nil {
		return err
	}
	if restricted {
		return access.CheckRestrictedChatAudience(ctx, tx, user, workspace, agent, chat)
	}
	return nil
}

func (h *CrewHandler) networkRequestFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason *string `json:"reason"`
		Remind bool    `json:"remind"`
	}
	if readJSONBounded(r, &body, 8192) != nil || (body.Reason != nil) == body.Remind {
		replyError(w, 400, "Send one reason or reminder")
		return
	}
	reason := ""
	if body.Reason != nil {
		reason = strings.TrimSpace(*body.Reason)
		if reason == "" || len(reason) > 2000 {
			replyError(w, 400, "Reason must be between 1 and 2000 bytes")
			return
		}
	}
	ctx := r.Context()
	actor := UserFromContext(ctx)
	if actor == nil {
		replyError(w, 403, "Forbidden")
		return
	}
	ws, chat, id := WorkspaceIDFromContext(ctx), r.PathValue("chatId"), r.PathValue("request")
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin request feedback", err)
		return
	}
	defer tx.Rollback()
	if err := networkRequestChatAudience(ctx, tx, actor.ID, ws, chat); err != nil {
		replyError(w, 404, "Chat not found")
		return
	}
	now := tsformat.Format(time.Now())
	result, err := tx.ExecContext(ctx, `UPDATE crew_network_requests SET last_requested_at=? WHERE id=? AND state='pending_approval' AND EXISTS(SELECT 1 FROM crew_network_request_runs o WHERE o.request_id=? AND o.chat_id=?)`, now, id, id, chat)
	if err != nil {
		replyInternalError(w, h.logger, "remind network approvers", err)
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		replyError(w, 404, "Pending request not found")
		return
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO crew_network_request_feedback(request_id,chat_id,user_id,reason,updated_at) VALUES(?,?,?,?,?)
        ON CONFLICT(request_id,chat_id,user_id) DO UPDATE SET reason=CASE WHEN excluded.reason='' THEN reason ELSE excluded.reason END,updated_at=excluded.updated_at`, id, chat, actor.ID, reason, now)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		replyInternalError(w, h.logger, "save network request feedback", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
