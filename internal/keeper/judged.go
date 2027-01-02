package keeper

import (
	"context"
	"database/sql"
	"log/slog"
)

// Judged is the agent and the crew a review is about. AgentID is for the cost
// ledger and is empty when the agent is not one of the crew, so that a review
// is never billed to a stranger. The names are for the model and never an ID.
type Judged struct {
	AgentID, AgentName, CrewName string
}

// JudgedAgent looks up who a review of a tool call or of a failure is about.
// Callers have IDs from a run or from a request, and only the database knows
// that they belong together and what they are called.
func JudgedAgent(ctx context.Context, db *sql.DB, logger *slog.Logger, workspaceID, crewID, agentID string) Judged {
	out := Judged{AgentName: "an agent", CrewName: "a crew"}
	look := func(dest *string, query string, args ...any) bool {
		err := db.QueryRowContext(ctx, query, args...).Scan(dest)
		if err != nil && err != sql.ErrNoRows {
			logger.Warn("keeper: name for a review", "error", err)
		}
		return err == nil
	}
	if agentID != "" && look(&out.AgentName, `SELECT name FROM agents WHERE id=? AND workspace_id=? AND (?='' OR crew_id=?)`, agentID, workspaceID, crewID, crewID) {
		out.AgentID = agentID
	}
	if crewID != "" {
		look(&out.CrewName, `SELECT name FROM crews WHERE id=? AND workspace_id=?`, crewID, workspaceID)
	}
	return out
}
