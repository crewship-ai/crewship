package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ChatStopOrigin marks a recovered chat turn the user stopped after a server
// restart had already lost its stream.
const ChatStopOrigin = "chat_stop"

// ErrRunNotRecovered reports that runID has no recovered runtime record this
// process could stop: it is live here, already ended, or was never recorded.
var ErrRunNotRecovered = errors.New("run has no recovered runtime to stop")

// StopRecoveredChatRun stops the exact runtime of a chat turn that an earlier
// server process started. Like an agent stop of a recovered run, it signals
// only the recorded location and records the stop only after the provider
// confirms absence, so the history projection can settle the turn.
func (o *Orchestrator) StopRecoveredChatRun(ctx context.Context, runID string) error {
	if o.state == nil || !ValidRunID(runID) {
		return ErrRunNotRecovered
	}
	if _, owned := o.agentRuns.Load(runID); owned {
		return ErrRunNotRecovered
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return ErrRunNotRecovered
	}
	var state RunState
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("decode recovered run %s: %w", runID, err)
	}
	if state.ID != runID || state.Status != "running" || state.ContainerID == "" || state.AgentSlug == "" {
		return ErrRunNotRecovered
	}
	location := RunLocation{ContainerID: state.ContainerID, AgentSlug: state.AgentSlug, RunID: state.ID, Managed: state.ManagedLaunch != nil}
	for {
		stopped, err := o.StopRunAt(ctx, location)
		if err != nil {
			return err
		}
		if stopped {
			return o.persistStoppedRunWithOrigin(ctx, state, ChatStopOrigin)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stop recovered chat run %s not confirmed: %w", runID, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
