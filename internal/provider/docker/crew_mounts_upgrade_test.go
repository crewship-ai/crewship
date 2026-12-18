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
		{"docker label and image VOLUME", func(t *testing.T, f *covRT) {
			withImageVolumes(t, f, "/data")
			f.volumeBodies = map[string]string{hex: volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
		}, configured()},
		{"image VOLUME, no label", func(t *testing.T, f *covRT) {
			withImageVolumes(t, f, "/data")
			f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		}, configured()},
		{"mounts unknown", func(t *testing.T, f *covRT) {
			withImageVolumes(t, f, "/data")
			f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
		}, unknownMounts()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "exited", actualVolume(hex, "/data", true))
			staleContract(t, f)
			tc.setup(t, f)
			serveReplacement(f, "docker", replacementTestID, actualVolume(hex, "/data", true))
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
// the host), the image's anonymous volume is carried to the next container
// through a record on disk that survives a server restart, and
// runtime-managed volumes are still checked as before.
func TestReplacementContext_RestartAgents(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("8a", 32)
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	inspect := &container.InspectResponse{
		Config:     &container.Config{Volumes: map[string]struct{}{"/data": {}}},
		HostConfig: &container.HostConfig{},
		Mounts: []container.MountPoint{
			{Type: mount.TypeVolume, Name: "mnt-shared", Destination: "/mnt/sec2", RW: true},
			{Type: mount.TypeVolume, Name: hex, Destination: "/data", RW: true},
			{Type: mount.TypeVolume, Name: p.homeVolumeName("crew1", "alpha"), Destination: "/home/agent", RW: true},
		},
	}
	rctx, _, err := p.replacementContext(context.Background(), "crew1", inspect, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.verifyReplacementVolumes(rctx, inspect.Mounts, "crew1", "alpha"); err != nil {
		t.Fatalf("restart-agents refused: %v", err)
	}
	if !detachedVolume(rctx, "mnt-shared") || detachedVolume(rctx, hex) || !carriedVolume(rctx, hex) {
		t.Fatal("legacy volume must be detached and the image volume carried")
	}
	// Without the plan, the same mounts are still refused.
	if err := p.verifyReplacementVolumes(context.Background(), inspect.Mounts, "crew1", "alpha"); err == nil {
		t.Fatal("plain replacement accepted unverified volumes")
	}
	if err := p.saveCarry(rctx, "crew1"); err != nil {
		t.Fatal(err)
	}
	// A new provider (a restarted server) reads the same record.
	restarted := &Provider{cfg: p.cfg}
	got, err := restarted.carriedMountsFor("crew1", nil, nil, nil)
	if err != nil || len(got) != 1 || got[0].Source != hex || got[0].Target != "/data" {
		t.Fatalf("carried = %+v, %v", got, err)
	}
	if got, err := restarted.carriedMountsFor("crew1", []mount.Mount{{Target: "/data"}}, nil, nil); len(got) != 0 || !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("carried volume overlapping an existing mount: %+v, %v", got, err)
	}
	restarted.clearCarry("crew1")
	if got, err := restarted.carriedMountsFor("crew1", nil, nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("record not cleared: %+v, %v", got, err)
	}
}

// specVolume makes the fixture container's own spec mount the named volume,
// as a legacy configuration that named it would have.
func specVolume(t *testing.T, f *covRT, name, target string) {
	t.Helper()
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(f.inspectBody), &inspect); err != nil {
		t.Fatal(err)
	}
	host, _ := inspect["HostConfig"].(map[string]any)
	if host == nil {
		host = map[string]any{}
	}
	mounts, _ := host["Mounts"].([]any)
	host["Mounts"] = append(mounts, map[string]any{"Type": "volume", "Source": name, "Target": target})
	inspect["HostConfig"] = host
	body, _ := json.Marshal(inspect)
	f.inspectBody = string(body)
}

