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
)

// dockerAnonymousVolumeLabel is the label Docker puts on the volume it
// creates for an image's VOLUME or an unnamed -v target.
const dockerAnonymousVolumeLabel = "com.docker.volume.anonymous"

// isAnonymousVolume reports whether the engine created the named volume as an
// anonymous one. Only the engine's own record decides it: Docker's
// anonymous-volume label, or Podman's Anonymous flag (libpod volume inspect;
// Podman's Docker-compatible inspect does not carry it). Anonymous volumes
// always get a 64-hex name, so other names are never anonymous and are not
// looked up. A volume someone named with 64 hex characters has no marker and
// is treated like any other named volume. Only when the engine cannot be
// asked does the name decide.
func (p *Provider) isAnonymousVolume(ctx context.Context, name string) bool {
	if !devcontainer.IsAnonymousVolumeName(name) {
		return false
	}
	if p.client == nil {
		return true
	}
	got, err := p.client.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		return true
	}
	if _, ok := got.Volume.Labels[dockerAnonymousVolumeLabel]; ok {
		return true
	}
	var flag struct{ Anonymous bool }
	if json.Unmarshal(got.Raw, &flag) == nil && flag.Anonymous {
		return true
	}
	if p.detected.Runtime != "podman" {
		return false
	}
	anon, err := p.libpodVolumeAnonymous(ctx, name)
	if err != nil {
		p.logger.Debug("libpod volume inspect unavailable; judging the volume by its name", "volume", name, "error", err)
		return true
	}
	return anon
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
