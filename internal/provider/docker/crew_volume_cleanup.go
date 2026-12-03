package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

var _ resourcelifecycle.CrewVolumeRuntime = (*cleanupRuntime)(nil)

// ListCrewVolumes reports crew home and tools volumes. Both kinds carry
// managed-by=crewship. A labelled one (crewPersistentVolumeLabels) is read
// from its labels; an unlabelled one from an older install is recognised by
// its name under prefix, <prefix>-home-<slug>-<crew id>, and stays marked as
// not labelled so only an explicit prune can remove it.
func (r *cleanupRuntime) ListCrewVolumes(ctx context.Context, prefix string) ([]resourcelifecycle.CrewVolume, error) {
	managed := make(client.Filters).Add("label", "managed-by=crewship")
	listed, err := r.client.VolumeList(ctx, client.VolumeListOptions{Filters: managed})
	if err != nil {
		return nil, fmt.Errorf("list crew volumes: %w", err)
	}
	if len(listed.Warnings) > 0 {
		return nil, errors.New("incomplete crew volume inventory")
	}
	// Docker's dangling filter counts references from stopped containers.
	unused, err := r.client.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).
		Add("label", "managed-by=crewship").
		Add("dangling", "true")})
	if err != nil {
		return nil, fmt.Errorf("list unused crew volumes: %w", err)
	}
	if len(unused.Warnings) > 0 {
		return nil, errors.New("incomplete crew volume inventory")
	}
	dangling := map[string]bool{}
	for _, v := range unused.Items {
		dangling[v.Name] = true
	}
	out := []resourcelifecycle.CrewVolume{}
	for _, v := range listed.Items {
		cv, ok := crewVolumeFrom(v, prefix)
		if !ok {
			continue
		}
		cv.InUse = !dangling[v.Name]
		out = append(out, cv)
	}
	return out, nil
}

// crewVolumeFrom classifies one volume. A volume with any crewship.kind label
// is judged by its labels alone, so a sidecar or bind volume is never read as
// a legacy home volume from its name.
func crewVolumeFrom(v volume.Volume, prefix string) (resourcelifecycle.CrewVolume, bool) {
	if v.Labels["managed-by"] != "crewship" {
		return resourcelifecycle.CrewVolume{}, false
	}
	if kind, labelled := v.Labels[crewKindLabel]; labelled {
		crew := v.Labels[crewCrewIDLabel]
		if (kind != crewHomeVolumeKind && kind != crewToolsVolumeKind) || crew == "" {
			return resourcelifecycle.CrewVolume{}, false
		}
		return resourcelifecycle.CrewVolume{Name: v.Name, InstanceID: v.Labels[resourcelifecycle.InstanceLabel], CrewID: crew, Kind: kind, Labelled: true}, true
	}
	if v.Labels[resourcelifecycle.InstanceLabel] != "" || v.Labels[crewCrewIDLabel] != "" {
		return resourcelifecycle.CrewVolume{}, false
	}
	crew, kind, ok := parseLegacyCrewVolumeName(v.Name, prefix)
	if !ok {
		return resourcelifecycle.CrewVolume{}, false
	}
	return resourcelifecycle.CrewVolume{Name: v.Name, CrewID: crew, Kind: kind}, true
}

// parseLegacyCrewVolumeName reads <prefix>-home-<slug>-<crew id> and
// <prefix>-tools-<slug>-<crew id> (crewResourceName). Slugs contain dashes,
// crew ids do not: the id is the last segment.
func parseLegacyCrewVolumeName(name, prefix string) (crew, kind string, ok bool) {
	if prefix == "" {
		return "", "", false
	}
	for _, k := range []struct{ segment, kind string }{{"home", crewHomeVolumeKind}, {"tools", crewToolsVolumeKind}} {
		rest, found := strings.CutPrefix(name, prefix+"-"+k.segment+"-")
		if !found {
			continue
		}
		i := strings.LastIndexByte(rest, '-')
		if i <= 0 || !legacyCrewID(rest[i+1:]) {
			return "", "", false
		}
		return rest[i+1:], k.kind, true
	}
	return "", "", false
}

// legacyCrewID accepts the collision-resistant ids crews are created with:
// lowercase letters and digits, long enough that a slug word is not one.
func legacyCrewID(s string) bool {
	if len(s) < 16 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// RemoveCrewVolume inspects the volume again and removes it only if it is
// still the volume the caller classified, no container references it, and
// the daemon agrees without force.
func (r *cleanupRuntime) RemoveCrewVolume(ctx context.Context, want resourcelifecycle.CrewVolume) error {
	fresh, err := r.client.VolumeInspect(ctx, want.Name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return resourcelifecycle.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("inspect crew volume: %w", err)
	}
	if fresh.Volume.Name != want.Name {
		return errors.New("crew volume changed")
	}
	// The prefix only matters for a legacy name and the name is unchanged,
	// so classifying with the name's own prefix is exact here.
	got, ok := crewVolumeFrom(fresh.Volume, legacyPrefixOf(want))
	if !ok || got.Labelled != want.Labelled || got.InstanceID != want.InstanceID || got.CrewID != want.CrewID || got.Kind != want.Kind {
		return errors.New("crew volume changed")
	}
	users, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("volume", want.Name)})
	if err != nil {
		return fmt.Errorf("list crew volume users: %w", err)
	}
	if len(users.Items) > 0 {
		return resourcelifecycle.ErrVolumeInUse
	}
	_, err = r.client.VolumeRemove(ctx, want.Name, client.VolumeRemoveOptions{Force: false})
	switch {
	case err == nil:
		return nil
	case cerrdefs.IsNotFound(err):
		return resourcelifecycle.ErrNotFound
	case cerrdefs.IsConflict(err), strings.Contains(strings.ToLower(err.Error()), "in use"):
		return resourcelifecycle.ErrVolumeInUse
	default:
		return fmt.Errorf("remove crew volume: %w", err)
	}
}

// legacyPrefixOf recovers the prefix a legacy volume was listed under from
// its own name. Labelled volumes do not need one.
func legacyPrefixOf(v resourcelifecycle.CrewVolume) string {
	if v.Labelled {
		return ""
	}
	for _, segment := range []string{"-home-", "-tools-"} {
		if i := strings.Index(v.Name, segment); i > 0 {
			if crew, kind, ok := parseLegacyCrewVolumeName(v.Name, v.Name[:i]); ok && crew == v.CrewID && kind == v.Kind {
				return v.Name[:i]
			}
		}
	}
	return ""
}
