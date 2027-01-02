package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// A server that restarts can leave the agent of a routine step at work in its
// container. The step starts again with the resumed routine, and two agents must
// not do the same work: the routine waits until the earlier one is known to have
// ended. Nobody knowing is no end.

// EarlierAgentWait is what a routine says of itself during that wait.
const EarlierAgentWait = "Waiting for the agent of the previous run to stop."

// earlierAgentCancelledMessage is the end of a routine that was stopped during
// that wait. The stop ended the wait, not the agent.
const earlierAgentCancelledMessage = "run cancelled while it waited for the agent of the previous run; that agent may still finish its work, with its effects"

// errEarlierAgentUnconfirmed: the wait ended before the agent was known to have.
var errEarlierAgentUnconfirmed = errors.New("the agent of the previous run is not known to have stopped")

// earlierAgentPoll is how often a waiting routine asks.
const earlierAgentPoll = time.Second

// SetEarlierAgent wires the question whether an agent that was started for the
// routine run may still be at work.
func (s *RunStore) SetEarlierAgent(fn func(ctx context.Context, runID string) (bool, error)) {
	s.earlierAgent = fn
}

// WaitingFor tells what a running routine waits for before its step may start,
// or "". Only the server that holds the routine knows.
func (s *RunStore) WaitingFor(runID string) string {
	if _, waits := s.waitsForAgent.Load(runID); waits {
		return EarlierAgentWait
	}
	return ""
}

// awaitEarlierAgent returns once no agent of an earlier server works for the run.
// It ends with ctx, which a person who stops the routine cancels.
func (e *Executor) awaitEarlierAgent(ctx context.Context, in RunInput, runID string) (waited bool, err error) {
	if e.runStore.earlierAgent == nil {
		return false, nil
	}
	started := time.Now()
	for {
		working, err := e.runStore.earlierAgent(ctx, runID)
		if ctx.Err() != nil {
			return waited, fmt.Errorf("%w: %w", errEarlierAgentUnconfirmed, ctx.Err())
		}
		if err == nil && !working {
			if waited {
				e.noteEarlierAgent(ctx, in, runID, "acquired", "The agent of the previous run has stopped; the step starts again.", started)
			}
			return waited, nil
		}
		if !waited {
			waited = true
			e.runStore.waitsForAgent.Store(runID, true)
			defer e.runStore.waitsForAgent.Delete(runID)
			slog.Default().Info("pipeline resume: an agent of the earlier server may still be at work; waiting for its end", "run_id", runID, "error", err)
			e.noteEarlierAgent(ctx, in, runID, "waiting", EarlierAgentWait, started)
		}
		select {
		case <-ctx.Done():
			return waited, fmt.Errorf("%w: %w", errEarlierAgentUnconfirmed, ctx.Err())
		case <-time.After(earlierAgentPoll):
		}
	}
}

func (e *Executor) noteEarlierAgent(ctx context.Context, in RunInput, runID, phase, summary string, started time.Time) {
	payload := map[string]any{"run_id": runID, "pipeline_id": in.PipelineID, "step_id": in.resumeCurrentStepID,
		"wait_id": runID + ":earlier-agent", "phase": phase, "reason": "earlier_agent"}
	if phase != "waiting" {
		payload["duration_ms"] = time.Since(started).Milliseconds()
	}
	_, _ = e.emitter.Emit(ctx, journal.Entry{WorkspaceID: in.WorkspaceID, CrewID: in.AuthorCrewID,
		Type: journal.EntryPipelineStepAgentWait, Severity: journal.SeverityInfo, ActorType: journal.ActorOrchestrator,
		ActorID: runID, TraceID: runID, Summary: summary, Payload: payload})
}
