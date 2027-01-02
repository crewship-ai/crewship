package docker

// Coverage tests for sidecar.go — the per-crew service (Redis/Postgres/
// etc.) lifecycle. No real Docker daemon: every test wires the Provider
// to an httptest server that fakes the slice of the Docker REST API the
// code under test touches (same approach as fakeapi_test.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// newCovProvider wires a Provider to an httptest fake docker daemon with
// a silent logger and a digest resolver that fails fast (no real network:
// all image refs used by these tests point at 127.0.0.1, so registry
// HEADs are instant connection-refused or served by the same fake).
func newCovProvider(t *testing.T, cfg Config, handler http.HandlerFunc) *Provider {
	t.Helper()

	srv := httptest.NewServer(handler)
	cli, err := client.New(
		client.WithHost(srv.URL),
		client.WithAPIVersion("1.43"),
	)
	if err != nil {
		srv.Close()
		t.Fatalf("docker client: %v", err)
	}

	p := &Provider{
		client:         cli,
		cfg:            cfg,
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		digestResolver: dockerutil.NewDigestResolver(time.Hour, 2*time.Second),
		// Default the test provider to host-local-daemon semantics so volume
		// self-heal tests run their intended path regardless of the test
		// host's OS. The VM-runtime case is covered by an explicit test that
		// flips this to false.
		checkVolumeMountpoint: true,
	}
	t.Cleanup(func() {
		_ = cli.Close()
		srv.Close()
	})
	return p
}

// newCovProviderTCP is newCovProvider with a tcp:// docker host. The
// SDK's hijack path (exec attach) dials the raw network named in the
// host URL, so http:// hosts break it with "unknown network http" —
// tests that exercise hijacked connections must use this variant.
func newCovProviderTCP(t *testing.T, cfg Config, handler http.HandlerFunc) *Provider {
	t.Helper()

	srv := httptest.NewServer(handler)
	cli, err := client.New(
		client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")),
		client.WithAPIVersion("1.43"),
	)
	if err != nil {
		srv.Close()
		t.Fatalf("docker client: %v", err)
	}

	p := &Provider{
		client:         cli,
		cfg:            cfg,
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		digestResolver: dockerutil.NewDigestResolver(time.Hour, 2*time.Second),
		// Default the test provider to host-local-daemon semantics so volume
		// self-heal tests run their intended path regardless of the test
		// host's OS. The VM-runtime case is covered by an explicit test that
		// flips this to false.
		checkVolumeMountpoint: true,
	}
	t.Cleanup(func() {
		_ = cli.Close()
		srv.Close()
	})
	return p
}

// covCrewID is the crew id every sidecar in this file belongs to. Sidecar
// containers and volumes are namespaced by it (#1732), so it appears in every
// expected name and in the crewship.crew-id label the lifecycle matches on.
const covCrewID = "ckalpha0001"

func covRedisSvc() provider.CrewService {
	return provider.CrewService{
		Name:    "redis",
		Image:   "redis:7",
		Command: []string{"redis-server", "--appendonly", "yes"},
		Env:     map[string]string{"B": "2", "A": "1"},
		Ports:   []string{"6379", "5432/tcp"},
		Volumes: []provider.CrewServiceVolume{{Name: "data", Mount: "/data"}},
	}
}

func TestReadToDiscard_DrainsAll(t *testing.T) {
	t.Parallel()
	n, err := readToDiscard(strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("readToDiscard: %v", err)
	}
	if n != 5 {
		t.Errorf("n = %d, want 5", n)
	}
}

func TestVolumeListOptions_NoFilters(t *testing.T) {
	t.Parallel()
	opts := volumeListOptions()
	if len(opts.Filters) != 0 {
		t.Errorf("expected no filters, got %d", len(opts.Filters))
	}
}

func TestSidecarContainerName(t *testing.T) {
	t.Parallel()
	p := &Provider{cfg: Config{}}
	if got := p.sidecarContainerName(covCrewID, "alpha", "redis"); got != "crewship-svc-alpha-"+covCrewID+"-redis" {
		t.Errorf("default prefix name = %q", got)
	}
	p.cfg.ContainerPrefix = "acme"
	if got := p.sidecarContainerName(covCrewID, "alpha", "redis"); got != "acme-svc-alpha-"+covCrewID+"-redis" {
		t.Errorf("custom prefix name = %q", got)
	}
}

func TestSidecarVolumeName(t *testing.T) {
	t.Parallel()
	p := &Provider{cfg: Config{}}
	if got := p.sidecarVolumeName(covCrewID, "alpha", "data"); got != "crewship-svc-alpha-"+covCrewID+"-vol-data" {
		t.Errorf("default prefix volume = %q", got)
	}
	p.cfg.ContainerPrefix = "acme"
	if got := p.sidecarVolumeName(covCrewID, "alpha", "data"); got != "acme-svc-alpha-"+covCrewID+"-vol-data" {
		t.Errorf("custom prefix volume = %q", got)
	}
}

