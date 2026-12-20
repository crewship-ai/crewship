package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

type shellScope struct{ workspace, crew string }
type shellEvidence struct {
	container, image, revision, digest, lock string
	managed, outer                           bool
	state                                    string
}

func shellKey(container, image string, d *managedlaunch.Descriptor, outer bool) shellEvidence {
	e := shellEvidence{container: container, image: image, managed: d != nil, outer: outer}
	if d != nil {
		e.revision, e.digest, e.lock = d.RevisionID, d.SHA256, d.LockSHA256
	}
	return e
}

// Keep no command, output, prompt or credential. A restart loses this observation.
func (o *Orchestrator) observeCodexShell(req AgentRunRequest, f *inBandFailure, exit int) {
	if !managedlaunch.WithTools(req.CLIAdapter, req.ToolProfile) || req.ContainerID == "" || req.CrewID == "" || req.WorkspaceID == "" || !dockerutil.IsLocalImageID(req.runtimeImageID) {
		return
	}
	e := shellKey(req.ContainerID, req.runtimeImageID, req.managedLaunch, req.codexOuterSandbox)
	switch {
	case f.blocks.failure() == codexNamespace:
		e.state = managedlaunch.Blocked
	case exit == 0 && !f.failed() && f.blocks.shellTerminal:
		e.state = managedlaunch.ShellVerified
	default:
		return
	}
	o.codexShell.Store(shellScope{req.WorkspaceID, req.CrewID}, e)
}

func (o *Orchestrator) ManagedPilot(crew string) bool { return o != nil && o.managedLaunchCrews[crew] }

type CodexRuntimeEvidence struct {
	LauncherMountMismatch, Unsupported, ImageMismatch, AttestationFailed, Inspected bool
	Shell                                                                           string
}

// InspectCodexRuntime only retains an already running crew. It does not start,
// rebuild or exec anything, or treat a successful mount check as shell proof.
func (o *Orchestrator) InspectCodexRuntime(ctx context.Context, workspace, crew, slug, image string, outer bool, d *managedlaunch.Descriptor) CodexRuntimeEvidence {
	var e CodexRuntimeEvidence
	if o == nil || o.container == nil {
		return e
	}
	managed := outer || o.ManagedPilot(crew)
	_, supportsOuter := o.container.(provider.CodexOuterSandboxProvider)
	_, supportsManaged := o.container.(provider.ManagedLaunchProvider)
	e.Unsupported = outer && !supportsOuter || !outer && managed && !supportsManaged
	ctx, cancel := context.WithTimeout(provider.WithRuntimeUseNoWait(ctx), 3*time.Second)
	defer cancel()
	p, ok := o.container.(provider.CrewRuntimeUseProvider)
	if !ok {
		return e
	}
	lookup, ok := o.container.(provider.CrewContainerLookup)
	if !ok {
		return e
	}
	id, running, err := lookup.FindCrewContainer(ctx, crew, slug)
	if err != nil || !running || id == "" {
		e.AttestationFailed = errors.Is(err, provider.ErrRuntimeStorageUnverified)
		return e
	}
	status, err := o.container.ContainerStatus(ctx, id)
	if err != nil || status == nil || status.ID != id || status.State != "running" || !dockerutil.IsLocalImageID(status.ImageID) {
		return e
	}
	use, err := p.RetainCrewRuntimeUse(ctx, crew, status.ID)
	if err != nil || use == nil {
		e.AttestationFailed = errors.Is(err, provider.ErrRuntimeStorageUnverified)
		return e
	}
	defer use.Release()
	if !use.Matches(crew, status.ID) {
		return e
	}
	e.LauncherMountMismatch = status.LauncherMountMismatch
	e.ImageMismatch = image != "" && image != status.ImageID
	if managed {
		if d == nil || e.Unsupported {
			return e
		}
		if outer {
			copy := *d
			copy.OuterSandbox = true
			err = o.attestCodexOuterSandbox(ctx, AgentRunRequest{CrewID: crew, ContainerID: status.ID, managedLaunch: &copy})
		} else {
			err = o.attestManagedLaunch(ctx, status.ID, *d)
		}
		if ctx.Err() != nil {
			return e
		}
		if err != nil {
			e.AttestationFailed = true
			return e
		}
	}
	e.Inspected = true
	if value, ok := o.codexShell.Load(shellScope{workspace, crew}); ok {
		previous := value.(shellEvidence)
		state := previous.state
		previous.state = ""
		if previous == shellKey(status.ID, status.ImageID, d, outer) {
			e.Shell = state
		}
	}
	return e
}
