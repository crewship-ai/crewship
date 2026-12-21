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
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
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
//     image's VOLUME the spec did not ask for, or one the server recorded
//     as carried into this container). The replacement mounts each one
//     again by name at the same path (carryRecord). Any other anonymous
//     volume is never carried: the replacement is refused.
//
// Crewship-managed and runtime volumes are in neither list; the existing
// checks keep deciding those. With team nil (restart-agents, which does not
// resolve the crew's configuration) every named volume outside the runtime's
// own paths is detached; the next start validates the configuration again.
// With the crew's mounts unknown nothing is detached.
//
// It also returns the configured-mount drift, so the reconcile that computed
// the plan does not inspect the volumes twice.
func (p *Provider) replacementContext(ctx context.Context, crewID string, inspect *container.InspectResponse, team *provider.CrewConfig) (context.Context, string, error) {
	if inspect == nil {
		return ctx, "", nil
	}
	// Use one verified snapshot for both decisions. An unreadable record
	// must never turn a previously carried volume into a named one to detach.
	rec, err := p.confirmCarry(crewID, inspect)
	if err != nil {
		return ctx, "", err
	}
	var detach []string
	var drift string
	switch {
	case team == nil:
		drift = privilegeDrift(inspect, nil)
		for _, m := range inspect.Mounts {
			if m.Type != mount.TypeVolume || m.Name == "" || underRuntimeTarget(m.Destination) ||
				devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) ||
				p.classifyVolume(ctx, rec, inspect, m) != classNamed {
				continue
			}
			detach = append(detach, m.Name)
		}
	case team.MountsUnknown:
		if err := p.verifyConfiguredVolumeMounts(ctx, inspect, crewID, rec); err != nil {
			// A partial configuration cannot authorize detaching the volume.
			// Preserve the repair detail and the restart safety classification.
			return ctx, "", fmt.Errorf("%w: %w", provider.ErrRuntimeStorageUnverified, err)
		}
		drift = privilegeDrift(inspect, team)
	default:
		// Validates the configuration first: an invalid legacy mount fails
		// here with its repair message, not later as unverified storage.
		dr, d, err := p.configuredMountDrift(ctx, inspect, *team, rec)
		if err != nil {
			return ctx, "", err
		}
		drift, detach = dr, d
	}
	carry := p.anonymousVolumesToCarry(ctx, rec, inspect, team)
	return withCarriedVolumes(withDetachedVolumes(ctx, detach), carry), drift, nil
}

