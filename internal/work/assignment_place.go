package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AssignmentHold is why the work of an assignment cannot start by itself while
// somebody waits for it.
type AssignmentHold string

const (
	// HoldNone: it has started, has ended, or starts without the waiter's help.
	HoldNone AssignmentHold = ""
	// HoldNoPlace: the crew or the server has no free place, and the waiter's run
	// takes one.
	HoldNoPlace AssignmentHold = "no_place"
	// HoldCircle: its agent is busy and waits, directly or through others, for
	// the one who waits for it.
	HoldCircle AssignmentHold = "circle"
)

// AssignmentHold looks at the work of an assignment that the agent waiter wants
// to wait for. It runs on plain reads, like HostChatAdmission, and can be out of
// date as soon as it returns.
func (s *Store) AssignmentHold(ctx context.Context, assignmentID, waiter string) (AssignmentHold, error) {
	it, err := scanItem(s.db.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM work_items WHERE source=? AND domain_kind=? AND domain_id=? AND replay_of IS NULL`,
		SourceAssignment, DomainAssignment, assignmentID))
	if errors.Is(err, sql.ErrNoRows) {
		return HoldNone, nil
	}
	if err != nil {
		return HoldNone, fmt.Errorf("work: read the work of an assignment: %w", err)
	}
	if it.State != StateQueued {
		return HoldNone, nil
	}
	live, err := s.countLiveTx(ctx, s.db)
	if err != nil {
		return HoldNone, err
	}
	fits, err := s.admitsTx(ctx, s.db, it, SerialAgentLimits(), live)
	if err != nil || fits {
		return HoldNone, err
	}
	target := it.AgentID
	// Without the agent and the session only the server and the crew can refuse.
	it.AgentID, it.SessionID = "", ""
	if fits, err = s.admitsTx(ctx, s.db, it, SerialAgentLimits(), live); err != nil {
		return HoldNone, err
	}
	if !fits {
		return HoldNoPlace, nil
	}
	circle, err := s.AgentAwaits(ctx, it.WorkspaceID, target, waiter)
	if err != nil || !circle {
		return HoldNone, err
	}
	return HoldCircle, nil
}

// AgentAwaits reports whether agent handed out work that has not ended and that
// leads, over any number of agents, to other.
func (s *Store) AgentAwaits(ctx context.Context, workspaceID, agent, other string) (bool, error) {
	if agent == "" || other == "" {
		return false, nil
	}
	var awaits bool
	err := s.db.QueryRowContext(ctx, `WITH RECURSIVE awaited(id) AS (
  SELECT ?
  UNION
  SELECT a.assigned_to_id FROM awaited JOIN assignments a ON a.assigned_by_id=awaited.id
  WHERE a.workspace_id=? AND a.status IN ('PENDING','QUEUED','RUNNING')
) SELECT EXISTS(SELECT 1 FROM awaited WHERE id=?)`, agent, workspaceID, other).Scan(&awaits)
	if err != nil {
		return false, fmt.Errorf("work: follow handed-over work: %w", err)
	}
	return awaits, nil
}
