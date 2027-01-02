package docker

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// choiceProvider answers the network and container lists; an empty body is a
// daemon error. The host has a route for the instance bridge.
func choiceProvider(t *testing.T, networks, containers string, inContainer bool, extra ...netip.Prefix) *Provider {
	t.Helper()
	origIn, origRoutes := runningInContainer, hostIPv4Routes
	t.Cleanup(func() { runningInContainer, hostIPv4Routes = origIn, origRoutes })
	runningInContainer = func() bool { return inContainer }
	hostIPv4Routes = func() ([]netip.Prefix, error) {
		return append([]netip.Prefix{netip.MustParsePrefix("172.20.0.0/16")}, extra...), nil
	}
	p, done := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		body := networks
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			body = containers
		}
		if body == "" {
			http.Error(w, `{"message":"daemon is busy"}`, http.StatusInternalServerError)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("the check changed something: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	t.Cleanup(done)
	p.cfg.Network = "instance"
	return p
}

const (
	visibleBridge = `[{"Name":"instance","IPAM":{"Config":[{"Subnet":"172.20.0.0/16"}]}}]`
	hiddenBridge  = `[{"Name":"instance","IPAM":{"Config":[{"Subnet":"172.30.0.0/16"}]}}]`
)

// An automatic choice falls back only on what is known beforehand. Nothing
// else, and never a definite choice, may put crews on the shared network.
func TestSettleAutoCrewNetworks(t *testing.T) {
	lan := netip.MustParsePrefix("10.231.4.0/24")
	for _, tc := range []struct {
		name               string
		auto, all          bool
		networks, pool     string
		host               string
		inContainer        bool
		routes             []netip.Prefix
		wantAll, wantKept  bool
		wantReasonContains string
	}{
		{name: "supported", auto: true, networks: visibleBridge, wantAll: true, wantKept: true},
		{name: "server in a container", auto: true, networks: visibleBridge, inContainer: true, wantReasonContains: "runs in a container"},
		{name: "remote daemon", auto: true, networks: visibleBridge, host: "tcp://10.0.0.9:2375", wantReasonContains: "not local"},
		{name: "routes of the host not visible", auto: true, networks: hiddenBridge, wantReasonContains: "crew_network_pool"},
		{name: "default range in use", auto: true, networks: visibleBridge, routes: []netip.Prefix{lan}, wantReasonContains: "overlaps host route"},
		{name: "chosen range in use is an error, not a fallback", auto: true, networks: visibleBridge, pool: "10.231.0.0/16", routes: []netip.Prefix{lan}, wantAll: true},
		{name: "daemon error is not a no", auto: true, wantAll: true},
		{name: "definite choice in a container", all: true, networks: visibleBridge, inContainer: true, wantAll: true},
		{name: "existing installation", networks: visibleBridge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := choiceProvider(t, tc.networks, "[]", tc.inContainer, tc.routes...)
			p.cfg.CrewNetworkAuto, p.cfg.CrewNetworkAll, p.cfg.CrewNetworkPool, p.detected.Host = tc.auto, tc.all, tc.pool, tc.host
			p.cfg.CrewNetworkCrews = []string{"pilot"}
			p.settleAutoCrewNetworks(t.Context())
			if p.cfg.CrewNetworkAll != tc.wantAll || p.CrewNetworksSettled() != tc.wantKept {
				t.Fatalf("all=%t settled=%t, want %t %t", p.cfg.CrewNetworkAll, p.CrewNetworksSettled(), tc.wantAll, tc.wantKept)
			}
			if (p.crewNetworkShared != "") != (tc.wantReasonContains != "") || !strings.Contains(p.crewNetworkShared, tc.wantReasonContains) {
				t.Errorf("reason %q, want %q", p.crewNetworkShared, tc.wantReasonContains)
			}
			// Crews picked one by one keep their own network either way.
			if got := p.crewNetworkFor("id-pilot", "pilot"); got != "instance-crew-id-pilot" {
				t.Errorf("picked crew is on %q", got)
			}
			if tc.wantAll && (tc.inContainer || tc.networks == "") {
				if name, err := p.ensureCrewNetwork(t.Context(), "id", "crew"); err == nil {
					t.Errorf("a crew was put on %q although its own network cannot be made", name)
				}
			}
		})
	}
}

func TestCrewNetworkReport(t *testing.T) {
	c := func(id, kind, state, nets string) string {
		return `{"Id":"` + id + kind + `","Names":["/x"],"State":"` + state + `","Labels":{"crewship.crew-id":"` + id + `","crewship.kind":"` + kind + `"},"NetworkSettings":{"Networks":{` + nets + `}}}`
	}
	own := func(id string) string { return `"instance-crew-` + id + `":{}` }
	containers := "[" + strings.Join([]string{
		c("a", crewRuntimeKind, "running", own("a")), c("a", sidecarKind, "running", own("a")),
		c("b", crewRuntimeKind, "running", own("b")), c("b", sidecarKind, "running", `"instance":{}`),
		c("c", crewRuntimeKind, "running", own("c")+`,"instance":{}`),
		c("d", crewRuntimeKind, "exited", `"instance":{}`),
		c("e", crewRuntimeKind, "running", `"instance":{}`), c("e", sidecarKind, "running", `"instance":{}`),
		c("f", crewRuntimeKind, "running", `"somewhere-else":{}`),
		c("g", crewRuntimeKind, "running", own("g")+`,"somewhere-else":{}`),
		c("h", crewRuntimeKind, "running", own("h")), c("h", sidecarKind, "running", `"somewhere-else":{}`),
		c("other-installation", crewRuntimeKind, "running", `"instance":{}`),
	}, ",") + "]"
	p := choiceProvider(t, visibleBridge, containers, false)
	p.cfg.CrewNetworkAll, p.cfg.CrewNetworkSource = true, "why"
	got, err := p.CrewNetworkReport(t.Context(), []provider.CrewRef{{ID: "a", Slug: "a"}, {ID: "b", Slug: "b"}, {ID: "c", Slug: "c"}, {ID: "d", Slug: "d"}, {ID: "e", Slug: "e"}, {ID: "f", Slug: "f"}, {ID: "g", Slug: "g"}, {ID: "h", Slug: "h"}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.All || got.Source != "why" || got.Unavailable != "" || len(got.Crews) != 8 {
		t.Fatalf("report %+v", got)
	}
	for i, want := range []provider.CrewNetworkPlace{provider.CrewNetworkOwn, provider.CrewNetworkMixed, provider.CrewNetworkMixed, "", provider.CrewNetworkShared, provider.CrewNetworkUnknown, provider.CrewNetworkOwnAndUnknown, provider.CrewNetworkOwnAndUnknown} {
		if s := got.Crews[i]; s.Network != want || s.Running != (want != "") || !s.Wanted {
			t.Errorf("crew %s: %+v, want %q", s.Crew.ID, s, want)
		}
	}
	runningInContainer = func() bool { return true }
	if got, err = p.CrewNetworkReport(t.Context(), nil); err != nil || got.Unavailable == "" {
		t.Errorf("an unsupported deployment is not reported: %+v, %v", got, err)
	}
}
