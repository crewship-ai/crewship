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

	"github.com/docker/go-connections/sockets"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// dockerAnonymousVolumeLabel is the label Docker puts on the volume it
// creates for an image's VOLUME or an unnamed -v target.
const dockerAnonymousVolumeLabel = "com.docker.volume.anonymous"

// isAnonymousVolume reports whether the engine created the volume mounted at
// destination as an anonymous one. Anonymous volumes always get a 64-hex
// name, so other names are never anonymous and are not looked up. For a
// 64-hex name the engine decides:
//
//   - Docker's anonymous-volume label, or Podman's Anonymous flag (libpod
//     volume inspect; Podman's Docker-compatible inspect does not carry it);
//   - or the container's image declares a VOLUME at that destination
//     (imageVolumes, the container's Config.Volumes). Docker reports that list
//     reliably, and volumes an older daemon created (before the label
//     existed) carry no label even for an image's VOLUME.
//
// A volume someone named with 64 hex characters, with no marker and not at an
// image VOLUME, is treated like any other named volume. Only when the engine
// cannot be asked does the name alone decide. The engine's verdict is cached
// per volume name; volume names are unique on an engine and the verdict does
// not change.
func (p *Provider) isAnonymousVolume(ctx context.Context, name, destination string, imageVolumes map[string]struct{}) bool {
	if !devcontainer.IsAnonymousVolumeName(name) {
		return false
	}
	if _, ok := imageVolumes[destination]; ok && destination != "" {
		return true
	}
	if cached, ok := p.anonymousVolumes.Load(name); ok {
		return cached.(bool)
	}
	anon, known := p.engineSaysAnonymous(ctx, name)
	if !known {
		return true
	}
	p.anonymousVolumes.Store(name, anon)
	return anon
}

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
	version := strings.TrimPrefix(p.detected.Version, "v")
	if version == "" || strings.ContainsAny(version, "/?#") || strings.ContainsAny(name, "/?#") {
		return false, errors.New("libpod volume inspect: unknown Podman version or invalid name")
	}
	host, err := client.ParseHostURL(p.client.DaemonHost())
	if err != nil {
		return false, fmt.Errorf("libpod volume inspect: %w", err)
	}
	tr := p.inspectTransport
	if tr == nil {
		tr = &http.Transport{DisableKeepAlives: true}
		if err := sockets.ConfigureTransport(tr, host.Scheme, host.Host); err != nil {
			return false, fmt.Errorf("libpod volume inspect: %w", err)
		}
	}
	endpoint := url.URL{Scheme: "http", Host: host.Host, Path: path.Join("/", host.Path, "v"+version, "libpod", "volumes", name, "json")}
	if host.Scheme == "unix" || host.Scheme == "npipe" {
		endpoint.Host = client.DummyHost
	}
	if tr.TLSClientConfig != nil || host.Scheme == "https" {
		endpoint.Scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return false, fmt.Errorf("libpod volume inspect: %w", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return false, fmt.Errorf("libpod volume inspect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("libpod volume inspect: HTTP %d", resp.StatusCode)
	}
	var vol struct {
		Name      string
		Anonymous bool
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return false, fmt.Errorf("libpod volume inspect: %w", err)
	}
	if len(raw) > limit || json.Unmarshal(raw, &vol) != nil || vol.Name != name {
		return false, errors.New("libpod volume inspect: invalid volume record")
	}
	return vol.Anonymous, nil
}
