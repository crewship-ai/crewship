package docker

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/network"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestCrewNetworkFor(t *testing.T) {
	p := &Provider{cfg: Config{Network: "crewship-2-agents", CrewNetworkCrews: []string{"ops", "cm-mkt"}}}
	for _, tc := range []struct{ id, slug, want string }{
		{"cm-ops", "ops", "crewship-2-agents-crew-cm-ops"},
		{"cm-mkt", "marketing", "crewship-2-agents-crew-cm-mkt"},
		{"cm-x", "x", "crewship-2-agents"},
	} {
		if got := p.crewNetworkFor(tc.id, tc.slug); got != tc.want {
			t.Fatalf("crewNetworkFor(%s,%s) = %q, want %q", tc.id, tc.slug, got, tc.want)
		}
	}
	if got := (&Provider{cfg: Config{Network: "n"}}).crewNetworkFor("a", "b"); got != "n" {
		t.Fatalf("empty list must keep the instance network, got %q", got)
	}
}

func TestCrewNetworkAllSelection(t *testing.T) {
	p := &Provider{cfg: Config{Network: "instance", CrewNetworkCrews: []string{"pilot", "id-c"}}}
	for _, all := range []bool{false, true, false} {
		p.cfg.CrewNetworkAll = all
		for _, tc := range []struct {
			id, slug string
			pilot    bool
		}{
			{"id-a", "same", false}, {"id-b", "same", false},
			{"id-c", "renamed", true}, {"id-d", "pilot", true},
		} {
			want := "instance"
			if all || tc.pilot {
				want += "-crew-" + tc.id
			}
			if got := p.crewNetworkFor(tc.id, tc.slug); got != want {
				t.Errorf("all=%t id=%s: network %q, want %q", all, tc.id, got, want)
			}
		}
	}
}

func TestCrewNetworkAllRuntimeContract(t *testing.T) {
	cfg := covRTConfig(t)
	cfg.Network = "instance"
	before := (&covRT{}).provider(t, cfg).crewRuntimeContractDigest()
	cfg.CrewNetworkAll = true
	p := (&covRT{}).provider(t, cfg)
	if after := p.crewRuntimeContractDigest(); before == "" || after != before {
		t.Fatalf("rollout changed the instance runtime contract: %q -> %q", before, after)
	}
	team := provider.CrewConfig{ID: "id", Slug: "crew"}
	dirs := crewDirs{output: "/output", workspace: "/workspace", crew: "/crew"}
	_, host, err := p.assembleCrewSpec(team, "image", "runc", 256, 1, dirs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host.NetworkMode != "instance-crew-id" {
		t.Fatalf("crew runtime uses %q, want a dedicated bridge", host.NetworkMode)
	}
}

func TestCandidateSubnets(t *testing.T) {
	got := candidateSubnets(netip.MustParsePrefix("10.231.0.0/25"), 27)
	want := []string{"10.231.0.0/27", "10.231.0.32/27", "10.231.0.64/27", "10.231.0.96/27"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("subnet %d = %s, want %s", i, got[i], want[i])
		}
	}
	if candidateSubnets(netip.MustParsePrefix("10.0.0.0/28"), 27) != nil {
		t.Fatal("a pool smaller than one subnet yields nothing")
	}
}

func TestOverlapsAny(t *testing.T) {
	used := []netip.Prefix{netip.MustParsePrefix("10.231.0.32/27"), netip.MustParsePrefix("172.20.0.0/16")}
	if !overlapsAny(netip.MustParsePrefix("10.231.0.32/27"), used) || overlapsAny(netip.MustParsePrefix("10.231.0.0/27"), used) {
		t.Fatal("overlap detection wrong")
	}
}

func TestCrewNetworkPool(t *testing.T) {
	for _, tc := range []struct {
		raw string
		ok  bool
	}{
		{"", true}, {"10.231.0.0/16", true}, {"10.231.0.0/27", true},
		{"10.231.0.0/28", false}, {"fd00::/64", false}, {"nonsense", false},
		{"0.0.0.0/0", false}, {"10.0.0.0/8", false}, {"10.0.0.0/15", false},
	} {
		_, err := (&Provider{cfg: Config{CrewNetworkPool: tc.raw}}).crewNetworkPool()
		if (err == nil) != tc.ok {
			t.Fatalf("pool %q: err=%v ok=%v", tc.raw, err, tc.ok)
		}
		if err != nil && !errors.Is(err, errCrewNetworkPool) {
			t.Fatalf("pool error must wrap errCrewNetworkPool: %v", err)
		}
	}
}

