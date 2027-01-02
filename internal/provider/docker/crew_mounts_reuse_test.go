package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/provider"
)

func ownVolume(name string) string {
	return devcontainer.ExpandVars(name+"-${devcontainerId}", covTeam().ID)
}

// A read-only mount reaches the Docker create spec read-only, and the type
// follows the source: a name is a volume even when the config said "bind".
func TestEnsureCrewRuntime_ReadOnlyAndTypeFromSource_Docker(t *testing.T) {
	t.Parallel()
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	team := covTeam()
	team.ExtraMounts = []provider.CrewMount{
		{Source: ownVolume("ro"), Target: "/mnt/ro", Type: "bind", ReadOnly: true},
		{Source: ownVolume("rw"), Target: "/mnt/rw"},
	}
	if _, err := p.EnsureCrewRuntime(context.Background(), team); err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	got := map[string]mount.Mount{}
	for _, m := range f.realCreate(t).HostConfig.Mounts {
		got[m.Target] = m
	}
	if m := got["/mnt/ro"]; m.Type != mount.TypeVolume || !m.ReadOnly || m.Source != ownVolume("ro") {
		t.Errorf("/mnt/ro = %+v, want read-only volume", m)
	}
	if m := got["/mnt/rw"]; m.Type != mount.TypeVolume || m.ReadOnly {
		t.Errorf("/mnt/rw = %+v, want read-write volume", m)
	}
}

