package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

func TestRuntimeUseReadsNetworkAfterExclusiveWait(t *testing.T) {
	p, daemon, hash := newSidecarRefreshFixture(t, "", "running")
	daemon.containers[refreshOldID].labels[crewSidecarHashLabel] = hash
	release, ok := p.runtimeUseGate(refreshCrewID).TryExclusive()
	if !ok {
		t.Fatal("could not reserve the runtime for a network update")
	}
	defer release()

	var reads atomic.Int32
	var haveNewPolicy atomic.Bool
	p.SetRuntimeNetworkResolver(func(_ context.Context, id string) (provider.CrewRuntimeNetwork, error) {
		reads.Add(1)
		if id != refreshCrewID || !haveNewPolicy.Load() {
			return provider.CrewRuntimeNetwork{}, errors.New("network policy read before exclusive update finished")
		}
		return provider.CrewRuntimeNetwork{Mode: "restricted", AllowedDomains: []string{"new.example"}}, nil
	})
	waiting := make(chan struct{}, 1)
	cfg := refreshCrew()
	cfg.NetworkMode = "restricted"
	cfg.AllowedDomains = []string{"old.example"}
	cfg.ProvisionSink = func(ev devcontainer.ProvisionEvent) {
		if ev.Step == devcontainer.ProvStepRuntimeDrain {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
	}

	type result struct {
		use *provider.RuntimeUse
		err error
	}
	finished := make(chan result, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		use, err := p.AcquireCrewRuntimeUse(ctx, cfg)
		finished <- result{use, err}
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("acquisition did not wait for exclusive update")
	}
	if reads.Load() != 0 {
		t.Fatal("network policy was read without a runtime reservation")
	}
	haveNewPolicy.Store(true)
	release()
	got := <-finished
	defer got.use.Release()
	if got.err != nil {
		t.Fatal(got.err)
	}
	retained, err := got.use.Retain()
	if err != nil {
		t.Fatal(err)
	}
	defer retained.Release()
	network, ok := retained.Network()
	if !ok || network.Mode != "restricted" || len(network.AllowedDomains) != 1 || network.AllowedDomains[0] != "new.example" {
		t.Fatalf("admitted network = %+v, present=%t", network, ok)
	}
}

func TestIdleNetworkRuntimeRestoresFenceBeforeCensus(t *testing.T) {
	t.Setenv("CREWSHIP_RUNTIME", "runc")
	const id = "runtime-0123456789"
	const started = "2026-12-06T16:30:00Z"
	var helperExited atomic.Bool
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"sha256:runtime","Config":{"Env":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": id, "Image": "sha256:runtime", "State": map[string]any{"Running": true, "Status": "running", "StartedAt": started},
				"Config": map[string]any{"Volumes": map[string]any{"/image-data": map[string]any{}}, "Labels": map[string]string{
					resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: "crew", crewCrewLabel: "eng", crewKindLabel: crewRuntimeKind,
				}},
				"Mounts": []map[string]string{
					{"Type": "volume", "Name": "extra-data", "Destination": "/extra"},
					{"Type": "volume", "Name": strings.Repeat("a", 64), "Destination": "/image-data"},
				},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+strings.Repeat("a", 64)):
			// The image's anonymous volume, as Docker labels it.
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": strings.Repeat("a", 64), "Driver": "local",
				"Labels": map[string]string{dockerAnonymousVolumeLabel: ""}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes/"):
			http.Error(w, `{"message":"no such volume"}`, http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct{ HostConfig struct{ NetworkMode string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.HostConfig.NetworkMode != "container:"+id {
				t.Errorf("helper namespace = %q, err=%v", body.HostConfig.NetworkMode, err)
			}
			_, _ = w.Write([]byte(`{"Id":"fence-helper"}`))
		case strings.HasSuffix(r.URL.Path, "/fence-helper/start") || r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/fence-helper/wait"):
			helperExited.Store(true)
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = "installation"
	p.cfg.EgressFenceCrews = []string{"crew"}
	p.cfg.SidecarBinaryPath = "/test/crewship-sidecar"
	p.SetRuntimeIdleVerifier(func(ctx context.Context, crewID, containerID string) error {
		if crewID != "crew" || containerID != id || !helperExited.Load() {
			t.Fatal("occupancy census ran without restoring the runtime fence")
		}
		_, err := p.guardFencedExec(ctx, containerID)
		return err
	})

	applied := false
	err := p.WithIdleNetworkRuntime(t.Context(), "crew", "eng", func() (provider.CrewConfig, error) {
		if unlock, ok := p.runtimeUseGate("crew").TryExclusive(); ok {
			unlock()
			t.Fatal("fence configuration read outside the exclusive reservation")
		}
		return provider.CrewConfig{ID: "crew", Slug: "eng", NetworkMode: "restricted"}, nil
	}, func(containerID string) error {
		applied = containerID == id
		return nil
	})
	if err != nil || !applied {
		t.Fatalf("idle apply after restart with extra volumes = %t, %v", applied, err)
	}
	// With the crew's mounts unknown, a named volume no configuration
	// explains blocks the replacement. With them known, the replacement
	// detaches it (it stays on the host) and carries the anonymous volume.
	cfg := provider.CrewConfig{ID: "crew", Slug: "eng", NetworkMode: "restricted", MountsUnknown: true}
	if err := p.verifyUnusedCrewRuntime(t.Context(), cfg.ID, id, &cfg, true); !errors.Is(err, provider.ErrRuntimeStorageUnverified) || !errors.Is(err, devcontainer.ErrMountNotAllowed) {
		t.Fatalf("replacement with extra volumes: %v, want unverified storage and a refused mount", err)
	}
	cfg.MountsUnknown = false
	if err := p.verifyUnusedCrewRuntime(t.Context(), cfg.ID, id, &cfg, true); err != nil {
		t.Fatalf("replacement with a known configuration: %v", err)
	}
}

func TestIdleNetworkRuntimeAfterRename(t *testing.T) {
	for _, current := range []string{"missing", "stopped", "also-running"} {
		t.Run(current, func(t *testing.T) {
			const oldID = "runtime-before-rename"
			labels := map[string]string{
				resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: "crew",
				crewCrewLabel: "before", crewKindLabel: crewRuntimeKind,
			}
			p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": oldID, "Names": []string{"/crewship-team-before-crew"}, "Labels": labels, "State": "running"}})
				case strings.HasSuffix(r.URL.Path, "/"+oldID+"/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": oldID, "Config": map[string]any{"Labels": labels}, "State": map[string]any{"Running": true, "Status": "running"}})
				case strings.HasSuffix(r.URL.Path, "/json"):
					if current == "missing" {
						http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "current-runtime", "State": map[string]any{"Running": current == "also-running"}})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			t.Cleanup(cleanup)
			p.cfg.InstanceID = "installation"
			var observed, applied string
			p.SetRuntimeIdleVerifier(func(_ context.Context, crew, id string) error {
				observed = id
				return nil
			})
			err := p.WithIdleNetworkRuntime(t.Context(), "crew", "after", nil, func(id string) error {
				applied = "applied:" + id
				return nil
			})
			if current == "also-running" {
				if !errors.Is(err, provider.ErrRuntimeObservation) || applied != "" {
					t.Fatalf("ambiguous runtimes: applied=%q err=%v", applied, err)
				}
			} else if err != nil || observed != oldID || applied != "applied:"+oldID {
				t.Fatalf("renamed runtime: observed=%q applied=%q err=%v", observed, applied, err)
			}
		})
	}
}

func TestNetworkRevocationWaitsForColdStartBeforeConfirmingStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	starting := make(chan struct{})
	completeStart := make(chan struct{})
	firstStop := make(chan struct{})
	var running atomic.Bool
	var pending atomic.Bool
	var stops atomic.Int32
	fake := (&covRT{}).handler()
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/cov-cid-0123456789ab/start"):
			close(starting)
			select {
			case <-completeStart:
				running.Store(true)
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			}
		case strings.HasSuffix(r.URL.Path, "/stop"):
			if r.URL.Query().Get("t") != "1" {
				t.Errorf("revoked runtime stop must use the one-second timeout: %s", r.URL)
			}
			if stops.Add(1) == 1 {
				close(firstStop)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such container"}`))
				return
			}
			if !running.Swap(false) {
				t.Error("final stop raced ahead of cold start")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			fake(w, r)
		}
	})
	t.Cleanup(cleanup)
	p.cfg = covRTConfig(t)
	p.digestResolver = dockerutil.NewDigestResolver(0, 0)
	p.SetRuntimeNetworkResolver(func(context.Context, string) (provider.CrewRuntimeNetwork, error) {
		if pending.Load() {
			return provider.CrewRuntimeNetwork{}, errors.New("stop unconfirmed")
		}
		return provider.CrewRuntimeNetwork{Mode: "restricted", AllowedDomains: []string{"old.example"}}, nil
	})

	cfg := covTeam()
	admitted := make(chan error, 1)
	go func() {
		use, err := p.AcquireCrewRuntimeUse(ctx, cfg)
		use.Release()
		admitted <- err
	}()
	select {
	case <-starting:
	case <-ctx.Done():
		t.Fatal("cold start did not reach the daemon")
	}

	pending.Store(true)
	revoked := make(chan error, 1)
	go func() { revoked <- p.StopRevokedNetworkRuntime(ctx, cfg.ID, cfg.Slug) }()
	select {
	case <-firstStop:
	case <-ctx.Done():
		t.Fatal("revocation did not attempt an immediate stop")
	}
	close(completeStart)
	if err := <-admitted; !errors.Is(err, provider.ErrRuntimeUsesInvalidated) {
		t.Fatalf("cold start with revoked snapshot: %v", err)
	}
	if err := <-revoked; err != nil || running.Load() || stops.Load() != 2 {
		t.Fatalf("revocation confirmation: err=%v running=%v stops=%d", err, running.Load(), stops.Load())
	}
}

