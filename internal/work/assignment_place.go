package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AssignmentLacksPlace reports whether the work of an assignment has not started
// because its crew, or the server, has no free place for it. Work that waits
// only for its own agent is not meant: that agent ends its run by itself.
//
// It runs on plain reads, like HostChatAdmission, and can be out of date as soon
// as it returns.
func (s *Store) AssignmentLacksPlace(ctx context.Context, assignmentID string) (bool, error) {
	it, err := scanItem(s.db.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM work_items WHERE source=? AND domain_kind=? AND domain_id=? AND replay_of IS NULL`,
		SourceAssignment, DomainAssignment, assignmentID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("work: read the work of an assignment: %w", err)
	}
	if it.State != StateQueued {
		return false, nil
	}
	live, err := s.countLiveTx(ctx, s.db)
	if err != nil {
		return false, err
	}
	// Only the limits of the server and the crew are asked about.
	it.AgentID, it.SessionID = "", ""
	fits, err := s.admitsTx(ctx, s.db, it, SerialAgentLimits(), live)
	return !fits, err
}