// Podman (rootful and rootless share this path): configured volumes stay API
// mounts, not native binds, and keep their read-only flag.
func TestAssembleCrewSpec_ReadOnlyVolume_Podman(t *testing.T) {
	for _, selinux := range []bool{false, true} {
		cfg := covRTConfig(t)
		p := (&covRT{}).provider(t, cfg)
		p.detected.Runtime, p.selinuxEnabled = "podman", selinux
		team := provider.CrewConfig{ID: covTeam().ID, ExtraMounts: []provider.CrewMount{{Source: ownVolume("ro"), Target: "/mnt/ro", Type: "volume", ReadOnly: true}}}
		dirs, err := p.prepareCrewDirs(team)
		if err != nil {
			t.Fatal(err)
		}
		_, host, err := p.assembleCrewSpec(team, "image", "", 256, 1, dirs, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range host.Mounts {
			if m.Target == "/mnt/ro" {
				found = true
				if m.Type != mount.TypeVolume || !m.ReadOnly || m.Source != ownVolume("ro") {
					t.Errorf("selinux=%v: /mnt/ro = %+v, want read-only volume", selinux, m)
				}
			}
		}
		if !found {
			t.Errorf("selinux=%v: /mnt/ro missing from mounts %+v (binds %v)", selinux, host.Mounts, host.Binds)
		}
	}
}

// The runtime refuses a target over its own /tmp tmpfs at create, too.
func TestEnsureCrewRuntime_TmpTargetRefused(t *testing.T) {
	t.Parallel()
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	team := covTeam()
	team.ExtraMounts = []provider.CrewMount{{Source: ownVolume("t"), Target: "/tmp", Type: "volume", Configured: true}}
	if _, err := p.EnsureCrewRuntime(context.Background(), team); !errors.Is(err, devcontainer.ErrMountTargetNotAllowed) {
		t.Fatalf("err = %v, want ErrMountTargetNotAllowed", err)
	}
}

// reuseFixture is an existing crew container whose actual configured mount is
// `actual`, in the given state.
func reuseFixture(t *testing.T, state string, actual map[string]any) (*covRT, Config) {
	t.Helper()
	inspect := map[string]any{}
	_ = json.Unmarshal([]byte(covHealthyInspect(covRuntimeRef)), &inspect)
	mounts := inspect["Mounts"].([]any)
	inspect["Mounts"] = append(mounts, actual)
	if state != "running" {
		inspect["State"] = map[string]any{"Running": false}
	}
	body, _ := json.Marshal(inspect)
	cfg := covRTConfig(t)
	for _, rel := range [][]string{{"workspaces", "crew1"}, {"crew1"}, {"crews", "crew1"}} {
		if err := os.MkdirAll(filepath.Join(append([]string{cfg.OutputBasePath}, rel...)...), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &covRT{listBody: covExistingList(state), inspectBody: string(body)}, cfg
}

func actualVolume(name, target string, rw bool) map[string]any {
	return map[string]any{"Type": "volume", "Name": name, "Source": "/var/lib/docker/volumes/" + name + "/_data", "Destination": target, "RW": rw}
}

func configured(m ...provider.CrewMount) provider.CrewConfig {
	team := covTeam()
	for i := range m {
		m[i].Configured = true
	}
	team.ExtraMounts = m
	return team
}

// Reusing a container compares every configured mount (source, target, type,
// mode) with the container's actual mounts. A running container that differs
// is not handed out; the caller is told the runtime must be replaced.
func TestEnsureCrewRuntime_ReuseMountDrift_Running(t *testing.T) {
	t.Parallel()
	want := provider.CrewMount{Source: ownVolume("c"), Target: "/mnt/c", Type: "volume"}
	for _, tc := range []struct {
		name   string
		actual map[string]any
		drift  bool
	}{
		{"same", actualVolume(ownVolume("c"), "/mnt/c", true), false},
		{"mode changed", actualVolume(ownVolume("c"), "/mnt/c", false), true},
		{"source changed", actualVolume(ownVolume("old"), "/mnt/c", true), true},
		{"target changed", actualVolume(ownVolume("c"), "/mnt/old", true), true},
		{"type changed", map[string]any{"Type": "bind", "Source": ownVolume("c"), "Destination": "/mnt/c", "RW": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "running", tc.actual)
			p := f.provider(t, cfg)
			id, err := p.EnsureCrewRuntime(context.Background(), configured(want))
			if !tc.drift {
				if err != nil || id != "old-cid" {
					t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
				}
				return
			}
			var pending *provider.RuntimeImageUpdatePendingError
			if !errors.As(err, &pending) {
				t.Fatalf("EnsureCrewRuntime = %q, %v; want RuntimeImageUpdatePendingError", id, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.deletes) != 0 || len(f.creates) != 0 {
				t.Fatalf("running container touched: deletes=%v creates=%d", f.deletes, len(f.creates))
			}
		})
	}
}

// A stopped container whose mounts differ is recreated with the configured
// mounts. The volumes are named, so removing the container keeps their data.
func TestEnsureCrewRuntime_ReuseMountDrift_StoppedRecreates(t *testing.T) {
	t.Parallel()
	f, cfg := reuseFixture(t, "exited", actualVolume(ownVolume("c"), "/mnt/c", true))
	p := f.provider(t, cfg)
	want := provider.CrewMount{Source: ownVolume("c"), Target: "/mnt/c", Type: "volume", ReadOnly: true}
	if _, err := p.EnsureCrewRuntime(context.Background(), configured(want)); err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	f.mu.Lock()
	removed := slices.Contains(f.deletes, "old-cid")
	f.mu.Unlock()
	if !removed {
		t.Fatalf("deletes = %v, want the stale container removed", f.deletes)
	}
	for _, m := range f.realCreate(t).HostConfig.Mounts {
		if m.Target == "/mnt/c" && m.ReadOnly && m.Source == ownVolume("c") {
			return
		}
	}
	t.Fatal("recreated container lacks the read-only mount")
}

// When the crew's config could not be read, its mounts are unknown and an
// existing container with the crew's own volumes is not torn down for them.
func TestEnsureCrewRuntime_ReuseUnresolvedCallerKeepsContainer(t *testing.T) {
	t.Parallel()
	f, cfg := reuseFixture(t, "running", actualVolume(ownVolume("c"), "/mnt/c", true))
	p := f.provider(t, cfg)
	if id, err := p.EnsureCrewRuntime(context.Background(), unknownMounts()); err != nil || id != "old-cid" {
		t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
	}
}

// The warm cache does not bypass the comparison: a changed mount sends the
// call back through the full reconcile.
func TestEnsureCrewRuntime_WarmHitRechecksMounts(t *testing.T) {
	t.Parallel()
	f, cfg := reuseFixture(t, "running", actualVolume(ownVolume("c"), "/mnt/c", true))
	p := f.provider(t, cfg)
	p.setWarm(covTeam().ID, "old-cid", "")
	want := provider.CrewMount{Source: ownVolume("c"), Target: "/mnt/c", Type: "volume", ReadOnly: true}
	_, err := p.EnsureCrewRuntime(context.Background(), configured(want))
	var pending *provider.RuntimeImageUpdatePendingError
	if !errors.As(err, &pending) {
		t.Fatalf("err = %v, want RuntimeImageUpdatePendingError from the full reconcile", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listCount == 0 {
		t.Fatal("warm hit returned without the full reconcile")
	}
}

func unknownMounts() provider.CrewConfig {
	team := covTeam()
	team.MountsUnknown = true
	return team
}

// privilegedReuseFixture is an existing crew container created privileged.
func privilegedReuseFixture(t *testing.T, state string) (*covRT, Config) {
	t.Helper()
	f, cfg := reuseFixture(t, state, actualVolume(ownVolume("c"), "/mnt/c", true))
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(f.inspectBody), &inspect); err != nil {
		t.Fatal(err)
	}
	host, _ := inspect["HostConfig"].(map[string]any)
	if host == nil {
		host = map[string]any{}
	}
	host["Privileged"] = true
	inspect["HostConfig"] = host
	body, _ := json.Marshal(inspect)
	f.inspectBody = string(body)
	return f, cfg
}

// A container created privileged is not reused once the crew's configuration
// no longer asks for privileged mode: removing it takes effect at the next
// start, not at some later recreate. A running container is not handed out
// (it is replaced once idle); a stopped one is recreated unprivileged. While
// the crew is still privileged and allowed, the container is reused.
func TestEnsureCrewRuntime_ReusePrivilegedDrift(t *testing.T) {
	t.Parallel()
	mount := provider.CrewMount{Source: ownVolume("c"), Target: "/mnt/c", Type: "volume"}

	t.Run("running, no longer privileged", func(t *testing.T) {
		t.Parallel()
		f, cfg := privilegedReuseFixture(t, "running")
		p := f.provider(t, cfg)
		id, err := p.EnsureCrewRuntime(context.Background(), configured(mount))
		var pending *provider.RuntimeImageUpdatePendingError
		if !errors.As(err, &pending) {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want RuntimeImageUpdatePendingError", id, err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.deletes) != 0 || len(f.creates) != 0 {
			t.Fatalf("running container touched: deletes=%v creates=%d", f.deletes, len(f.creates))
		}
	})

	t.Run("stopped, no longer privileged", func(t *testing.T) {
		t.Parallel()
		f, cfg := privilegedReuseFixture(t, "exited")
		p := f.provider(t, cfg)
		if _, err := p.EnsureCrewRuntime(context.Background(), configured(mount)); err != nil {
			t.Fatalf("EnsureCrewRuntime: %v", err)
		}
		f.mu.Lock()
		removed := slices.Contains(f.deletes, "old-cid")
		f.mu.Unlock()
		if !removed {
			t.Fatalf("deletes = %v, want the privileged container removed", f.deletes)
		}
		if f.realCreate(t).HostConfig.Privileged {
			t.Fatal("the replacement must not be privileged")
		}
	})

	// The completer could not read the crew's configuration: it grants no
	// privilege, so a privileged container is not handed out.
	t.Run("running, configuration unknown", func(t *testing.T) {
		t.Parallel()
		f, cfg := privilegedReuseFixture(t, "running")
		p := f.provider(t, cfg)
		id, err := p.EnsureCrewRuntime(context.Background(), unknownMounts())
		var pending *provider.RuntimeImageUpdatePendingError
		if !errors.As(err, &pending) {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want RuntimeImageUpdatePendingError", id, err)
		}
	})

	t.Run("still privileged and allowed", func(t *testing.T) {
		t.Parallel()
		f, cfg := privilegedReuseFixture(t, "running")
		p := f.provider(t, cfg)
		team := configured(mount)
		team.Privileged, team.PrivilegedAllowed = true, true
		if id, err := p.EnsureCrewRuntime(context.Background(), team); err != nil || id != "old-cid" {
			t.Fatalf("EnsureCrewRuntime = %q, %v; want reuse", id, err)
		}
	})
}

// privilegeDrift counts only privilege the configuration does not grant, and
// compares capabilities in any CAP_/case form.
func TestPrivilegeDrift(t *testing.T) {
	inspect := func(privileged bool, caps ...string) *container.InspectResponse {
		return &container.InspectResponse{HostConfig: &container.HostConfig{Privileged: privileged, CapAdd: caps}}
	}
	cases := []struct {
		name    string
		have    *container.InspectResponse
		team    *provider.CrewConfig
		drifted bool
	}{
		{"plain", inspect(false), &provider.CrewConfig{}, false},
		{"granted capability, other form", inspect(false, "CAP_NET_BIND_SERVICE"), &provider.CrewConfig{CapAdd: []string{"net_bind_service"}}, false},
		{"extra capability", inspect(false, "CAP_SYS_ADMIN"), &provider.CrewConfig{CapAdd: []string{"NET_BIND_SERVICE"}}, true},
		{"missing capability is not drift", inspect(false), &provider.CrewConfig{CapAdd: []string{"NET_BIND_SERVICE"}}, false},
		{"privileged, configuration dropped it", inspect(true), &provider.CrewConfig{}, true},
		{"privileged, workspace no longer allows", inspect(true), &provider.CrewConfig{Privileged: true}, true},
		{"privileged and allowed", inspect(true), &provider.CrewConfig{Privileged: true, PrivilegedAllowed: true}, false},
		{"privileged, no configuration", inspect(true), nil, true},
	}
	for _, tc := range cases {
		if got := privilegeDrift(tc.have, tc.team) != ""; got != tc.drifted {
			t.Errorf("%s: drift = %v, want %v", tc.name, got, tc.drifted)
		}
	}
}
