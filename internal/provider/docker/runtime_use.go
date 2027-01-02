package docker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

var _ provider.CrewRuntimeUseProvider = (*Provider)(nil)
var _ provider.CrewIdleStopper = (*Provider)(nil)

type managedRuntimeUseKey struct{}

func (p *Provider) runtimeUseGate(crewID string) *provider.RuntimeUseGate {
	value, _ := p.runtimeUses.LoadOrStore(crewID, &provider.RuntimeUseGate{})
	return value.(*provider.RuntimeUseGate)
}

// SetRuntimeIdleVerifier installs controller evidence for recovered runs and
// external occupancy. With no verifier automatic activation is refused.
func (p *Provider) SetRuntimeIdleVerifier(fn func(context.Context, string, string) error) {
	p.runtimeIdleMu.Lock()
	p.runtimeIdleVerifier = fn
	p.runtimeIdleMu.Unlock()
}

// SetOptionalRuntimeUseStopper installs the controller's way to end work that
// reserves a crew's runtime but may be dropped. It returns once that work
// released the runtime, or after a bounded wait.
func (p *Provider) SetOptionalRuntimeUseStopper(fn func(context.Context, string)) {
	p.runtimeIdleMu.Lock()
	p.stopOptionalUses = fn
	p.runtimeIdleMu.Unlock()
}

// SetRuntimeNetworkResolver installs the control plane's effective network
// policy reader. It is called only after admission to the runtime gate.
func (p *Provider) SetRuntimeNetworkResolver(fn func(context.Context, string) (provider.CrewRuntimeNetwork, error)) {
	p.runtimeIdleMu.Lock()
	p.runtimeNetwork = fn
	p.runtimeIdleMu.Unlock()
}

func (p *Provider) resolveRuntimeNetwork(ctx context.Context, crewID string) (*provider.CrewRuntimeNetwork, error) {
	p.runtimeIdleMu.RLock()
	resolve := p.runtimeNetwork
	p.runtimeIdleMu.RUnlock()
	if resolve == nil {
		return nil, nil
	}
	network, err := resolve(ctx, crewID)
	if err != nil {
		return nil, fmt.Errorf("resolve admitted runtime network: %w", err)
	}
	return &network, nil
}

func (p *Provider) refreshRuntimeNetwork(ctx context.Context, cfg *provider.CrewConfig) (*provider.CrewRuntimeNetwork, error) {
	network, err := p.resolveRuntimeNetwork(ctx, cfg.ID)
	if network != nil {
		network.ApplyTo(cfg)
	}
	return network, err
}

func (p *Provider) AcquireCrewRuntimeUse(ctx context.Context, cfg provider.CrewConfig) (*provider.RuntimeUse, error) {
	if cfg.ID == "" {
		return nil, errors.New("runtime use requires a crew id")
	}
	ctx = context.WithValue(ctx, managedRuntimeUseKey{}, true)
	gate := p.runtimeUseGate(cfg.ID)
	emitUpgrade := func(step string) {
		if cfg.ProvisionSink != nil {
			cfg.ProvisionSink(devcontainer.ProvisionEvent{Phase: devcontainer.ProvisionPhase, Step: step, Status: devcontainer.ProvStatusStarted})
		}
	}
	activations := 0
	for {
		waited := false
		release, err := gate.UseNotify(ctx, func() { waited = true; emitUpgrade(devcontainer.ProvStepRuntimeDrain) })
		if waited && err != nil {
			return nil, fmt.Errorf("%w: waiting for runtime replacement: %w", provider.ErrRuntimeImageUpdatePending, err)
		}
		if err != nil {
			return nil, err
		}
		id, network, err := p.ensureCrewRuntime(ctx, cfg)
		if err == nil {
			return provider.NewRuntimeUseWithNetwork(cfg.ID, id, release, network), nil
		}
		release()
		var refresh *sidecarRefreshPendingError
		if errors.As(err, &refresh) {
			// Never waits: a runtime in use keeps its outdated sidecar.
			ctx = p.recycleStaleSidecarRuntime(ctx, cfg, refresh)
			continue
		}
		var pending *provider.RuntimeImageUpdatePendingError
		if !errors.As(err, &pending) {
			return nil, err
		}
		if provider.RuntimeUseNoWait(ctx) {
			return nil, err
		}
		activations++
		if activations > 3 {
			return nil, fmt.Errorf("%w: runtime did not converge after three activations", provider.ErrRuntimeImageUpdatePending)
		}
		unlock, immediate := gate.TryExclusive()
		if !immediate && provider.ManualRuntimeStart(ctx) {
			return nil, provider.ErrRuntimeOccupied
		}
		if !immediate {
			emitUpgrade(devcontainer.ProvStepRuntimeDrain)
			unlock, err = gate.Exclusive(ctx)
			if err != nil {
				return nil, fmt.Errorf("%w: waiting for runtime users: %w", provider.ErrRuntimeImageUpdatePending, err)
			}
		}
		emitUpgrade(devcontainer.ProvStepRuntimeUpgrade)
		err = p.activateUnusedCrewRuntime(ctx, cfg)
		unlock()
		if err != nil {
			return nil, err
		}
		// Reacquire shared use and resolve again. Another desired revision may
		// have won before this reservation; never return a stale runtime handle.
	}
}