// anonymousVolumesToCarry lists the container's own anonymous volumes the
// replacement mounts again. One on a runtime path, or on a path a configured
// mount now uses, is not carried; verifyReplacementVolumes then still refuses
// the replacement, as before.
func (p *Provider) anonymousVolumesToCarry(ctx context.Context, rec carryRecord, inspect *container.InspectResponse, team *provider.CrewConfig) []mount.Mount {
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
			p.classifyVolume(ctx, rec, inspect, m) != classOwnAnonymous {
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

// carryDir holds, per crew, Crewship's own record of carried anonymous
// volumes (carryRecord). It sits in the server's output root, next to the
// per-crew directories but never mounted into a container: no crew ID
// starts with a dot.
const carryDir = ".runtime-carry"

var carryCrewIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// carryRecord is the server-side record of a crew's carried volumes:
//
//   - Pending: the anonymous volumes the crew's next container mounts
//     again. Written before the old container is removed, so a server
//     restart in between (after restart-agents, say) keeps them.
//   - ContainerID and Carried: the container the last create put them in,
//     and their names. classifyVolume trusts this, and only for that
//     container, never a label.
type carryRecord struct {
	Pending     []mount.Mount `json:"pending,omitempty"`
	ContainerID string        `json:"container_id,omitempty"`
	Carried     []string      `json:"carried,omitempty"`
}

func (p *Provider) carryFile(crewID string) string {
	if p.cfg.OutputBasePath == "" || !carryCrewIDRE.MatchString(crewID) {
		return ""
	}
	return filepath.Join(p.cfg.OutputBasePath, carryDir, crewID+".json")
}

func (p *Provider) readCarry(crewID string) (carryRecord, error) {
	var rec carryRecord
	file := p.carryFile(crewID)
	if file == "" {
		return rec, nil
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return rec, nil
	}
	if err != nil {
		return rec, fmt.Errorf("%w: read the carried-volume record: %w", provider.ErrRuntimeStorageUnverified, err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return carryRecord{}, fmt.Errorf("%w: decode the carried-volume record: %w", provider.ErrRuntimeStorageUnverified, err)
	}
	if !rec.valid() {
		return carryRecord{}, fmt.Errorf("%w: invalid carried-volume record for crew %s", provider.ErrRuntimeStorageUnverified, crewID)
	}
	return rec, nil
}

// An empty record is represented by an absent file. Never silently discard
// a broken entry and give the crew a new, empty volume in its place.
func (rec carryRecord) valid() bool {
	if len(rec.Pending) == 0 && len(rec.Carried) == 0 || len(rec.Carried) > 0 && rec.ContainerID == "" {
		return false
	}
	for _, name := range rec.Carried {
		if !devcontainer.IsAnonymousVolumeName(name) {
			return false
		}
	}
	for _, m := range rec.Pending {
		if m.Type != mount.TypeVolume || !devcontainer.IsAnonymousVolumeName(m.Source) ||
			!strings.HasPrefix(m.Target, "/") || path.Clean(m.Target) != m.Target || m.Target == "/" {
			return false
		}
	}
	return true
}

func (p *Provider) writeCarry(crewID string, rec carryRecord) error {
	file := p.carryFile(crewID)
	if len(rec.Pending) == 0 && len(rec.Carried) == 0 {
		if file != "" {
			if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	if file == "" {
		return errors.New("no place to record carried volumes")
	}
	if !rec.valid() {
		return errors.New("invalid carried-volume record")
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// saveCarry records the carried volumes from ctx as the crew's pending
// carry, before the old container is removed. A carry that cannot be
// recorded refuses the replacement.
func (p *Provider) saveCarry(ctx context.Context, crewID string) error {
	rec, err := p.readCarry(crewID)
	if err != nil {
		return err
	}
	if len(rec.Pending) != 0 {
		return fmt.Errorf("%w: the previous volume transfer is still pending", provider.ErrRuntimeStorageUnverified)
	}
	rec.Pending = carriedVolumes(ctx)
	if err := p.writeCarry(crewID, rec); err != nil {
		if len(rec.Pending) == 0 {
			return fmt.Errorf("%w: clear the carried-volume record: %w", provider.ErrRuntimeStorageUnverified, err)
		}
		return fmt.Errorf("%w: record the image volumes the replacement keeps: %w", provider.ErrRuntimeStorageUnverified, err)
	}
	return nil
}

// verifyCarrySources checks the original volumes immediately before create.
// An engine can create a missing source as a new, empty volume of the same
// name. A later container inspect would not distinguish that from a transfer.
func (p *Provider) verifyCarrySources(ctx context.Context, pending []mount.Mount) error {
	for _, m := range pending {
		v, err := p.client.VolumeInspect(ctx, m.Source, client.VolumeInspectOptions{})
		if err != nil {
			return fmt.Errorf("%w: inspect pending volume at %s: %w", provider.ErrRuntimeStorageUnverified, m.Target, err)
		}
		if v.Volume.Name != m.Source {
			return fmt.Errorf("%w: unexpected volume identity at %s", provider.ErrRuntimeStorageUnverified, m.Target)
		}
	}
	return nil
}

// confirmCreatedCarry checks the new container by ID. The create request
// describes the intended transfer. Only the engine's mount points confirm it.
func (p *Provider) confirmCreatedCarry(ctx context.Context, crewID, containerID string, pending []mount.Mount) error {
	if len(pending) == 0 {
		_, err := p.recordCarried(crewID, containerID, nil)
		return err
	}
	created, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("%w: inspect replacement %s: %w", provider.ErrRuntimeStorageUnverified, containerID, err)
	}
	if containerID == "" || created.Container.ID != containerID {
		return fmt.Errorf("%w: cannot confirm replacement container %s", provider.ErrRuntimeStorageUnverified, containerID)
	}
	_, err = p.confirmMountedCarry(crewID, &created.Container, pending)
	return err
}

// confirmCarry recovers an interruption between saving the old container's
// volumes and recording the new container ID. Either container may exist.
// Only confirm a transfer if the engine shows every pending volume mounted
// exactly as saved. A mismatch or failed write leaves Pending for retry.
func (p *Provider) confirmCarry(crewID string, inspect *container.InspectResponse) (carryRecord, error) {
	rec, err := p.readCarry(crewID)
	if err != nil || len(rec.Pending) == 0 {
		return rec, err
	}
	return p.confirmMountedCarry(crewID, inspect, rec.Pending)
}

func (p *Provider) confirmMountedCarry(crewID string, inspect *container.InspectResponse, pending []mount.Mount) (carryRecord, error) {
	for _, want := range pending {
		if !slices.ContainsFunc(inspect.Mounts, func(m container.MountPoint) bool {
			return m.Type == mount.TypeVolume && m.Name == want.Source && m.Destination == want.Target && m.RW == !want.ReadOnly
		}) {
			return carryRecord{}, fmt.Errorf("%w: cannot confirm the pending volume at %s on container %s", provider.ErrRuntimeStorageUnverified, want.Target, inspect.ID)
		}
	}
	return p.recordCarried(crewID, inspect.ID, pending)
}

// recordCarried replaces the pending carry, once the new container exists,
// with the record of what it was given.
func (p *Provider) recordCarried(crewID, containerID string, carried []mount.Mount) (carryRecord, error) {
	rec := carryRecord{ContainerID: containerID}
	for _, m := range carried {
		rec.Carried = append(rec.Carried, m.Source)
	}
	if err := p.writeCarry(crewID, rec); err != nil {
		return carryRecord{}, fmt.Errorf("%w: confirm the carried volumes on container %s: %w", provider.ErrRuntimeStorageUnverified, containerID, err)
	}
	return rec, nil
}

// carriedInto reports whether the server recorded name as carried into the
// crew's container containerID.
func (rec carryRecord) carriedInto(containerID, name string) bool {
	return containerID != "" && rec.ContainerID == containerID && slices.Contains(rec.Carried, name)
}

// clearCarry drops the crew's record (crew deleted).
func (p *Provider) clearCarry(crewID string) {
	if file := p.carryFile(crewID); file != "" {
		_ = os.Remove(file)
	}
}

// carriedMountsFor restores the whole transfer or refuses the create.
// A configuration change during an interruption cannot silently discard it.
func (p *Provider) carriedMountsFor(crewID string, existing []mount.Mount, binds []string, tmpfs map[string]string) ([]mount.Mount, error) {
	rec, err := p.readCarry(crewID)
	if err != nil || len(rec.Pending) == 0 {
		return nil, err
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
	for _, m := range rec.Pending {
		if slices.ContainsFunc(taken, func(t string) bool { return pathsOverlap(t, m.Target) }) {
			return nil, fmt.Errorf("%w: pending volume at %s overlaps another mount", provider.ErrRuntimeStorageUnverified, m.Target)
		}
		out = append(out, mount.Mount{Type: mount.TypeVolume, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return out, nil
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

// carriedIn lists the carried volumes in a create spec: the only 64-hex
// named sources it has (crew volumes end in a 16-hex id, and the runtime's
// bind-backed volumes have no source).
func carriedIn(host *container.HostConfig) []mount.Mount {
	if host == nil {
		return nil
	}
	var out []mount.Mount
	for _, m := range host.Mounts {
		if m.Type == mount.TypeVolume && devcontainer.IsAnonymousVolumeName(m.Source) {
			out = append(out, m)
		}
	}
	return out
}

// crewshipLabelsRead are the container labels Crewship reads back. An image
// can define any label and the engine copies it onto the container unless
// the create spec sets the same key, so each of these is always set.
var crewshipLabelsRead = []string{
	crewCarriedVolumesLabel, crewRuntimeContractLabel, crewSidecarHashLabel,
	"crewship.agent-cli-sha256", resourcelifecycle.InstanceLabel,
	crewKindLabel, crewCrewLabel, crewCrewIDLabel, "managed-by",
	sidecarSvcLabel, devcontainer.TempContainerLabelKey,
}

// overrideImageLabels reserves Crewship's container identity labels. The
// image may declare its own pre-backup flush hook (backup.FlushHookLabel).
func (p *Provider) overrideImageLabels(ctx context.Context, image string, cfg *container.Config) {
	if cfg == nil {
		return
	}
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	for _, k := range crewshipLabelsRead {
		if _, ok := cfg.Labels[k]; !ok {
			cfg.Labels[k] = ""
		}
	}
	if image == "" || p.client == nil {
		return
	}
	img, err := p.client.ImageInspect(ctx, image)
	if err != nil || img.Config == nil {
		return
	}
	for k := range img.Config.Labels {
		if k == "crewship.backup.flush" {
			continue
		}
		if _, ok := cfg.Labels[k]; !ok && strings.HasPrefix(k, "crewship.") {
			cfg.Labels[k] = ""
		}
	}
}
