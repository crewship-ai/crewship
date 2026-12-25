package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/docker/go-connections/sockets"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// dockerAnonymousVolumeLabel is the label Docker puts on the volume it
// creates for an image's VOLUME or an unnamed -v target.
const dockerAnonymousVolumeLabel = "com.docker.volume.anonymous"

// volumeClass is what a container's volume mount is to Crewship.
type volumeClass int

const (
	// classNamed: a named volume, or one the container's own spec asked for
	// by name. A configured mount, or one an older configuration attached.
	classNamed volumeClass = iota
	// classOwnAnonymous: an anonymous volume a replacement may carry: one
	// Crewship's server-side record says it carried into this very
	// container, or one the engine created for this container's image
	// VOLUME (not asked for by the spec, at a path the image declares).
	classOwnAnonymous
	// classEngineAnonymous: not asked for by the spec and marked anonymous
	// by the engine, but not at an image VOLUME path. Not mount drift, but
	// never carried: a replacement refuses it.
	classEngineAnonymous
	// classUnknown: 64-hex, not asked for by the spec, and the engine could
	// not be asked. Not mount drift either, and never carried.
	classUnknown
)

// crewCarriedVolumesLabel lists, on a crew container, the anonymous volumes
// Crewship carried into it. It is for people reading `docker inspect` only:
// an image can define any label, so no decision reads it. The decision uses
// the server-side record (carriedInto).
const crewCarriedVolumesLabel = "crewship.carried-volumes"

// classifyVolume decides whether a volume mount of the inspected container is
// the container's own anonymous volume. The container's own spec, the
// server-side carry record and the engine decide, never the 64-hex name
// alone, and never anything the crew owner controls (labels, which an image
// can set):
//
//   - a volume the server recorded as carried into this container (by crew
//     and container ID) is own;
//   - a volume the spec asked for by name (HostConfig.Mounts or Binds, where
//     Docker and Podman both list explicitly named volumes) is named: a
//     legacy configuration could name another crew's anonymous volume, and
//     Docker's anonymous label does not say whose it is;
//   - a container that takes volumes from another container (VolumesFrom)
//     gives no answer;
//   - otherwise the engine created it for this container: own when the
//     image declares a VOLUME at that path (older daemons do not label it);
//     merely engine-anonymous when the engine marks it so elsewhere.
func (p *Provider) classifyVolume(ctx context.Context, rec carryRecord, inspect *container.InspectResponse, m container.MountPoint) volumeClass {
	if m.Type != mount.TypeVolume || !devcontainer.IsAnonymousVolumeName(m.Name) || inspect == nil {
		return classNamed
	}
	if rec.carriedInto(inspect.ID, m.Name) {
		return classOwnAnonymous
	}
	if host := inspect.HostConfig; host != nil {
		for _, hm := range host.Mounts {
			if hm.Source == m.Name {
				return classNamed
			}
		}
		for _, b := range host.Binds {
			if src, _, _ := strings.Cut(b, ":"); src == m.Name {
				return classNamed
			}
		}
		if len(host.VolumesFrom) > 0 {
			return classUnknown
		}
	}
	if _, ok := imageVolumesOf(inspect.Config)[m.Destination]; ok && m.Destination != "" {
		return classOwnAnonymous
	}
	switch p.engineVerdict(ctx, m.Name) {
	case classEngineAnonymous:
		return classEngineAnonymous
	case classNamed:
		return classNamed
	}
	return classUnknown
}

// volumeVerdictTTL bounds how long an engine verdict is reused.
const volumeVerdictTTL = 10 * time.Minute

type volumeVerdict struct {
	class volumeClass
	at    time.Time
}

