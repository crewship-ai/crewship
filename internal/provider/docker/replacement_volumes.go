package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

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
//     configuration attached them, by any name, 64-hex included). The new
//     container goes without them; a replacement never deletes a volume
//     (removeReplacedContainer), so their data stays on the host.
//   - carry: the container's own anonymous volumes (classifyVolume: an
//     image's VOLUME, or one Crewship carried earlier). The replacement
//     mounts each one again by name at the same path, and records it on the
//     new container (crewCarriedVolumesLabel). A volume whose owner the
//     engine cannot confirm is never carried: the replacement is refused.
//
// Crewship-managed and runtime volumes are in neither list; the existing
// checks keep deciding those. With team nil (restart-agents, which does not
// resolve the crew's configuration) every named volume outside the runtime's
// own paths is detached; the next start validates the configuration again.
// With the crew's mounts unknown nothing is detached.
//
// It also returns the configured-mount drift, so the reconcile that computed
// the plan does not inspect the volumes twice.
func (p *Provider) replacementContext(ctx context.Context, inspect *container.InspectResponse, team *provider.CrewConfig) (context.Context, string, error) {
	if inspect == nil {
		return ctx, "", nil
	}
	var detach []string
	var drift string
	switch {
	case team == nil:
		for _, m := range inspect.Mounts {
			if m.Type != mount.TypeVolume || m.Name == "" || underRuntimeTarget(m.Destination) ||
				devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) ||
				p.classifyVolume(ctx, inspect, m) != classNamed {
				continue
			}
			detach = append(detach, m.Name)
		}
	case !team.MountsUnknown:
		// Validates the configuration first: an invalid legacy mount fails
		// here with its repair message, not later as unverified storage.
		dr, d, err := p.configuredMountDrift(ctx, inspect, *team)
		if err != nil {
			return ctx, "", err
		}
		drift, detach = dr, d
	}
	carry := p.anonymousVolumesToCarry(ctx, inspect, team)
	return withCarriedVolumes(withDetachedVolumes(ctx, detach), carry), drift, nil
}

// anonymousVolumesToCarry lists the container's own anonymous volumes the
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
	var carry []mount.Mount
	for _, m := range inspect.Mounts {
		if m.Type != mount.TypeVolume || m.Name == "" || underRuntimeTarget(m.Destination) ||
			slices.ContainsFunc(configured, func(t string) bool { return pathsOverlap(t, m.Destination) }) ||
			p.classifyVolume(ctx, inspect, m) != classOwnAnonymous {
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

func carriedVolumeNames(ctx context.Context) []string {
	var names []string
	for _, m := range carriedVolumes(ctx) {
		names = append(names, m.Source)
	}
	return names
}

func carriedVolume(ctx context.Context, name string) bool {
	return name != "" && slices.ContainsFunc(carriedVolumes(ctx), func(m mount.Mount) bool { return m.Source == name })
}

// carryDir holds, per crew, the anonymous volumes the crew's next container
// mounts again. It is written before the old container is removed and
// cleared once the new one exists, so a server restart in between (after
// restart-agents, say) does not leave the data behind. It sits in the
// server's output root, next to the per-crew directories but never mounted
// into a container: no crew ID starts with a dot.
const carryDir = ".runtime-carry"

var carryCrewIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func (p *Provider) carryFile(crewID string) string {
	if p.cfg.OutputBasePath == "" || !carryCrewIDRE.MatchString(crewID) {
		return ""
	}
	return filepath.Join(p.cfg.OutputBasePath, carryDir, crewID+".json")
}

// saveCarry records the carried volumes from ctx for the crew's next
// container, or clears the record when there are none. A carry that cannot
// be recorded refuses the replacement.
func (p *Provider) saveCarry(ctx context.Context, crewID string) error {
	carry := carriedVolumes(ctx)
	file := p.carryFile(crewID)
	if len(carry) == 0 {
		if file != "" {
			if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: clear the carried-volume record: %w", provider.ErrRuntimeStorageUnverified, err)
			}
		}
		return nil
	}
	if file == "" {
		return fmt.Errorf("%w: no place to record the image volumes the replacement keeps", provider.ErrRuntimeStorageUnverified)
	}
	data, err := json.Marshal(carry)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(file), 0o700)
	}
	if err == nil {
		tmp := file + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, file)
		}
	}
	if err != nil {
		return fmt.Errorf("%w: record the image volumes the replacement keeps: %w", provider.ErrRuntimeStorageUnverified, err)
	}
	return nil
}

// loadCarry reads the crew's carried-volume record. Entries that are not a
// 64-hex volume at a clean absolute path are ignored.
func (p *Provider) loadCarry(crewID string) []mount.Mount {
	file := p.carryFile(crewID)
	if file == "" {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && p.logger != nil {
			p.logger.Warn("cannot read the carried-volume record; the earlier container's image volumes are kept but not mounted", "crew_id", crewID, "error", err)
		}
		return nil
	}
	var stored []mount.Mount
	if json.Unmarshal(data, &stored) != nil {
		return nil
	}
	var out []mount.Mount
	for _, m := range stored {
		if devcontainer.IsAnonymousVolumeName(m.Source) && strings.HasPrefix(m.Target, "/") && path.Clean(m.Target) == m.Target && m.Target != "/" {
			out = append(out, mount.Mount{Type: mount.TypeVolume, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
		}
	}
	return out
}

func (p *Provider) clearCarry(crewID string) {
	if file := p.carryFile(crewID); file != "" {
		_ = os.Remove(file)
	}
}

// carriedMountsFor returns the carried volumes for the crew's next container,
// minus any that would overlap a mount the create spec already has.
func (p *Provider) carriedMountsFor(crewID string, existing []mount.Mount, binds []string, tmpfs map[string]string) []mount.Mount {
	stored := p.loadCarry(crewID)
	if len(stored) == 0 {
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
	for _, m := range stored {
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

// removeReplacedContainer removes a crew container that is being replaced.
// It never removes volumes with the container (no RemoveVolumes): detached
// named volumes and carried anonymous ones must survive, and an unverified
// anonymous volume was refused before this point. The carried volumes are
// recorded first (saveCarry). The runtime's own bind-backed noexec volume
// records (/workspace, /output, /crew; the host data is the bind source and
// is never touched) are then removed by name, once the volume is confirmed
// to be this crew's record.
func (p *Provider) removeReplacedContainer(ctx context.Context, containerID, crewID string, force bool, mounts []container.MountPoint) error {
	if err := p.saveCarry(ctx, crewID); err != nil {
		return err
	}
	if _, err := p.client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: force}); err != nil {
		return err
	}
	p.removeNoexecRecords(ctx, crewID, mounts)
	return nil
}

func (p *Provider) removeNoexecRecords(ctx context.Context, crewID string, mounts []container.MountPoint) {
	for _, m := range mounts {
		if m.Type != mount.TypeVolume || m.Name == "" || !agentWritableNoexecTargets[m.Destination] {
			continue
		}
		v, err := p.client.VolumeInspect(ctx, m.Name, client.VolumeInspectOptions{})
		if err != nil || v.Volume.Labels[crewKindLabel] != noexecBindVolumeKind || v.Volume.Labels[crewCrewIDLabel] != crewID {
			continue
		}
		if _, err := p.client.VolumeRemove(ctx, m.Name, client.VolumeRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			if p.logger != nil {
				p.logger.Warn("could not remove a replaced runtime's bind volume record; the reaper retries", "crew_id", crewID, "volume", m.Name, "error", err)
			}
			continue
		}
		p.forgetVolumeVerdict(m.Name)
	}
}
