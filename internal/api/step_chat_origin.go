package api

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
)

// withStepChatOrigin binds the journal entries about work from chatID to the
// chat behind the routine run of that step, so they keep its readers after the
// run is deleted. Until then the chat itself names the run, so a failed lookup
// leaves nothing open and the work goes on.
func withStepChatOrigin(ctx context.Context, db *sql.DB, logger *slog.Logger, workspaceID, chatID string) context.Context {
	chat, err := chataudience.StepChatSource(ctx, db, workspaceID, chatID)
	if err != nil {
		logger.Warn("chat behind the step's run", "error", err, "chat_id", chatID)
		return ctx
	}
	return journal.WithRoutineChat(ctx, chataudience.RoutineChatKey, chat)
}
