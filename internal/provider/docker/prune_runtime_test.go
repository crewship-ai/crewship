package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// runtimeDaemonHandler mimics the Docker REST slice PruneCrewRuntimes touches:
// container list + remove, volume list + remove. The fixture holds, for crew
// (id "crew1", slug "engineering"): its id-scoped agent container + home/tools
// volumes, its sidecar container (matched by label) + sidecar volume, AND
// unrelated resources for a SECOND crew that must survive untouched.
func runtimeDaemonHandler(t *testing.T, prefix string, delC, delV *[]string) http.HandlerFunc {
	t.Helper()
	containers := []map[string]any{
		// Target crew: id-scoped agent container.
		{"Id": "agent1", "Names": []string{"/" + prefix + "-team-engineering-crew1"}},
		// Target crew: sidecar (matched by its crew-id label, since the name
		// also carries the service name this function does not have).
		{"Id": "sidecar1", "Names": []string{"/" + prefix + "-svc-engineering-crew1-mcp"},
			"Labels": map[string]string{"crewship.crew-id": "crew1", "crewship.crew": "engineering", "crewship.kind": "sidecar"}},
		// Other crew: must survive.
		{"Id": "agent2", "Names": []string{"/" + prefix + "-team-quality-crew2"}},
		// A crew in ANOTHER WORKSPACE with the IDENTICAL slug — same
		// crewship.crew label, different crew id. Nuking one workspace used to
		// take this one's live sidecar with it (#1732).
		{"Id": "sidecar-twin", "Names": []string{"/" + prefix + "-svc-engineering-crewOther-mcp"},
			"Labels": map[string]string{"crewship.crew-id": "crewOther", "crewship.crew": "engineering", "crewship.kind": "sidecar"}},
	}
	volumes := []map[string]any{
		{"Name": prefix + "-home-engineering-crew1"},  // target
		{"Name": prefix + "-tools-engineering-crew1"}, // target
		{"Name": prefix + "-svc-engineering-crew1-vol-work", // target sidecar vol
			"Labels": map[string]string{"crewship.crew-id": "crew1", "crewship.kind": "sidecar-volume"}},
		{"Name": prefix + "-home-quality-crew2"}, // other crew, keep
		// Same slug, another workspace: its data directory must survive.
		{"Name": prefix + "-svc-engineering-crewOther-vol-work",
			"Labels": map[string]string{"crewship.crew-id": "crewOther", "crewship.kind": "sidecar-volume"}},
		// Pre-#1732 slug-only volume: ownership unprovable, so it is reported
		// and LEFT, not deleted on a guess.
		{"Name": prefix + "-svc-engineering-vol-work"},
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode(containers)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/agent1/json"):
			writeTeardownRuntime(w, "agent1", prefix+"-team-engineering-crew1", "crew1", "exited")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": volumes, "Warnings": nil})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			parts := strings.Split(r.URL.Path, "/")
			*delC = append(*delC, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
			parts := strings.Split(r.URL.Path, "/")
			*delV = append(*delV, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
}

func TestPruneCrewRuntimes_RemovesIDScopedAndSidecarOnly(t *testing.T) {
	t.Parallel()

	var delC, delV []string
	p, cleanup := newFakeDockerProvider(t, runtimeDaemonHandler(t, "crewship", &delC, &delV))
	defer cleanup()
	p.cfg.ContainerPrefix = "crewship"
	p.cfg.InstanceID = "installation"
	p.SetCrewPruneVerifier(func(context.Context, []string) error { return nil })

	removed, err := p.PruneCrewRuntimes(context.Background(),
		[]provider.CrewRef{{ID: "crew1", Slug: "engineering"}})
	if err != nil {
		t.Fatalf("PruneCrewRuntimes: %v", err)
	}

	// Containers: the id-scoped agent + the labelled sidecar, never crew2's.
	sort.Strings(delC)
	wantC := []string{"agent1", "sidecar1"}
	if strings.Join(delC, ",") != strings.Join(wantC, ",") {
		t.Errorf("container deletes = %v; want %v (other crew must survive)", delC, wantC)
	}
	// Volumes: home+tools+sidecar for the target crew, never crew2's home.
	sort.Strings(delV)
	wantV := []string{"crewship-home-engineering-crew1", "crewship-svc-engineering-crew1-vol-work", "crewship-tools-engineering-crew1"}
	if strings.Join(delV, ",") != strings.Join(wantV, ",") {
		t.Errorf("volume deletes = %v; want %v (other crew must survive)", delV, wantV)
	}
	// removed contains names (container names + volume names).
	for _, n := range removed {
		if strings.Contains(n, "quality") || strings.Contains(n, "crew2") {
			t.Errorf("removed a non-target resource %q", n)
		}
	}
	if len(removed) != 5 {
		t.Errorf("removed count = %d (%v); want 5", len(removed), removed)
	}
}

func TestPruneCrewRuntimes_NoCrewsNoop(t *testing.T) {
	t.Parallel()

	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("empty crew set must not touch the daemon: %s %s", r.Method, r.URL.Path)
	})
	defer cleanup()

	removed, err := p.PruneCrewRuntimes(context.Background(), nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %v; want none", removed)
	}
}

// A ref missing id or slug can't form an unambiguous id-scoped name; it must be
// skipped rather than risk matching a legacy (slug-only) resource. With only
// such a ref, the daemon must never be listed.
func TestPruneCrewRuntimes_IncompleteRefSkipped(t *testing.T) {
	t.Parallel()

	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("incomplete ref must not touch the daemon: %s %s", r.Method, r.URL.Path)
	})
	defer cleanup()
	p.cfg.ContainerPrefix = "crewship"
	p.cfg.InstanceID = "installation"
	p.SetCrewPruneVerifier(func(context.Context, []string) error { return nil })

	removed, err := p.PruneCrewRuntimes(context.Background(),
		[]provider.CrewRef{{Slug: "engineering"}}) // no ID
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(removed) != 0 {
		t.Errorf("removed = %v; want none", removed)
	}
}