func TestNetworkRevocationStopsReservedRuntimeWithoutWaitingForRelease(t *testing.T) {
	var stopped atomic.Bool
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/stop") {
			t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		stopped.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	t.Cleanup(cleanup)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	release, err := p.runtimeUseGate("crew").Use(ctx)
	if err != nil {
		t.Fatal(err)
	}
	use := provider.NewRuntimeUse("crew", "runtime", release)
	defer use.Release()
	retained, err := use.Retain()
	if err != nil {
		t.Fatal(err)
	}
	defer retained.Release()

	if err := p.StopRevokedNetworkRuntime(ctx, "crew", "eng"); err != nil || !stopped.Load() {
		t.Fatalf("stop while reservation was held: stopped=%t err=%v", stopped.Load(), err)
	}
	cfg := provider.CrewConfig{ID: "crew", Slug: "eng"}
	use.Release()
	if _, err := p.AcquireCrewRuntimeUse(ctx, cfg); !errors.Is(err, provider.ErrRuntimeUsesInvalidated) {
		t.Fatalf("managed admission with retained revoked use: %v", err)
	}
	if _, err := p.EnsureCrewRuntime(ctx, cfg); !errors.Is(err, provider.ErrRuntimeUsesInvalidated) {
		t.Fatalf("direct admission with retained revoked use: %v", err)
	}
	retained.Release()
	release, err = p.runtimeUseGate("crew").Use(ctx)
	if err != nil {
		t.Fatalf("admission after release: %v", err)
	}
	release()
}