// removeForReconcile makes every automatic recreation path obey managed
// admission for healthy containers, including mount migration. Restart backoff
// retains its separate crash recovery path. Only the exclusive
// activation path may stop a confirmed idle runtime; reconciliation itself
// removes only freshly inspected inactive containers, without Docker force.
func (p *Provider) removeForReconcile(ctx context.Context, containerID, crewID string) error {
	if managed, _ := ctx.Value(managedRuntimeUseKey{}).(bool); !managed {
		return p.forceTeardown(ctx, containerID, crewID)
	}
	inspected, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	c := inspected.Container
	state := c.State
	if state == nil || state.Running || state.Paused || state.Restarting || (state.Status != "exited" && state.Status != "created") {
		return &provider.RuntimeImageUpdatePendingError{ContainerID: containerID, CurrentImageID: c.Image}
	}
	if err := p.verifyReplacementVolumes(ctx, c.Mounts, crewID, crewSlugFromInspect(c.Config)); err != nil {
		return err
	}
	if err := p.removeReplacedContainer(ctx, containerID, crewID, false, c.Mounts); err != nil {
		return fmt.Errorf("remove inactive runtime for reconciliation: %w", err)
	}
	p.evictWarm(crewID)
	p.forgetFenced(containerID)
	return nil
}

func (p *Provider) activateUnusedCrewRuntime(ctx context.Context, cfg provider.CrewConfig) error {
	_, network, err := p.ensureCrewRuntime(ctx, cfg)
	if err == nil {
		return nil
	}
	var pending *provider.RuntimeImageUpdatePendingError
	if !errors.As(err, &pending) {
		return err
	}
	if network != nil {
		network.ApplyTo(&cfg)
	}
	// Re-observe occupancy under the writer reservation. Only this request
	// proceeds to execution, regardless of how many observations it needed.
	wait, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	unknown := 0
	waiting := false
	for {
		err := p.verifyUnusedCrewRuntime(wait, cfg.ID, pending.ContainerID, &cfg, true)
		if err == nil {
			break
		}
		delay := time.Second
		if errors.Is(err, provider.ErrRuntimeOccupied) {
			if provider.ManualRuntimeStart(ctx) {
				return err
			}
			if !waiting && cfg.ProvisionSink != nil {
				cfg.ProvisionSink(devcontainer.ProvisionEvent{Phase: devcontainer.ProvisionPhase, Step: devcontainer.ProvStepRuntimeDrain, Status: devcontainer.ProvStatusStarted})
			}
			waiting = true
			delay = 3 * time.Second
		} else if errors.Is(err, provider.ErrRuntimeObservation) {
			unknown++
			if unknown >= 3 {
				return err
			}
			delay *= time.Duration(unknown)
		} else {
			return err
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("%w: %w", err, wait.Err())
		case <-time.After(delay):
		}
	}
	return p.stopIdleCrewRuntime(ctx, pending.ContainerID)
}

