package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestEgressFenceManagedServiceRefresh(t *testing.T) {
	t.Setenv("CREWSHIP_RUNTIME", "runc")
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	runningInContainer = func() bool { return false }

	// Pins predate the current name order. The running fence also grants
	// postgres an image-exposed port absent from the service declaration.
	const (
		bridge  = "instance-crew-id"
		start   = "2026-01-01T00:00:00Z"
		wantKey = "10.231.0.4:6379/tcp,10.231.0.5:5432/tcp,10.231.0.5:5433/udp"
	)
	services := []provider.CrewService{
		{Name: "redis", Image: "redis:7", Ports: []string{"6379"}, ControllerManaged: true, Env: map[string]string{"KEY": "fixture"}},
		{Name: "postgres", Image: "postgres:16", Ports: []string{"5432/tcp"}, ControllerManaged: true},
	}
	const valid = "both independent restores"
	for _, tc := range []string{
		valid, "missing policy", "no declaration", "missing sibling ports", "invalid sibling port",
		"conflicting selected ports", "stale runtime hosts", "conflicting sibling address",
	} {
		t.Run(tc, func(t *testing.T) {
			var containers []map[string]any
			ips := map[string]string{"redis": "10.231.0.4", "postgres": "10.231.0.5"}
			p, done := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodGet {
					t.Errorf("unexpected mutation or fence replacement: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_ = json.NewEncoder(w).Encode(containers)
				case strings.HasSuffix(r.URL.Path, "/containers/runtime/json"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": "runtime", "State": map[string]any{"Running": true, "StartedAt": start},
						"HostConfig": map[string]any{"Runtime": "runc", "NetworkMode": bridge,
							"ExtraHosts": []string{"host.docker.internal:host-gateway", "redis:10.231.0.4", "postgres:10.231.0.5"}},
					})
				case strings.HasSuffix(r.URL.Path, "/networks"):
					_, _ = w.Write([]byte(serviceBridgeFixture))
				default:
					for name, ip := range ips {
						if !strings.HasSuffix(r.URL.Path, "/containers/"+name+"/json") {
							continue
						}
						exposed := map[string]any{}
						if name == "postgres" {
							exposed["5433/udp"] = map[string]any{}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Config":          map[string]any{"ExposedPorts": exposed},
							"HostConfig":      map[string]any{"RestartPolicy": map[string]string{"Name": "no"}},
							"NetworkSettings": map[string]any{"Networks": map[string]any{bridge: map[string]string{"IPAddress": ip}}},
						})
						return
					}
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			defer done()
			p.cfg.Network, p.cfg.CrewNetworkAll, p.cfg.EgressFenceCrews = "instance", true, []string{"id"}
			p.fenced.Store("runtime", start)
			p.fenceDests.Store("runtime", wantKey)
			containers = []map[string]any{{"Id": "runtime", "State": "running", "Names": []string{"/" + p.CrewContainerName("id", "crew")}}}
			cfg := provider.CrewConfig{ID: "id", Slug: "crew", NetworkMode: "restricted",
				DeclaredServiceNames: []string{"redis", "postgres"}, DeclaredServicePorts: map[string][]string{}}
			for _, svc := range services {
				cfg.DeclaredServicePorts[svc.Name] = svc.Ports
				containers = append(containers, map[string]any{
					"Id": svc.Name, "State": "running", "Names": []string{"/" + p.sidecarContainerName("id", "crew", svc.Name)}, "Image": svc.Image,
					"Labels":          map[string]string{crewCrewIDLabel: "id", crewKindLabel: sidecarKind, sidecarSvcLabel: svc.Name, sidecarSpecHashLabel: computeSidecarSpecHash(&svc)},
					"NetworkSettings": map[string]any{"Networks": map[string]any{bridge: map[string]string{"IPAddress": ips[svc.Name]}}},
				})
			}
			switch tc {
			case "missing policy":
				cfg.NetworkMode = ""
			case "no declaration":
				cfg.DeclaredServiceNames = nil
			case "missing sibling ports":
				delete(cfg.DeclaredServicePorts, "postgres")
			case "invalid sibling port":
				cfg.DeclaredServicePorts["postgres"] = []string{"invalid"}
			case "conflicting selected ports":
				cfg.DeclaredServicePorts["redis"] = []string{"6380"}
			case "stale runtime hosts":
				cfg.DeclaredServiceNames = []string{"redis"}
				delete(cfg.DeclaredServicePorts, "postgres")
			case "conflicting sibling address":
				ips["postgres"] = "10.231.0.6"
			}
			if tc != valid {
				p.SetServiceOperationGate(func(context.Context, string) (func(context.Context) error, error) {
					t.Fatal("incompatible restore reached service mutation admission")
					return nil, nil
				})
			} else if err := p.ensureEgressFence(t.Context(), cfg, "runtime"); err != nil {
				t.Fatalf("runtime with all services managed: %v", err)
			}
			for _, svc := range services {
				cfg.Services = []provider.CrewService{svc}
				ids, err := p.EnsureCrewServices(t.Context(), cfg)
				if !p.fenceCurrent("runtime", start, wantKey) {
					t.Fatal("lost the running fence or a sibling endpoint")
				}
				if tc != valid {
					if err == nil || !strings.Contains(err.Error(), "egress fence before services") {
						t.Fatalf("expected preflight rejection, got %v", err)
					}
					return
				}
				if err != nil || len(ids) != 1 || ids[svc.Name] != svc.Name {
					t.Fatalf("restore of %s: %v, %v", svc.Name, ids, err)
				}
				plan, err := p.planEgressFence(t.Context(), cfg, "runtime")
				if err != nil || plan.targets.key() != wantKey || len(plan.team.Services) != 2 {
					t.Fatalf("incomplete fence after %s: %s, %v", svc.Name, plan.targets.key(), err)
				}
				for _, endpoint := range plan.team.Services {
					if endpoint.Env != nil || endpoint.Image != "" {
						t.Fatal("fence retained private service configuration")
					}
				}
			}
		})
	}
}

