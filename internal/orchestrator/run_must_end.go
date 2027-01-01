package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// overdueGrace leaves the capture helper the time to end a run at its limit
// itself, which it does without any server.
const overdueGrace = 30 * time.Second

// mustEndOrigin says why a run whose context has ended must end.
func mustEndOrigin(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return TimeLimitOrigin
	}
	return RoutineStopOrigin
}

// EndOverdueProtectedRun asks for the end of a protected run that an earlier
// server left behind although it has to end: its stop was not confirmed, or its
// time limit is over. It reports whether it had to ask. Nobody asks a run that
// has finished, whose result recovery then keeps, or one this server drives.
func (o *Orchestrator) EndOverdueProtectedRun(ctx context.Context, runID string) (asked bool, err error) {
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	var run RunState
	if err := json.Unmarshal(raw, &run); err != nil {
		return false, err
	}
	if run.ID != runID || run.Status != "running" || run.Output == nil || run.Output.Version != 2 || run.Output.RetainedResult != nil || o.RunLocallyOwned(runID) {
		return false, nil
	}
	if !run.StopUnderWay() && (run.Output.Deadline.IsZero() || time.Now().Before(run.Output.Deadline.Add(overdueGrace))) {
		return false, nil
	}
	if snapshot, err := o.ReadRetainedRunResult(ctx, run); err == nil && snapshot.Complete && (snapshot.Result.Reason == "exited" || o.forcedHostEndConfirmed(ctx, run, snapshot)) {
		return false, nil
	}
	_, err = o.StopRunAt(ctx, RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID, Managed: run.ManagedLaunch != nil})
	return true, err
}