func (p *Provider) verifyUnusedCrewRuntime(ctx context.Context, crewID, containerID string, cfg *provider.CrewConfig, replacing bool) error {
	p.runtimeIdleMu.RLock()
	verify := p.runtimeIdleVerifier
	p.runtimeIdleMu.RUnlock()
	if verify == nil || p.cfg.InstanceID == "" {
		return fmt.Errorf("%w: runtime occupancy or installation ownership is unavailable", provider.ErrRuntimeImageUpdatePending)
	}
	inspected, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	c := inspected.Container
	if c.Config == nil || c.Config.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID || c.Config.Labels[crewCrewIDLabel] != crewID || c.Config.Labels[crewKindLabel] != crewRuntimeKind || c.State == nil || !c.State.Running || c.State.Status != "running" || c.State.Dead || c.State.Paused || c.State.Restarting {
		return fmt.Errorf("%w: runtime ownership or state is unconfirmed", provider.ErrRuntimeImageUpdatePending)
	}
	if p.cfg.OwnerActive != nil {
		if err := p.cfg.OwnerActive(ctx, crewID); err != nil {
			return err
		}
	}
	slug := crewSlugFromInspect(c.Config)
	if cfg != nil {
		slug = cfg.Slug
	}
	if err := p.verifyManagedRuntimeMounts(c.Mounts, crewID, slug); err != nil {
		return err
	}
	if replacing {
		rctx, _, err := p.replacementContext(ctx, crewID, &c, cfg)
		if err != nil {
			return err
		}
		if err := p.verifyReplacementVolumes(rctx, c.Mounts, crewID, slug); err != nil {
			return err
		}
	}
	// After server restart the start-specific fence cache is empty. Confirm
	// the fence with the resolved configuration before the census exec.
	if cfg != nil {
		if err := p.ensureEgressFence(ctx, *cfg, containerID); err != nil {
			return fmt.Errorf("%w: prepare fence for occupancy probe: %w", provider.ErrRuntimeImageUpdatePending, err)
		}
	}
	if err := verify(ctx, crewID, containerID); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrRuntimeImageUpdatePending, err)
	}
	return ctx.Err()
}

// RetainCrewRuntimeUse guards callers that already have a concrete runtime.
// It does not admit a replacement or authorize access to the crew.
func (p *Provider) RetainCrewRuntimeUse(ctx context.Context, crewID, containerID string) (*provider.RuntimeUse, error) {
	if crewID == "" || containerID == "" {
		return nil, errors.New("runtime use requires crew and container identities")
	}
	release, err := p.runtimeUseGate(crewID).Use(ctx)
	if err != nil {
		return nil, err
	}
	inspected, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		release()
		return nil, err
	}
	c := inspected.Container
	if c.Config == nil || c.State == nil || !c.State.Running || c.State.Paused || c.State.Restarting {
		release()
		return nil, errors.New("runtime use refers to an inactive container")
	}
	label := c.Config.Labels[crewCrewIDLabel]
	name := strings.TrimPrefix(c.Name, "/")
	prefix := p.namePrefix() + "-team-"
	suffix := "-" + crewID
	if (label != "" && label != crewID) || (label == "" && (!strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix))) {
		release()
		return nil, errors.New("runtime use refers to another crew")
	}
	slug := crewSlugFromInspect(c.Config)
	if slug == "" {
		// Old containers may have the ID-scoped name without the slug
		// label. Recover the slug from the same name used for legacy
		// ownership checks, so valid persistent mounts remain usable.
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			if inferred, ok := strings.CutSuffix(rest, suffix); ok {
				slug = inferred
			}
		}
	}
	if err := p.verifyManagedRuntimeMounts(c.Mounts, crewID, slug); err != nil {
		release()
		return nil, err
	}
	network, err := p.resolveRuntimeNetwork(ctx, crewID)
	if err != nil {
		release()
		return nil, err
	}
	if err := p.runtimeUseGate(crewID).CheckInvalidatedUses(); err != nil {
		release()
		return nil, err
	}
	return provider.NewRuntimeUseWithNetwork(crewID, c.ID, release, network), nil
}