func TestNetworkRevocationStopsRuntimeUnderPreviousSlug(t *testing.T) {
	const instance = "installation"
	const crewID = "crew"
	stops := make(chan string, 5)
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/crewship-team-new-crew/stop"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			labels := func(owner, kind string) map[string]string {
				return map[string]string{resourcelifecycle.InstanceLabel: owner, crewCrewIDLabel: crewID, crewKindLabel: kind}
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "old-runtime", "Names": []string{"/crewship-team-old-crew"}, "Labels": labels(instance, crewRuntimeKind)},
				{"Id": "foreign-runtime", "Names": []string{"/foreign-runtime"}, "Labels": labels("foreign", crewRuntimeKind)},
				{"Id": "crew-service", "Names": []string{"/crew-service"}, "Labels": labels(instance, "service")},
			})
		case strings.HasSuffix(r.URL.Path, "/stop"):
			stops <- extractContainerID(r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = instance
	if err := p.StopRevokedNetworkRuntime(t.Context(), crewID, "new"); err != nil {
		t.Fatal(err)
	}
	if len(stops) != 1 || <-stops != "old-runtime" {
		t.Fatal("expected to stop only this installation's runtime under the old slug")
	}
}

func TestNetworkRevocationRetriesPartialStopAfterRename(t *testing.T) {
	const instance = "installation"
	const crewID = "crew"
	const current = "crewship-team-new-crew"
	const previous = "previous-runtime"
	const oldest = "oldest-runtime"
	oldestStopped := make(chan struct{})
	attempts := make(map[string]int)
	var mu sync.Mutex
	labels := map[string]string{
		resourcelifecycle.InstanceLabel: instance, crewCrewIDLabel: crewID, crewKindLabel: crewRuntimeKind,
	}
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "current-runtime", "Names": []string{current}, "Labels": labels},
				{"Id": previous, "Names": []string{"/crewship-team-previous-crew"}, "Labels": labels},
				{"Id": oldest, "Names": []string{"/crewship-team-oldest-crew"}, "Labels": labels},
				{"Id": "foreign-runtime", "Labels": map[string]string{
					resourcelifecycle.InstanceLabel: "foreign", crewCrewIDLabel: crewID, crewKindLabel: crewRuntimeKind,
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/stop"):
			id := extractContainerID(r.URL.Path)
			mu.Lock()
			attempts[id]++
			attempt := attempts[id]
			mu.Unlock()
			switch id {
			case current, previous:
				if attempt == 1 {
					select {
					case <-oldestStopped:
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(map[string]string{"message": id + " stop failed"})
					case <-r.Context().Done():
					}
					return
				}
			case oldest:
				if attempt == 1 {
					close(oldestStopped)
				} else {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			default:
				t.Errorf("unexpected stop of %q", id)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected daemon request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = instance
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	assertAttempts := func(want int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(attempts) != 3 || attempts[current] != want || attempts[previous] != want || attempts[oldest] != want {
			t.Fatalf("stop attempts = %v; want %d each for current and both previous runtimes", attempts, want)
		}
	}

	err := p.StopRevokedNetworkRuntime(ctx, crewID, "new")
	if err == nil || !strings.Contains(err.Error(), current+" stop failed") || !strings.Contains(err.Error(), previous+" stop failed") {
		t.Fatalf("partial revocation = %v; want both stop errors", err)
	}
	assertAttempts(1)
	if err := p.StopRevokedNetworkRuntime(ctx, crewID, "new"); err != nil {
		t.Fatalf("retry after partial revocation: %v", err)
	}
	assertAttempts(2)
}

func TestRuntimeUseCancelledWhileWaitingForCrewOperationReleasesReservation(t *testing.T) {
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cancelled start contacted the runtime: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	t.Cleanup(cleanup)
	held := p.lockForCrew("crew")
	if !held.tryLock() {
		t.Fatal("could not take crew operation lock")
	}
	defer held.unlock()

	arrived := make(chan struct{})
	p.cfg.OwnerActive = func(context.Context, string) error {
		close(arrived)
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		use, err := p.AcquireCrewRuntimeUse(ctx, provider.CrewConfig{ID: "crew"})
		if use != nil {
			use.Release()
		}
		finished <- err
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("runtime acquisition did not reach crew setup")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled runtime acquisition: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled runtime acquisition stayed behind another crew operation")
	}

	// A later activation can drain the shared reservation even while the
	// previous crew operation retains its independent reconciliation lock.
	release, ok := p.runtimeUseGate("crew").TryExclusive()
	if !ok {
		t.Fatal("cancelled start left a runtime use reservation behind")
	}
	release()
}

func TestRuntimeUseIdleStopRequiresConfirmedState(t *testing.T) {
	for _, status := range []string{"running", "", "dead", "removing", "exited", "created", "paused", "restarting"} {
		t.Run(status, func(t *testing.T) {
			var stops atomic.Int32
			p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": "runtime", "State": map[string]any{"Running": true, "Status": status},
						"Config": map[string]any{"Labels": map[string]string{
							resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: "crew", crewKindLabel: crewRuntimeKind,
						}},
					})
				case strings.HasSuffix(r.URL.Path, "/stop"):
					stops.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			t.Cleanup(cleanup)
			p.cfg.InstanceID = "installation"
			p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return nil })
			stopped, err := p.StopUnusedCrewRuntime(t.Context(), "crew", "runtime")
			if status == "running" {
				if !stopped || err != nil || stops.Load() != 1 {
					t.Fatalf("confirmed idle stop: stopped=%v err=%v stops=%d", stopped, err, stops.Load())
				}
			} else if stopped || !errors.Is(err, provider.ErrRuntimeImageUpdatePending) || stops.Load() != 0 {
				t.Fatalf("unconfirmed state stopped: stopped=%v err=%v stops=%d", stopped, err, stops.Load())
			}
		})
	}
}

