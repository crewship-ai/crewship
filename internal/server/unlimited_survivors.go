package server

import (
	"context"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// survivorEnd is how long a run without a time limit counts after a restart
// unless its process is found at work. Its recorded end never passes, and
// recovery cannot always tell how such a run ended: a container without a
// recorded identity, or a runtime that does not answer, leaves it open. Without
// this bound a crash could put backups off for good.
const survivorEnd = time.Hour

// boundUnlimitedSurvivors gives the runs without a time limit that an earlier
// server left behind an end. It is called before this server admits work, so
// every such record is an earlier server's. Runs with a work item are left
// alone: their item says whether they work.
func (s *Server) boundUnlimitedSurvivors(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agent_run_ends SET ends_at=?
 WHERE ends_at=? AND NOT EXISTS (SELECT 1 FROM work_attempts a WHERE a.run_id=agent_run_ends.run_id)`,
		tsformat.Format(time.Now().Add(survivorEnd)), tsformat.Format(orchestrator.NoRunEnd))
	return err
}

// extendUnlimitedSurvivor moves that end on while the process of the run is
// found. Anything else, also a runtime that does not answer, lets it pass.
func (s *Server) extendUnlimitedSurvivor(ctx context.Context, run orchestrator.RunState) {
	if !run.NoTimeLimit || run.Status != "running" || run.ContainerID == "" || run.AgentSlug == "" || s.db == nil || s.orchestrator == nil {
		return
	}
	var due bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM agent_run_ends WHERE run_id=? AND ends_at<?)`,
		run.ID, tsformat.Format(time.Now().Add(survivorEnd/2))).Scan(&due); err != nil || !due {
		return
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	alive, err := s.orchestrator.RunIsAliveAt(probe, orchestrator.RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID, Managed: run.ManagedLaunch != nil})
	cancel()
	if err != nil || !alive {
		return
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE agent_run_ends SET ends_at=? WHERE run_id=?`,
		tsformat.Format(time.Now().Add(survivorEnd)), run.ID); err != nil {
		s.logger.Warn("the end of a surviving run was not moved on", "run_id", run.ID, "error", err)
	}
}
