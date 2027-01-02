package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// A routine that an agent started ends when a person stops that agent. While
// the server runs, the API ends it. After a restart only the stored stop of the
// agent run is left, and the routine must not be continued.

const (
	sourceStoppedMessage = "the agent run that started this routine was stopped"
	// sourceStoppedScriptMessage: the server that ran the script is gone, and
	// nobody has seen the script end.
	sourceStoppedScriptMessage = sourceStoppedMessage + "; the step that was running may still finish, with its effects"
)

// sourceStopPoll is how often a continued run asks about its agent.
const sourceStopPoll = 2 * time.Second

// SetSourceStopped wires the question whether a person stopped an agent run.
func (s *RunStore) SetSourceStopped(fn func(ctx context.Context, agentRunID string) (bool, error)) {
	s.sourceStopped = fn
}

func (s *RunStore) stoppedWithSource(ctx context.Context, sourceRunID string) (bool, error) {
	if s.sourceStopped == nil || sourceRunID == "" {
		return false, nil
	}
	return s.sourceStopped(ctx, sourceRunID)
}

// CancelRunsOfStoppedAgents cancels every unfinished run, also one that waits,
// whose agent a person stopped. Runs of other agents and of the same routine
// started otherwise are not touched. It runs at boot, before anything resumes.
func (s *RunStore) CancelRunsOfStoppedAgents(ctx context.Context) (int, error) {
	if s.sourceStopped == nil {
		return 0, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, invocation_source_run_id, status FROM pipeline_runs
 WHERE status IN ('queued','running','waiting') AND COALESCE(invocation_source_run_id,'')<>''`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type linked struct {
		from   string
		status RunStatus
	}
	source := map[string]linked{}
	for rows.Next() {
		var id string
		var run linked
		if err := rows.Scan(&id, &run.from, &run.status); err != nil {
			return 0, err
		}
		source[id] = run
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for id, run := range source {
		stopped, err := s.stoppedWithSource(ctx, run.from)
		if err == nil && stopped {
			var applied bool
			if applied, err = s.cancelWithSource(ctx, id, run.status); applied {
				n++
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", id, err))
		}
	}
	return n, errors.Join(errs...)
}

// cancelWithSource settles a run that no process executes. The waits go first:
// one left behind would still offer its decision. was is the status in which
// the lost server had left it.
func (s *RunStore) cancelWithSource(ctx context.Context, runID string, was RunStatus) (bool, error) {
	if err := s.cancelWaitpointsFor(ctx, runID); err != nil {
		return false, err
	}
	rec, err := s.Get(ctx, runID)
	if err != nil {
		return false, err
	}
	message := sourceStoppedMessage
	if was != RunStatusQueued && s.stepMayGoOn(ctx, rec, was == RunStatusWaiting) {
		message = sourceStoppedScriptMessage
	}
	applied, err := s.markTerminal(ctx, MarkTerminalInput{RunID: runID, Status: RunStatusCancelled,
		ErrorMessage: message, Output: rec.Output, CostUSD: rec.CostUSD, DurationMs: rec.DurationMs})
	if err == nil && applied {
		s.emitSettledTerminal(ctx, runID, "source_run_stopped")
	}
	return applied, err
}

// stepMayGoOn reports whether the step that a lost server was running can work
// on without it. An agent is ended by its own stop, and the other kinds live in
// the server. A called routine counts as able: which definition it ran is not
// recorded. A waiting run works on only beside its wait. A definition that
// cannot be read rules nothing out.
func (s *RunStore) stepMayGoOn(ctx context.Context, rec *RunRecord, waiting bool) bool {
	var definition string
	err := s.db.QueryRowContext(ctx, `SELECT definition_json FROM pipelines WHERE id=?1 AND definition_hash=?2
 UNION ALL SELECT definition_json FROM pipeline_versions WHERE pipeline_id=?1 AND definition_hash=?2 LIMIT 1`,
		rec.PipelineID, rec.DefinitionHash).Scan(&definition)
	if err != nil {
		return true
	}
	dsl, err := Parse([]byte(definition))
	if err != nil {
		return true
	}
	steps, parallel := dsl.Steps, dsl.Parallelism != ""
	for _, step := range dsl.Steps {
		parallel = parallel || len(step.Needs) > 0
		if step.ID == rec.CurrentStepID {
			steps = []Step{step}
		}
	}
	if parallel {
		steps = dsl.Steps // several can run at once
	} else if waiting {
		return len(steps) == 1 && steps[0].Type == StepCallPipeline
	}
	return dsl.Hooks != nil || anyStepMayGoOn(steps)
}

func anyStepMayGoOn(steps []Step) bool {
	for _, step := range steps {
		if step.Hooks != nil {
			return true
		}
		switch step.Type {
		case StepAgentRun, StepWait, StepTransform, StepNotify, StepQuery, StepCrewship:
		case StepForeach:
			if step.Foreach == nil || anyStepMayGoOn(step.Foreach.Steps) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// SourceLeftStep reports whether a routine of the stopped agent run was
// cancelled while nobody could say that its step, or the agent an earlier server
// had started for it, had ended.
func SourceLeftStep(ctx context.Context, db *sql.DB, sourceRunID string) (left bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pipeline_runs
 WHERE invocation_source_run_id=? AND status='cancelled' AND error_message IN (?,?))`, sourceRunID, sourceStoppedScriptMessage, earlierAgentCancelledMessage).Scan(&left)
	return left, err
}

// refuseStoppedSource is the last look before a continued run executes a step.
// A question without an answer continues nothing.
func (e *Executor) refuseStoppedSource(ctx context.Context, rec *RunRecord) (*RunResult, error) {
	stopped, err := e.runStore.stoppedWithSource(ctx, rec.InvocationSourceRunID)
	if err != nil {
		// Asked again later: one failed read must not end the routine for good.
		return nil, fmt.Errorf("%w: was the agent run behind this routine stopped: %w", errResumeNotClaimed, err)
	}
	if !stopped {
		return nil, nil
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := e.runStore.cancelWithSource(settle, rec.ID, rec.Status); err != nil {
		return nil, fmt.Errorf("%w: record the routine of a stopped agent run: %w", errResumeNotClaimed, err)
	}
	return &RunResult{RunID: rec.ID, PipelineID: rec.PipelineID, PipelineSlug: rec.PipelineSlug, Status: "CANCELLED", ErrorMessage: sourceStoppedMessage}, nil
}

// followSource cancels a continued run when its agent is stopped only now. The
// request that had followed the agent ended with the earlier process.
func (e *Executor) followSource(ctx context.Context, runID, sourceRunID string) {
	if e.runs == nil || e.runStore.sourceStopped == nil || sourceRunID == "" {
		return
	}
	go func() {
		tick := time.NewTicker(sourceStopPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			stopped, err := e.runStore.stoppedWithSource(ctx, sourceRunID)
			if err != nil {
				slog.Default().Debug("could not ask whether an agent run was stopped", "run_id", runID, "error", err)
			}
			if stopped {
				_ = e.runs.Cancel(runID)
				return
			}
		}
	}()
}