// A legacy configuration could mount another crew's anonymous volume by its
// 64-hex name at a path the crew's own image declares as a VOLUME. Docker's
// anonymous label and the VOLUME list are true of that volume too, so the
// container's own spec decides: a volume the spec asked for by name is never
// carried. With the config known it is detached (kept on the host, not
// mounted); with it unknown the container is refused; restart-agents
// detaches it.
func TestReplacement_ForeignAnonymousVolumeNeverCarried(t *testing.T) {
	t.Parallel()
	foreign := strings.Repeat("6e", 32)
	setup := func(t *testing.T) (*covRT, Config) {
		f, cfg := reuseFixture(t, "exited", actualVolume(foreign, "/data", true))
		staleContract(t, f)
		withImageVolumes(t, f, "/data")
		specVolume(t, f, foreign, "/data")
		f.volumeBodies = map[string]string{foreign: volumeBody(foreign, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
		return f, cfg
	}
	t.Run("config known: detached, not mounted", func(t *testing.T) {
		t.Parallel()
		f, cfg := setup(t)
		if _, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured()); err != nil {
			t.Fatalf("EnsureCrewRuntime: %v", err)
		}
		create := f.realCreate(t)
		for _, m := range create.HostConfig.Mounts {
			if m.Source == foreign {
				t.Fatalf("foreign volume mounted again: %+v", m)
			}
		}
		if create.Config.Labels[crewCarriedVolumesLabel] != "" {
			t.Fatalf("carried label = %q", create.Config.Labels[crewCarriedVolumesLabel])
		}
	})
	t.Run("config unknown: refused", func(t *testing.T) {
		t.Parallel()
		f, cfg := setup(t)
		_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts())
		if !errors.Is(err, devcontainer.ErrMountNotAllowed) {
			t.Fatalf("err = %v, want ErrMountNotAllowed", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.deletes) != 0 || len(f.creates) != 0 {
			t.Fatalf("container replaced: deletes=%v creates=%d", f.deletes, len(f.creates))
		}
	})
	t.Run("restart-agents: detached", func(t *testing.T) {
		t.Parallel()
		f, cfg := setup(t)
		p := f.provider(t, cfg)
		inspect := &container.InspectResponse{}
		if err := json.Unmarshal([]byte(f.inspectBody), inspect); err != nil {
			t.Fatal(err)
		}
		rctx, _, err := p.replacementContext(context.Background(), "crew1", inspect, nil)
		if err != nil {
			t.Fatal(err)
		}
		if carriedVolume(rctx, foreign) || !detachedVolume(rctx, foreign) {
			t.Fatal("foreign volume must be detached, never carried")
		}
	})
}

// A 64-hex volume the spec did not ask for, on a path the image does not
// declare, whose owner the engine cannot confirm (inspect fails), is neither
// carried nor detached: the replacement is refused and nothing is removed.
func TestReplacement_UnknownVolumeRefused(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("5c", 32)
	f, cfg := reuseFixture(t, "exited", actualVolume(hex, "/srv/cache", true))
	staleContract(t, f)
	_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured())
	if !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("err = %v, want ErrRuntimeStorageUnverified", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deletes) != 0 {
		t.Fatalf("container removed: %v", f.deletes)
	}
}

