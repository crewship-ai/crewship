package docker

// Live (id-scoped) crew runtime teardown for the workspace full-teardown path
// (seed --nuke). Distinct from the legacy (slug-only) pruner in
// docker_container.go: that removes pre-C1 orphans instance-wide; this removes
// the current runtime of a specific set of crews before nuke deletes their rows.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/moby/moby/client"
)

func (p *Provider) SetCrewPruneVerifier(verify func(context.Context, []string) error) {
	p.runtimeIdleMu.Lock()
	p.crewPruneVerifier = verify
	p.runtimeIdleMu.Unlock()
}

// PruneCrewRuntimes removes the LIVE id-scoped runtime resources of each crew:
//
//   - agent container  "<prefix>-team-<slug>-<id>"
//   - home volume      "<prefix>-home-<slug>-<id>"
//   - tools volume     "<prefix>-tools-<slug>-<id>"
//   - sidecar container(s)  (labels crewship.crew-id=<id>, crewship.kind=sidecar)
//   - sidecar volumes       (labels crewship.crew-id=<id>, crewship.kind=sidecar-volume)
//
// Sidecars used to be matched here by the crewship.crew SLUG label and by the
// volume name prefix "<prefix>-svc-<slug>-vol-". Both reach across tenants
// (#1732): slugs are UNIQUE(workspace_id, slug), so nuking one workspace's
// crews removed another workspace's identically-slugged live sidecars and
// deleted their data volumes. Matching the globally-unique crew id label
// cannot. Pre-#1732 slug-only sidecar resources are re-keyed by
// migrateLegacySidecarResources the first time the crew's services start;
// any that are still on the daemon are reported here, not removed.
//
// Cached devcontainer images (crewship-cache:<hash>) are deliberately NOT
// touched — a reseed reuses them so no rebuild is forced. Satisfies
// provider.CrewRuntimePruner.
//
// The daemon is enumerated ONCE (not per crew). Containers are removed before
// volumes so docker won't refuse a still-attached volume. A per-resource
// removal failure does not stop the rest (a volume still "in use" must not
// wedge them), but it is returned: every failure is joined into the error
// alongside whatever was removed, so a partial teardown is never reported as
// a complete one.
func (p *Provider) PruneCrewRuntimes(ctx context.Context, crews []provider.CrewRef) ([]string, error) {
	removed := []string{}
	var failed []error
	if len(crews) == 0 {
		return removed, nil
	}

	prefix := p.namePrefix()

	// Build the exact-match target sets (agent container + its named volumes)
	// and the sidecar match keys (label for containers, name-prefix for
	// volumes). A ref missing id or slug can't form an unambiguous id-scoped
	// name — skip it rather than risk matching a legacy (slug-only) resource.
	targetContainers := make(map[string]provider.CrewRef, len(crews))
	targetVolumes := make(map[string]bool, len(crews)*2)
	sidecarCrewIDs := make(map[string]bool, len(crews))
	legacySidecarVolPrefixes := make([]string, 0, len(crews))
	crewIDs := make([]string, 0, len(crews))
	for _, c := range crews {
		if c.ID == "" || c.Slug == "" {
			continue
		}
		if !sidecarCrewIDs[c.ID] {
			release, err := p.reserveCrewTeardown(ctx, c.ID)
			if err != nil {
				return removed, err
			}
			defer release()
			crewIDs = append(crewIDs, c.ID)
		}
		targetContainers[p.CrewContainerName(c.ID, c.Slug)] = c
		targetVolumes[p.homeVolumeName(c.ID, c.Slug)] = true
		targetVolumes[p.toolsVolumeName(c.ID, c.Slug)] = true
		sidecarCrewIDs[c.ID] = true
		legacySidecarVolPrefixes = append(legacySidecarVolPrefixes, prefix+"-svc-"+c.Slug+"-vol-")
	}
	if len(crewIDs) == 0 {
		return removed, nil
	}

	p.runtimeIdleMu.RLock()
	verify := p.crewPruneVerifier
	p.runtimeIdleMu.RUnlock()
	if verify == nil {
		return removed, fmt.Errorf("%w: durable crew occupancy is unavailable", provider.ErrRuntimeObservation)
	}
	if err := verify(ctx, crewIDs); err != nil {
		return removed, err
	}

	listResult, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return removed, fmt.Errorf("list containers (crew runtime prune): %w", err)
	}
	type teardownTarget struct {
		id, name, crewID string
		running          bool
	}
	var targets []teardownTarget
	// Check every matched agent runtime before changing any resource. A
	// recovered invocation can still be active without an in-process lease.
	for _, c := range listResult.Items {
		name := ""
		var crew provider.CrewRef
		for _, n := range c.Names {
			trimmed := strings.TrimPrefix(n, "/")
			if ref, match := targetContainers[trimmed]; match {
				name, crew = trimmed, ref
				break
			}
		}
		if crew.ID != "" {
			runtime, err := p.inspectTeardownRuntime(ctx, crew, c.ID)
			if err != nil {
				return removed, err
			}
			targets = append(targets, teardownTarget{runtime.ID, name, crew.ID, runtime.State.Running})
			continue
		}
		crewID := c.Labels[crewCrewIDLabel]
		if c.Labels[crewKindLabel] == sidecarKind && sidecarCrewIDs[crewID] && hasNamePrefix(c.Names, prefix) {
			targets = append(targets, teardownTarget{c.ID, strings.TrimPrefix(c.Names[0], "/"), crewID, c.State == "running"})
		}
	}
	for _, target := range targets {
		if _, rmErr := p.removeTeardownContainer(ctx, target.crewID, target.id, target.running); rmErr != nil {
			p.logger.Warn("crew runtime container remove failed", "container", target.name, "error", rmErr)
			failed = append(failed, fmt.Errorf("remove container %s: %w", target.name, rmErr))
		} else {
			removed = append(removed, target.name)
		}
	}

	volList, err := p.client.VolumeList(ctx, volumeListOptions())
	if err != nil {
		return removed, errors.Join(append(failed, fmt.Errorf("list volumes (crew runtime prune): %w", err))...)
	}
	for _, vol := range volList.Items {
		match := targetVolumes[vol.Name] ||
			(vol.Labels[crewKindLabel] == sidecarVolumeKind && sidecarCrewIDs[vol.Labels[crewCrewIDLabel]] && strings.HasPrefix(vol.Name, prefix+"-svc-"))
		if !match {
			// Pre-#1732 sidecar volumes carry no crew id, in the name or in a
			// label, so nothing here can prove which crew owns one — and this
			// crew's slug is shared with any identically-slugged crew in another
			// workspace. Name them for the operator; do NOT delete another
			// tenant's data directory on a guess.
			for _, pfx := range legacySidecarVolPrefixes {
				if strings.HasPrefix(vol.Name, pfx) && vol.Labels[crewCrewIDLabel] == "" {
					p.logger.Warn("legacy slug-scoped sidecar volume left in place: it carries no crew id, so ownership cannot be proven — start the crew once to migrate it (#1732), or remove it by hand",
						"volume", vol.Name)
					break
				}
			}
			continue
		}
		if _, rmErr := p.client.VolumeRemove(ctx, vol.Name, client.VolumeRemoveOptions{}); rmErr != nil {
			p.logger.Warn("crew runtime volume remove failed", "volume", vol.Name, "error", rmErr)
			failed = append(failed, fmt.Errorf("remove volume %s: %w", vol.Name, rmErr))
		} else {
			removed = append(removed, vol.Name)
		}
	}

	return removed, errors.Join(failed...)
}