func TestRuntimeUseIdleStopCannotBypassReservation(t *testing.T) {
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("reserved runtime contacted for idle stop: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	t.Cleanup(cleanup)
	release, err := p.runtimeUseGate("crew").Use(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stopped, err := p.StopUnusedCrewRuntime(t.Context(), "crew", "runtime")
	if stopped || err != nil {
		t.Fatalf("active reservation ignored: stopped=%v err=%v", stopped, err)
	}
}

func TestRuntimeUseIdleStopChecksCrewOwner(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(map[bool]string{true: "active", false: "deleted"}[active], func(t *testing.T) {
			var stops, owners, idle atomic.Int32
			p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": "runtime", "State": map[string]any{"Running": true, "Status": "running"},
						"Config": map[string]any{"Labels": map[string]string{
							resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: "crew", crewKindLabel: crewRuntimeKind,
						}},
					})
				case strings.HasSuffix(r.URL.Path, "/stop"):
					stops.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			t.Cleanup(cleanup)
			p.cfg.InstanceID = "installation"
			denied := errors.New("crew owner unavailable")
			p.SetCrewOwnerCheck(func(_ context.Context, id string) error {
				owners.Add(1)
				if id != "crew" {
					t.Errorf("owner lookup used %q, want crew id", id)
					return denied
				}
				if !active {
					return denied
				}
				return nil
			})
			p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { idle.Add(1); return nil })
			stopped, err := p.StopUnusedCrewRuntime(t.Context(), "crew", "runtime")
			if owners.Load() != 1 {
				t.Fatalf("owner checks = %d", owners.Load())
			}
			if active {
				if !stopped || err != nil || stops.Load() != 1 || idle.Load() != 1 {
					t.Fatalf("active owner: stopped=%v err=%v stops=%d idle=%d", stopped, err, stops.Load(), idle.Load())
				}
			} else if stopped || !errors.Is(err, denied) || stops.Load() != 0 || idle.Load() != 0 {
				t.Fatalf("denied owner: stopped=%v err=%v stops=%d idle=%d", stopped, err, stops.Load(), idle.Load())
			}
		})
	}
}

