package devcontainer

import (
	"context"
	"fmt"

	"github.com/moby/moby/api/types/container"
)

// BuildLimits applies to image provisioning for the whole server. Scratch
// limits belong to the temporary build container, independently of crew sizing.
type scratchMemoryLimitContextKey struct{}

type BuildLimits struct {
	MaxConcurrent   int
	ScratchMemoryMB int
	ScratchCPUs     float64
}

// SetBuildLimits configures the provisioner before it starts accepting jobs.
func (p *Provisioner) SetBuildLimits(limits BuildLimits) {
	p.buildSlots = nil
	if limits.MaxConcurrent > 0 {
		p.buildSlots = make(chan struct{}, limits.MaxConcurrent)
	}
	p.scratchResources = container.Resources{
		Memory:     int64(limits.ScratchMemoryMB) << 20,
		MemorySwap: int64(limits.ScratchMemoryMB) << 20,
		NanoCPUs:   int64(limits.ScratchCPUs * 1e9),
	}
}

func (p *Provisioner) acquireBuild(ctx context.Context, sink ProvisionSink) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.buildSlots == nil {
		return func() {}, nil
	}
	waited := false
	select {
	case p.buildSlots <- struct{}{}:
	default:
		waited = true
		emitProvision(sink, ProvisionEvent{
			Step: ProvStepCapacityHold, Status: ProvStatusStarted, Reason: "build_concurrency",
			Detail: fmt.Sprintf("Waiting for one of %d server build slots", cap(p.buildSlots)),
		})
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for a server build slot: %w", ctx.Err())
		case p.buildSlots <- struct{}{}:
		}
	}
	release := func() { <-p.buildSlots }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	if waited {
		emitProvision(sink, ProvisionEvent{Step: ProvStepCapacityHold, Status: ProvStatusCompleted})
	}
	return release, nil
}
