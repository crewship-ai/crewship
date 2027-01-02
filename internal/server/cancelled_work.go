package server

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// adoptWorkCancel takes over a cancel of background work that the earlier server
// had accepted and not finished. Only the work ledger knows of it: the run's
// record does not, and without this the work would hold its agent until a person
// settles it. A chat turn has its own way, see settleInterruptedChat.
func (s *Server) adoptWorkCancel(ctx context.Context, key string, run orchestrator.RunState) orchestrator.RunState {
	if run.ID != key || run.AgentID == "" || s.orchestrator == nil {
		return run
	}
	var at, by, phase string
	err := s.db.QueryRowContext(ctx, `SELECT a.cancel_requested_at, COALESCE(a.cancel_requested_by,''), a.runtime_phase
 FROM work_attempts a JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 WHERE a.run_id=? AND w.agent_id=? AND a.cancel_requested_at IS NOT NULL AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL
 AND a.runtime_phase IN ('requested','confirmed') AND a.runtime_locator IN ('','agent-run:'||a.run_id)
 AND w.state IN ('starting','running','needs_reconciliation') AND NOT (w.source=? AND w.domain_kind=?)`,
		run.ID, run.AgentID, string(work.SourceChat), work.DomainHostChatTurn).Scan(&at, &by, &phase)
	if errors.Is(err, sql.ErrNoRows) {
		return run
	}
	if err == nil {
		cancel := orchestrator.WorkCancel{Origin: orchestrator.WorkCancelOrigin, Started: phase == "confirmed"}
		if by == "agent_stop" {
			cancel.Origin = by
		}
		if cancel.At, err = time.Parse(time.RFC3339Nano, at); err == nil {
			run, err = s.orchestrator.AdoptWorkCancel(ctx, run, cancel)
		}
	}
	if err != nil {
		s.logger.Error("could not finish cancelled work of the earlier server", "run_id", run.ID, "error", err)
	}
	return run
}
