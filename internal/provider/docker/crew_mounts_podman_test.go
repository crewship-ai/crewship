package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Podman leaves HostConfig.Mounts empty and reports mounts only in the
// top-level Mounts list. A container that still mounts a volume the crew does
// not own is refused there too when the caller does not know the crew's
// mounts, and recreated (the volume is named and stays) when it does and the
// container is stopped.
func TestEnsureCrewRuntime_PodmanShapedLegacyVolume(t *testing.T) {
	t.Parallel()
	legacy := actualVolume("sec2-shared", "/mnt/sec2", true)

	t.Run("mounts unknown, refused", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", legacy)
		p := f.provider(t, cfg)
		_, err := p.EnsureCrewRuntime(context.Background(), unknownMounts())
		if !errors.Is(err, devcontainer.ErrMountNotAllowed) || !strings.Contains(err.Error(), "sec2-shared") {
			t.Fatalf("err = %v, want ErrMountNotAllowed naming the volume", err)
		}
	})
	t.Run("resolved and stopped, recreated", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "exited", legacy)
		p := f.provider(t, cfg)
		team := configured(provider.CrewMount{Source: ownVolume("c"), Target: "/mnt/sec2", Type: "volume"})
		if _, err := p.EnsureCrewRuntime(context.Background(), team); err != nil {
			t.Fatalf("EnsureCrewRuntime: %v", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.Contains(f.deletes, "old-cid") {
			t.Fatalf("deletes = %v, want the legacy container recreated", f.deletes)
		}
	})
}

// An anonymous volume (64 hex characters) is the engine's, never a configured
// mount, even when the image's VOLUME list is not reported, as on Podman.
// Counting it would recreate the container on every start.
func TestEnsureCrewRuntime_AnonymousVolumeIsNotDrift(t *testing.T) {
	t.Parallel()
	anon := strings.Repeat("ab", 32)
	f, cfg := reuseFixture(t, "running", actualVolume(anon, "/data", true))
	p := f.provider(t, cfg)
	if id, err := p.EnsureCrewRuntime(context.Background(), configured()); err != nil || id != "old-cid" {
		t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
	}
}

// A crew volume template can never expand to an anonymous-looking name.
func TestCrewVolumeNeverAnonymousShaped(t *testing.T) {
	if devcontainer.IsAllowedMountSource(strings.Repeat("a", 48) + "${devcontainerId}") {
		t.Fatal("a template that expands to 64 hex characters is accepted")
	}
}