func TestEnsureCrewServices_NoServicesIsNoop(t *testing.T) {
	t.Parallel()

	var calls int32
	var mu sync.Mutex
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})

	ids, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{ID: "c1", Slug: "alpha"})
	if err != nil {
		t.Fatalf("EnsureCrewServices: %v", err)
	}
	if ids != nil {
		t.Errorf("ids = %v, want nil", ids)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Errorf("expected zero docker API calls, got %d", calls)
	}
}

func TestEnsureCrewServices_RequiresSlug(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	})

	_, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
		ID:       "c1",
		Services: []provider.CrewService{covRedisSvc()},
	})
	if err == nil || !strings.Contains(err.Error(), "requires a crew slug") {
		t.Fatalf("expected slug error, got %v", err)
	}
}

func TestEnsureCrewServices_NetworkEnsureError(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{Network: "covnet"}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(r.URL.Path, "/images/"):
			_, _ = w.Write([]byte("{}\n"))
		case strings.HasSuffix(r.URL.Path, "/networks"):
			http.Error(w, `{"message":"daemon down"}`, http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	_, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
		ID: "c1", Slug: "alpha",
		Services: []provider.CrewService{covRedisSvc()},
	})
	if err == nil || !strings.Contains(err.Error(), "ensure network for services") {
		t.Fatalf("expected ensure-network error, got %v", err)
	}
}

func TestEnsureCrewServices_ReusesMatchingRunningSidecar(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	hash := computeSidecarSpecHash(&svc)

	creates := 0
	var mu sync.Mutex
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/cid-redis/json"):
			hc := &container.HostConfig{}
			applyServiceQuotas(hc)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-redis", "HostConfig": hc})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":    "cid-redis",
				"Names": []string{"/crewship-svc-alpha-ckalpha0001-redis"},
				"Image": "redis:7",
				"State": "running",
				"Labels": map[string]string{
					sidecarSpecHashLabel: hash,
				},
			}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			// The pre-#1732 sidecar migration enumerates volumes; nothing legacy here.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Volumes":[],"Warnings":null}`))
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			creates++
			http.Error(w, `{"message":"should not create"}`, http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	ids, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
		ID: covCrewID, Slug: "alpha",
		Services: []provider.CrewService{svc},
	})
	if err != nil {
		t.Fatalf("EnsureCrewServices: %v", err)
	}
	if ids["redis"] != "cid-redis" {
		t.Errorf("ids = %v, want redis=cid-redis", ids)
	}
	mu.Lock()
	defer mu.Unlock()
	if creates != 0 {
		t.Errorf("matching running sidecar must be reused, got %d creates", creates)
	}
}

func TestEnsureCrewServices_StartsStoppedMatchingSidecar(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	hash := computeSidecarSpecHash(&svc)

	var starts []string
	var mu sync.Mutex
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/cid-redis/json"):
			hc := &container.HostConfig{}
			applyServiceQuotas(hc)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-redis", "HostConfig": hc})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     "cid-redis",
				"Names":  []string{"/crewship-svc-alpha-ckalpha0001-redis"},
				"Image":  "redis:7",
				"State":  "exited",
				"Labels": map[string]string{sidecarSpecHashLabel: hash},
			}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Volumes":[],"Warnings":null}`))
		case strings.HasSuffix(r.URL.Path, "/start"):
			starts = append(starts, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	ids, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
		ID: covCrewID, Slug: "alpha",
		Services: []provider.CrewService{svc},
	})
	if err != nil {
		t.Fatalf("EnsureCrewServices: %v", err)
	}
	if ids["redis"] != "cid-redis" {
		t.Errorf("ids = %v", ids)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) != 1 || !strings.Contains(starts[0], "cid-redis") {
		t.Errorf("expected one start for cid-redis, got %v", starts)
	}
}

func TestEnsureSidecar_StartExistingError(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	hash := computeSidecarSpecHash(&svc)

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/cid-redis/json"):
			hc := &container.HostConfig{}
			applyServiceQuotas(hc)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-redis", "HostConfig": hc})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     "cid-redis",
				"Names":  []string{"/crewship-svc-alpha-ckalpha0001-redis"},
				"Image":  "redis:7",
				"State":  "exited",
				"Labels": map[string]string{sidecarSpecHashLabel: hash},
			}})
		case strings.HasSuffix(r.URL.Path, "/start"):
			http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "start existing sidecar") {
		t.Fatalf("expected start-existing error, got %v", err)
	}
}

