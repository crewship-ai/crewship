package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// StopStepsOfCancelledRoutines marks the agents that an earlier server process
// had started for a step of a routine that is cancelled by now. They would work
// on in their container although the routine says that it has ended. Boot
// recovery then ends them like any stop that a restart cut off. The link is the
// routine run each such agent run was started for, so nothing else is touched.
// An agent of a called routine that an older version started has no such link;
// the message of the cancelled routine admits it (see stepMayGoOn).
// It runs at boot, before any routine does.
func (s *Server) StopStepsOfCancelledRoutines(ctx context.Context) (int, error) {
	if s.state == nil || s.db == nil || s.orchestrator == nil {
		return 0, nil
	}
	states, err := s.state.List(ctx, "agent_runs")
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for key, raw := range states {
		var run orchestrator.RunState
		if json.Unmarshal(raw, &run) != nil || run.ID != key || run.Status != "running" || run.StopRequest != nil {
			continue
		}
		var cancelled bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entries j
 JOIN pipeline_runs p ON p.id=CASE WHEN json_valid(j.payload)
  THEN COALESCE(json_extract(j.payload,'$.metadata.'||?),json_extract(j.payload,'$.metadata.pipeline_run_id')) END AND p.workspace_id=j.workspace_id
 WHERE j.trace_id=? AND j.agent_id=? AND j.entry_type='run.started' AND p.status='cancelled')`, pipeline.RootRunKey, run.ID, run.AgentID).Scan(&cancelled)
		if err == nil && cancelled {
			var stored bool
			if stored, err = s.orchestrator.StopRecoveredStep(run.ID); err == nil && !stored {
				err = errors.New("the state store cannot keep the request")
			}
			if err == nil {
				n++
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("agent run %s: %w", run.ID, err))
		}
	}
	return n, errors.Join(errs...)
}