// The replacement records on the server which volumes it carried into the
// new container, and a later replacement of that container carries them
// again although its spec names them. The pending record is replaced by that
// record once the new container exists.
func TestReplacement_CarriedRecord(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("4d", 32)
	f, cfg := reuseFixture(t, "exited", actualVolume(hex, "/data", true))
	staleContract(t, f)
	withImageVolumes(t, f, "/data")
	f.volumeBodies = map[string]string{hex: volumeBody(hex, nil, nil)}
	serveReplacement(f, "docker", replacementTestID, actualVolume(hex, "/data", true))
	p := f.provider(t, cfg)
	if _, err := p.EnsureCrewRuntime(context.Background(), configured()); err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	create := f.realCreate(t)
	rec, err := p.readCarry(covTeam().ID)
	if err != nil || len(rec.Pending) != 0 || rec.ContainerID == "" || !slices.Equal(rec.Carried, []string{hex}) {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	next := &container.InspectResponse{
		ID:         rec.ContainerID,
		Config:     &container.Config{Labels: create.Config.Labels},
		HostConfig: create.HostConfig,
		Mounts:     []container.MountPoint{{Type: mount.TypeVolume, Name: hex, Destination: "/data", RW: true}},
	}
	if p.classifyVolume(context.Background(), rec, next, next.Mounts[0]) != classOwnAnonymous {
		t.Fatal("carried volume not recognised on the next replacement")
	}
}

// An image can define crewship.carried-volumes naming a foreign volume the
// legacy configuration mounts by name. The label is never trusted: the
// volume is detached (config known) or refused (config unknown), never
// carried, and the new container's label is Crewship's own.
func TestReplacement_ForgedCarriedLabel(t *testing.T) {
	t.Parallel()
	foreign := strings.Repeat("3f", 32)
	setup := func(t *testing.T) (*covRT, Config) {
		f, cfg := reuseFixture(t, "exited", actualVolume(foreign, "/data", true))
		staleContract(t, f)
		withImageVolumes(t, f, "/data")
		specVolume(t, f, foreign, "/data")
		inspect := map[string]any{}
		_ = json.Unmarshal([]byte(f.inspectBody), &inspect)
		inspect["Config"].(map[string]any)["Labels"].(map[string]any)[crewCarriedVolumesLabel] = foreign
		body, _ := json.Marshal(inspect)
		f.inspectBody = string(body)
		f.imgInspectFn = func(int) (string, int) {
			return `{"Id":"sha256:cov","RepoDigests":[],"Config":{"Env":["PATH=/usr/bin:/bin"],"Labels":{"crewship.carried-volumes":"` + foreign + `","crewship.backup.flush":"sync"}}}`, 200
		}
		f.volumeBodies = map[string]string{foreign: volumeBody(foreign, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
		return f, cfg
	}
	t.Run("config known: detached", func(t *testing.T) {
		t.Parallel()
		f, cfg := setup(t)
		if _, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured()); err != nil {
			t.Fatalf("EnsureCrewRuntime: %v", err)
		}
		create := f.realCreate(t)
		for _, m := range create.HostConfig.Mounts {
			if m.Source == foreign {
				t.Fatalf("foreign volume carried: %+v", m)
			}
		}
		if v, ok := create.Config.Labels[crewCarriedVolumesLabel]; !ok || v != "" {
			t.Fatalf("carried label = %q, %v; want Crewship's empty value over the image's", v, ok)
		}
		if _, ok := create.Config.Labels["crewship.backup.flush"]; ok {
			t.Fatal("the create request must let the engine inherit the image's flush hook")
		}
	})
	t.Run("config unknown: refused", func(t *testing.T) {
		t.Parallel()
		f, cfg := setup(t)
		if _, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), unknownMounts()); !errors.Is(err, devcontainer.ErrMountNotAllowed) {
			t.Fatalf("err = %v, want ErrMountNotAllowed", err)
		}
	})
}

// An anonymous volume the engine marks but the image does not declare at
// that path is not carried (fail closed): the replacement is refused and
// nothing is removed.
func TestReplacement_EngineAnonymousOutsideImageVolumeRefused(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("2b", 32)
	f, cfg := reuseFixture(t, "exited", actualVolume(hex, "/srv/cache", true))
	staleContract(t, f)
	f.volumeBodies = map[string]string{hex: volumeBody(hex, map[string]string{dockerAnonymousVolumeLabel: ""}, nil)}
	_, err := f.provider(t, cfg).EnsureCrewRuntime(context.Background(), configured())
	if !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("err = %v, want ErrRuntimeStorageUnverified", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deletes) != 0 {
		t.Fatalf("container removed: %v", f.deletes)
	}
}
