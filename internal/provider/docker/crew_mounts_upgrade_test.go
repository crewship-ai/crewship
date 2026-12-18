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

// staleContract makes the fixture's container look created by an earlier
// build: its runtime-contract stamp differs from this build's.
func staleContract(t *testing.T, f *covRT) {
	t.Helper()
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(f.inspectBody), &inspect); err != nil {
		t.Fatal(err)
	}
	inspect["Config"].(map[string]any)["Labels"] = map[string]any{crewRuntimeContractLabel: "earlier-build"}
	body, _ := json.Marshal(inspect)
	f.inspectBody = string(body)
}

// After an upgrade, a stopped container from the earlier build is recreated
// for the new runtime contract. That recreate decides the volumes the same way
// as a mount change: a legacy mount in the config fails with its repair
// message; once the config is fixed, the foreign volume is detached (kept on
// the host) and the container is recreated with the crew's own volume.
func TestEnsureCrewRuntime_StaleContractLegacyVolume(t *testing.T) {
	t.Parallel()
	legacy := actualVolume("mnt-shared", "/mnt/sec2", true)

	t.Run("config not fixed: repair message", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "exited", legacy)
		staleContract(t, f)
		team := configured(provider.CrewMount{Source: "mnt-shared", Target: "/mnt/sec2", Type: "volume"})
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), team)
		if !errors.Is(err, devcontainer.ErrMountNotAllowed) || !strings.Contains(err.Error(), "mnt-shared-${devcontainerId}") {
			t.Fatalf("err = %v, want the repair message", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.deletes) != 0 {
			t.Fatalf("container removed before the config was fixed: %v", f.deletes)
		}
	})
	t.Run("config fixed: recreated, old volume detached", func(t *testing.T) {
		t.Parallel()
		f, cfg := reuseFixture(t, "exited", legacy)
		staleContract(t, f)
		own := ownVolume("mnt-shared")
		team := configured(provider.CrewMount{Source: own, Target: "/mnt/sec2", Type: "volume"})
		if _, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), team); err != nil {
			t.Fatalf("EnsureCrewRuntime: %v", err)
		}
		f.mu.Lock()
		removed := slices.Contains(f.deletes, "old-cid")
		f.mu.Unlock()
		if !removed {
			t.Fatalf("deletes = %v, want the earlier build's container recreated", f.deletes)
		}
		var sources []string
		for _, m := range f.realCreate(t).HostConfig.Mounts {
			if m.Target == "/mnt/sec2" {
				sources = append(sources, m.Source)
			}
		}
		if !slices.Equal(sources, []string{own}) {
			t.Fatalf("/mnt/sec2 sources = %v, want only the crew's own volume", sources)
		}
	})
}

// An image's VOLUME (redis /data) gives the container an anonymous volume. A
// stopped container from the earlier build is recreated for the new runtime
// contract without deleting that volume: it is removed without its volumes
// and the replacement mounts the same volume again at the same path. Both
// engine shapes: Docker's label, and an unlabelled volume at an image VOLUME.
func TestEnsureCrewRuntime_StaleContractKeepsImageVolume(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("9b", 32)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *covRT)
		team  provider.CrewConfig
	}{
		{"docker label", func(t *testing.T, f *covRT) {
			f.volumeBodies = map[string]string{hex: volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
		}, configured()},
		{"image VOLUME, no label", func(t *testing.T, f *covRT) {
			withImageVolumes(t, f, "/data")
			f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		}, configured()},
		{"mounts unknown", func(t *testing.T, f *covRT) {
			withImageVolumes(t, f, "/data")
		}, unknownMounts()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "exited", actualVolume(hex, "/data", true))
			staleContract(t, f)
			tc.setup(t, f)
			p := f.provider(t, cfg)
			if _, err := p.EnsureCrewRuntime(context.Background(), tc.team); err != nil {
				t.Fatalf("EnsureCrewRuntime: %v", err)
			}
			f.mu.Lock()
			i := slices.Index(f.deletes, "old-cid")
			var query string
			if i >= 0 {
				query = f.deleteQueries[i]
			}
			f.mu.Unlock()
			if i < 0 || strings.Contains(query, "v=1") || strings.Contains(query, "v=true") {
				t.Fatalf("deletes = %v, query %q; want the container removed without its volumes", f.deletes, query)
			}
			found := false
			for _, m := range f.realCreate(t).HostConfig.Mounts {
				if m.Target == "/data" && m.Source == hex && string(m.Type) == "volume" {
					found = true
				}
			}
			if !found {
				t.Fatal("replacement does not mount the image's volume again")
			}
		})
	}
}

// restart-agents does not resolve the crew's configuration and removes the
// container without its volumes. A legacy named volume is detached (kept on
// the host), the image's anonymous volume is carried to the next container,
// and runtime-managed volumes are still checked as before.
func TestReplacementContext_RestartAgents(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("8a", 32)
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	inspect := &container.InspectResponse{
		Config: &container.Config{Volumes: map[string]struct{}{"/data": {}}},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "mnt-shared", Destination: "/mnt/sec2", RW: true},
			{Type: mount.TypeVolume, Name: hex, Destination: "/data", RW: true},
			{Type: mount.TypeVolume, Name: p.homeVolumeName("crew1", "alpha"), Destination: "/home/agent", RW: true},
		},
	}
	rctx, err := p.replacementContext(context.Background(), inspect, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.verifyReplacementVolumes(rctx, inspect.Mounts, "crew1", "alpha"); err != nil {
		t.Fatalf("restart-agents refused: %v", err)
	}
	if !detachedVolume(rctx, "mnt-shared") || detachedVolume(rctx, hex) || !carriedVolume(rctx, hex) || removeVolumesOnReplace(rctx) {
		t.Fatal("legacy volume must be detached and the image volume carried, with volumes kept on removal")
	}
	// Without the plan, the same mounts are still refused.
	if err := p.verifyReplacementVolumes(context.Background(), inspect.Mounts, "crew1", "alpha"); err == nil {
		t.Fatal("plain replacement accepted unverified volumes")
	}
	p.rememberCarried(rctx, "crew1")
	got := p.carriedMountsFor("crew1", nil, nil, nil)
	if len(got) != 1 || got[0].Source != hex || got[0].Target != "/data" {
		t.Fatalf("carried = %+v", got)
	}
	if got := p.carriedMountsFor("crew1", []mount.Mount{{Target: "/data"}}, nil, nil); len(got) != 0 {
		t.Fatalf("carried volume overlapping an existing mount: %+v", got)
	}
}
