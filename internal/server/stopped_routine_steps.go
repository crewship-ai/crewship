package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// SettleEarlierRoutines prepares the routines of an earlier server process for
// being resumed. It belongs to the boot of the process that owns the database,
// before any request is served and before any routine goes on:
//   - the artifact access of agents nobody waits for any more ends,
//   - routines end with the agent that had started them and was stopped,
//   - the agents still at work for a step are asked to end.
//
// An error means that earlier access may still be open: resume nothing then. An
// agent that could not be asked is only logged, because its routine waits for it
// (EarlierAgentAtWork).
func (s *Server) SettleEarlierRoutines(ctx context.Context, runs *pipeline.RunStore) error {
	err := s.endEarlierArtifactAccess(ctx)
	// The agent of a step can have started a routine as well.
	for {
		n, err := runs.CancelRunsOfStoppedAgents(ctx)
		if err != nil {
			s.logger.Error("could not cancel every routine whose agent was stopped", "error", err)
		} else if n > 0 {
			s.logger.Info("routines cancelled with their stopped agent runs", "count", n)
		}
		steps, err := s.StopEarlierRoutineSteps(ctx)
		if err != nil {
			s.logger.Error("could not stop every agent an earlier server left at a routine step", "error", err)
		}
		if steps == 0 {
			break
		}
	}
	return err
}

func (s *Server) endEarlierArtifactAccess(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	var err error
	for try := 0; try < 3; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		var n int64
		if n, err = artifactrun.EndLeft(ctx, s.db); err == nil {
			if n > 0 {
				s.logger.Info("ended the artifact access of runs an earlier server had left", "count", n)
			}
			return nil
		}
	}
	return fmt.Errorf("end the artifact access of earlier runs: %w", err)
}

// StopEarlierRoutineSteps marks the agents that an earlier server process had
// started for a step of a routine that is cancelled by now, or that goes on and
// starts the step again. They would work on in their container although nobody
// takes their result. Boot recovery then ends them like any stop that a restart
// cut off. The link is the routine run each such agent run was started for, so
// nothing else is touched. An agent of a called routine that an older version
// started has no such link; the message of the cancelled routine admits it (see
// stepMayGoOn). It runs at boot, before any routine does.
func (s *Server) StopEarlierRoutineSteps(ctx context.Context) (int, error) {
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
		if json.Unmarshal(raw, &run) != nil || run.ID != key || run.Status != "running" || run.StopUnderWay() {
			continue // a stop that had failed is asked for again
		}
		_, status, err := s.routineOfAgentRun(ctx, run.ID, run.AgentID)
		origin := ""
		switch status {
		case pipeline.RunStatusCancelled:
			origin = orchestrator.RoutineStopOrigin
		case pipeline.RunStatusQueued, pipeline.RunStatusRunning, pipeline.RunStatusWaiting:
			origin = orchestrator.RoutineRestartOrigin
		}
		if err == nil && origin != "" {
			var stored bool
			if stored, err = s.orchestrator.StopRecoveredStep(run.ID, origin); err == nil && !stored {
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

// routineOfAgentRun finds the recorded routine run that an agent run works for:
// for a called routine the one that had called it. Both are "" for other runs,
// and for one that was not started for agentID, if given.
func (s *Server) routineOfAgentRun(ctx context.Context, agentRunID, agentID string) (id string, status pipeline.RunStatus, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT p.id,p.status FROM journal_entries j
 JOIN pipeline_runs p ON p.id=CASE WHEN json_valid(j.payload)
  THEN COALESCE(json_extract(j.payload,'$.metadata.'||?1),json_extract(j.payload,'$.metadata.pipeline_run_id')) END AND p.workspace_id=j.workspace_id
 WHERE j.trace_id=?2 AND (?3='' OR j.agent_id=?3) AND j.entry_type='run.started' LIMIT 1`, pipeline.RootRunKey, agentRunID, agentID).Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, status, err
}

// EarlierAgentAtWork reports whether an agent started for the routine run may
// still be at work. Only a recorded end, which boot recovery writes once it has
// proven it, says that one is not.
func (s *Server) EarlierAgentAtWork(ctx context.Context, routineRunID string) (bool, error) {
	if s.state == nil || s.db == nil {
		return false, nil
	}
	states, err := s.state.List(ctx, "agent_runs")
	if err != nil {
		return false, err
	}
	for key, raw := range states {
		var run orchestrator.RunState
		if json.Unmarshal(raw, &run) == nil && run.Ended() {
			continue
		}
		routine, _, err := s.routineOfAgentRun(ctx, key, "")
		if err != nil {
			return false, err
		}
		if routine == routineRunID {
			return true, nil
		}
	}
	return false, nil
}
