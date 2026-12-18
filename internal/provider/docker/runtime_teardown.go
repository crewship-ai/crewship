package docker

import (
	"context"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

var _ provider.CrewRuntimeRestarter = (*Provider)(nil)

// reserveCrewTeardown excludes managed invocations as well as direct runtime
// setup and service reconciliation. An already-busy crew leaves immediately.
func (p *Provider) reserveCrewTeardown(ctx context.Context, crewID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, ok := p.runtimeUseGate(crewID).TryExclusive()
	if !ok {
		// Only optional work may be in the way, such as the package inventory
		// after a chat reply. An explicit teardown does not wait for it to
		// complete.
		p.runtimeIdleMu.RLock()
		stop := p.stopOptionalUses
		p.runtimeIdleMu.RUnlock()
		if stop != nil {
			stop(ctx, crewID)
			release, ok = p.runtimeUseGate(crewID).TryExclusive()
		}
	}
	if !ok {
		return nil, fmt.Errorf("%w: crew %s has active runtime work", provider.ErrRuntimeOccupied, crewID)
	}
	lock := p.lockForCrew(crewID)
	if !lock.tryLock() {
		release()
		return nil, fmt.Errorf("%w: crew %s is changing runtime state", provider.ErrRuntimeOccupied, crewID)
	}
	return func() {
		lock.unlock()
		release()
	}, nil
}

// inspectTeardownRuntime checks immutable container identity after obtaining
// both reservations. Inactive containers cannot have a running invocation.
func (p *Provider) inspectTeardownRuntime(ctx context.Context, crew provider.CrewRef, ref string) (container.InspectResponse, error) {
	result, err := p.client.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, err
	}
	c := result.Container
	if c.ID == "" || strings.TrimPrefix(c.Name, "/") != p.CrewContainerName(crew.ID, crew.Slug) ||
		c.Config == nil || p.cfg.InstanceID == "" || c.Config.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID ||
		c.Config.Labels[crewCrewIDLabel] != crew.ID || c.Config.Labels[crewKindLabel] != crewRuntimeKind ||
		c.State == nil || c.State.Dead || c.State.Paused || c.State.Restarting {
		return container.InspectResponse{}, fmt.Errorf("%w: crew runtime identity or state is unconfirmed", provider.ErrRuntimeObservation)
	}
	switch c.State.Status {
	case "created", "exited":
		if !c.State.Running {
			return c, ctx.Err()
		}
	case "running":
		if c.State.Running {
			return c, p.verifyUnusedCrewRuntime(ctx, crew.ID, c.ID, nil, false)
		}
	}
	return container.InspectResponse{}, fmt.Errorf("%w: crew runtime is changing state", provider.ErrRuntimeObservation)
}

func (p *Provider) RestartIdleCrewRuntime(ctx context.Context, crew provider.CrewRef) (bool, error) {
	if crew.ID == "" || crew.Slug == "" {
		return false, fmt.Errorf("%w: crew runtime identity is incomplete", provider.ErrRuntimeObservation)
	}
	release, err := p.reserveCrewTeardown(ctx, crew.ID)
	if err != nil {
		return false, err
	}
	defer release()
	c, err := p.inspectTeardownRuntime(ctx, crew, p.CrewContainerName(crew.ID, crew.Slug))
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// restart-agents removes the container without its volumes, so a named
	// volume an older configuration attached is detached and an image's
	// anonymous volume is mounted again by the next container.
	rctx, _, err := p.replacementContext(ctx, crew.ID, &c, nil)
	if err != nil {
		return false, err
	}
	if err := p.verifyReplacementVolumes(rctx, c.Mounts, crew.ID, crew.Slug); err != nil {
		return false, err
	}
	// Record the carried volumes before the container goes, so the next
	// start mounts them even after a server restart in between.
	if err := p.saveCarry(rctx, crew.ID); err != nil {
		return false, err
	}
	removed, err := p.removeTeardownContainer(ctx, crew.ID, c.ID, c.State.Running)
	if err == nil && removed {
		p.removeNoexecRecords(ctx, crew.ID, c.Mounts)
	}
	return removed, err
}

func (p *Provider) removeTeardownContainer(ctx context.Context, crewID, id string, running bool) (bool, error) {
	p.evictWarm(crewID)
	if running {
		if err := p.stopIdleCrewRuntime(ctx, id); err != nil {
			return false, err
		}
	}
	_, err := p.client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	if err != nil {
		return false, err
	}
	p.forgetFenced(id)
	return true, nil
}