func TestRuntimeUseReconcileNeverForceRemoves(t *testing.T) {
	for _, status := range []string{"running", "restarting", "", "exited", "created"} {
		t.Run(status, func(t *testing.T) {
			var removes atomic.Int32
			p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "runtime", "State": map[string]any{"Status": status, "Running": status == "running"}})
				case r.Method == http.MethodDelete:
					if force := r.URL.Query().Get("force"); force == "true" || force == "1" {
						t.Error("forced removal bypassed admission")
					}
					removes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected mutation %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			t.Cleanup(cleanup)
			ctx := context.WithValue(t.Context(), managedRuntimeUseKey{}, true)
			err := p.removeForReconcile(ctx, "runtime", "crew")
			if status == "exited" || status == "created" {
				if err != nil || removes.Load() != 1 {
					t.Fatalf("inactive reconciliation failed: %v removes=%d", err, removes.Load())
				}
			} else if !errors.Is(err, provider.ErrRuntimeImageUpdatePending) || removes.Load() != 0 {
				t.Fatalf("unconfirmed runtime removed: %v removes=%d", err, removes.Load())
			}
		})
	}
}

func TestRuntimeUpgradeRetriesUnknownOccupancy(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(map[bool]string{true: "permanent", false: "temporary"}[permanent], func(t *testing.T) {
			p, daemon, hash := newSidecarRefreshFixture(t, "", "running")
			old := daemon.containers[refreshOldID]
			old.labels[crewRuntimeContractLabel] = "previous"
			old.labels[crewSidecarHashLabel] = hash
			calls := 0
			p.SetRuntimeIdleVerifier(func(context.Context, string, string) error {
				calls++
				if permanent || calls == 1 {
					return provider.ErrRuntimeObservation
				}
				return nil
			})
			use, err := p.AcquireCrewRuntimeUse(t.Context(), refreshCrew())
			if permanent {
				if !errors.Is(err, provider.ErrRuntimeObservation) || calls != 3 || daemon.count("stop ") != 0 || daemon.count("remove ") != 0 {
					t.Fatalf("unknown occupancy: err=%v calls=%d", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer use.Release()
			if calls != 2 || use.ContainerID() == refreshOldID || daemon.count("stop ") != 1 {
				t.Fatalf("retry did not converge: calls=%d id=%s", calls, use.ContainerID())
			}
		})
	}
}

func TestContractUpgradeSharesOneReplacement(t *testing.T) {
	p, daemon, hash := newSidecarRefreshFixture(t, "", "running")
	old := daemon.containers[refreshOldID]
	old.labels[crewRuntimeContractLabel] = "previous"
	old.labels[crewSidecarHashLabel] = hash
	p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return nil })
	type outcome struct {
		id  string
		err error
	}
	results := make(chan outcome, 8)
	for range cap(results) {
		go func() {
			use, err := p.AcquireCrewRuntimeUse(t.Context(), refreshCrew())
			if err != nil {
				results <- outcome{err: err}
				return
			}
			id := use.ContainerID()
			use.Release()
			results <- outcome{id: id}
		}()
	}
	first := ""
	for range cap(results) {
		res := <-results
		if res.err != nil {
			t.Fatalf("concurrent admission: %v", res.err)
		}
		if first == "" {
			first = res.id
		}
		if first == "" || res.id != first || res.id == refreshOldID {
			t.Fatalf("competing runtimes: %q vs %q", first, res.id)
		}
	}
	if daemon.count("stop ") != 1 || daemon.count("remove ") != 1 {
		t.Fatal("replacement repeated")
	}
}