func (p *Provider) StopUnusedCrewRuntime(ctx context.Context, crewID, containerID string) (bool, error) {
	if crewID == "" || containerID == "" {
		return false, errors.New("idle stop requires runtime identity")
	}
	unlock, ok := p.runtimeUseGate(crewID).TryExclusive()
	if !ok {
		return false, nil
	}
	defer unlock()
	if err := p.verifyUnusedCrewRuntime(ctx, crewID, containerID, nil, false); err != nil {
		return false, err
	}
	if err := p.stopIdleCrewRuntime(ctx, containerID); err != nil {
		return false, err
	}
	return true, nil
}

func crewSlugFromInspect(cfg *container.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Labels[crewCrewLabel]
}

// Runtime-owned named volumes are valid only at their declared destinations.
func (p *Provider) verifyManagedRuntimeMounts(mounts []container.MountPoint, crew, slug string) error {
	for _, m := range mounts {
		if m.Type != mount.TypeVolume || !devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) {
			continue
		}
		if slug != "" && (m.Destination == "/home/agent" && m.Name == p.homeVolumeName(crew, slug) ||
			m.Destination == "/opt/crew-tools" && m.Name == p.toolsVolumeName(crew, slug)) {
			continue
		}
		return fmt.Errorf("%w: unexpected managed volume at %s; remove the runtime container while preserving its volumes before retrying", provider.ErrRuntimeStorageUnverified, m.Destination)
	}
	return nil
}

// verifyConfiguredVolumeMounts refuses to reuse a crew container whose
// configured mounts the current rules no longer allow, when the crew's mounts
// are unknown and the drift comparison (configuredMountDrift) therefore cannot
// decide. Before mounts were restricted, a devcontainer config could attach
// any Docker volume by name, anywhere in the container, and such a container
// keeps that mount for as long as it is reused. Refused are a named volume the
// crew does not own, and any volume (the crew's own included) on a target that
// is now protected: a system or runtime directory, or /tmp. It reads the
// reported mount points, which Docker and Podman both fill (Podman leaves
// HostConfig.Mounts empty). Runtime-managed volumes are checked by
// verifyManagedRuntimeMounts, and anonymous volumes belong to the engine.
func (p *Provider) verifyConfiguredVolumeMounts(ctx context.Context, inspect *container.InspectResponse, crew string, rec carryRecord) error {
	if inspect == nil {
		return nil
	}
	mounts := inspect.Mounts
	const repair = "Then have an administrator remove the crew container (named volumes, this one included, are kept) so the next start recreates it"
	for _, m := range mounts {
		if m.Type != mount.TypeVolume || m.Name == "" ||
			devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) ||
			p.classifyVolume(ctx, rec, inspect, m) != classNamed {
			continue
		}
		if !devcontainer.IsCrewVolumeName(m.Name, crew) {
			return fmt.Errorf("%w: the crew container mounts it at %s: %s. %s",
				devcontainer.ErrMountNotAllowed, m.Destination, devcontainer.LegacyVolumeRepair(m.Name, crew), repair)
		}
		if err := devcontainer.ValidateMountTarget(m.Name, m.Destination); err != nil {
			return fmt.Errorf("the crew container mounts its volume %q at a path a mount may no longer use: %w. "+
				"Move the mount to another target (such as /mnt/data) in the crew's devcontainer config. %s", m.Name, err, repair)
		}
	}
	return nil
}

