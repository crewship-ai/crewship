package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

// NetworkRequest seeds a synthetic denial through the production request
// recorder. Registration is restricted to WithE2EFixtures.
func (h *E2EFixtureHandler) NetworkRequest(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" || UserFromContext(r.Context()) == nil {
		replyError(w, http.StatusUnauthorized, "auth required")
		return
	}
	if role := RoleFromContext(r.Context()); role != "OWNER" && role != "ADMIN" {
		replyError(w, http.StatusForbidden, "workspace administration required")
		return
	}
	var body struct {
		AgentID string `json:"agent_id"`
		ChatID  string `json:"chat_id"`
		Host    string `json:"host"`
		Port    int    `json:"port"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid body")
		return
	}
	host, port, ok := deniedNetworkTarget(body.Host, body.Port)
	if !ok || host != body.Host || !strings.HasSuffix(host, ".example.test") || body.AgentID == "" || body.ChatID == "" {
		replyError(w, http.StatusBadRequest, "provide an agent, chat and synthetic example.test authority")
		return
	}
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin network request fixture", err)
		return
	}
	defer tx.Rollback()

	var crewID string
	err = tx.QueryRowContext(ctx, `
		SELECT c.id
		FROM chats ch
		JOIN agents a ON a.id = ch.agent_id AND a.workspace_id = ch.workspace_id
		JOIN crews c ON c.id = a.crew_id AND c.workspace_id = a.workspace_id
		WHERE ch.id = ? AND a.id = ? AND ch.workspace_id = ?
		    AND a.deleted_at IS NULL AND c.deleted_at IS NULL`,
		body.ChatID, body.AgentID, workspaceID).Scan(&crewID)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "fixture chat not found in the agent's crew")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "find network request fixture chat", err)
		return
	}
	requestID, err := recordCrewNetworkRequest(ctx, tx, workspaceID, crewID, host, port, &networkRequestOrigin{
		RunID:   "e2e-network-" + body.ChatID,
		ChatID:  body.ChatID,
		AgentID: body.AgentID,
	})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		replyInternalError(w, h.logger, "seed network request fixture", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"request_id": requestID})
}