func TestEnsureSidecar_ListError(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"down"}`, http.StatusInternalServerError)
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "list containers") {
		t.Fatalf("expected list error, got %v", err)
	}
}

// TestEnsureSidecar_RecreateOnSpecDrift pins the drift path: image matches
// but the stored spec hash differs → stop (tolerating a stop failure) +
// force-remove + recreate.
func TestEnsureSidecar_RecreateOnSpecDrift(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()

	var mu sync.Mutex
	var removed, created, started bool
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     "cid-old",
				"Names":  []string{"/crewship-svc-alpha-ckalpha0001-redis"},
				"Image":  "redis:7",
				"State":  "running",
				"Labels": map[string]string{sidecarSpecHashLabel: "stale-hash"},
			}})
		case strings.HasSuffix(path, "/stop"):
			// Stop failure must be tolerated (container may already be gone).
			http.Error(w, `{"message":"already stopped"}`, http.StatusInternalServerError)
		case r.Method == http.MethodDelete && strings.Contains(path, "/containers/cid-old"):
			removed = true
			if r.URL.Query().Get("force") != "1" {
				t.Errorf("remove should be forced, query=%v", r.URL.Query())
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodGet && strings.Contains(path, "/volumes/"):
			http.Error(w, `{"message":"no such volume"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/volumes/create"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": "v"})
		case strings.HasSuffix(path, "/containers/create"):
			created = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-new"})
		case strings.HasSuffix(path, "/start"):
			started = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	id, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err != nil {
		t.Fatalf("ensureSidecar: %v", err)
	}
	if id != "cid-new" {
		t.Errorf("id = %q, want cid-new", id)
	}
	mu.Lock()
	defer mu.Unlock()
	if !removed || !created || !started {
		t.Errorf("removed=%v created=%v started=%v, want all true", removed, created, started)
	}
}

func TestEnsureSidecar_RecreateOnImageDrift_RemoveFails(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc() // wants redis:7; existing runs redis:6
	hash := computeSidecarSpecHash(&svc)

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     "cid-old",
				"Names":  []string{"/crewship-svc-alpha-ckalpha0001-redis"},
				"Image":  "redis:6",
				"State":  "running",
				"Labels": map[string]string{sidecarSpecHashLabel: hash},
			}})
		case strings.HasSuffix(r.URL.Path, "/stop"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"device busy"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "remove sidecar") {
		t.Fatalf("expected remove error, got %v", err)
	}
}

