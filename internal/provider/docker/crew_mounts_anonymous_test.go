package docker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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

// classifyAt classifies one volume mount at /data of a container whose
// HostConfig and Config are given.
func classifyAt(t *testing.T, p *Provider, name string, host *container.HostConfig, cfg *container.Config) volumeClass {
	t.Helper()
	m := container.MountPoint{Type: mount.TypeVolume, Name: name, Destination: "/data", RW: true}
	inspect := &container.InspectResponse{ID: "cid", HostConfig: host, Config: cfg, Mounts: []container.MountPoint{m}}
	rec, err := p.confirmCarry("crew1", inspect)
	if err != nil {
		t.Fatal(err)
	}
	return p.classifyVolume(context.Background(), rec, inspect, m)
}

// Whether a volume is the container's own anonymous volume is decided by
// the container's spec and the engine: Docker's com.docker.volume.anonymous
// label, or Podman's Anonymous flag, which only its libpod inspect reports.
// A 64-hex name without the marker is a named volume, and an engine that
// cannot be asked gives no answer (unknown), never "anonymous".
func TestClassifyVolume_EngineShapes(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("c3", 32)
	for _, tc := range []struct {
		name    string
		volume  string
		runtime string
		compat  string // Docker-compatible /volumes/{name}; "" => 404
		libpod  string // /libpod/volumes/{name}/json; "" => 404
		want    volumeClass
	}{
		{"docker anonymous label", hex, "docker", volumeBody(hex, map[string]string{"com.docker.volume.anonymous": ""}, nil), "", classEngineAnonymous},
		{"docker named 64-hex", hex, "docker", volumeBody(hex, map[string]string{"owner": "someone"}, nil), "", classNamed},
		{"podman anonymous", hex, "podman", volumeBody(hex, nil, nil), volumeBody(hex, nil, map[string]any{"Anonymous": true}), classEngineAnonymous},
		{"podman named 64-hex", hex, "podman", volumeBody(hex, nil, nil), volumeBody(hex, nil, map[string]any{"Anonymous": false}), classNamed},
		{"podman libpod unavailable", hex, "podman", volumeBody(hex, nil, nil), "", classUnknown},
		{"inspect unavailable", hex, "docker", "", "", classUnknown},
		{"not 64-hex", "data-" + hex[:16], "docker", volumeBody("data-"+hex[:16], map[string]string{"com.docker.volume.anonymous": ""}, nil), "", classNamed},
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
			if got := classifyAt(t, p, tc.volume, nil, nil); got != tc.want {
				t.Fatalf("classifyVolume(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// A volume the container's own spec asked for by name is never its own
// anonymous volume, whatever the engine or the image says: a legacy
// configuration could name another crew's anonymous volume, and both the
// image's VOLUME list and Docker's anonymous label are true of that volume
// too. Only Crewship's carried-volume record overrides the spec.
func TestClassifyVolume_SpecAndImage(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("d7", 32)
	labelled := volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)
	image := &container.Config{Volumes: map[string]struct{}{"/data": {}}}
	for _, tc := range []struct {
		name string
		host *container.HostConfig
		cfg  *container.Config
		want volumeClass
	}{
		{"spec mount, image VOLUME, engine label", &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: hex, Target: "/data"}}}, image, classNamed},
		{"spec bind string", &container.HostConfig{Binds: []string{hex + ":/data:rw"}}, image, classNamed},
		{"not in spec, image VOLUME", &container.HostConfig{}, image, classOwnAnonymous},
		{"carried label from the image is ignored", &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: hex, Target: "/data"}}},
			&container.Config{Volumes: image.Volumes, Labels: map[string]string{crewCarriedVolumesLabel: "other," + hex}}, classNamed},
		// Podman lists explicitly named volumes in HostConfig.Binds with its
		// own option string and leaves HostConfig.Mounts empty.
		{"podman bind string", &container.HostConfig{Binds: []string{hex + ":/data:rw,rprivate,nosuid,nodev,rbind"}}, image, classNamed},
		{"podman image volume (not in Binds)", &container.HostConfig{Binds: []string{"/srv/ws:/workspace:rw,rprivate,rbind"}}, image, classOwnAnonymous},
		{"engine label, no image VOLUME", &container.HostConfig{}, nil, classEngineAnonymous},
		{"volumes from another container", &container.HostConfig{VolumesFrom: []string{"other"}}, image, classUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &covRT{volumeBodies: map[string]string{hex: labelled}}
			p := f.provider(t, covRTConfig(t))
			if got := classifyAt(t, p, hex, tc.host, tc.cfg); got != tc.want {
				t.Fatalf("classifyVolume = %v, want %v", got, tc.want)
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
		if !errors.Is(err, provider.ErrRuntimeStorageUnverified) || !strings.Contains(err.Error(), "appears to be a Crewship-managed volume") || !strings.Contains(err.Error(), name) {
			t.Errorf("volume %q: err = %v, want a message naming another crew's volume", name, err)
		}
	}
	// An unrelated volume keeps the generic refusal.
	err := p.verifyReplacementVolumes(context.Background(), []container.MountPoint{{Type: mount.TypeVolume, Name: "pgdata", Destination: "/mnt/cache"}}, "crew1", "alpha")
	if !errors.Is(err, provider.ErrRuntimeStorageUnverified) || strings.Contains(err.Error(), "Crewship-managed") {
		t.Errorf("unrelated volume: err = %v", err)
	}
}