// Refuse replacement when an image or an operator attached a volume that
// the crew create path cannot reattach. Anonymous volumes can hold user data.
func (p *Provider) verifyReplacementVolumes(ctx context.Context, mounts []container.MountPoint, crew, slug string) error {
	for _, m := range mounts {
		if m.Type == mount.TypeBind && agentWritableNoexecTargets[m.Destination] && p.detected.Runtime == "podman" {
			// A legacy exec-capable bind may still retain data at the
			// expected host path. Refuse to switch to a different source.
			if m.Source != p.crewDataSource(crew, m.Destination) {
				return fmt.Errorf("%w: unexpected bind source at %s", provider.ErrRuntimeStorageUnverified, m.Destination)
			}
			continue
		}
		if m.Type != mount.TypeVolume {
			continue
		}
		if slug != "" && (m.Destination == "/home/agent" && m.Name == p.homeVolumeName(crew, slug) || m.Destination == "/opt/crew-tools" && m.Name == p.toolsVolumeName(crew, slug)) {
			continue
		}
		// A crew's own configured volume is named, survives the container,
		// and the create path attaches it again by the same name. A named
		// volume the replacement detaches (an older configuration attached
		// it) also survives: removal deletes anonymous volumes only. A
		// carried anonymous volume is kept (the removal leaves volumes
		// alone) and mounted again (replacementContext).
		if devcontainer.IsCrewVolumeName(m.Name, crew) || detachedVolume(ctx, m.Name) || carriedVolume(ctx, m.Name) {
			continue
		}
		device := p.crewDataSource(crew, m.Destination)
		if device != "" && m.Name != "" {
			v, err := p.client.VolumeInspect(ctx, m.Name, client.VolumeInspectOptions{})
			if err != nil {
				return fmt.Errorf("%w: inspect persistent volume: %w", provider.ErrRuntimeImageUpdatePending, err)
			}
			if v.Volume.Name == m.Name && v.Volume.Driver == "local" && v.Volume.Options["type"] == "none" && v.Volume.Options["device"] == device && v.Volume.Options["o"] == noexecBindMountOpts {
				continue
			}
		}
		if devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) || devcontainer.LooksLikeCrewVolumeName(m.Name) {
			return fmt.Errorf("%w: the container mounts %q at %s, which appears to be a Crewship-managed volume of another crew. An older configuration attached it; "+
				"change the mount in this crew's devcontainer config, then have an administrator remove this crew's container (volumes are kept, the other crew's included) so the next start recreates it",
				provider.ErrRuntimeStorageUnverified, m.Name, m.Destination)
		}
		return fmt.Errorf("%w: existing volume at %s has no verified replacement mount", provider.ErrRuntimeStorageUnverified, m.Destination)
	}
	return nil
}

// detachVolumesKey carries the named volumes a mount-drift recreate may detach.
type detachVolumesKey struct{}

func withDetachedVolumes(ctx context.Context, names []string) context.Context {
	if len(names) == 0 {
		return ctx
	}
	return context.WithValue(ctx, detachVolumesKey{}, names)
}

func detachedVolumes(ctx context.Context) []string {
	names, _ := ctx.Value(detachVolumesKey{}).([]string)
	return names
}

func detachedVolume(ctx context.Context, name string) bool {
	names, _ := ctx.Value(detachVolumesKey{}).([]string)
	return name != "" && slices.Contains(names, name)
}

func (p *Provider) crewDataSource(crew, target string) string {
	var device string
	switch target {
	case "/workspace":
		device = filepath.Join(p.cfg.OutputBasePath, "workspaces", crew)
	case "/output":
		device = filepath.Join(p.cfg.OutputBasePath, crew)
	case "/crew":
		device = filepath.Join(p.cfg.OutputBasePath, "crews", crew)
	}
	return device
}

// Compare the effective mount and the engine's recorded configuration.
// Podman reports the normalized mount flags in HostConfig.Binds and can
// leave MountPoint.Mode empty. An anonymous name is never a host path.
func (p *Provider) verifiedPodmanDataBind(host *container.HostConfig, m container.MountPoint, crew string) bool {
	if p.detected.Runtime != "podman" || host == nil || m.Type != mount.TypeBind || !m.RW || m.Source != p.crewDataSource(crew, m.Destination) || !filepath.IsAbs(m.Source) {
		return false
	}
	matches := 0
	for _, spec := range host.Binds {
		fields := strings.Split(spec, ":")
		if len(fields) < 2 || fields[1] != m.Destination {
			continue
		}
		matches++
		if len(fields) != 3 || fields[0] != m.Source {
			return false
		}
		opts := strings.Split(fields[2], ",")
		if !slices.Contains(opts, "noexec") || !slices.Contains(opts, "nosuid") || slices.Contains(opts, "exec") || slices.Contains(opts, "suid") {
			return false
		}
	}
	return matches == 1
}

