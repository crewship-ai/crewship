package docker

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestRestartIdleCrewRuntimeGuardsTeardown(t *testing.T) {
	crew := provider.CrewRef{ID: "crew1", Slug: "engineering"}
	for _, tc := range []struct {
		name, owner, state string
		busy, setup, idle  bool
		wantErr            error
		want               []string
	}{
		{name: "active runtime use", busy: true, wantErr: provider.ErrRuntimeOccupied},
		{name: "container setup", setup: true, wantErr: provider.ErrRuntimeOccupied},
		{name: "recovered work", owner: "crew1", state: "running", wantErr: provider.ErrRuntimeOccupied},
		{name: "foreign runtime", owner: "other", state: "running", wantErr: provider.ErrRuntimeObservation},
		{name: "verified running", owner: "crew1", state: "running", idle: true, want: []string{"stop", "remove"}},
		{name: "inactive runtime", owner: "crew1", state: "exited", want: []string{"remove"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var mu sync.Mutex
			p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
					if tc.busy || tc.setup {
						t.Error("teardown accessed the daemon while the runtime was reserved")
					}
					writeTeardownRuntime(w, "runtime", "crewship-team-engineering-crew1", tc.owner, tc.state)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/runtime/stop"):
					calls = append(calls, "stop")
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/runtime"):
					calls = append(calls, "remove")
					if r.URL.Query().Get("force") != "" || r.URL.Query().Get("v") != "" {
						t.Errorf("restart requested force or volume removal: %s", r.URL.RawQuery)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected call", http.StatusInternalServerError)
				}
			})
			t.Cleanup(cleanup)
			p.cfg.InstanceID = "installation"
			p.SetRuntimeIdleVerifier(func(context.Context, string, string) error {
				if !tc.idle {
					return provider.ErrRuntimeOccupied
				}
				return nil
			})
			if tc.busy {
				release, err := p.runtimeUseGate(crew.ID).Use(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			if tc.setup {
				lock := p.lockForCrew(crew.ID)
				if err := lock.lock(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer lock.unlock()
			}
			removed, err := p.RestartIdleCrewRuntime(t.Context(), crew)
			mu.Lock()
			defer mu.Unlock()
			if !errors.Is(err, tc.wantErr) || removed != (tc.wantErr == nil) || !slices.Equal(calls, tc.want) {
				t.Fatalf("removed=%t calls=%v err=%v, want calls=%v err=%v", removed, calls, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestTeardownStopsOnlyOptionalRuntimeUse(t *testing.T) {
	for _, runActive := range []bool{false, true} {
		p := &Provider{}
		gate := p.runtimeUseGate("crew1")
		inventory, err := gate.Use(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if runActive {
			run, err := gate.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer run()
		}
		p.SetOptionalRuntimeUseStopper(func(_ context.Context, crewID string) {
			if crewID != "crew1" {
				t.Errorf("stopped work of crew %q", crewID)
			}
			inventory()
		})
		release, err := p.reserveCrewTeardown(t.Context(), "crew1")
		if runActive {
			if !errors.Is(err, provider.ErrRuntimeOccupied) {
				t.Fatalf("teardown during a run: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("teardown refused because of optional work: %v", err)
		}
		release()
	}
}