// TestEnsureSidecar_CreateBody drives the full create path (no existing
// container) and asserts the exact docker create request: name, image,
// env, command, exposed ports, labels (incl. spec hash), healthcheck,
// hardening (no-new-privileges + pids limit), volume mounts and the
// network alias.
func TestEnsureSidecar_CreateBody(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	// A UDP port must survive as-is: the old TrimSuffix+"/tcp" normalization
	// mangled "53/udp" into the malformed key "53/udp/tcp".
	svc.Ports = append(svc.Ports, "53/udp")
	svc.Healthcheck = &provider.CrewServiceHealthcheck{
		Test:        []string{"CMD", "redis-cli", "ping"},
		Interval:    2 * time.Second,
		Timeout:     time.Second,
		Retries:     3,
		StartPeriod: 5 * time.Second,
	}
	wantHash := computeSidecarSpecHash(&svc)

	var mu sync.Mutex
	var createReq container.CreateRequest
	var createRawNetworking struct {
		NetworkingConfig struct {
			EndpointsConfig map[string]struct {
				Aliases []string
			}
		}
	}
	var createName string
	var volumeCreates []string
	p := newCovProvider(t, Config{Network: "covnet"}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodGet && strings.Contains(path, "/volumes/"):
			http.Error(w, `{"message":"no such volume"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/volumes/create"):
			var vreq struct{ Name string }
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &vreq)
			volumeCreates = append(volumeCreates, vreq.Name)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": vreq.Name})
		case strings.HasSuffix(path, "/containers/create"):
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &createReq)
			_ = json.Unmarshal(body, &createRawNetworking)
			createName = r.URL.Query().Get("name")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-new"})
		case strings.HasSuffix(path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	id, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err != nil {
		t.Fatalf("ensureSidecar: %v", err)
	}
	if id != "cid-new" {
		t.Errorf("id = %q", id)
	}

	mu.Lock()
	defer mu.Unlock()

	if createName != "crewship-svc-alpha-ckalpha0001-redis" {
		t.Errorf("create name = %q", createName)
	}
	cfg := createReq.Config
	if cfg == nil {
		t.Fatal("no Config captured")
	}
	if cfg.Image != "redis:7" {
		t.Errorf("image = %q", cfg.Image)
	}
	envSet := map[string]bool{}
	for _, e := range cfg.Env {
		envSet[e] = true
	}
	if !envSet["A=1"] || !envSet["B=2"] {
		t.Errorf("env = %v, want A=1 and B=2", cfg.Env)
	}
	if strings.Join(cfg.Cmd, " ") != "redis-server --appendonly yes" {
		t.Errorf("cmd = %v", cfg.Cmd)
	}
	if _, ok := cfg.ExposedPorts[network.MustParsePort("6379/tcp")]; !ok {
		t.Errorf("exposed ports missing 6379/tcp: %v", cfg.ExposedPorts)
	}
	if _, ok := cfg.ExposedPorts[network.MustParsePort("5432/tcp")]; !ok {
		t.Errorf("exposed ports missing 5432/tcp: %v", cfg.ExposedPorts)
	}
	if _, ok := cfg.ExposedPorts[network.MustParsePort("53/udp")]; !ok {
		t.Errorf("exposed ports missing 53/udp: %v", cfg.ExposedPorts)
	}
	if len(cfg.ExposedPorts) != 3 {
		t.Errorf("exposed ports = %v, want exactly 6379/tcp, 5432/tcp, 53/udp", cfg.ExposedPorts)
	}
	wantLabels := map[string]string{
		"managed-by":         "crewship",
		"crewship.crew-id":   covCrewID,
		"crewship.crew":      "alpha",
		"crewship.kind":      "sidecar",
		"crewship.svc":       "redis",
		sidecarSpecHashLabel: wantHash,
	}
	for k, v := range wantLabels {
		if cfg.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, cfg.Labels[k], v)
		}
	}
	if cfg.Healthcheck == nil {
		t.Fatal("healthcheck not propagated")
	}
	if strings.Join(cfg.Healthcheck.Test, " ") != "CMD redis-cli ping" {
		t.Errorf("healthcheck test = %v", cfg.Healthcheck.Test)
	}
	if cfg.Healthcheck.Interval != 2*time.Second || cfg.Healthcheck.Retries != 3 {
		t.Errorf("healthcheck interval/retries = %v/%d", cfg.Healthcheck.Interval, cfg.Healthcheck.Retries)
	}

	hc := createReq.HostConfig
	if hc == nil {
		t.Fatal("no HostConfig captured")
	}
	if len(hc.SecurityOpt) != 1 || hc.SecurityOpt[0] != "no-new-privileges:true" {
		t.Errorf("SecurityOpt = %v", hc.SecurityOpt)
	}
	if hc.Resources.PidsLimit == nil || *hc.Resources.PidsLimit != 512 {
		t.Errorf("PidsLimit = %v, want 512", hc.Resources.PidsLimit)
	}
	if hc.RestartPolicy.Name != container.RestartPolicyOnFailure || hc.RestartPolicy.MaximumRetryCount != 3 {
		t.Errorf("RestartPolicy = %+v", hc.RestartPolicy)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0].Source != "crewship-svc-alpha-ckalpha0001-vol-data" || hc.Mounts[0].Target != "/data" {
		t.Errorf("Mounts = %+v", hc.Mounts)
	}

	ep, ok := createRawNetworking.NetworkingConfig.EndpointsConfig["covnet"]
	if !ok {
		t.Fatalf("networking config missing covnet endpoint: %+v", createRawNetworking)
	}
	if len(ep.Aliases) != 1 || ep.Aliases[0] != "redis" {
		t.Errorf("aliases = %v, want [redis]", ep.Aliases)
	}

	if len(volumeCreates) != 1 || volumeCreates[0] != "crewship-svc-alpha-ckalpha0001-vol-data" {
		t.Errorf("volume creates = %v", volumeCreates)
	}
}

func TestEnsureSidecar_CreateError(t *testing.T) {
	t.Parallel()

	svc := provider.CrewService{Name: "redis", Image: "redis:7"}
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			_, _ = w.Write([]byte("{}"))
		case strings.HasSuffix(path, "/containers/create"):
			http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "create sidecar") {
		t.Fatalf("expected create error, got %v", err)
	}
}

func TestEnsureSidecar_StartError(t *testing.T) {
	t.Parallel()

	svc := provider.CrewService{Name: "redis", Image: "redis:7"}
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			_, _ = w.Write([]byte("{}"))
		case strings.HasSuffix(path, "/containers/create"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-new"})
		case strings.HasSuffix(path, "/start"):
			http.Error(w, `{"message":"oci runtime error"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "start sidecar") {
		t.Fatalf("expected start error, got %v", err)
	}
}

func TestEnsureSidecar_VolumeEnsureError(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodGet && strings.Contains(path, "/volumes/"):
			http.Error(w, `{"message":"no such volume"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/volumes/create"):
			http.Error(w, `{"message":"disk full"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), `ensure volume "data"`) {
		t.Fatalf("expected ensure-volume error, got %v", err)
	}
}

func TestPullSidecarImage_LocalIDAndRegistryReferences(t *testing.T) {
	t.Parallel()
	id := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name      string
		ref       string
		missing   bool
		wantPulls int32
	}{
		{"local ID", id, false, 0},
		{"missing local ID", id, true, 0},
		{"mutable tag", "redis:7", false, 1},
		{"registry digest", "redis@" + id, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pulls atomic.Int32
			p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/json"):
					if tc.missing {
						w.WriteHeader(http.StatusNotFound)
						_ = json.NewEncoder(w).Encode(map[string]string{"message": "no such image"})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
				case strings.HasSuffix(r.URL.Path, "/images/create"):
					pulls.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "pulled"})
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			err := p.pullSidecarImage(context.Background(), tc.ref)
			if tc.missing {
				if !errors.Is(err, ErrCachedImageMissing) || !strings.Contains(err.Error(), id) {
					t.Fatalf("missing local service image: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := pulls.Load(); got != tc.wantPulls {
				t.Fatalf("got %d registry pulls, want %d", got, tc.wantPulls)
			}
		})
	}
}

func TestPullSidecarImage_LocalCopyFallbackOnPullError(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:local"})
		case strings.HasSuffix(path, "/images/create"):
			http.Error(w, `{"message":"registry unreachable"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	if err := p.pullSidecarImage(context.Background(), "redis:7"); err != nil {
		t.Fatalf("expected nil (local copy fallback), got %v", err)
	}
}

func TestPullSidecarImage_ErrorWhenNoLocalCopy(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			http.Error(w, `{"message":"registry unreachable"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	err := p.pullSidecarImage(context.Background(), "redis:7")
	if err == nil || !strings.Contains(err.Error(), "pull redis:7") {
		t.Fatalf("expected pull error, got %v", err)
	}
}

func TestPullSidecarImage_SuccessDrainsStream(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			_, _ = w.Write([]byte(`{"status":"Pulling from redis"}` + "\n"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	if err := p.pullSidecarImage(context.Background(), "redis:7"); err != nil {
		t.Fatalf("pullSidecarImage: %v", err)
	}
}

func TestWaitSidecarHealthy_TimeoutBeforeFirstTick(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no inspect should happen before the first 1s tick")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err := p.waitSidecarHealthy(ctx, "cid")
	if err == nil || !strings.Contains(err.Error(), "timeout waiting for healthy") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

// TestWaitSidecarHealthy_TransientStatesThenRunning walks the poll loop
// through every "keep polling" branch: inspect error → nil State →
// running-but-no-health... wait, that returns. Sequence is:
// tick 1: inspect 500 (transient, continue)
// tick 2: State null (continue)
// tick 3: running with no healthcheck → ready (return nil)
func TestWaitSidecarHealthy_TransientStatesThenRunning(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	call := 0
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		call++
		n := call
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			http.Error(w, `{"message":"transient"}`, http.StatusInternalServerError)
		case 2:
			_, _ = w.Write([]byte(`{"Id":"cid","State":null}`))
		default:
			_, _ = w.Write([]byte(`{"Id":"cid","State":{"Running":true}}`))
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.waitSidecarHealthy(ctx, "cid"); err != nil {
		t.Fatalf("waitSidecarHealthy: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if call != 3 {
		t.Errorf("expected 3 inspect calls, got %d", call)
	}
}

func TestWaitSidecarHealthy_NotRunningNoHealthKeepsPolling(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	call := 0
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		call++
		n := call
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Created but not yet running, no healthcheck → keep polling.
			_, _ = w.Write([]byte(`{"Id":"cid","State":{"Running":false}}`))
			return
		}
		_, _ = w.Write([]byte(`{"Id":"cid","State":{"Running":true,"Health":{"Status":"healthy"}}}`))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.waitSidecarHealthy(ctx, "cid"); err != nil {
		t.Fatalf("waitSidecarHealthy: %v", err)
	}
}

// TestEnsureCrewServices_HealthcheckGate covers the post-start health
// gate: a service that declares a healthcheck blocks EnsureCrewServices
// until docker reports healthy / unhealthy.
func TestEnsureCrewServices_HealthcheckGate(t *testing.T) {
	t.Parallel()

	mkSvc := func() provider.CrewService {
		svc := covRedisSvc()
		svc.Healthcheck = &provider.CrewServiceHealthcheck{Test: []string{"CMD", "redis-cli", "ping"}, Retries: 1}
		return svc
	}

	mkHandler := func(healthStatus string) http.HandlerFunc {
		svc := mkSvc()
		hash := computeSidecarSpecHash(&svc)
		return func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			switch {
			case strings.HasSuffix(path, "/images/create"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}\n"))
			case strings.Contains(path, "/images/"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Id":"redis-image"}`))
			case strings.HasSuffix(path, "/containers/json"):
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"Id":     "cid-redis",
					"Names":  []string{"/crewship-svc-alpha-ckalpha0001-redis"},
					"Image":  "redis:7",
					"State":  "running",
					"Labels": map[string]string{sidecarSpecHashLabel: hash},
				}})
			case r.Method == http.MethodGet && strings.HasSuffix(path, "/volumes"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Volumes":[],"Warnings":null}`))
			case strings.Contains(path, "/containers/cid-redis/json"):
				w.Header().Set("Content-Type", "application/json")
				hc := &container.HostConfig{}
				applyServiceQuotas(hc)
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-redis", "HostConfig": hc, "State": map[string]any{"Running": true, "Health": map[string]string{"Status": healthStatus}}})
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}
	}

	t.Run("healthy passes", func(t *testing.T) {
		t.Parallel()
		p := newCovProvider(t, Config{}, mkHandler("healthy"))
		ids, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
			ID: covCrewID, Slug: "alpha", Services: []provider.CrewService{mkSvc()},
		})
		if err != nil {
			t.Fatalf("EnsureCrewServices: %v", err)
		}
		if ids["redis"] != "cid-redis" {
			t.Errorf("ids = %v", ids)
		}
	})

	t.Run("unhealthy fails loudly", func(t *testing.T) {
		t.Parallel()
		p := newCovProvider(t, Config{}, mkHandler("unhealthy"))
		_, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
			ID: covCrewID, Slug: "alpha", Services: []provider.CrewService{mkSvc()},
		})
		if err == nil || !strings.Contains(err.Error(), `sidecar "redis" not healthy`) {
			t.Fatalf("expected not-healthy error, got %v", err)
		}
		if !strings.Contains(err.Error(), "sidecar reported unhealthy") {
			t.Errorf("error should carry the unhealthy cause: %v", err)
		}
	})
}

func TestEnsureCrewServices_SidecarErrorIsNamed(t *testing.T) {
	t.Parallel()

	// The daemon answers the container list (so the pre-#1732 migration sweep
	// finds nothing to do) and then fails everything else, which is what puts
	// the failure inside a specific sidecar's ensure.
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		http.Error(w, `{"message":"down"}`, http.StatusInternalServerError)
	})

	_, err := p.EnsureCrewServices(context.Background(), provider.CrewConfig{
		ID: covCrewID, Slug: "alpha",
		Services: []provider.CrewService{{Name: "pg", Image: "postgres:16"}},
	})
	if err == nil || !strings.Contains(err.Error(), `sidecar "pg"`) {
		t.Fatalf("expected error naming the sidecar, got %v", err)
	}
}

