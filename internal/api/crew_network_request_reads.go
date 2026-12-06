package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/chataudience"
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
		var agent string
		args := append([]any{chat, workspace}, chataudience.Args(actor.ID)...)
		err := tx.QueryRowContext(ctx, `SELECT a.id FROM chats c JOIN agents a ON a.id=c.agent_id AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL WHERE c.id=? AND c.workspace_id=? AND `+chataudience.VisibleSQL, args...).Scan(&agent)
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, 404, "Chat not found")
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "read chat audience", err)
			return
		}
		var restricted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=? AND access_mode='restricted')`, actor.ID).Scan(&restricted); err != nil {
			replyInternalError(w, h.logger, "read chat access mode", err)
			return
		}
		if restricted {
			if err := access.CheckRestrictedChatAudience(ctx, tx, actor.ID, workspace, agent, chat); err != nil {
				replyError(w, 404, "Chat not found")
				return
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT q.id,c.id,c.name,q.host,q.port,q.state FROM crew_network_requests q
        JOIN crews c ON c.id=q.crew_id AND c.deleted_at IS NULL
        WHERE c.workspace_id=? AND (?='' OR c.id=?) AND q.state<>'revoked'
        AND (?='' OR EXISTS(SELECT 1 FROM crew_network_request_runs origin WHERE origin.request_id=q.id AND origin.chat_id=?))
        ORDER BY q.last_requested_at DESC,q.id`, workspace, crew, crew, chat, chat)
	if err != nil {
		replyInternalError(w, h.logger, "read network requests", err)
		return
	}
	var cards []networkRequestCard
	for rows.Next() {
		var card networkRequestCard
		if err := rows.Scan(&card.ID, &card.CrewID, &card.CrewName, &card.Host, &card.Port, &card.State); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "scan network request", err)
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