func TestParseProcNetRoute(t *testing.T) {
	const table = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n"
	got, err := parseProcNetRoute(bufio.NewScanner(strings.NewReader(table)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"0.0.0.0/0", "172.17.0.0/16", "192.168.1.0/24"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Fatalf("route %d = %s, want %s", i, got[i], want[i])
		}
	}
}

// A crew network's own bridge route must not make the pool look taken; a LAN
// or VPN route inside the pool must (found by the integration test: the
// second crew failed on the first crew's bridge route).
func TestForeignRouteInPool(t *testing.T) {
	pool := netip.MustParsePrefix("10.239.248.0/24")
	ours := netip.MustParsePrefix("10.239.248.0/27")
	lan := netip.MustParsePrefix("10.239.248.128/25")
	def := netip.MustParsePrefix("0.0.0.0/0")
	if _, bad := foreignRouteInPool(pool, []netip.Prefix{def, ours}, []netip.Prefix{ours}); bad {
		t.Fatal("a docker bridge route inside the pool is not a conflict")
	}
	if r, bad := foreignRouteInPool(pool, []netip.Prefix{def, ours, lan}, []netip.Prefix{ours}); !bad || r != lan {
		t.Fatalf("a foreign route inside the pool must be reported, got %v %v", r, bad)
	}
}