func covServiceListJSON() []map[string]any {
	return []map[string]any{
		{"Id": "c1", "State": "running", "Labels": map[string]string{"crewship.crew-id": covCrewID, "crewship.crew": "alpha", "crewship.kind": "sidecar"}},
		{"Id": "c2", "State": "exited", "Labels": map[string]string{"crewship.crew-id": covCrewID, "crewship.crew": "alpha", "crewship.kind": "sidecar"}},
		{"Id": "c3", "State": "running", "Labels": map[string]string{"crewship.crew-id": "ckbeta00002", "crewship.crew": "beta", "crewship.kind": "sidecar"}},
		{"Id": "c4", "State": "running", "Labels": map[string]string{"crewship.crew-id": covCrewID, "crewship.crew": "alpha", "crewship.kind": "runtime"}},
		// Same SLUG as alpha, different workspace: identical crewship.crew,
		// different crewship.crew-id. Selecting on the slug swept this one too
		// — that is #1732, and it must never match here again.
		{"Id": "c5", "State": "running", "Labels": map[string]string{"crewship.crew-id": "ckotherws0003", "crewship.crew": "alpha", "crewship.kind": "sidecar"}},
	}
}

func TestStopCrewServices_StopsOnlyRunningCrewSidecars(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var stopped []string
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(covServiceListJSON())
		case strings.HasSuffix(r.URL.Path, "/stop"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/stop"), "/")
			stopped = append(stopped, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})

	if err := p.StopCrewServices(context.Background(), covCrewID, "alpha"); err != nil {
		t.Fatalf("StopCrewServices: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stopped) != 1 || stopped[0] != "c1" {
		t.Errorf("stopped = %v, want only c1 (running alpha sidecar)", stopped)
	}
}

func TestStopCrewServices_AggregatesFailures(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(covServiceListJSON())
		case strings.HasSuffix(r.URL.Path, "/stop"):
			http.Error(w, `{"message":"cannot stop"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	err := p.StopCrewServices(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), `stop 1 sidecar(s) for crew "alpha"`) {
		t.Fatalf("expected aggregated stop error, got %v", err)
	}
}

func TestStopCrewServices_ListError(t *testing.T) {
	t.Parallel()
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"down"}`, http.StatusInternalServerError)
	})
	err := p.StopCrewServices(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), "list containers") {
		t.Fatalf("expected list error, got %v", err)
	}
}