// engineVerdict asks the engine whether a 64-hex volume is anonymous:
// classEngineAnonymous, classNamed, or classUnknown when it cannot be asked.
// Known verdicts are cached for volumeVerdictTTL; forgetVolumeVerdict drops
// one when Crewship removes the volume.
func (p *Provider) engineVerdict(ctx context.Context, name string) volumeClass {
	if v, ok := p.anonymousVolumes.Load(name); ok {
		if cached := v.(volumeVerdict); time.Since(cached.at) < volumeVerdictTTL {
			return cached.class
		}
	}
	anon, known := p.engineSaysAnonymous(ctx, name)
	if !known {
		return classUnknown
	}
	class := classNamed
	if anon {
		class = classEngineAnonymous
	}
	p.anonymousVolumes.Store(name, volumeVerdict{class: class, at: time.Now()})
	return class
}

func (p *Provider) forgetVolumeVerdict(name string) { p.anonymousVolumes.Delete(name) }

// engineSaysAnonymous asks the engine for its anonymous marker. known is
// false when the engine could not be asked.
func (p *Provider) engineSaysAnonymous(ctx context.Context, name string) (anon, known bool) {
	if p.client == nil {
		return false, false
	}
	ictx, cancel := context.WithTimeout(ctx, dockerutil.DefaultHeadTimeout)
	defer cancel()
	got, err := p.client.VolumeInspect(ictx, name, client.VolumeInspectOptions{})
	if err != nil {
		return false, false
	}
	if _, ok := got.Volume.Labels[dockerAnonymousVolumeLabel]; ok {
		return true, true
	}
	var flag struct{ Anonymous bool }
	if json.Unmarshal(got.Raw, &flag) == nil && flag.Anonymous {
		return true, true
	}
	if p.detected.Runtime != "podman" {
		return false, true
	}
	anon, err = p.libpodVolumeAnonymous(ictx, name)
	if err != nil {
		p.libpodAnonWarn.Do(func() {
			if p.logger != nil {
				p.logger.Warn("Podman's libpod volume inspect is unavailable; anonymous volumes are recognised by their name only", "error", err)
			}
		})
		return false, false
	}
	return anon, true
}

// libpodVolumeAnonymous reads Podman's own volume record
// (GET /v<podman version>/libpod/volumes/<name>/json) for its Anonymous flag.
// It uses the provider's endpoint and transport, like ExecInspect.
func (p *Provider) libpodVolumeAnonymous(ctx context.Context, name string) (bool, error) {
	raw, err := p.libpodInspect(ctx, "volumes", name)
	if err != nil {
		return false, err
	}
	var vol struct {
		Name      string
		Anonymous bool
	}
	if json.Unmarshal(raw, &vol) != nil || vol.Name != name {
		return false, errors.New("libpod volume inspect: invalid volume record")
	}
	return vol.Anonymous, nil
}

// libpodInspect uses the same daemon endpoint and transport as the
// compatibility API. RoundTrip never follows redirects.
func (p *Provider) libpodInspect(ctx context.Context, resource, name string) ([]byte, error) {
	version := strings.TrimPrefix(p.detected.Version, "v")
	if version == "" || strings.ContainsAny(version, "/?#") || strings.ContainsAny(name, "/?#") {
		return nil, errors.New("libpod inspect: unknown Podman version or invalid name")
	}
	host, err := client.ParseHostURL(p.client.DaemonHost())
	if err != nil {
		return nil, fmt.Errorf("libpod inspect: %w", err)
	}
	tr := p.inspectTransport
	if tr == nil {
		tr = &http.Transport{DisableKeepAlives: true}
		if err := sockets.ConfigureTransport(tr, host.Scheme, host.Host); err != nil {
			return nil, fmt.Errorf("libpod inspect: %w", err)
		}
	}
	endpoint := url.URL{Scheme: "http", Host: host.Host, Path: path.Join("/", host.Path, "v"+version, "libpod", resource, name, "json")}
	if host.Scheme == "unix" || host.Scheme == "npipe" {
		endpoint.Host = client.DummyHost
	}
	if tr.TLSClientConfig != nil || host.Scheme == "https" {
		endpoint.Scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("libpod inspect: %w", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("libpod inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("libpod inspect: HTTP %d", resp.StatusCode)
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("libpod inspect: %w", err)
	}
	if len(raw) > limit {
		return nil, errors.New("libpod inspect: oversized record")
	}
	return raw, nil
}
