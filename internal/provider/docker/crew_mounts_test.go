package docker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

// A crew's own volume ("<name>-${devcontainerId}", expanded for that crew)
// reaches the container spec as a named volume at its target.
func TestEnsureCrewRuntime_CrewVolumeMounted(t *testing.T) {
	t.Parallel()
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))

	team := covTeam()
	own := devcontainer.ExpandVars("cache-${devcontainerId}", team.ID)
	team.ExtraMounts = []provider.CrewMount{{Source: own, Target: "/mnt/cache", Type: "volume"}}
	if _, err := p.EnsureCrewRuntime(context.Background(), team); err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	for _, m := range f.realCreate(t).HostConfig.Mounts {
		if m.Target == "/mnt/cache" {
			if m.Source != own || m.Type != mount.TypeVolume {
				t.Fatalf("crew volume mount = %+v", m)
			}
			return
		}
	}
	t.Fatal("crew volume not mounted")
}

// Every start path ends in assembleCrewSpec, so a mount the crew does not own
// fails the start there, with the reason, and no container is created. That
// covers a config stored before the rule, another crew's (or workspace's)
// volume, a Compose install's database volume, a volume Crewship manages, and
// a target over a path the runtime owns.
func TestEnsureCrewRuntime_ForeignMountFailsClosed(t *testing.T) {
	t.Parallel()
	team := covTeam()
	for _, tc := range []struct {
		name  string
		mount provider.CrewMount
		want  error
	}{
		{"bare volume from an older config", provider.CrewMount{Source: "sec2-shared", Target: "/mnt/sec2", Type: "volume"}, devcontainer.ErrMountNotAllowed},
		{"another crew's volume", provider.CrewMount{Source: devcontainer.ExpandVars("cache-${devcontainerId}", "other-crew"), Target: "/mnt/cache", Type: "volume"}, devcontainer.ErrMountNotAllowed},
		{"compose database volume", provider.CrewMount{Source: "docker_crewship-db", Target: "/x", Type: "volume"}, devcontainer.ErrMountNotAllowed},
		{"managed volume", provider.CrewMount{Source: "crewship-home-other-crew-id", Target: "/other-home", Type: "volume"}, devcontainer.ErrMountNotAllowed},
		{"own volume over secrets", provider.CrewMount{Source: devcontainer.ExpandVars("cache-${devcontainerId}", team.ID), Target: "/secrets", Type: "volume"}, devcontainer.ErrMountTargetNotAllowed},
		{"own volume over system binaries", provider.CrewMount{Source: devcontainer.ExpandVars("cache-${devcontainerId}", team.ID), Target: "/usr/local/bin", Type: "volume"}, devcontainer.ErrMountTargetNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &covRT{}
			p := f.provider(t, covRTConfig(t))
			team := covTeam()
			m := tc.mount
			m.Configured = true // from the crew's own config: refused, not dropped
			team.ExtraMounts = []provider.CrewMount{m}
			_, err := p.EnsureCrewRuntime(context.Background(), team)
			if !errors.Is(err, tc.want) {
				t.Fatalf("EnsureCrewRuntime error = %v, want %v", err, tc.want)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, c := range f.creates {
				if c.Config != nil && c.Config.User == "1001:1001" {
					t.Fatal("agent container created despite a refused mount")
				}
			}
		})
	}
}

// A container created before the rule keeps whatever volume it was created
// with for as long as it is reused. A running one is not handed out: with the
// crew's mounts known it is replaced once idle, without them it is refused
// with the repair message. One that mounts only the crew's own volume, as
// configured, is reused.
func TestEnsureCrewRuntime_ReuseRefusesForeignConfiguredVolume(t *testing.T) {
	t.Parallel()
	t.Run("known mounts", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume("sec2-shared", "/mnt/sec2", true))
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured())
		var pending *provider.RuntimeImageUpdatePendingError
		if !errors.As(err, &pending) || !strings.Contains(err.Error(), "sec2-shared") {
			t.Fatalf("err = %v, want replace-when-idle naming the volume", err)
		}
	})
	t.Run("unknown mounts", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume("sec2-shared", "/mnt/sec2", true))
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts())
		if !errors.Is(err, devcontainer.ErrMountNotAllowed) || !strings.Contains(err.Error(), "sec2-shared") {
			t.Fatalf("err = %v, want ErrMountNotAllowed naming the volume", err)
		}
	})
	t.Run("own volume", func(t *testing.T) {
		t.Parallel()
		own := devcontainer.ExpandVars("cache-${devcontainerId}", covTeam().ID)
		f, cfg := reuseFixture(t, "running", actualVolume(own, "/mnt/sec2", true))
		id, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured(provider.CrewMount{Source: own, Target: "/mnt/sec2"}))
		if err != nil || id != "old-cid" {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
		}
	})
}

func TestVerifyConfiguredVolumeMounts(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	crew := "crew1"
	own := devcontainer.ExpandVars("cache-${devcontainerId}", crew)
	ok := []container.MountPoint{
		{Type: mount.TypeBind, Source: "/srv/ws", Destination: "/workspace"},
		{Type: mount.TypeVolume, Name: p.homeVolumeName(crew, "alpha"), Destination: "/home/agent"},
		{Type: mount.TypeVolume, Name: own, Destination: "/mnt/cache"},
		{Type: mount.TypeVolume, Name: strings.Repeat("0f", 32), Destination: "/data"}, // anonymous
		{Type: mount.TypeBind, Source: "/dev/fuse", Destination: "/dev/fuse"},
	}
	if err := p.verifyConfiguredVolumeMounts(context.Background(), &container.InspectResponse{Mounts: ok}, crew, carryRecord{}); err != nil {
		t.Fatalf("own mounts refused: %v", err)
	}
	for _, name := range []string{"docker_crewship-db", devcontainer.ExpandVars("cache-${devcontainerId}", "crew2")} {
		bad := []container.MountPoint{{Type: mount.TypeVolume, Name: name, Destination: "/x"}}
		if err := p.verifyConfiguredVolumeMounts(context.Background(), &container.InspectResponse{Mounts: bad}, crew, carryRecord{}); !errors.Is(err, devcontainer.ErrMountNotAllowed) {
			t.Errorf("volume %q: err = %v, want ErrMountNotAllowed", name, err)
		}
	}
}

// Replacing a crew container keeps a crew's own configured volume: it is
// named, outlives the container, and the create path attaches it again.
func TestVerifyReplacementVolumes_AcceptsCrewVolume(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	own := devcontainer.ExpandVars("cache-${devcontainerId}", "crew1")
	if err := p.verifyReplacementVolumes(context.Background(), []container.MountPoint{{Type: mount.TypeVolume, Name: own, Destination: "/mnt/cache"}}, "crew1", "alpha"); err != nil {
		t.Fatalf("own volume blocks replacement: %v", err)
	}
	other := devcontainer.ExpandVars("cache-${devcontainerId}", "crew2")
	if err := p.verifyReplacementVolumes(context.Background(), []container.MountPoint{{Type: mount.TypeVolume, Name: other, Destination: "/mnt/cache"}}, "crew1", "alpha"); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("foreign volume: err = %v, want ErrRuntimeStorageUnverified", err)
	}
}
