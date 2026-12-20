package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

type shellScope struct{ workspace, crew, agent string }
type shellObservation struct{ result atomic.Pointer[shellEvidence] }
type shellEvidence struct {
	container, started, image, revision, digest, lock, profile          string
	managed, outer, sidecar, healthy, skip, networkAccess, networkKnown bool
	policy                                                              [32]byte
	state                                                               string
}

func shellKey(req AgentRunRequest) shellEvidence {
	raw, _ := json.Marshal(provider.CrewRuntimeNetwork{Mode: req.NetworkMode, AllowedDomains: req.AllowedDomains, AllowPrivateEndpoints: req.AllowPrivateEndpoints})
	e := shellEvidence{
		container: req.ContainerID, started: req.shellStart, image: req.runtimeImageID, profile: req.ToolProfile,
		managed: req.managedLaunch != nil, outer: req.codexOuterSandbox,
		sidecar: req.sidecarActive, healthy: req.sidecarHealthy, skip: req.SkipSidecar,
		networkAccess: codexNetworkAccess(req), networkKnown: req.runtimeNetworkKnown, policy: sha256.Sum256(raw),
	}
	if d := req.managedLaunch; d != nil {
		e.revision, e.digest, e.lock = d.RevisionID, d.SHA256, d.LockSHA256
	}
	return e
}

// Only the latest started run owns the visible slot. An older completion
// can only update its own detached observation. Never use this for admission.
func (o *Orchestrator) beginShellObservation(req *AgentRunRequest) {
	req.shellAttempt = nil
	if req.WorkspaceID == "" || req.CrewID == "" || req.AgentID == "" {
		return
	}
	key := shellScope{req.WorkspaceID, req.CrewID, req.AgentID}
	if !managedlaunch.WithTools(req.CLIAdapter, req.ToolProfile) {
		o.codexShell.Delete(key)
		return
	}
	req.shellAttempt = &shellObservation{}
	o.codexShell.Store(key, req.shellAttempt)
}
func (o *Orchestrator) recordShell(req AgentRunRequest, state string) {
	if req.shellAttempt == nil || req.shellStart == "" || !dockerutil.IsLocalImageID(req.runtimeImageID) {
		return
	}
	e := shellKey(req)
	e.state = state
	req.shellAttempt.result.Store(&e)
}

func (o *Orchestrator) observeCodexShell(req AgentRunRequest, f *inBandFailure, exit int) {
	switch {
	case f.blocks.failure() == codexNamespace:
		o.recordShell(req, managedlaunch.Blocked)
	case exit == 0 && !f.failed() && f.blocks.shellTerminal:
		o.recordShell(req, managedlaunch.ShellVerified)
	}
}

func (o *Orchestrator) ManagedPilot(crew string) bool { return o != nil && o.managedLaunchCrews[crew] }

type CodexRuntimeEvidence struct {
	LauncherMountMismatch, Unsupported, ImageMismatch, AttestationFailed, Inspected bool
	Shell                                                                           string
}

// InspectCodexRuntime only retains an already running crew. It does not start,
// rebuild or exec anything, or treat a successful mount check as shell proof.
func (o *Orchestrator) InspectCodexRuntime(ctx context.Context, workspace, crew, slug, image, agent, profile string, outer bool, d *managedlaunch.Descriptor) CodexRuntimeEvidence {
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
	// This read-only inspection has no run identity and never dispatches.
	var req AgentRunRequest
	req.WorkspaceID, req.CrewID, req.AgentID = workspace, crew, agent
	req.ContainerID, req.runtimeImageID, req.shellStart = id, status.ImageID, status.Uptime
	req.managedLaunch, req.codexOuterSandbox, req.ToolProfile = d, outer, profile
	e.LauncherMountMismatch = status.LauncherMountMismatch
	e.ImageMismatch = image != "" && image != status.ImageID
	if managed {
		if d == nil || e.Unsupported {
			return e
		}
		if outer {
			copy := *d
			copy.OuterSandbox = true
			req.managedLaunch = &copy
			err = o.attestCodexOuterSandbox(ctx, req)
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
	if agent == "" || status.Uptime == "" || e.ImageMismatch {
		return e
	}
	value, ok := o.codexShell.Load(shellScope{workspace, crew, agent})
	if !ok {
		return e
	}
	observation := value.(*shellObservation).result.Load()
	if observation == nil {
		return e
	}
	o.mu.RLock()
	sidecar := o.sidecarEnabled
	o.mu.RUnlock()
	// A skipped or unhealthy sidecar is never evidence for a normal run.
	// No read-only request may infer actual health from the server switch.
	if observation.skip || observation.sidecar != sidecar || observation.healthy != sidecar {
		return e
	}
	req.sidecarActive, req.sidecarHealthy = observation.sidecar, observation.healthy
	if n, ok := use.Network(); ok {
		req.runtimeNetworkKnown = true
		req.NetworkMode = n.Mode
		req.AllowedDomains = n.AllowedDomains
		req.AllowPrivateEndpoints = effectiveAllowPrivateEndpoints(n.AllowPrivateEndpoints)
	}
	if sidecar && !req.runtimeNetworkKnown {
		return e
	}
	want := shellKey(req)
	want.state = observation.state
	if *observation == want {
		current, err := o.container.ContainerStatus(ctx, id)
		latest, _ := o.codexShell.Load(shellScope{workspace, crew, agent})
		if err == nil && current != nil && current.ID == id && current.State == "running" && current.Uptime == status.Uptime && current.ImageID == status.ImageID && latest == value && observation == value.(*shellObservation).result.Load() {
			e.Shell = observation.state
		}
	}
	return e
}
