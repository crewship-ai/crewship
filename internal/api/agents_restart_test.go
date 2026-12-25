package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// The live integration test pulls Alpine from the registry when the daemon
// lacks the fixture. The Unix socket test below runs even without a registry.
func TestRestartCrewAgents_RealDocker(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-Docker restart test in short mode")
	}
	testRestartCrewAgents(t, true)
}

// Exercise the same handler, provider, naming and removal path even when
// the machine has no Docker daemon. Serve the engine API over a Unix socket.
func TestRestartCrewAgents_OfflineDocker(t *testing.T) {
	var mu sync.Mutex
	var name string
	var cfg container.Config
	var started, stopped, removed bool
	const id = "restart-fixture"
	socket := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.Header().Set("Api-Version", "1.48")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(path, "/version"):
			_, _ = w.Write([]byte(`{"ApiVersion":"1.48","Components":[{"Name":"Engine"}]}`))
		case strings.HasSuffix(path, "/info"):
			_, _ = w.Write([]byte(`{}`))
		case r.Method == "GET" && strings.HasSuffix(path, "/images/alpine:3/json"):
			_, _ = w.Write([]byte(`{"Id":"alpine-fixture"}`))
		case name == "" && r.Method == "GET" && strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/json"):
			// A containerized test runner may inspect itself during provider setup.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no server container"}`))
		case r.Method == "POST" && strings.HasSuffix(path, "/containers/create"):
			name = r.URL.Query().Get("name")
			if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
		case r.Method == "POST" && strings.HasSuffix(path, "/containers/"+id+"/start"):
			started = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && (strings.HasSuffix(path, "/containers/"+name+"/json") || strings.HasSuffix(path, "/containers/"+id+"/json")) && started && !removed:
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "/" + name, "Config": cfg, "State": map[string]any{"Running": true, "Status": "running"}})
		case r.Method == "POST" && strings.HasSuffix(path, "/containers/"+id+"/stop") && started:
			stopped = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "DELETE" && strings.HasSuffix(path, "/containers/"+id) && stopped && !removed:
			if r.URL.Query().Get("force") != "" || r.URL.Query().Get("v") != "" {
				t.Error("unexpected forced or volume removal")
			}
			removed = true
			w.WriteHeader(http.StatusNoContent)
		case removed && strings.HasSuffix(path, "/containers/"+id+"/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"container removed"}`))
		default:
			t.Errorf("unexpected engine call %s %s", r.Method, path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Setenv("DOCKER_HOST", "unix://"+socket)
	for _, key := range []string{"DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "DOCKER_API_VERSION"} {
		t.Setenv(key, "")
	}
	testRestartCrewAgents(t, false)
	mu.Lock()
	defer mu.Unlock()
	if !started || !stopped || !removed {
		t.Fatalf("started=%t stopped=%t removed=%t", started, stopped, removed)
	}
}

func testRestartCrewAgents(t *testing.T, live bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		if live {
			t.Skipf("docker client unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	if _, err := docker.Ping(ctx, client.PingOptions{}); err != nil {
		if live {
			t.Skipf("docker daemon not reachable: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := docker.ImageInspect(ctx, "alpine:3"); err != nil {
		if !live || !cerrdefs.IsNotFound(err) {
			t.Fatal(err)
		}
		pull, pullErr := docker.ImagePull(ctx, "alpine:3", client.ImagePullOptions{})
		if pullErr != nil {
			t.Skipf("cannot pull alpine: %v", pullErr)
		}
		if pullErr = pull.Wait(ctx); pullErr != nil {
			t.Skipf("cannot pull alpine: %v", pullErr)
		}
	}

	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// Only the runtime restarter needs a daemon. Do not start background GC.
	h := NewProvisioningHandler(db, logger, nil, nil, nil, nil, "", nil)
	t.Cleanup(h.Stop)
	t.Setenv("CREWSHIP_STRANDED_CREWS", "report")
	runtime, err := dockerprovider.New(ctx, dockerprovider.Config{InstanceID: "restart-test", ContainerPrefix: "crewship"}, logger)
	if err != nil {
		t.Fatalf("create runtime provider: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return nil })
	h.runtimeRestarter = runtime

	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)

	// Use a unique slug per run so parallel CI doesn't collide on the
	// container name. crewship-team-{slug} is the canonical pattern.
	slug := "restart-test-" + time.Now().Format("150405")
	crewID := "crew-restart-1"
	if _, err := db.Exec(
		`INSERT INTO crews (id, workspace_id, name, slug, devcontainer_config, cached_image)
		 VALUES (?, ?, 'Restartable', ?, ?, 'alpine:3')`,
		crewID, wsID, slug, `{"image":"alpine:3"}`,
	); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
	// Two agents in this crew so the response counter is non-trivial.
	for _, agentID := range []string{"agent-r1", "agent-r2"} {
		if _, err := db.Exec(
			`INSERT INTO agents (id, workspace_id, crew_id, name, slug, system_prompt_legacy, agent_role)
			 VALUES (?, ?, ?, ?, ?, '', 'AGENT')`,
			agentID, wsID, crewID, agentID, agentID,
		); err != nil {
			t.Fatalf("seed agent %s: %v", agentID, err)
		}
	}

	// Mirror the provider's real naming: <prefix>-team-<slug>-<crewID>.
	containerName := "crewship-team-" + slug + "-" + crewID
	createResp, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: "alpine:3",
			Cmd:   []string{"sleep", "60"},
			Labels: map[string]string{
				resourcelifecycle.InstanceLabel: "restart-test",
				"crewship.crew-id":              crewID,
				"crewship.kind":                 "crew",
			},
		},
		Name: containerName,
	})
	if err != nil {
		t.Fatalf("create test container: %v", err)
	}
	createdID := createResp.ID
	removed := false
	t.Cleanup(func() {
		if removed {
			return
		}
		// Best-effort cleanup if the test fails before RestartCrewAgents
		// removed the container.
		_, _ = docker.ContainerRemove(context.Background(), createdID, client.ContainerRemoveOptions{Force: true})
	})
	if _, err := docker.ContainerStart(ctx, createdID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start test container: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/crews/{crewId}/restart-agents", h.RestartCrewAgents)

	req := httptest.NewRequest("POST", "/api/v1/crews/"+crewID+"/restart-agents", nil)
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: userID}), wsID, "OWNER"))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Restarted int `json:"restarted"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Restarted != 2 {
		t.Errorf("restarted = %d, want 2 (we seeded 2 agents)", resp.Restarted)
	}

	// The container must actually be gone — that's the whole point.
	if _, err := docker.ContainerInspect(ctx, createdID, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
		t.Fatalf("expected container %s to be gone after restart, got %v", createdID, err)
	}
	removed = true
}

// TestRestartCrewAgents_ForbiddenRole locks down the authorization gate. Roles
// below MANAGER must get 403 — destroying a live crew container is a
// privileged action even when the workspace is otherwise readable. No Docker
// needed: the role check fires before any container work.
func TestRestartCrewAgents_ForbiddenRole(t *testing.T) {
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewProvisioningHandler(db, logger, nil, nil, nil, nil, "", nil)
	t.Cleanup(h.Stop)

	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/crews/{crewId}/restart-agents", h.RestartCrewAgents)

	for _, role := range []string{"MEMBER", "VIEWER", ""} {
		t.Run("role="+role, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/api/v1/crews/whatever/restart-agents", nil)
			req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: userID}), wsID, role))
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Errorf("role %q: status = %d, want 403; body: %s", role, rr.Code, rr.Body.String())
			}
		})
	}
}

// TestRestartCrewAgents_NoDocker covers the 503 path. With a permitted role
// but a nil Docker client (e.g. server started without container runtime),
// the handler must return 503 — not 200, not 500. Catches regressions where
// the nil-check is reordered after the DB call.
func TestRestartCrewAgents_NoDocker(t *testing.T) {
	db := setupTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewProvisioningHandler(db, logger, nil, nil, nil /* docker */, nil /* builder */, "", nil)
	t.Cleanup(h.Stop)

	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/crews/{crewId}/restart-agents", h.RestartCrewAgents)

	req := httptest.NewRequest("POST", "/api/v1/crews/anything/restart-agents", nil)
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: userID}), wsID, "OWNER"))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body: %s", rr.Code, rr.Body.String())
	}
}
