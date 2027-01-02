package orchestrator

import (
	"context"
	"time"
)

// RunEnd is the latest moment one run may last to, NoRunEnd without a limit. It is known only when the
// agent's process is about to start: waiting in the queue does not use up the
// run's time, and a routine step may set a limit of its own.
type RunEnd struct {
	WorkspaceID, AgentID, RunID string
	EndsAt                      time.Time
}

// SetRunEndRecorder installs the writer of RunEnd. Set it before serving.
func (o *Orchestrator) SetRunEndRecorder(record func(context.Context, RunEnd) error) {
	o.runEndRecorder = record
}

// recordRunEnd stores the end of a run whose execution context is ready. A run
// without a record is still judged by its agent's own limit, so a failed write
// does not stop it.
func (o *Orchestrator) recordRunEnd(ctx context.Context, req AgentRunRequest) {
	if o.runEndRecorder == nil || req.RunID == "" {
		return
	}
	ends, ok := ctx.Deadline()
	if !ok {
		ends = NoRunEnd
	}
	if err := o.runEndRecorder(ctx, RunEnd{WorkspaceID: req.WorkspaceID, AgentID: req.AgentID, RunID: req.RunID, EndsAt: ends}); err != nil {
		o.loggerForRun(req).Warn("the run's end was not recorded; its agent's own limit applies", "run_id", req.RunID, "error", err)
	}
}