// The route check only means something when this process provably sees the
// Docker host's routing table: the daemon's bridges must show up as routes
// (Codex review of #2767: a local socket alone, e.g. Docker Desktop, does not
// prove it).
func TestHostRoutesVisible(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	bridge := netip.MustParsePrefix("172.20.0.0/16")
	withBridge := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), bridge}
	noBridge := []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("192.168.1.0/24")}
	for _, tc := range []struct {
		name      string
		host      string
		container bool
		routes    []netip.Prefix
		want      bool
	}{
		{"native, bridge routes visible", "unix:///var/run/docker.sock", false, withBridge, true},
		{"local socket but daemon in a VM (Docker Desktop)", "unix:///var/run/docker.sock", false, noBridge, false},
		{"inside a container", "unix:///var/run/docker.sock", true, withBridge, false},
		{"remote daemon", "tcp://10.0.0.5:2376", false, withBridge, false},
	} {
		runningInContainer = func() bool { return tc.container }
		p := &Provider{detected: DetectResult{Host: tc.host}}
		if got := p.hostRoutesVisible(tc.routes, []netip.Prefix{bridge}); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Stopping or removing a container must drop its warm entry, or an ensure
// within the warm TTL hands back the stopped container unchecked (found by
// the #2767 migration test).
func TestEvictWarmContainer(t *testing.T) {
	p := &Provider{}
	p.setWarm("crew-a", "abc123def456", "")
	p.setWarm("crew-b", "zzz", "")
	p.evictWarmContainer("abc123def456")
	if _, ok := p.warmHit("crew-a", ""); ok {
		t.Fatal("warm entry of the stopped container survived")
	}
	if _, ok := p.warmHit("crew-b", ""); !ok {
		t.Fatal("another crew's warm entry was dropped")
	}
	p.setWarm("crew-a", "abc123def456", "")
	p.evictWarmContainer("abc123def456"[:12])
	if _, ok := p.warmHit("crew-a", ""); ok {
		t.Fatal("a short container id must evict too")
	}
}

// First stage: crew networks only where crewshipd runs on the Docker host
// itself. In the production compose file crewshipd is a container on the
// internal instance network behind a socket proxy; it is not attached to
// crew networks, so a listed crew could not reach it (review of #2767).
// Refuse there instead of starting crews that cannot work.
func TestCrewNetworkTopologySupported(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	for _, tc := range []struct {
		name      string
		host      string
		container bool
		ok        bool
	}{
		{"native local socket", "unix:///var/run/docker.sock", false, true},
		{"default host", "", false, true},
		{"crewshipd in a container", "unix:///var/run/docker.sock", true, false},
		{"socket proxy (production compose)", "tcp://docker-socket-proxy:2375", true, false},
		{"remote daemon", "tcp://10.0.0.5:2376", false, false},
	} {
		runningInContainer = func() bool { return tc.container }
		p := &Provider{detected: DetectResult{Host: tc.host}}
		err := p.crewNetworkTopologySupported()
		if (err == nil) != tc.ok {
			t.Fatalf("%s: err=%v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, errCrewNetworkUnsupported) {
			t.Fatalf("%s: error must wrap errCrewNetworkUnsupported: %v", tc.name, err)
		}
		if !tc.ok {
			p.cfg.Network = "instance"
			p.cfg.CrewNetworkAll = true
			if name, err := p.ensureCrewNetwork(t.Context(), "id", "crew"); name != "" || !errors.Is(err, errCrewNetworkUnsupported) {
				t.Fatalf("%s: rollout should refuse unsupported topology, got %q, %v", tc.name, name, err)
			}
		}
	}
}

// A crew network copies Internal from the instance network; when that
// network is not on the daemon there is nothing to copy, and guessing
// "not internal" could make the crew network less isolated (review of #2767).
func TestInstanceNetworkInternal(t *testing.T) {
	nets := []network.Summary{
		{Network: network.Network{Name: "inst", Internal: true}},
		{Network: network.Network{Name: "other"}},
	}
	if internal, err := instanceNetworkInternal(nets, "inst"); err != nil || !internal {
		t.Fatalf("got %v %v, want internal", internal, err)
	}
	if internal, err := instanceNetworkInternal(nets, "other"); err != nil || internal {
		t.Fatalf("got %v %v, want not internal", internal, err)
	}
	if internal, err := instanceNetworkInternal(nets, ""); err != nil || internal {
		t.Fatalf("no instance network (default bridge): got %v %v, want not internal", internal, err)
	}
	if _, err := instanceNetworkInternal(nets, "missing"); err == nil {
		t.Fatal("a missing instance network must be an error")
	}
}

func serviceNetworkTestProvider(t *testing.T, networks, mode string, hosts []string, attached ...string) *Provider {
	t.Helper()
	var containerName string
	p, done := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if mode == "" {
				_, _ = w.Write([]byte("[]"))
			} else {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "runtime", "Names": []string{"/" + containerName}, "State": "running"}})
			}
		case strings.HasSuffix(r.URL.Path, "/containers/runtime/json"):
			endpoints := map[string]any{}
			for _, name := range attached {
				endpoints[name] = map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"HostConfig":      map[string]any{"NetworkMode": mode, "ExtraHosts": hosts},
				"NetworkSettings": map[string]any{"Networks": endpoints},
			})
		case strings.HasSuffix(r.URL.Path, "/networks"):
			if networks == "" {
				http.Error(w, "unavailable", 503)
				return
			}
			_, _ = w.Write([]byte(networks))
		default:
			t.Errorf("unexpected network operation %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	t.Cleanup(done)
	p.cfg.Network = "instance"
	containerName = p.CrewContainerName("id", "crew")
	return p
}

const serviceBridgeFixture = `[{"Name":"instance"},{"Name":"instance-crew-id",
	"Labels":{"crewship.kind":"crew-network","crewship.crew-id":"id"},
	"IPAM":{"Config":[{"Subnet":"10.231.0.0/27","IPRange":"10.231.0.16/28"}]}}]`

