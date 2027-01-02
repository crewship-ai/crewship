package orchestrator

import (
	"context"
	"errors"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

// logCodexContainerBoundary records, once the exec gate admits the run, that a
// tool-enabled Codex run executes without Codex's nested sandbox. The crew
// container is the boundary, as for every other adapter, so this is a
// structured log line rather than a per-run audit record.
func (o *Orchestrator) logCodexContainerBoundary(req AgentRunRequest) {
	if !managedlaunch.WithTools(req.CLIAdapter, req.ToolProfile) {
		return
	}
	o.loggerForRun(req).Info("codex run uses the crew container boundary", "run_id", req.RunID, "crew_id", req.CrewID,
		"agent_id", req.AgentID, "sandbox", "danger-full-access", "image_id", req.runtimeImageID)
}

func (o *Orchestrator) currentManagedDescriptor(ctx context.Context, req AgentRunRequest) (*managedlaunch.Descriptor, error) {
	if o.managedLaunchResolver == nil {
		return nil, errors.New("managed launch: build authority unavailable")
	}
	return o.managedLaunchResolver(ctx, req.WorkspaceID, req.CrewID, req.CLIAdapter)
}
