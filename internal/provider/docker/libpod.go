package docker

import (
	"bytes"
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

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/provider"
)

// libpodRequest calls Podman's own API on the socket the Docker API uses.
func (p *Provider) libpodRequest(ctx context.Context, method string, body []byte, segments ...string) (*http.Response, error) {
	version := strings.TrimPrefix(p.detected.Version, "v")
	if version == "" || strings.ContainsAny(version, "/?#") {
		return nil, errors.New("unknown Podman version")
	}
	for _, s := range segments {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/?#") {
			return nil, errors.New("invalid name")
		}
	}
	host, err := client.ParseHostURL(p.client.DaemonHost())
	if err != nil {
		return nil, err
	}
	tr := p.inspectTransport
	if tr == nil {
		tr = &http.Transport{DisableKeepAlives: true}
		if err := sockets.ConfigureTransport(tr, host.Scheme, host.Host); err != nil {
			return nil, err
		}
	}
	endpoint := url.URL{Scheme: "http", Host: host.Host, Path: path.Join(append([]string{"/", host.Path, "v" + version, "libpod"}, segments...)...)}
	if host.Scheme == "unix" || host.Scheme == "npipe" {
		endpoint.Host = client.DummyHost
	}
	if tr.TLSClientConfig != nil || host.Scheme == "https" {
		endpoint.Scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	return tr.RoundTrip(req)
}

var _ provider.ExecEnder = (*Provider)(nil)

// EndExec implements provider.ExecEnder for Podman, the only supported runtime
// with such a call. Podman sends SIGTERM to the exec's process, waits until it
// is gone, and holds the container meanwhile, for up to the container's stop
// timeout: other execs in the container wait too. Call it only for a program
// known to end on SIGTERM.
//
// Podman answers success also for an exec that had ended by itself, so the exec
// must be seen running, and in this very container, just before.
func (p *Provider) EndExec(ctx context.Context, containerID, execID string) error {
	if p.detected.Runtime != "podman" {
		return fmt.Errorf("end exec: %w", errors.ErrUnsupported)
	}
	if containerID == "" || execID == "" {
		return errors.New("end exec: missing identity")
	}
	seen, err := p.client.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return fmt.Errorf("end exec: %w", err)
	}
	if seen.ID != execID || seen.ContainerID != containerID {
		return errors.New("end exec: the exec belongs to another container")
	}
	if !seen.Running {
		return fmt.Errorf("end exec: %w", provider.ErrExecNotRunning)
	}
	body, _ := json.Marshal(map[string]bool{"Force": true})
	resp, err := p.libpodRequest(ctx, http.MethodPost, body, "exec", execID, "remove")
	if err != nil {
		return fmt.Errorf("end exec: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("end exec: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	return nil
}

var _ provider.ExecSettler = (*Provider)(nil)

// confirmNotPodman asks again when the runtime did not give its version at
// startup. Podman is told from Docker by that answer, and Podman reports an exec
// that was never started like one that has ended.
func (p *Provider) confirmNotPodman(ctx context.Context) error {
	if p.detected.Version != "" {
		return nil
	}
	v, err := p.client.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return fmt.Errorf("the runtime is not known: %w", err)
	}
	if v.Version == "" {
		return errors.New("the runtime is not known")
	}
	for _, c := range v.Components {
		if strings.EqualFold(c.Name, "Podman Engine") {
			return errors.New("the runtime is Podman, which was not recognized at startup")
		}
	}
	return nil
}

// SettleExec implements provider.ExecSettler.
//
// Docker reports an exit code only for a process that has run and ended, so a
// complete answer is the proof, and so is an exec it no longer knows: it cannot
// start that one any more. An exec that was never started stays unsettled, because
// Docker has no call that takes it back; a restart of the container does. Podman answers the same for
// both, but removes the record of an exec that does not run, which also rules
// out a start that is still on its way. Without force it refuses a running one.
func (p *Provider) SettleExec(ctx context.Context, containerID, execID string) error {
	if containerID == "" || execID == "" {
		return errors.New("settle exec: missing identity")
	}
	if p.detected.Runtime != "podman" {
		running, _, err := p.ExecInspect(ctx, execID)
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if err == nil && running {
			err = errors.New("the process is running")
		}
		if err == nil {
			err = p.confirmNotPodman(ctx)
		}
		if err != nil {
			return fmt.Errorf("settle exec: %w", err)
		}
		return nil
	}
	body, _ := json.Marshal(map[string]bool{"Force": false})
	resp, err := p.libpodRequest(ctx, http.MethodPost, body, "exec", execID, "remove")
	if err != nil {
		return fmt.Errorf("settle exec: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("settle exec: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	return nil
}
