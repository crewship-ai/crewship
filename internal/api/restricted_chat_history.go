package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/chatrunstate"
)

func restrictedChatHistory(db *sql.DB, runs *restrictedRunRegistry, w http.ResponseWriter, r *http.Request) bool {
	user := UserFromContext(r.Context())
	if user == nil {
		return false
	}
	store := access.Store{DB: db}
	restricted, err := store.HasRestrictedMembership(r.Context(), user.ID)
	if err != nil {
		replyHistoryUnavailable(w, nil, http.StatusServiceUnavailable, r.PathValue("chatId"), err)
		return true
	}
	if !restricted {
		return false
	}
	chat := r.PathValue("chatId")
	workspace := WorkspaceIDFromContext(r.Context())
	var agent string
	if err = db.QueryRowContext(r.Context(), `SELECT agent_id FROM chats WHERE id=? AND workspace_id=?`, chat, workspace).Scan(&agent); err != nil {
		replyError(w, http.StatusNotFound, "Chat not found")
		return true
	}
	entries, err := store.ContextEntriesForChat(r.Context(), user.ID, workspace, agent, chat)
	if err != nil {
		replyError(w, http.StatusNotFound, "Chat not found")
		return true
	}
	result := []map[string]string{}
	lastRole := ""
	for _, entry := range entries {
		if entry.Kind == access.ContextHistory {
			result = append(result, map[string]string{"id": entry.ID, "role": entry.Role, "content": entry.Content, "ts": entry.CreatedAt})
			lastRole = entry.Role
		}
	}
	state := chatrunstate.State{Status: chatrunstate.Idle, Revision: int64(len(result))}
	if n := len(result); n > 0 {
		state.LastMessageID = result[n-1]["id"]
	}
	state.Status = restrictedRunStatus(r.Context(), db, runs, workspace, chat, user.ID, lastRole)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":        result,
		"revision":        state.Revision,
		"last_message_id": state.LastMessageID,
		"run_state":       state,
	})
	return true
}

// restrictedRunStatus derives a restricted chat's run status (chat recovery,
// PRD 6.0 O5). A restricted run saves the user's message before it starts and
// the reply only when it completes; it never saves a partial reply, so
// partial_saved is always false here.
func restrictedRunStatus(ctx context.Context, db *sql.DB, runs *restrictedRunRegistry, workspace, chat, user, lastRole string) chatrunstate.Status {
	running, stopped := false, false
	if runs != nil {
		running, stopped = runs.chatState(workspace, chat, user)
	}
	switch {
	case running:
		return chatrunstate.Running
	case stopped:
		// The latest run of this caller ended by an explicit Stop. A stopped
		// attempt is revoked, which withdraws its question from the history
		// too, so the transcript alone cannot tell this apart from idle.
		return chatrunstate.Stopped
	case lastRole == "":
		return chatrunstate.Idle
	case lastRole != "user":
		return chatrunstate.Completed
	}
	// The newest message is a question with no saved reply and nothing runs
	// here: the latest attempt's recorded outcome tells why.
	var outcome string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(o.state,'') FROM access_attempts a
		LEFT JOIN access_attempt_outcomes o ON o.attempt_id = a.id
		WHERE a.chat_id = ? AND a.workspace_id = ?
		ORDER BY a.generation DESC LIMIT 1`, chat, workspace).Scan(&outcome)
	switch {
	case errors.Is(err, sql.ErrNoRows), err != nil:
		return chatrunstate.Idle
	case outcome == "canceled":
		return chatrunstate.Stopped
	case outcome == "completed", outcome == "denied":
		return chatrunstate.Completed
	default:
		// No outcome (the server stopped mid-run) or a failed run that saved
		// no reply: the reply was interrupted before the agent finished.
		return chatrunstate.Interrupted
	}
}
