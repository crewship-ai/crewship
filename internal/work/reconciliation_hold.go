package work

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ReconciliationHold is a work item parked for reconciliation that still
// holds an agent's run slot or a chat's session.
//
// Nothing frees such an item on its own: a person must check it and either
// resolve it or, for a chat turn, stop it. A refusal that only said "the
// agent is busy" sent that person to wait for something that would never
// end. The hold names the item, so the refusal can name the command that
// shows the truth (`crewship work get`) and the one that ends it.
type ReconciliationHold struct {
	// WorkID is the work item's id.
	WorkID string
	// SessionID is the chat the item belongs to, when it has one.
	SessionID string
	// HostChat is true for a host chat turn, which `crewship chat stop`
	// can end.
	HostChat bool
	// Assignment is true for work on an issue or a task of another agent, which
	// the end of the crew's container closes.
	Assignment bool
	// RunID is the run of the item's current attempt, when it has one.
	RunID string
	// Reason is the item's state reason, as `work get` shows it.
	Reason string
	// AuthorizedBy is the user the item runs for; for a chat turn, the
	// person who sent its message and may stop it.
	AuthorizedBy string
	// AdminOnly is true for an item only workspace admins can read
	// (a restricted workflow).
	AdminOnly bool
}

const reconciliationHoldColumns = `w.id, COALESCE(w.session_id,''), w.source, w.domain_kind, COALESCE(w.state_reason,''), COALESCE(w.authorized_by_user_id,''),
 COALESCE((SELECT a.run_id FROM work_attempts a WHERE a.work_id=w.id AND a.generation=w.generation ORDER BY a.rowid DESC LIMIT 1),'')`

// AgentReconciliationHold returns the oldest item parked for reconciliation
// that still holds agentID's run slot, or nil when none does. An item whose
// runtime end is confirmed gave its slot back and is not returned.
func (s *Store) AgentReconciliationHold(ctx context.Context, agentID string) (*ReconciliationHold, error) {
	if agentID == "" {
		return nil, nil
	}
	return s.reconciliationHold(ctx, `SELECT `+reconciliationHoldColumns+` FROM work_items w
 WHERE w.agent_id=? AND w.state='`+string(StateNeedsReconciliation)+`' AND `+SQLHoldsExecutionSlot("w")+`
 ORDER BY w.updated_at ASC, w.id ASC LIMIT 1`, agentID)
}

// SessionReconciliationHold returns the item parked for reconciliation that
// occupies chat session sessionID, or nil when none does.
func (s *Store) SessionReconciliationHold(ctx context.Context, sessionID string) (*ReconciliationHold, error) {
	if sessionID == "" {
		return nil, nil
	}
	return s.reconciliationHold(ctx, `SELECT `+reconciliationHoldColumns+` FROM work_items w
 WHERE w.session_id=? AND w.state='`+string(StateNeedsReconciliation)+`'
 ORDER BY w.updated_at ASC, w.id ASC LIMIT 1`, sessionID)
}

// OpenChatTurn returns the work item and run of the host chat turn that is
// open in chat session sessionID and not parked, or empty ids when none is. It
// occupies the session whether or not a process still works on it: a server
// that died leaves it open until its lease expires.
func (s *Store) OpenChatTurn(ctx context.Context, sessionID string) (workID, runID string, err error) {
	if sessionID == "" {
		return "", "", nil
	}
	err = s.db.QueryRowContext(ctx, `SELECT w.id, a.run_id FROM work_items w
 JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.session_id=? AND w.source=? AND w.domain_kind=? AND w.state IN (?,?)
   AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL
 ORDER BY w.created_at DESC, w.id DESC LIMIT 1`,
		sessionID, string(SourceChat), DomainHostChatTurn, string(StateStarting), string(StateRunning)).Scan(&workID, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("work: read open chat turn: %w", err)
	}
	return workID, runID, nil
}

// restrictedWorkflowDomain is the domain kind whose items only workspace
// admins can read (internal/api privateWorkVisibilitySQL).
const restrictedWorkflowDomain = "restricted_workflow"

func (s *Store) reconciliationHold(ctx context.Context, query, arg string) (*ReconciliationHold, error) {
	var h ReconciliationHold
	var source, domainKind string
	err := s.db.QueryRowContext(ctx, query, arg).Scan(&h.WorkID, &h.SessionID, &source, &domainKind, &h.Reason, &h.AuthorizedBy, &h.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("work: read reconciliation hold: %w", err)
	}
	h.HostChat = source == string(SourceChat) && domainKind == DomainHostChatTurn
	h.Assignment = source == string(SourceAssignment) && domainKind == DomainAssignment
	h.AdminOnly = domainKind == restrictedWorkflowDomain
	return &h, nil
}
