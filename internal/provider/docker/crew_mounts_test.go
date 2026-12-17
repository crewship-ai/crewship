package docker

import (
	"context"
	"encoding/json"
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
			team.ExtraMounts = []provider.CrewMount{tc.mount}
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
// with for as long as it is reused. Reusing it must fail with the reason; a
// container that mounts only the crew's own volume is reused as before.
func TestEnsureCrewRuntime_ReuseRefusesForeignConfiguredVolume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source string
		wantErr      bool
	}{
		{"foreign volume", "sec2-shared", true},
		{"own volume", devcontainer.ExpandVars("cache-${devcontainerId}", covTeam().ID), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inspect := map[string]any{}
			_ = json.Unmarshal([]byte(covHealthyInspect(covRuntimeRef)), &inspect)
			host := inspect["HostConfig"].(map[string]any)
			host["Mounts"] = []map[string]any{{"Type": "volume", "Source": tc.source, "Target": "/mnt/sec2"}}
			body, _ := json.Marshal(inspect)

			f := &covRT{listBody: covExistingList("running"), inspectBody: string(body)}
			p := f.provider(t, covRTConfig(t))
			id, err := p.EnsureCrewRuntime(context.Background(), covTeam())
			if tc.wantErr {
				if !errors.Is(err, devcontainer.ErrMountNotAllowed) || !strings.Contains(err.Error(), "sec2-shared") {
					t.Fatalf("EnsureCrewRuntime = %q, %v; want ErrMountNotAllowed naming the volume", id, err)
				}
				return
			}
			if err != nil || id != "old-cid" {
				t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse of old-cid", id, err)
			}
		})
	}
}

func TestVerifyConfiguredVolumeMounts(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	crew := "crew1"
	own := devcontainer.ExpandVars("cache-${devcontainerId}", crew)
	ok := &container.HostConfig{Mounts: []mount.Mount{
		{Type: mount.TypeVolume, Target: "/workspace"}, // anonymous crew data mount
		{Type: mount.TypeVolume, Source: p.homeVolumeName(crew, "alpha"), Target: "/home/agent"},
		{Type: mount.TypeVolume, Source: own, Target: "/mnt/cache"},
		{Type: mount.TypeBind, Source: "/dev/fuse", Target: "/dev/fuse"},
	}}
	if err := p.verifyConfiguredVolumeMounts(ok, crew); err != nil {
		t.Fatalf("own mounts refused: %v", err)
	}
	if err := p.verifyConfiguredVolumeMounts(nil, crew); err != nil {
		t.Fatalf("nil host config: %v", err)
	}
	for _, source := range []string{"docker_crewship-db", devcontainer.ExpandVars("cache-${devcontainerId}", "crew2")} {
		bad := &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: source, Target: "/x"}}}
		if err := p.verifyConfiguredVolumeMounts(bad, crew); !errors.Is(err, devcontainer.ErrMountNotAllowed) {
			t.Errorf("source %q: err = %v, want ErrMountNotAllowed", source, err)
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