func TestCrewNetworkAllServiceAttachment(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	runningInContainer = func() bool { return false }
	team := provider.CrewConfig{ID: "id", Slug: "crew", Services: []provider.CrewService{{Name: "postgres"}}}
	for _, tc := range []struct {
		name       string
		all        bool
		mode, want string
		attached   []string
	}{
		{"new crew", true, "", "instance-crew-id", nil},
		{"pending rollout", true, "instance", "instance", nil},
		{"rollout complete", true, "instance-crew-id", "instance-crew-id", nil},
		{"pending rollback", false, "instance-crew-id", "instance-crew-id", nil},
		{"rollback complete", false, "", "instance", nil},
		{"generic mode during rollout", true, "bridge", "instance", []string{"instance"}},
		{"generic mode during rollback", false, "bridge", "instance-crew-id", []string{"instance-crew-id"}},
		{"unconfirmed bridge", true, "bridge", "", nil},
		{"ambiguous bridge", true, "instance", "", []string{"instance", "instance-crew-id"}},
		{"ambiguous rollback", false, "bridge", "", []string{"instance", "instance-crew-id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := serviceNetworkTestProvider(t, serviceBridgeFixture, tc.mode, nil, tc.attached...)
			p.cfg.CrewNetworkAll = tc.all
			name, fixed, err := p.serviceAttachmentFor(t.Context(), team)
			if tc.want == "" {
				if err == nil || name != "" || len(fixed) != 0 {
					t.Errorf("unconfirmed attachment: got %q, %v, %v", name, fixed, err)
				}
				return
			}
			if err != nil || name != tc.want {
				t.Fatalf("attachment = %q, %v, want %q", name, err, tc.want)
			}
			if tc.want == "instance" {
				if len(fixed) != 0 {
					t.Errorf("shared bridge received fixed addresses %v", fixed)
				}
			} else if fixed["postgres"] != netip.MustParseAddr("10.231.0.4") {
				t.Errorf("dedicated bridge lost the runtime's fixed service address: %v", fixed)
			}
		})
	}
}

func TestCrewNetworkIndependentServiceRestores(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	runningInContainer = func() bool { return false }
	p := serviceNetworkTestProvider(t, serviceBridgeFixture, "", nil)
	p.cfg.CrewNetworkAll = true
	team := provider.CrewConfig{ID: "id", Slug: "crew", DeclaredServiceNames: []string{"redis", "postgres"}}
	// Both are managed independently. Even a runtime with no on-demand
	// sidecars needs the complete host map.
	hosts, err := p.serviceExtraHosts(t.Context(), team)
	if err != nil || !slices.Equal(hosts, []string{"postgres:10.231.0.4", "redis:10.231.0.5"}) {
		t.Fatalf("runtime hosts %v, %v", hosts, err)
	}
	for _, tc := range []struct{ name, ip string }{
		{"redis", "10.231.0.5"}, {"postgres", "10.231.0.4"}, {"redis", "10.231.0.5"},
	} {
		team.Services = []provider.CrewService{{Name: tc.name, ControllerManaged: true}}
		name, fixed, err := p.serviceAttachmentFor(t.Context(), team)
		if err != nil || name != "instance-crew-id" || len(fixed) != 1 || fixed[tc.name] != netip.MustParseAddr(tc.ip) {
			t.Fatalf("restore of %s: %q, %v, %v", tc.name, name, fixed, err)
		}
	}
}

func TestCrewNetworkRollbackPreservesRuntimeHosts(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	runningInContainer = func() bool { return false }
	hosts := []string{"host.docker.internal:host-gateway", "postgres:10.231.0.4", "redis:10.231.0.5"}
	p := serviceNetworkTestProvider(t, serviceBridgeFixture, "bridge", hosts, "instance-crew-id")
	// Postgres was removed. Its address remains in the running runtime's hosts.
	team := provider.CrewConfig{ID: "id", Slug: "crew", Services: []provider.CrewService{{Name: "redis"}}}
	name, fixed, err := p.serviceAttachmentFor(t.Context(), team)
	if err != nil || name != "instance-crew-id" || fixed["redis"] != netip.MustParseAddr("10.231.0.5") {
		t.Fatalf("rollback reassigned redis: %q, %v, %v", name, fixed, err)
	}
	// A new service cannot take over an old alias until runtime replacement.
	team.Services = append(team.Services, provider.CrewService{Name: "cache"})
	if _, _, err := p.serviceAttachmentFor(t.Context(), team); err == nil {
		t.Fatal("rolled back service took an address still assigned to postgres")
	}
}