func TestManualStartAfterImageChange(t *testing.T) {
	p, daemon, hash := newSidecarRefreshFixture(t, "", "running")
	daemon.containers[refreshOldID].labels[crewSidecarHashLabel] = hash
	cfg := refreshCrew()
	cfg.CachedImage = "crew/codex:updated"
	calls := 0
	p.SetRuntimeIdleVerifier(func(context.Context, string, string) error {
		calls++
		return provider.ErrRuntimeOccupied
	})
	ctx, cancel := context.WithTimeout(provider.WithManualRuntimeStart(t.Context()), 10*time.Second)
	defer cancel()
	gate := p.runtimeUseGate(cfg.ID)
	unlock, ok := gate.TryExclusive()
	if !ok {
		t.Fatal("expected unused runtime gate")
	}
	use, err := p.AcquireCrewRuntimeUse(ctx, cfg)
	unlock()
	use.Release()
	if !errors.Is(err, provider.ErrRuntimeUseBusy) {
		t.Fatalf("concurrent replacement: %v", err)
	}
	release, err := gate.Use(ctx)
	if err != nil {
		t.Fatal(err)
	}
	use, err = p.AcquireCrewRuntimeUse(ctx, cfg)
	release()
	use.Release()
	if !errors.Is(err, provider.ErrRuntimeOccupied) || calls != 0 {
		t.Fatalf("active runtime reservation: %v, checks=%d", err, calls)
	}
	use, err = p.AcquireCrewRuntimeUse(ctx, cfg)
	use.Release()
	if !errors.Is(err, provider.ErrRuntimeOccupied) || ctx.Err() != nil || calls != 1 {
		t.Fatalf("occupied replacement should return promptly: %v, checks=%d", err, calls)
	}
	if daemon.count("stop ") != 0 || daemon.count("remove ") != 0 {
		t.Fatal("interrupted an occupied runtime")
	}
	p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return nil })
	next, err := p.AcquireCrewRuntimeUse(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if next.ContainerID() == refreshOldID || daemon.count("stop ") != 1 {
		t.Fatal("idle retry did not replace the old runtime")
	}
}
