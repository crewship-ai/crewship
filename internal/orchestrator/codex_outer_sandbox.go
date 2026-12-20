package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

// CodexContainerBoundarySource names the isolation model in the run audit:
// the crew container is the boundary, as for every other CLI adapter.
const CodexContainerBoundarySource = "crew_container_boundary"

type CodexSandboxRecorder interface {
	RecordCodexSandboxPreflight(context.Context, provider.CodexSandboxEvidence) error
}

// recordCodexContainerBoundary notes that a tool-enabled Codex run executes
// without Codex's nested sandbox. The record is informational: the crew
// container, not this audit row, is the security boundary, so a failed write
// is logged and the run continues exactly like a Claude Code run would.
func (o *Orchestrator) recordCodexContainerBoundary(ctx context.Context, req AgentRunRequest) {
	if !managedlaunch.WithTools(req.CLIAdapter, req.ToolProfile) {
		return
	}
	audit, ok := o.getAuditLog().(CodexSandboxRecorder)
	if !ok {
		return
	}
	op, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	e := provider.CodexSandboxEvidence{WorkspaceID: req.WorkspaceID, CrewID: req.CrewID, AgentID: req.AgentID, RunID: req.RunID,
		Mode: "danger-full-access", Status: "admitted", Source: CodexContainerBoundarySource, ImageID: req.runtimeImageID}
	if err := audit.RecordCodexSandboxPreflight(op, e); err != nil {
		o.logger.Warn("codex container-boundary audit not recorded", "run_id", req.RunID, "error", err)
	}
}

func (o *Orchestrator) currentManagedDescriptor(ctx context.Context, req AgentRunRequest) (*managedlaunch.Descriptor, error) {
	if o.managedLaunchResolver == nil {
		return nil, errors.New("managed launch: build authority unavailable")
	}
	return o.managedLaunchResolver(ctx, req.WorkspaceID, req.CrewID, req.CLIAdapter)
}