func TestCrewNetworkPartialRestoreRejectsConflictingAddresses(t *testing.T) {
	const networkName = "instance-crew-id"
	subnet := netip.MustParsePrefix("10.231.0.0/27")
	team := provider.CrewConfig{Services: []provider.CrewService{{Name: "redis"}}, DeclaredServiceNames: []string{"redis"}}
	for _, hosts := range [][]string{
		{"redis:10.231.0.4", "postgres:10.231.0.4"},
		{"redis:10.231.0.16"},
		{"redis:10.231.0.36"},
	} {
		if _, err := addressesForServices(subnet, team, hosts); err == nil {
			t.Errorf("accepted unconfirmed address mapping %v", hosts)
		}
	}
	// No runtime yet. Another service holding the requested slot must
	// survive a one-service restore even if the declaration has changed.
	p, done := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"other","Labels":{"crewship.crew-id":"id","crewship.kind":"sidecar","crewship.svc":"postgres"}}]`))
		case strings.HasSuffix(r.URL.Path, "/containers/other/json"):
			_, _ = w.Write([]byte(`{"NetworkSettings":{"Networks":{"instance-crew-id":{"IPAddress":"10.231.0.4"}}}}`))
		default:
			t.Errorf("unexpected service operation %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	defer done()
	fixed := map[string]netip.Addr{"redis": netip.MustParseAddr("10.231.0.4")}
	if err := p.releaseServiceAddrs(t.Context(), "id", networkName, fixed, false); err == nil || !strings.Contains(err.Error(), "postgres") {
		t.Fatalf("expected address conflict with postgres, got %v", err)
	}
}

func TestCrewNetworkAllRequiresNamedBridge(t *testing.T) {
	orig := runningInContainer
	t.Cleanup(func() { runningInContainer = orig })
	runningInContainer = func() bool { return false }
	for _, name := range []string{"", "bridge", "host", "none"} {
		p := &Provider{cfg: Config{Network: name, CrewNetworkAll: true}}
		if err := p.crewNetworkTopologySupported(); !errors.Is(err, errCrewNetworkUnsupported) {
			t.Errorf("expected unsupported instance network %q, got %v", name, err)
		}
	}
}

func TestServiceNetworkInternal(t *testing.T) {
	for _, tc := range []struct {
		name, networks, liveNetwork string
		dedicated, want             bool
	}{
		{"shared internal", `[{"Name":"instance","Internal":true}]`, "", false, true},
		{"outbound", `[{"Name":"instance","Internal":false}]`, "", false, false},
		{"ambiguous network name", `[{"Name":"instance","Internal":true},{"Name":"instance","Internal":false}]`, "", false, false},
		{"missing instance", "[]", "", true, false},
		{"unavailable", "", "", false, false},
		{"dedicated inherits internal", `[{"Name":"instance","Internal":true}]`, "", true, true},
		{"current outbound future internal", `[{"Name":"instance","Internal":false},{"Name":"instance-crew-id","Internal":true}]`, "instance", true, false},
		{"dedicated internal", `[{"Name":"instance","Internal":false},{"Name":"instance-crew-id","Internal":true}]`, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := serviceNetworkTestProvider(t, tc.networks, tc.liveNetwork, nil)
			if tc.dedicated {
				p.cfg.CrewNetworkCrews = []string{"id"}
			}
			if got := p.ServiceNetworkInternal(t.Context(), "id", "crew"); got != tc.want {
				t.Errorf("internal=%t, want %t", got, tc.want)
			}
			if tc.dedicated {
				p.cfg.CrewNetworkCrews = nil
				p.cfg.CrewNetworkAll = true
				if got := p.ServiceNetworkInternal(t.Context(), "id", "crew"); got != tc.want {
					t.Errorf("all crews: internal=%t, want %t", got, tc.want)
				}
			}
		})
	}
}

func TestServiceNetworkRenameSelection(t *testing.T) {
	p, done := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/json") {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	})
	defer done()
	p.cfg.Network = "outbound"
	p.cfg.CrewNetworkCrews = []string{"old-slug"}
	if p.ServiceNetworkUnchangedOnRename(t.Context(), "id", "old-slug", "new-slug") {
		t.Fatal("rename from per-crew bridge to shared bridge reported unchanged")
	}
	p.cfg.CrewNetworkCrews = []string{"id"}
	if !p.ServiceNetworkUnchangedOnRename(t.Context(), "id", "old-slug", "new-slug") {
		t.Fatal("immutable crew selection changed on rename")
	}
}