func TestEgressFenceWanted(t *testing.T) {
	p := &Provider{cfg: Config{EgressFenceCrews: []string{"lab", "cm-id-2"}}}
	for _, tc := range []struct {
		team provider.CrewConfig
		want bool
	}{
		{provider.CrewConfig{ID: "x", Slug: "lab"}, true},
		{provider.CrewConfig{ID: "cm-id-2", Slug: "other"}, true},
		{provider.CrewConfig{ID: "y", Slug: "marketing"}, false},
		{provider.CrewConfig{}, false},
	} {
		if got := p.egressFenceWanted(tc.team); got != tc.want {
			t.Fatalf("wanted(%+v) = %v", tc.team, got)
		}
	}
	if (&Provider{}).egressFenceWanted(provider.CrewConfig{Slug: "lab"}) {
		t.Fatal("an empty pilot list must fence nothing")
	}
}

func TestEgressFenceApplicable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runtime string
		team    provider.CrewConfig
		ok      bool
	}{
		{"restricted runc", "runc", provider.CrewConfig{NetworkMode: "restricted"}, true},
		{"free has nothing to fence", "runc", provider.CrewConfig{NetworkMode: "free"}, false},
		{"privileged breaks the uid boundary", "runc", provider.CrewConfig{NetworkMode: "restricted", Privileged: true}, false},
		{"gvisor netstack bypasses the namespace", "runsc", provider.CrewConfig{NetworkMode: "restricted"}, false},
		{"services without the crew's own network", "runc", provider.CrewConfig{Slug: "svc", NetworkMode: "restricted", Services: []provider.CrewService{{Name: "pg"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_RUNTIME", tc.runtime)
			err := (&Provider{}).egressFenceApplicable(tc.team)
			if tc.name == "services without the crew's own network" {
				// With the crew on its own network the same crew is accepted.
				if err := (&Provider{cfg: Config{CrewNetworkCrews: []string{"svc"}}}).egressFenceApplicable(tc.team); err != nil {
					t.Fatalf("services on the crew's own network must be fenceable: %v", err)
				}
			}
			if tc.ok != (err == nil) {
				t.Fatalf("applicable err=%v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, errFenceUnsupported) {
				t.Fatalf("refusal must wrap errFenceUnsupported: %v", err)
			}
		})
	}
}

// Off by default: a crew not on the list never reaches the Docker client, so
// every existing crew keeps today's behaviour byte for byte.
func TestEnsureEgressFenceNoopWhenNotListed(t *testing.T) {
	p := &Provider{logger: slog.Default()} // nil client: any call would panic
	if err := p.ensureEgressFence(context.Background(), provider.CrewConfig{Slug: "lab", NetworkMode: "restricted"}, "cid"); err != nil {
		t.Fatalf("unlisted crew: %v", err)
	}
}

// Listed but not applicable fails closed rather than running unfenced.
func TestEnsureEgressFenceRefusesInapplicable(t *testing.T) {
	t.Setenv("CREWSHIP_RUNTIME", "runc")
	p := &Provider{cfg: Config{EgressFenceCrews: []string{"lab"}}, logger: slog.Default()}
	err := p.ensureEgressFence(context.Background(), provider.CrewConfig{Slug: "lab", NetworkMode: "restricted", Privileged: true}, "cid")
	if !errors.Is(err, errFenceUnsupported) {
		t.Fatalf("privileged listed crew must be refused, got %v", err)
	}
}

// A caller that gives up must not take the crew down, but the helper's own
// timeout must (review of #2760: the decision is on the caller's context,
// not on the error class).
func TestStopUnfencedRespectsOnlyTheCallersContext(t *testing.T) {
	p := &Provider{logger: slog.Default()} // nil client: a stop would panic
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Cancelled caller: returns without touching the client.
	p.stopUnfenced(ctx, provider.CrewConfig{ID: "c"}, "cid", context.Canceled)
	defer func() {
		if recover() == nil {
			t.Fatal("a live caller with a fence failure must reach the stop")
		}
	}()
	// Live caller, helper deadline: must stop (reaches the nil client).
	p.stopUnfenced(context.Background(), provider.CrewConfig{ID: "c"}, "cid", context.DeadlineExceeded)
}

// A stop drops the confirmed-start record first; removing the container
// afterwards must still drop the crew mapping and the lock, or anyFenced
// stays true for the life of the process (review of #2760).
func TestForgetFencedAfterStop(t *testing.T) {
	p := &Provider{}
	id := "abc123def4567890"
	p.fenced.Store(id, "2026-10-02T12:00:00Z")
	p.fencedCrew.Store(id, "crew-1")
	p.fenceLocks.Store(id, &sync.Mutex{})
	p.fenced.Delete(id) // what stopCrewContainer does
	p.forgetFenced(id[:12])
	if p.anyFenced() {
		t.Fatal("crew mapping survived removal")
	}
	if _, ok := p.fenceLocks.Load(id); ok {
		t.Fatal("per-container lock survived removal")
	}
}