// Provider must satisfy the optional interface so the API layer can
// type-assert it.
var _ provider.CrewRuntimePruner = (*Provider)(nil)

// A20: a resource the daemon refuses to remove is reported, not just logged;
// the rest of the teardown still runs.
func TestPruneCrewRuntimes_PerResourceFailureIsReturned(t *testing.T) {
	var delC, delV []string
	inner := runtimeDaemonHandler(t, "crewship", &delC, &delV)
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/volumes/crewship-home-engineering-crew1") {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"volume is in use"}`))
			return
		}
		inner(w, r)
	})
	defer cleanup()
	p.cfg.ContainerPrefix = "crewship"
	p.cfg.InstanceID = "installation"
	p.SetCrewPruneVerifier(func(context.Context, []string) error { return nil })

	removed, err := p.PruneCrewRuntimes(context.Background(), []provider.CrewRef{{ID: "crew1", Slug: "engineering"}})
	if err == nil || !strings.Contains(err.Error(), "crewship-home-engineering-crew1") {
		t.Fatalf("partial teardown reported as complete: removed=%v err=%v", removed, err)
	}
	if len(delV) == 0 || len(removed) == 0 {
		t.Fatalf("one failure stopped the rest: removed=%v", removed)
	}
}

func writeTeardownRuntime(w http.ResponseWriter, id, name, crew, status string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"Id": id, "Name": "/" + name,
		"State": map[string]any{"Running": status == "running", "Status": status},
		"Config": map[string]any{"Labels": map[string]string{
			resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: crew, crewKindLabel: crewRuntimeKind,
		}},
	})
}

func TestPruneCrewRuntimesProtectsActiveReservation(t *testing.T) {
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("busy prune touched daemon: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected call", http.StatusInternalServerError)
	})
	t.Cleanup(cleanup)
	use, err := p.runtimeUseGate("busy").Use(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer use()
	removed, err := p.PruneCrewRuntimes(t.Context(), []provider.CrewRef{{ID: "idle", Slug: "idle"}, {ID: "busy", Slug: "busy"}})
	if !errors.Is(err, provider.ErrRuntimeOccupied) || len(removed) != 0 {
		t.Fatalf("busy prune returned %v, %v", removed, err)
	}
	release, ok := p.runtimeUseGate("idle").TryExclusive()
	if !ok {
		t.Fatal("prune failed to release first crew's reservation")
	}
	release()
}

func TestPruneCrewRuntimesProtectsRecoveredWork(t *testing.T) {
	var mutations atomic.Int32
	var delC, delV []string
	inner := runtimeDaemonHandler(t, "crewship", &delC, &delV)
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/agent1/json") {
			writeTeardownRuntime(w, "agent1", "crewship-team-engineering-crew1", "crew1", "running")
			return
		}
		if r.Method != http.MethodGet {
			mutations.Add(1)
		}
		inner(w, r)
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = "installation"
	p.SetCrewPruneVerifier(func(context.Context, []string) error { return nil })
	p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return provider.ErrRuntimeOccupied })
	removed, err := p.PruneCrewRuntimes(t.Context(), []provider.CrewRef{{ID: "crew1", Slug: "engineering"}})
	if !errors.Is(err, provider.ErrRuntimeOccupied) || len(removed) != 0 || mutations.Load() != 0 {
		t.Fatalf("recovered work not protected: removed=%v err=%v daemon mutations=%d", removed, err, mutations.Load())
	}
}

func TestPruneCrewRuntimesChecksDurableOccupancyBeforeDaemon(t *testing.T) {
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("deferred prune contacted daemon: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected call", http.StatusInternalServerError)
	})
	t.Cleanup(cleanup)
	for _, want := range []error{provider.ErrRuntimeObservation, provider.ErrRuntimeOccupied} {
		calls := 0
		p.SetCrewPruneVerifier(func(_ context.Context, crewIDs []string) error {
			calls++
			if strings.Join(crewIDs, ",") != "absent,exited" {
				t.Errorf("wrong scope: %v", crewIDs)
			}
			return want
		})
		removed, err := p.PruneCrewRuntimes(t.Context(), []provider.CrewRef{
			{ID: "absent", Slug: "absent"}, {ID: "exited", Slug: "exited"},
		})
		if len(removed) != 0 || !errors.Is(err, want) || calls != 1 {
			t.Fatalf("durable occupancy: removed=%v err=%v checks=%d", removed, err, calls)
		}
	}
}
