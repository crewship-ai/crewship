package docker

import (
	"context"
	"path"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

// CodexImageArtifact never reads crew files. The absolute executable in the
// offline image must be backed by that same immutable layer in the live crew.
func (p *Provider) CodexImageArtifact(ctx context.Context, ref provider.SandboxRef, containerID string) (*managedlaunch.Artifact, error) {
	c, err := p.ownedSandbox(ctx, ref)
	if err != nil || c.ID != ref.RuntimeID || auditOfflineSandbox(c) != nil {
		return nil, provider.ErrSandboxDenied
	}
	artifact, err := devcontainer.CaptureCodexArtifact(ctx, p.client, c.ID)
	if err != nil {
		return nil, provider.ErrSandboxDenied
	}
	if err = p.checkCodexImagePath(ctx, containerID, ref.ImageID, artifact.Path); err != nil {
		return nil, err
	}
	return artifact, nil
}

func (p *Provider) checkCodexImagePath(ctx context.Context, id, image, executable string) error {
	got, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	c := got.Container
	h := c.HostConfig
	if err != nil || c.ID != id || dockerutil.ConfigImageID(c.Image) != image || h == nil || !h.ReadonlyRootfs || h.Privileged || len(h.CapAdd) != 0 || !managedlaunch.ImagePath(executable) {
		return provider.ErrSandboxDenied
	}
	hidden := func(dest string) bool {
		return !path.IsAbs(dest) || path.Clean(dest) != dest || covers(dest, executable)
	}
	for _, m := range c.Mounts {
		if hidden(m.Destination) {
			return provider.ErrSandboxDenied
		}
	}
	for dest := range h.Tmpfs {
		if hidden(dest) {
			return provider.ErrSandboxDenied
		}
	}
	// Reject symlink ancestors into writable locations even for unrelated mount names.
	for name := executable; name != "/"; name = path.Dir(name) {
		st, err := p.client.ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: name})
		if err != nil || !p.unaliasedPath(st.Stat, name) || name == executable && !st.Stat.Mode.IsRegular() || name != executable && !st.Stat.Mode.IsDir() {
			return provider.ErrSandboxDenied
		}
	}
	return nil
}

func (p *Provider) checkExecStart(ctx context.Context, cfg provider.ExecConfig) error {
	if cfg.ExpectedStartedAt == "" {
		return nil
	}
	got, err := p.client.ContainerInspect(ctx, cfg.ContainerID, client.ContainerInspectOptions{})
	c := got.Container
	if err != nil || c.ID != cfg.ContainerID || c.State == nil || !c.State.Running || c.State.StartedAt != cfg.ExpectedStartedAt {
		return provider.ErrSandboxDenied
	}
	return nil
}