func TestRemoveCrewServices_RemovesAllCrewSidecarsRegardlessOfState(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var removed []string
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(covServiceListJSON())
		case r.Method == http.MethodDelete:
			parts := strings.Split(r.URL.Path, "/")
			removed = append(removed, parts[len(parts)-1])
			if r.URL.Query().Get("force") != "1" {
				t.Errorf("remove should be forced")
			}
			if r.URL.Query().Get("v") == "1" {
				t.Errorf("remove must NOT delete volumes")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})

	if err := p.RemoveCrewServices(context.Background(), covCrewID, "alpha"); err != nil {
		t.Fatalf("RemoveCrewServices: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]bool{"c1": true, "c2": true}
	if len(removed) != 2 || !want[removed[0]] || !want[removed[1]] {
		t.Errorf("removed = %v, want c1+c2", removed)
	}
}

func TestRemoveCrewServices_AggregatesFailures(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(covServiceListJSON())
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"busy"}`, http.StatusConflict)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	err := p.RemoveCrewServices(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), `remove 2 sidecar(s) for crew "alpha"`) {
		t.Fatalf("expected aggregated remove error, got %v", err)
	}
}

func TestRemoveCrewServices_ListError(t *testing.T) {
	t.Parallel()
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"down"}`, http.StatusInternalServerError)
	})
	err := p.RemoveCrewServices(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), "list containers") {
		t.Fatalf("expected list error, got %v", err)
	}
}

