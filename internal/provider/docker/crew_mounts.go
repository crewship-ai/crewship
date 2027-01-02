package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

// configuredMounts turns the crew's feature- and config-declared mounts into
// the mounts its container is created with. Both are user-controlled via
// devcontainer.json, and neither is mounted unless it passes the rules: a
// host path from the allowlist, or the crew's own named volume
// ("<name>-${devcontainerId}"), on an allowed target. A mount the crew's own
// config declares fails the start with the reason. A mount a feature declares
// (docker-outside-of-docker's /var/run/docker.sock, an older docker-in-docker
// release's bare "dind-var-lib-docker") is dropped with a warning: the crew
// owner cannot edit feature metadata, so failing would leave nothing to fix.
// The type follows the source (a path is a bind, a name a volume), and
// read-only is kept.
func (p *Provider) configuredMounts(team provider.CrewConfig) ([]mount.Mount, error) {
	var out []mount.Mount
	for _, m := range team.ExtraMounts {
		err := devcontainer.ValidateRuntimeMount(m.Source, m.Target, team.ID)
		if err == nil && devcontainer.IsReservedVolumeName(m.Source, p.namePrefix()) {
			// A named volume in Crewship's own namespace belongs to one
			// crew and is attached by the runtime; configuration may not
			// name it.
			err = fmt.Errorf("%w: %q is a volume Crewship manages", devcontainer.ErrMountNotAllowed, m.Source)
		}
		if err != nil {
			if m.Configured {
				return nil, fmt.Errorf("crew %s mount at %s: %w", team.ID, m.Target, err)
			}
			p.warnDroppedMount(team.ID, m, err)
			continue
		}
		mt := mount.TypeVolume
		if devcontainer.MountTypeFor(m.Source) == "bind" {
			mt = mount.TypeBind
		}
		out = append(out, mount.Mount{Type: mt, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return out, nil
}

// warnDroppedMount logs a dropped feature mount once per crew, source and
// target: configuredMounts runs on every reuse check, warm hits included.
func (p *Provider) warnDroppedMount(crewID string, m provider.CrewMount, err error) {
	if _, seen := p.mountWarnings.LoadOrStore(crewID+"\x00"+m.Source+"\x00"+m.Target, true); seen {
		return
	}
	p.logger.Warn("dropping a feature-declared mount that the runtime does not allow; the crew starts without it",
		"crew_id", crewID,
		"source", m.Source,
		"target", m.Target,
		"reason", err.Error(),
	)
}

// checkConfiguredTargets refuses a configured mount that covers, shadows or
// sits inside a mount or tmpfs the runtime itself declares. The save path
// refuses the known paths by name; this holds for whatever the runtime adds.
func checkConfiguredTargets(configured []mount.Mount, runtime []mount.Mount, binds []string, tmpfs map[string]string) error {
	var owned []string
	for _, m := range runtime {
		owned = append(owned, m.Target)
	}
	for _, b := range binds {
		if fields := strings.Split(b, ":"); len(fields) >= 2 {
			owned = append(owned, fields[1])
		}
	}
	for target := range tmpfs {
		owned = append(owned, target)
	}
	for _, m := range configured {
		for _, o := range owned {
			if m.Target == o || strings.HasPrefix(m.Target, o+"/") || strings.HasPrefix(o, m.Target+"/") {
				return fmt.Errorf("%w: %q overlaps %s, which the runtime manages", devcontainer.ErrMountTargetNotAllowed, m.Target, o)
			}
		}
	}
	return nil
}

// runtimeMountTargets are the destinations every crew container gets from the
// runtime itself; they are never part of the configured mounts.
var runtimeMountTargets = map[string]bool{
	"/workspace": true, "/output": true, "/crew": true,
	"/home/agent": true, "/opt/crew-tools": true,
	"/usr/local/bin/crewship-sidecar": true, "/usr/local/bin/entrypoint.sh": true,
	agentCLIExecutable: true, "/secrets": true,
}

type mountKey struct {
	typ, source, target string
	readOnly            bool
}

func (k mountKey) String() string {
	mode := "rw"
	if k.readOnly {
		mode = "ro"
	}
	return fmt.Sprintf("%s %s:%s:%s", k.typ, k.source, k.target, mode)
}

// configuredMountDrift compares the crew's configured mounts with the mounts
// an existing container actually has: source, target, type and mode. It
// returns a description of the difference, or "" when they agree or when the
// crew's mounts are unknown (its config could not be read).
//
// Mount points the runtime owns are skipped, and so are anonymous volumes,
// which the engine creates for an image's VOLUME. The container's own spec,
// the server's carry record, the image's VOLUME list and the engine decide
// what is the container's own anonymous volume (classifyVolume), not the
// 64-hex name alone. Everything else on the
// container must be a configured mount: a volume attached by an older
// configuration counts as a difference.
//
// detach lists the named volumes on the container that no configured mount
// asks for any more; a recreate may leave them behind (they keep their data).
func (p *Provider) configuredMountDrift(ctx context.Context, inspect *container.InspectResponse, team provider.CrewConfig, rec carryRecord) (drift string, detach []string, err error) {
	if inspect == nil {
		return "", nil, nil
	}
	// Privilege is judged even when the mounts are unknown: an unreadable
	// configuration must not keep a privileged container in service.
	priv := privilegeDrift(inspect, &team)
	if team.MountsUnknown {
		return priv, nil, nil
	}
	drift, detach, err = p.mountDrift(ctx, inspect, team, rec)
	if err != nil {
		return "", nil, err
	}
	return joinDrift(drift, priv), detach, nil
}

func joinDrift(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "; " + b
}

// privilegeDrift reports a container that holds more privilege than its crew
// may have now: privileged mode the configuration no longer asks for, or that
// the server setting or the workspace flag no longer allows, and capabilities
// the configuration does not grant. Privilege is fixed at create, so without
// this a container created privileged kept serving after the crew dropped it,
// and the start check took effect only at the next recreate. team nil, or a
// configuration that could not be read (it carries no privilege), counts as
// granting nothing. Only extra privilege counts: a capability the container
// lacks is not a reason to replace it.
func privilegeDrift(inspect *container.InspectResponse, team *provider.CrewConfig) string {
	if inspect == nil || inspect.HostConfig == nil {
		return ""
	}
	var cfg provider.CrewConfig
	if team != nil {
		cfg = *team
	}
	var drift string
	if inspect.HostConfig.Privileged && (!cfg.Privileged || devcontainer.CheckPrivilegedStart(true, cfg.PrivilegedAllowed) != nil) {
		drift = "container is privileged, the crew's configuration does not allow it"
	}
	granted := map[string]bool{}
	for _, c := range cfg.CapAdd {
		granted[devcontainer.NormalizeCapability(c)] = true
	}
	var extra []string
	for _, c := range inspect.HostConfig.CapAdd {
		if n := devcontainer.NormalizeCapability(c); n != "" && !granted[n] {
			extra = append(extra, n)
		}
	}
	if len(extra) > 0 {
		slices.Sort(extra)
		drift = joinDrift(drift, "container has capabilities the configuration does not grant: "+strings.Join(extra, ", "))
	}
	return drift
}

// mountDrift is the mount half of configuredMountDrift.
func (p *Provider) mountDrift(ctx context.Context, inspect *container.InspectResponse, team provider.CrewConfig, rec carryRecord) (drift string, detach []string, err error) {
	desired, err := p.configuredMounts(team)
	if err != nil {
		return "", nil, err
	}
	wanted := map[string]bool{}
	for _, m := range desired {
		wanted[m.Source] = true
	}
	var want, have []string
	for _, m := range desired {
		want = append(want, mountKey{string(m.Type), m.Source, m.Target, m.ReadOnly}.String())
	}
	for _, m := range inspect.Mounts {
		if runtimeMountTargets[m.Destination] || m.Type == mount.TypeTmpfs {
			continue
		}
		source := m.Source
		if m.Type == mount.TypeVolume {
			source = m.Name
			class := p.classifyVolume(ctx, rec, inspect, m)
			if class != classNamed {
				// The container's own anonymous volume; an unknown one is not
				// counted either (a replacement refuses it instead).
				continue
			}
			if m.Name != "" && !wanted[m.Name] && !devcontainer.IsReservedVolumeName(m.Name, p.namePrefix()) {
				detach = append(detach, m.Name)
			}
		}
		have = append(have, mountKey{string(m.Type), source, m.Destination, !m.RW}.String())
	}
	slices.Sort(want)
	slices.Sort(have)
	if slices.Equal(want, have) {
		return "", nil, nil
	}
	return fmt.Sprintf("configured [%s], container has [%s]", strings.Join(want, ", "), strings.Join(have, ", ")), detach, nil
}

// imageVolumesOf is the container's VOLUME list, or nil.
func imageVolumesOf(cfg *container.Config) map[string]struct{} {
	if cfg == nil {
		return nil
	}
	return cfg.Volumes
}
