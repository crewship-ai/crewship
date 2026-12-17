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

func volumeBody(name string, labels map[string]string, extra map[string]any) string {
	v := map[string]any{"Name": name, "Driver": "local", "Labels": labels, "Mountpoint": "/var/lib/x/" + name, "Scope": "local"}
	for k, val := range extra {
		v[k] = val
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Whether a volume is anonymous is the engine's call: Docker's
// com.docker.volume.anonymous label, or Podman's Anonymous flag, which only
// its libpod inspect reports. A 64-hex name without the marker is a named
// volume. The name decides only when the engine cannot be asked.
func TestIsAnonymousVolume_EngineShapes(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("c3", 32)
	for _, tc := range []struct {
		name    string
		volume  string
		runtime string
		compat  string // Docker-compatible /volumes/{name}; "" => 404
		libpod  string // /libpod/volumes/{name}/json; "" => 404
		want    bool
	}{
		{"docker anonymous label", hex, "docker", volumeBody(hex, map[string]string{"com.docker.volume.anonymous": ""}, nil), "", true},
		{"docker named 64-hex", hex, "docker", volumeBody(hex, map[string]string{"owner": "someone"}, nil), "", false},
		{"podman anonymous", hex, "podman", volumeBody(hex, nil, nil), volumeBody(hex, nil, map[string]any{"Anonymous": true}), true},
		{"podman named 64-hex", hex, "podman", volumeBody(hex, nil, nil), volumeBody(hex, nil, map[string]any{"Anonymous": false}), false},
		{"podman libpod unavailable", hex, "podman", volumeBody(hex, nil, nil), "", true},
		{"inspect unavailable", hex, "docker", "", "", true},
		{"not 64-hex", "data-" + hex[:16], "docker", volumeBody("data-"+hex[:16], map[string]string{"com.docker.volume.anonymous": ""}, nil), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &covRT{volumeBodies: map[string]string{}, libpodVolumeBodies: map[string]string{}}
			if tc.compat != "" {
				f.volumeBodies[tc.volume] = tc.compat
			}
			if tc.libpod != "" {
				f.libpodVolumeBodies[tc.volume] = tc.libpod
			}
			p := f.provider(t, covRTConfig(t))
			p.detected = DetectResult{Runtime: tc.runtime, Version: "5.4.2"}
			if got := p.isAnonymousVolume(context.Background(), tc.volume); got != tc.want {
				t.Fatalf("isAnonymousVolume(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// A volume someone named with 64 hex characters is not skipped as the
// engine's: reusing a container that holds it without the configuration
// asking for it is mount drift. With the engine's anonymous marker it is not.
func TestEnsureCrewRuntime_NamedHexVolumeIsDrift(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("d4", 32)
	t.Run("named, drift", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume(hex, "/data", true))
		f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured())
		var pending *provider.RuntimeImageUpdatePendingError
		if !errors.As(err, &pending) {
			t.Fatalf("err = %v, want RuntimeImageUpdatePendingError", err)
		}
	})
	t.Run("docker anonymous, reused", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume(hex, "/data", true))
		f.volumeBodies = map[string]string{hex: volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
		if id, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured()); err != nil || id != "old-cid" {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
		}
	})
	t.Run("named, legacy check refuses", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume(hex, "/data", true))
		f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts())
		if !errors.Is(err, devcontainer.ErrMountNotAllowed) {
			t.Fatalf("err = %v, want ErrMountNotAllowed", err)
		}
	})
}

// While the crew's mounts are unknown, a legacy container is not reused when
// a mount, the crew's own volume included, lands on a target the rules now
// protect: a system or runtime directory, or /tmp.
func TestEnsureCrewRuntime_LegacyOwnVolumeOnProtectedTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"/tmp", "/tmp/cache", "/etc/app", "/usr/local/share/data", "/var/run/x"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "running", actualVolume(ownVolume("c"), target, true))
			_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts())
			if !errors.Is(err, devcontainer.ErrMountTargetNotAllowed) || !strings.Contains(err.Error(), ownVolume("c")) {
				t.Fatalf("err = %v, want ErrMountTargetNotAllowed naming the volume", err)
			}
		})
	}
	t.Run("allowed target reused", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume(ownVolume("c"), "/mnt/c", true))
		if id, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts()); err != nil || id != "old-cid" {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
		}
	})
}

// Replacing a container that mounts another crew's Crewship-managed volume
// says so, instead of the generic "no verified replacement mount".
func TestVerifyReplacementVolumes_OtherCrewVolumeNamed(t *testing.T) {
	t.Parallel()
	p := &Provider{}
	for _, name := range []string{
		devcontainer.ExpandVars("cache-${devcontainerId}", "crew2"),
		p.homeVolumeName("crew2", "beta"),
	} {
		err := p.verifyReplacementVolumes(context.Background(), []container.MountPoint{{Type: mount.TypeVolume, Name: name, Destination: "/mnt/cache"}}, "crew1", "alpha")
		if !errors.Is(err, provider.ErrRuntimeStorageUnverified) || !strings.Contains(err.Error(), "another crew") || !strings.Contains(err.Error(), name) {
			t.Errorf("volume %q: err = %v, want a message naming another crew's volume", name, err)
		}
	}
	// An unrelated volume keeps the generic refusal.
	err := p.verifyReplacementVolumes(context.Background(), []container.MountPoint{{Type: mount.TypeVolume, Name: "pgdata", Destination: "/mnt/cache"}}, "crew1", "alpha")
	if !errors.Is(err, provider.ErrRuntimeStorageUnverified) || strings.Contains(err.Error(), "another crew") {
		t.Errorf("unrelated volume: err = %v", err)
	}
}
