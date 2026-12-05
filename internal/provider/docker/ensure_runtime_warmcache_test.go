package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// TestEnsureCrewRuntime_WarmCacheSkipsSecondList is the #836 regression
// guard: once a crew's container is confirmed running, a follow-up
// EnsureCrewRuntime within warmCrewTTL (a DAG wave's sibling steps, or a
// prewarm + first step) must NOT re-scan every container on the host.
func TestEnsureCrewRuntime_WarmCacheSkipsSecondList(t *testing.T) {
	t.Parallel()

	inspect, _ := json.Marshal(map[string]any{
		"Id":     "old-cid",
		"State":  map[string]any{"Running": true},
		"Config": map[string]any{"Image": covRuntimeRef},
		"Mounts": []map[string]any{
			{"Destination": "/crew"},
			{"Destination": "/home/agent"},
			{"Destination": "/opt/crew-tools"},
		},
	})
	f := &covRT{listBody: covExistingList("running"), inspectBody: string(inspect)}
	p := f.provider(t, covRTConfig(t))

	// First call: cold path lists the host, reuses the running container,
	// and warms the cache.
	id1, err := p.EnsureCrewRuntime(context.Background(), covTeam())
	if err != nil {
		t.Fatalf("first EnsureCrewRuntime: %v", err)
	}
	f.mu.Lock()
	firstList := f.listCount
	f.mu.Unlock()
	if firstList == 0 {
		t.Fatal("first call should have performed a container list")
	}

	// Second call within TTL: warm hit — must return the same id without
	// another host-wide list.
	id2, err := p.EnsureCrewRuntime(context.Background(), covTeam())
	if err != nil {
		t.Fatalf("second EnsureCrewRuntime: %v", err)
	}
	if id1 != id2 {
		t.Errorf("warm hit returned a different id: %q vs %q", id1, id2)
	}
	f.mu.Lock()
	secondList := f.listCount
	f.mu.Unlock()
	if secondList != firstList {
		t.Errorf("warm hit must skip ContainerList; list count went %d → %d", firstList, secondList)
	}
}

// TestEnsureCrewRuntime_WarmCacheEvictedOnRecreate: tearing a container
// down (here: a missing required mount forces recreate) must evict the
// cache so the next call re-reconciles instead of returning a dead id.
func TestEnsureCrewRuntime_WarmCacheEvictedOnRecreate(t *testing.T) {
	t.Parallel()

	// Missing /opt/crew-tools mount → recreate path → evictWarm.
	inspect, _ := json.Marshal(map[string]any{
		"Id":     "old-cid",
		"State":  map[string]any{"Running": true},
		"Config": map[string]any{"Image": covRuntimeRef},
		"Mounts": []map[string]any{{"Destination": "/crew"}, {"Destination": "/home/agent"}},
	})
	f := &covRT{listBody: covExistingList("running"), inspectBody: string(inspect)}
	p := f.provider(t, covRTConfig(t))

	newID, err := p.EnsureCrewRuntime(context.Background(), covTeam())
	if err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	// The stale "old-cid" was evicted; the cache must now point at the
	// freshly created container, never the torn-down one.
	if newID == "old-cid" {
		t.Fatal("expected a freshly created container, got the stale one")
	}
	got, ok := p.warmHit(covTeam().ID, "")
	if !ok {
		t.Fatal("create path should warm the cache")
	}
	if got == "old-cid" {
		t.Errorf("warm cache still holds the torn-down container id")
	}
	if got != newID {
		t.Errorf("warm cache = %q, want the new container %q", got, newID)
	}
}

func TestEnsureCrewRuntime_MissingWarmRuntimeReconcilesOnlyOnNotFound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "confirmed removal", status: http.StatusNotFound},
		{name: "daemon error", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := covRTConfig(t)
			covCrewBindDirs(t, cfg)
			f := &covRT{listBody: "[]", inspectStatus: tc.status}
			p := f.provider(t, cfg)
			team := covTeam()
			p.setWarm(team.ID, "removed-cid", covRuntimeRef)

			id, err := p.EnsureCrewRuntime(context.Background(), team)

			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.status == http.StatusNotFound {
				if err != nil || id == "" || id == "removed-cid" {
					t.Fatalf("EnsureCrewRuntime = %q, %v; want a new runtime in the same call", id, err)
				}
				if f.listCount == 0 || !slices.Contains(f.createNames, p.CrewContainerName(team.ID, team.Slug)) {
					t.Fatalf("reconcile calls: list=%d create=%v; want a list and the crew runtime", f.listCount, f.createNames)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "inspect cached runtime") {
					t.Fatalf("EnsureCrewRuntime = %q, %v; want the inspect failure", id, err)
				}
				if f.listCount != 0 || len(f.creates) != 0 || len(f.deletes) != 0 {
					t.Fatalf("daemon error triggered reconciliation: list=%d create=%v delete=%v", f.listCount, f.createNames, f.deletes)
				}
			}
			if slices.Contains(f.deletes, "removed-cid") {
				t.Fatalf("attempted to delete the missing runtime: %v", f.deletes)
			}
		})
	}
}
