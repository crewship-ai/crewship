package docker

import (
	"context"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Replacing a crew container (a stale runtime contract, image drift, missing
// runtime mounts, configured-mount drift, restart backoff, restart-agents)
// must decide, for every volume the old container has, whether the
// replacement keeps it. replacementContext makes that decision once, the same
// way for every one of those paths, and hands it to verifyReplacementVolumes
// and to the removal through the context:
//
//   - detach: named volumes no configured mount asks for any more (an older
//     configuration attached them). The new container goes without them;
//     named volumes outlive the container, so their data stays on the host.
//   - carry: the engine's anonymous volumes (an image's VOLUME). Removing the
//     container with its anonymous volumes would delete their data, so the
//     container is removed without them and the replacement mounts each one
//     again by name at the same path.
//
// Crewship-managed and runtime volumes are in neither list; the existing
// checks keep deciding those. With team nil (restart-agents, which does not
// resolve the crew's configuration) every named volume outside the runtime's
// own paths is detached: that removal never deletes a volume, and the next
// start validates the configuration again. With the crew's mounts unknown
// nothing is detached.
func (p *Provider) replacementContext(ctx context.Context, inspect *container.InspectResponse, team *provider.CrewConfig) (context.Context, error) {
	if inspect == nil {
		return ctx, nil
	}
	imageVolumes := imageVolumesOf(inspect.Config)
	var detach []string
	switch {
	case team == nil:
		for _, m := range inspect.Mounts {
			if m.Type != mount.TypeVolume || m.Name == "" || underRuntimeTarget(m.Destination) ||
				devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) ||
				p.isAnonymousVolume(ctx, m.Name, m.Destination, imageVolumes) {
				continue
			}
			detach = append(detach, m.Name)
		}
	case !team.MountsUnknown:
		// Validates the configuration first: an invalid legacy mount fails
		// here with its repair message, not later as unverified storage.
		_, d, err := p.configuredMountDrift(ctx, inspect, *team)
		if err != nil {
			return ctx, err
		}
		detach = d
	}
	carry := p.anonymousVolumesToCarry(ctx, inspect, team)
	return withCarriedVolumes(withDetachedVolumes(ctx, detach), carry), nil
}

// anonymousVolumesToCarry lists the container's anonymous volumes the
// replacement mounts again. One on a runtime path, or on a path a configured
// mount now uses, is not carried; verifyReplacementVolumes then still refuses
// the replacement, as before.
func (p *Provider) anonymousVolumesToCarry(ctx context.Context, inspect *container.InspectResponse, team *provider.CrewConfig) []mount.Mount {
	var configured []string
	if team != nil && !team.MountsUnknown {
		if ms, err := p.configuredMounts(*team); err == nil {
			for _, m := range ms {
				configured = append(configured, m.Target)
			}
		}
	}
	imageVolumes := imageVolumesOf(inspect.Config)
	var carry []mount.Mount
	for _, m := range inspect.Mounts {
		if m.Type != mount.TypeVolume || m.Name == "" || underRuntimeTarget(m.Destination) ||
			slices.ContainsFunc(configured, func(t string) bool { return pathsOverlap(t, m.Destination) }) ||
			!p.isAnonymousVolume(ctx, m.Name, m.Destination, imageVolumes) {
			continue
		}
		carry = append(carry, mount.Mount{Type: mount.TypeVolume, Source: m.Name, Target: m.Destination, ReadOnly: !m.RW})
	}
	return carry
}

// underRuntimeTarget reports a destination equal to, inside or containing one
// of the runtime's own mount paths.
func underRuntimeTarget(dest string) bool {
	for t := range runtimeMountTargets {
		if pathsOverlap(t, dest) {
			return true
		}
	}
	return false
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// carriedVolumesKey carries the anonymous volumes a replacement keeps.
type carriedVolumesKey struct{}

func withCarriedVolumes(ctx context.Context, carry []mount.Mount) context.Context {
	if len(carry) == 0 {
		return ctx
	}
	return context.WithValue(ctx, carriedVolumesKey{}, carry)
}

func carriedVolumes(ctx context.Context) []mount.Mount {
	carry, _ := ctx.Value(carriedVolumesKey{}).([]mount.Mount)
	return carry
}

func carriedVolume(ctx context.Context, name string) bool {
	return name != "" && slices.ContainsFunc(carriedVolumes(ctx), func(m mount.Mount) bool { return m.Source == name })
}

// removeVolumesOnReplace is the RemoveVolumes flag for a replacement removal:
// false when anonymous volumes are carried, so the engine keeps them.
func removeVolumesOnReplace(ctx context.Context) bool {
	return len(carriedVolumes(ctx)) == 0
}

// rememberCarried records, after the old container is gone, the anonymous
// volumes its replacement must mount again. The next create for the crew
// takes them (carriedMountsFor) and forgets them once the container exists.
// The record is in memory: if the server restarts in between, the volume is
// not mounted again but is not deleted either.
func (p *Provider) rememberCarried(ctx context.Context, crewID string) {
	if carry := carriedVolumes(ctx); len(carry) > 0 && crewID != "" {
		p.pendingCarry.Store(crewID, carry)
	}
}

// carriedMountsFor returns the carried volumes for the crew's next container,
// minus any that would overlap a mount the create spec already has.
func (p *Provider) carriedMountsFor(crewID string, existing []mount.Mount, binds []string, tmpfs map[string]string) []mount.Mount {
	v, ok := p.pendingCarry.Load(crewID)
	if !ok {
		return nil
	}
	var taken []string
	for _, m := range existing {
		taken = append(taken, m.Target)
	}
	for _, b := range binds {
		if parts := strings.Split(b, ":"); len(parts) > 1 {
			taken = append(taken, parts[1])
		}
	}
	for t := range tmpfs {
		taken = append(taken, t)
	}
	var out []mount.Mount
	for _, m := range v.([]mount.Mount) {
		if slices.ContainsFunc(taken, func(t string) bool { return pathsOverlap(t, m.Target) }) {
			if p.logger != nil {
				p.logger.Warn("not mounting an earlier container's anonymous volume again: its path is now used by another mount; the volume is kept",
					"crew_id", crewID, "volume", m.Source, "target", m.Target)
			}
			continue
		}
		out = append(out, m)
	}
	return out
}