func TestRemoveCrewServiceVolumes_RemovesOnlyCrewPrefixedVolumes(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var removed []string
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			// A null entry (vol == nil guard); another crew's labelled volume;
			// an unlabelled volume; and — the #1732 case — a volume whose NAME
			// starts with alpha's own but which another crew owns.
			_, _ = w.Write([]byte(`{"Volumes":[` +
				`null,` +
				`{"Name":"crewship-svc-alpha-ckalpha0001-vol-data","Labels":{"crewship.crew-id":"ckalpha0001","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"crewship-svc-beta-ckbeta00002-vol-data","Labels":{"crewship.crew-id":"ckbeta00002","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"crewship-svc-alpha-ckalpha0001-vol-data-extra","Labels":{"crewship.crew-id":"ckother00003","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"unrelated"}` +
				`],"Warnings":null}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/volumes/"):
			parts := strings.Split(r.URL.Path, "/")
			removed = append(removed, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})

	if err := p.RemoveCrewServiceVolumes(context.Background(), covCrewID, "alpha"); err != nil {
		t.Fatalf("RemoveCrewServiceVolumes: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 1 || removed[0] != "crewship-svc-alpha-ckalpha0001-vol-data" {
		t.Errorf("removed = %v, want only the volume labelled crewship.crew-id=%s — a volume whose "+
			"NAME extends it belongs to whoever its label says (#1732)", removed, covCrewID)
	}
}

func TestRemoveCrewServiceVolumes_AggregatesFailures(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Volumes":[{"Name":"crewship-svc-alpha-ckalpha0001-vol-data",` +
				`"Labels":{"crewship.crew-id":"ckalpha0001","crewship.kind":"sidecar-volume"}}],"Warnings":null}`))
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"in use"}`, http.StatusConflict)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	err := p.RemoveCrewServiceVolumes(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), `remove 1 sidecar volume(s) for crew "alpha"`) {
		t.Fatalf("expected aggregated volume error, got %v", err)
	}
}

func TestRemoveCrewServiceVolumes_ListError(t *testing.T) {
	t.Parallel()
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"down"}`, http.StatusInternalServerError)
	})
	err := p.RemoveCrewServiceVolumes(context.Background(), covCrewID, "alpha")
	if err == nil || !strings.Contains(err.Error(), "list volumes") {
		t.Fatalf("expected list error, got %v", err)
	}
}

// Ownership is the label, not the name. Two volumes here are named exactly as
// this crew's would be under one prefix or the other; only the one whose
// crewship.crew-id label says so may be removed. Before #1732 the sweep was a
// strings.HasPrefix over the name, so a same-slug crew in another workspace
// (and any crew whose slug extended this one) lost its data directory.
func TestRemoveCrewServiceVolumes_SelectsByLabelNotName(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var removed []string
	p := newCovProvider(t, Config{ContainerPrefix: "acme"}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Volumes":[` +
				`{"Name":"acme-svc-alpha-ckalpha0001-vol-pg","Labels":{"crewship.crew-id":"ckalpha0001","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"crewship-svc-alpha-ckalpha0001-vol-pg","Labels":{"crewship.crew-id":"ckother00003","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"acme-svc-alpha-vol-pg"}` +
				`],"Warnings":null}`))
		case r.Method == http.MethodDelete:
			parts := strings.Split(r.URL.Path, "/")
			removed = append(removed, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	if err := p.RemoveCrewServiceVolumes(context.Background(), covCrewID, "alpha"); err != nil {
		t.Fatalf("RemoveCrewServiceVolumes: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 1 || removed[0] != "acme-svc-alpha-ckalpha0001-vol-pg" {
		t.Errorf("removed = %v, want only the volume this crew's label claims", removed)
	}
}

// An empty crew id must sweep NOTHING. A caller that could not resolve the crew
// has no business removing volumes, and a match that treated "" as a wildcard
// would empty the daemon.
func TestRemoveCrewServiceVolumes_EmptyCrewIDRemovesNothing(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var removed []string
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Volumes":[` +
				`{"Name":"crewship-svc-alpha-ckalpha0001-vol-data","Labels":{"crewship.crew-id":"ckalpha0001","crewship.kind":"sidecar-volume"}},` +
				`{"Name":"legacy-unlabelled"}` +
				`],"Warnings":null}`))
		case r.Method == http.MethodDelete:
			parts := strings.Split(r.URL.Path, "/")
			removed = append(removed, parts[len(parts)-1])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	if err := p.RemoveCrewServiceVolumes(context.Background(), "", "alpha"); err != nil {
		t.Fatalf("RemoveCrewServiceVolumes: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removed) != 0 {
		t.Errorf("removed = %v with no crew id — an unresolved crew must match nothing", removed)
	}
}