// withImageVolumes adds the image's VOLUME list to the fixture's inspect.
func withImageVolumes(t *testing.T, f *covRT, targets ...string) {
	t.Helper()
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(f.inspectBody), &inspect); err != nil {
		t.Fatal(err)
	}
	vols := map[string]any{}
	for _, target := range targets {
		vols[target] = map[string]any{}
	}
	inspect["Config"].(map[string]any)["Volumes"] = vols
	body, _ := json.Marshal(inspect)
	f.inspectBody = string(body)
}

// Volumes an older Docker daemon created carry no anonymous label, even for
// an image's VOLUME. An unlabelled 64-hex volume at a destination the image
// declares as a VOLUME is the engine's; elsewhere it is a named volume and
// counts as drift. A name that is not 64-hex is never accepted this way.
func TestEnsureCrewRuntime_UnlabelledVolumeAtImageVolume(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("e5", 32)
	for _, tc := range []struct {
		name, volume, target string
		drift                bool
	}{
		{"64-hex at image VOLUME", hex, "/data", false},
		{"64-hex elsewhere", hex, "/srv/other", true},
		{"named at image VOLUME", "sec2-shared", "/data", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "running", actualVolume(tc.volume, tc.target, true))
			withImageVolumes(t, f, "/data")
			f.volumeBodies = map[string]string{tc.volume: volumeBody(tc.volume, nil, nil)}
			id, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured())
			if !tc.drift {
				if err != nil || id != "old-cid" {
					t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
				}
				return
			}
			var pending *provider.RuntimeImageUpdatePendingError
			if !errors.As(err, &pending) {
				t.Fatalf("err = %v, want RuntimeImageUpdatePendingError", err)
			}
		})
	}
	t.Run("legacy check accepts the image VOLUME", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "running", actualVolume(hex, "/data", true))
		withImageVolumes(t, f, "/data")
		f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		if id, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts()); err != nil || id != "old-cid" {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
		}
	})
}