// WithIdleNetworkRuntime keeps new managed executions out until the
// sidecar and the database agree. An empty id means no running runtime.
func (p *Provider) WithIdleNetworkRuntime(ctx context.Context, crewID, slug string, loadConfig func() (provider.CrewConfig, error), apply func(string) error) error {
	release, ok := p.runtimeUseGate(crewID).TryExclusive()
	if !ok {
		return provider.ErrRuntimeOccupied
	}
	defer release()
	id, err := p.networkRuntimeID(ctx, crewID, slug)
	if err != nil {
		return err
	}
	if id == "" {
		return apply("")
	}
	inspection, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if inspection.Container.ID != id || inspection.Container.Config == nil {
		return provider.ErrRuntimeObservation
	}
	runtimeSlug := crewSlugFromInspect(inspection.Container.Config)
	var fenceConfig *provider.CrewConfig
	if p.egressFenceWanted(provider.CrewConfig{ID: crewID, Slug: slug}) ||
		p.egressFenceWanted(provider.CrewConfig{ID: crewID, Slug: runtimeSlug}) {
		// Service targets and fence eligibility can depend on the slug. Wait
		// for replacement if the live topology differs from the configuration.
		if runtimeSlug != slug {
			return provider.ErrRuntimeOccupied
		}
		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("load runtime configuration for idle network fence: %w", err)
		}
		if cfg.ID != crewID || cfg.Slug != slug {
			return fmt.Errorf("%w: crew identity changed before restoring the fence", provider.ErrRuntimeObservation)
		}
		fenceConfig = &cfg
	}
	if err := p.verifyUnusedCrewRuntime(ctx, crewID, id, fenceConfig, false); err != nil {
		return err
	}
	return apply(id)
}

// isCrewRuntimeName reports whether name is one the runtime create path gives
// a runtime of crewID (any slug, so a runtime predating a rename counts). The
// name, unlike a label, is never taken from an image: a container an older
// version created from an image that declared crew labels keeps those
// labels, but not this name.
func (p *Provider) isCrewRuntimeName(name, crewID string) bool {
	name = strings.TrimPrefix(name, "/")
	return crewID != "" && strings.HasPrefix(name, p.namePrefix()+"-team-") && strings.HasSuffix(name, "-"+crewID)
}

// networkRuntimeID runs under the crew's exclusive gate. Check the current
// name for legacy containers and immutable labels for runtimes predating a rename.
func (p *Provider) networkRuntimeID(ctx context.Context, crewID, slug string) (string, error) {
	if p.cfg.InstanceID == "" || crewID == "" {
		return "", provider.ErrRuntimeObservation
	}
	name := p.CrewContainerName(crewID, slug)
	current, err := p.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	var id string
	if err == nil {
		c := current.Container
		if c.State == nil || c.ID == "" {
			return "", provider.ErrRuntimeObservation
		}
		if c.State.Running || c.State.Restarting || c.State.Dead || c.State.OOMKilled {
			id = c.ID
		}
	} else if !errdefs.IsNotFound(err) {
		return "", err
	}
	filters := make(client.Filters).Add("label", crewCrewIDLabel+"="+crewID)
	active, err := p.client.ContainerList(ctx, client.ContainerListOptions{Filters: filters})
	if err != nil {
		return "", fmt.Errorf("list crew runtimes for network apply: %w", err)
	}
	for _, c := range active.Items {
		if c.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID ||
			c.Labels[crewCrewIDLabel] != crewID || c.Labels[crewKindLabel] != crewRuntimeKind ||
			!slices.ContainsFunc(c.Names, func(n string) bool { return p.isCrewRuntimeName(n, crewID) }) {
			continue
		}
		if c.ID == "" || (id != "" && id != c.ID) {
			return "", provider.ErrRuntimeObservation
		}
		id = c.ID
	}
	return id, nil
}