func TestComputeSidecarSpecHash_VolumeSortOrderIsCanonical(t *testing.T) {
	t.Parallel()

	// Same volumes, different author ordering — including a name tie
	// broken by mount path — must hash identically.
	a := provider.CrewService{
		Name: "pg", Image: "postgres:16",
		Volumes: []provider.CrewServiceVolume{
			{Name: "data", Mount: "/var/lib/b"},
			{Name: "data", Mount: "/var/lib/a"},
			{Name: "aux", Mount: "/aux"},
		},
	}
	b := provider.CrewService{
		Name: "pg", Image: "postgres:16",
		Volumes: []provider.CrewServiceVolume{
			{Name: "aux", Mount: "/aux"},
			{Name: "data", Mount: "/var/lib/a"},
			{Name: "data", Mount: "/var/lib/b"},
		},
	}
	if computeSidecarSpecHash(&a) != computeSidecarSpecHash(&b) {
		t.Error("volume ordering must not change the spec hash")
	}

	c := provider.CrewService{
		Name: "pg", Image: "postgres:16",
		Volumes: []provider.CrewServiceVolume{
			{Name: "data", Mount: "/var/lib/a"},
			{Name: "data", Mount: "/elsewhere"},
			{Name: "aux", Mount: "/aux"},
		},
	}
	if computeSidecarSpecHash(&a) == computeSidecarSpecHash(&c) {
		t.Error("changing a volume mount must change the spec hash")
	}
}

func TestEnsureSidecar_IgnoresUnrelatedContainers(t *testing.T) {
	t.Parallel()

	svc := covRedisSvc()
	hash := computeSidecarSpecHash(&svc)
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/cid-redis/json"):
			hc := &container.HostConfig{}
			applyServiceQuotas(hc)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid-redis", "HostConfig": hc})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "other", "Names": []string{"/some-other-container"}, "Image": "nginx", "State": "running"},
				{"Id": "cid-redis", "Names": []string{"/crewship-svc-alpha-ckalpha0001-redis"}, "Image": "redis:7",
					"State": "running", "Labels": map[string]string{sidecarSpecHashLabel: hash}},
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})

	id, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err != nil {
		t.Fatalf("ensureSidecar: %v", err)
	}
	if id != "cid-redis" {
		t.Errorf("id = %q, want cid-redis (skip non-matching names)", id)
	}
}

func TestEnsureSidecar_PullErrorPropagates(t *testing.T) {
	t.Parallel()

	svc := provider.CrewService{Name: "redis", Image: "redis:7"}
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			http.Error(w, `{"message":"registry down"}`, http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	_, err := p.ensureSidecar(context.Background(), covCrewID, "alpha", p.crewNetworkFor(covCrewID, "alpha"), netip.Addr{}, &svc)
	if err == nil || !strings.Contains(err.Error(), "pull redis:7") {
		t.Fatalf("expected pull error from create path, got %v", err)
	}
}

func TestPullSidecarImage_DrainError(t *testing.T) {
	t.Parallel()

	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
		case strings.HasSuffix(path, "/images/create"):
			// Truncated stream: lie about Content-Length so draining the
			// pull reader hits unexpected EOF.
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	err := p.pullSidecarImage(context.Background(), "redis:7")
	if err == nil || !strings.Contains(err.Error(), "drain pull redis:7") {
		t.Fatalf("expected drain error, got %v", err)
	}
}

func TestStopCrewService_OnlyStopsExactOwnedService(t *testing.T) {
	var stopped []string
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_, _ = io.WriteString(w, `[{"Id":"owned","State":"running","Labels":{"crewship.crew-id":"crew-a","crewship.kind":"sidecar","crewship.svc":"redis"}},{"Id":"sibling","State":"running","Labels":{"crewship.crew-id":"crew-b","crewship.kind":"sidecar","crewship.svc":"redis"}},{"Id":"other-service","State":"running","Labels":{"crewship.crew-id":"crew-a","crewship.kind":"sidecar","crewship.svc":"postgres"}}]`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/update") {
			var body struct{ RestartPolicy container.RestartPolicy }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RestartPolicy.Name != container.RestartPolicyDisabled {
				t.Fatal("missing durable stop policy")
			}
			if !strings.Contains(r.URL.Path, "/owned/") {
				t.Fatal("foreign service restart updated")
			}
			_, _ = io.WriteString(w, `{}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/stop") {
			stopped = append(stopped, r.URL.Path)
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(404)
	})
	if err := p.StopCrewService(context.Background(), "crew-a", "same-slug", "redis"); err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 || !strings.Contains(stopped[0], "/owned/") {
		t.Fatalf("foreign service stopped: %v", stopped)
	}
}

// A failed pull with a local copy ends well, so only the log says anything: it
// names the service's image and the kind of failure, not the registry's answer.
func TestServiceLogsDoNotRepeatTheRuntimesAnswer(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	p := newCovProvider(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/create") {
			http.Error(w, `{"message":"unauthorized: token MARK-VALUE"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:local"})
	})
	p.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if err := p.pullSidecarImage(context.Background(), "redis:7"); err != nil {
		t.Fatalf("the local copy was not used: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "using local copy") || !strings.Contains(got, "image=redis:7") || !strings.Contains(got, "kind=denied") || strings.Contains(got, "MARK-") {
		t.Fatalf("log: %s", got)
	}
}