// The engine's verdict is cached per volume name; a failed inspect is not,
// and forgetting a removed volume drops its verdict.
func TestEngineVerdict_Cache(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("f6", 32)
	f := &covRT{volumeBodies: map[string]string{hex: volumeBody(hex, nil, nil)}}
	p := f.provider(t, covRTConfig(t))
	ctx := context.Background()
	if p.engineVerdict(ctx, hex) != classNamed {
		t.Fatal("unlabelled named volume judged anonymous")
	}
	f.mu.Lock()
	f.volumeBodies[hex] = volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)
	f.mu.Unlock()
	if p.engineVerdict(ctx, hex) != classNamed {
		t.Fatal("verdict not cached")
	}
	p.forgetVolumeVerdict(hex)
	if p.engineVerdict(ctx, hex) != classEngineAnonymous {
		t.Fatal("forgotten verdict still cached")
	}
	other := strings.Repeat("a7", 32)
	if p.engineVerdict(ctx, other) != classUnknown {
		t.Fatal("inspect failure must give no answer")
	}
	f.mu.Lock()
	f.volumeBodies[other] = volumeBody(other, nil, nil)
	f.mu.Unlock()
	if p.engineVerdict(ctx, other) != classNamed {
		t.Fatal("a failed inspect was cached")
	}
}

// Only the server-side record says Crewship carried a volume into a
// container, and only for the container it names.
func TestClassifyVolume_ServerRecord(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("e8", 32)
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	spec := &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: hex, Target: "/data"}}}
	if classifyAt(t, p, hex, spec, nil) != classNamed {
		t.Fatal("spec-named volume without a record must be named")
	}
	if _, err := p.recordCarried("crew1", "cid", spec.Mounts); err != nil {
		t.Fatal(err)
	}
	if classifyAt(t, p, hex, spec, nil) != classOwnAnonymous {
		t.Fatal("recorded carry not recognised")
	}
	if _, err := p.recordCarried("crew1", "another-container", spec.Mounts); err != nil {
		t.Fatal(err)
	}
	if classifyAt(t, p, hex, spec, nil) != classNamed {
		t.Fatal("record for another container trusted")
	}
}

// The image may supply its own flush hook, but no identity labels.
func TestOverrideImageLabels(t *testing.T) {
	t.Parallel()
	f := &covRT{imgInspectFn: func(int) (string, int) {
		return `{"Id":"sha256:img","Config":{"Labels":{"crewship.carried-volumes":"` + strings.Repeat("ab", 32) + `","crewship.future":"x","crewship.backup.flush":"sync","org.example":"kept"}}}`, 200
	}}
	p := f.provider(t, covRTConfig(t))
	cfg := &container.Config{Labels: map[string]string{crewCrewIDLabel: "crew1"}}
	p.overrideImageLabels(context.Background(), "img", cfg)
	for _, k := range []string{crewCarriedVolumesLabel, "crewship.future", crewRuntimeContractLabel, crewSidecarHashLabel} {
		if v, ok := cfg.Labels[k]; !ok || v != "" {
			t.Errorf("label %s = %q, %v; want set empty", k, v, ok)
		}
	}
	if cfg.Labels[crewCrewIDLabel] != "crew1" {
		t.Error("own label overwritten")
	}
	if _, ok := cfg.Labels["org.example"]; ok {
		t.Error("label outside the namespace touched")
	}
	if _, ok := cfg.Labels["crewship.backup.flush"]; ok {
		t.Error("create must let the engine inherit the image's pre-backup flush hook")
	}
}

// When the image cannot be inspected, every crewship.* label the server
// reads is still set, so no image value can survive for them.
func TestOverrideImageLabels_InspectFails(t *testing.T) {
	t.Parallel()
	f := &covRT{imgInspectFn: func(int) (string, int) { return `{"message":"boom"}`, 500 }}
	p := f.provider(t, covRTConfig(t))
	cfg := &container.Config{}
	p.overrideImageLabels(context.Background(), "img", cfg)
	for _, k := range crewshipLabelsRead {
		if v, ok := cfg.Labels[k]; !ok || v != "" {
			t.Errorf("label %s = %q, %v; want set empty", k, v, ok)
		}
	}
	for _, k := range []string{sidecarSvcLabel, devcontainer.TempContainerLabelKey} {
		if !slices.Contains(crewshipLabelsRead, k) {
			t.Errorf("%s is not overridden", k)
		}
	}
}
