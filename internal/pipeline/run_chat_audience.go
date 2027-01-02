package pipeline

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
)

// withRunChatAudience binds a run's journal entries to the chat whose readers
// decide about it, and reports whether its content is closed to others.
func withRunChatAudience(ctx context.Context, db *sql.DB, workspaceID, runID string) (context.Context, bool, error) {
	shared, chat, err := chataudience.RoutineRunChat(ctx, db, workspaceID, runID)
	if err != nil {
		return ctx, true, err
	}
	return journal.WithRoutineChat(ctx, chataudience.RoutineChatKey, chat), !shared, nil
}

// bindChatAudience does so for a top-level run about to start. Runs it calls
// inherit the binding through ctx and never have a row of their own. A dry run
// has no row either: only one that a person started is theirs to show. When the
// audience cannot be read, the live events go out without content.
func (e *Executor) bindChatAudience(ctx context.Context, in RunInput, runID string) (context.Context, bool) {
	if e.store == nil || e.store.db == nil {
		return ctx, false
	}
	if in.Mode == ModeDryRun {
		return ctx, in.InvokingUserID == "" || in.InvokingAgentID != "" || in.ReplayOf != ""
	}
	ctx, private, err := withRunChatAudience(ctx, e.store.db, in.WorkspaceID, runID)
	if err != nil {
		e.persistWarn("run chat audience", runID, err)
		return ctx, true
	}
	return ctx, private
}
