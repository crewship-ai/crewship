package docker

import (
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
// devcontainer.json. A host path outside the allowlist (features such as
// docker-outside-of-docker declare /var/run/docker.sock) is dropped with a
// warning, as it always was. A named volume must be this crew's own
// ("<name>-${devcontainerId}") and land on an allowed target; anything else
// fails the start rather than attaching a volume another crew, workspace or
// program owns, or silently running without it. The type follows the source
// (a path is a bind, a name a volume), and read-only is kept.
func (p *Provider) configuredMounts(team provider.CrewConfig) ([]mount.Mount, error) {
	var out []mount.Mount
	for _, m := range team.ExtraMounts {
		if strings.HasPrefix(m.Source, "/") && !devcontainer.IsAllowedMountSource(m.Source) {
			p.logger.Warn("rejecting feature-declared mount with unsafe source",
				"crew_id", team.ID,
				"source", m.Source,
				"target", m.Target,
			)
			continue
		}
		if err := devcontainer.ValidateRuntimeMount(m.Source, m.Target, team.ID); err != nil {
			return nil, fmt.Errorf("crew %s mount at %s: %w", team.ID, m.Target, err)
		}
		// A named volume in Crewship's own namespace belongs to one crew and
		// is attached by the runtime; configuration may not name it.
		if devcontainer.IsReservedVolumeName(m.Source, p.namePrefix()) {
			return nil, fmt.Errorf("crew %s mount at %s: %w: %q is a volume Crewship manages", team.ID, m.Target, devcontainer.ErrMountNotAllowed, m.Source)
		}
		mt := mount.TypeVolume
		if devcontainer.MountTypeFor(m.Source) == "bind" {
			mt = mount.TypeBind
		}
		out = append(out, mount.Mount{Type: mt, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	return out, nil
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
// caller did not resolve the crew's mounts (it knows only the crew id).
//
// Mount points the runtime owns are skipped, and so are anonymous volumes at
// destinations the image declares as VOLUME, which the engine creates on its
// own. Everything else on the container must be a configured mount: a volume
// attached by an older configuration counts as a difference.
func (p *Provider) configuredMountDrift(inspect *container.InspectResponse, team provider.CrewConfig) (string, error) {
	if !team.MountsResolved || inspect == nil {
		return "", nil
	}
	desired, err := p.configuredMounts(team)
	if err != nil {
		return "", err
	}
	var want, have []string
	for _, m := range desired {
		want = append(want, mountKey{string(m.Type), m.Source, m.Target, m.ReadOnly}.String())
	}
	var imageVolumes map[string]struct{}
	if inspect.Config != nil {
		imageVolumes = inspect.Config.Volumes
	}
	for _, m := range inspect.Mounts {
		if runtimeMountTargets[m.Destination] || m.Type == mount.TypeTmpfs {
			continue
		}
		source := m.Source
		if m.Type == mount.TypeVolume {
			source = m.Name
			if _, declared := imageVolumes[m.Destination]; declared && anonymousVolumeName(m.Name) {
				continue
			}
		}
		have = append(have, mountKey{string(m.Type), source, m.Destination, !m.RW}.String())
	}
	slices.Sort(want)
	slices.Sort(have)
	if slices.Equal(want, have) {
		return "", nil
	}
	return fmt.Sprintf("configured [%s], container has [%s]", strings.Join(want, ", "), strings.Join(have, ", ")), nil
}

// anonymousVolumeName reports the engine-generated name of an anonymous
// volume: 64 lowercase hex characters.
func anonymousVolumeName(name string) bool {
	if len(name) != 64 {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
