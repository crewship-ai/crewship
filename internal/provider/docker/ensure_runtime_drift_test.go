package docker

// Image-drift regression for EnsureCrewRuntime.
//
// Before this fix, EnsureCrewRuntime found the running team container
// by name, checked its mounts, and — if everything looked OK — short-
// circuited with `return c.ID, nil`. It never compared the running
// image to the image the manifest now wants. The fallout in the field
// was that a `crewship crew provision <slug>` rebuild produced a fresh
// image tag, but the old container kept running with the OLD code; the
// operator's only workaround was `docker rm -f crewship-<n>-team-<slug>`.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/moby/moby/client"
)

// driftCallLog records the verbs+IDs the fake daemon sees, in order.
// The drift test only needs to know whether a remove happened on the
// stale container ID before a create happened; finer-grained matching
// (timeouts, force flags) is left to the integration tier.
type driftCallLog struct {
	mu    sync.Mutex
	calls []string
}

func (d *driftCallLog) add(s string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, s)
}

func (d *driftCallLog) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := make([]string, len(d.calls))
	copy(cp, d.calls)
	return cp
}

// newDriftFixture stands up a fake daemon that pretends one team
// container already exists under `containerName`, running image
// `runningImage`. A changed image must wait until it is confirmed stopped.
func newDriftFixture(t *testing.T, containerName, runningImage string) (*Provider, *driftCallLog) {
	return newDriftFixtureState(t, containerName, runningImage, map[string]any{"Status": "running", "Running": true})
}

func newDriftFixtureState(t *testing.T, containerName, runningImage string, state map[string]any) (*Provider, *driftCallLog) {
	t.Helper()
	calls := &driftCallLog{}
	p := &Provider{
		cfg: Config{
			RuntimeImage:      "default/runtime:latest",
			Network:           "crewship-test-net",
			OutputBasePath:    t.TempDir(),
			SidecarBinaryPath: "/fake/sidecar",
			EntrypointPath:    "/fake/entrypoint.sh",
		},
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		digestResolver: dockerutil.NewDigestResolver(0, 0),
	}
	runtimeContract := p.crewRuntimeContractDigest()
	const staleID = "stale-cid-0123456789ab"

	handler := func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		switch {
		// GET /v*/containers/json — return ONE matching container so the
		// existing-container loop fires.
		case strings.HasSuffix(path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"Id":    staleID,
					"Names": []string{"/" + containerName},
					"State": "running",
					"Image": runningImage,
				},
			})

		// GET /v*/containers/{id}/json — full inspect. Returns Mounts the
		// drift path expects to be "complete" (so we exercise the image
		// branch, not the missing-mount branch).
		case strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":    staleID,
				"State": state,
				"Image": "sha256:" + strings.Repeat("a", 64),
				"Config": map[string]any{
					"Image":  runningImage,
					"Labels": map[string]string{crewRuntimeContractLabel: runtimeContract},
				},
				"Mounts": []map[string]any{
					{"Destination": "/crew"},
					{"Destination": "/home/agent"},
					{"Destination": "/opt/crew-tools"},
				},
				// /secrets rides HostConfig.Tmpfs, not Mounts — a healthy
				// modern container carries this entry; without it the drift
				// path recreates.
				"HostConfig": map[string]any{
					"Tmpfs": map[string]string{"/secrets": secretsTmpfsSpec},
				},
			})

		// Stop the stale container.
		case strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/stop"):
			calls.add(fmt.Sprintf("stop %s", extractContainerID(path)))
			w.WriteHeader(http.StatusNoContent)

		// Remove the stale container.
		case strings.Contains(path, "/containers/") && r.Method == http.MethodDelete:
			calls.add(fmt.Sprintf("remove %s", extractContainerID(path)))
			w.WriteHeader(http.StatusNoContent)

		// Create the replacement container.
		case strings.HasSuffix(path, "/containers/create"):
			calls.add("create")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "new-cid-0123456789ab"})

		// Volume list — empty, so the legacy-C1 migration finds nothing to
		// migrate (it now fails closed if it can't enumerate volumes).
		case strings.HasSuffix(path, "/volumes") && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": []any{}, "Warnings": nil})

		// Volumes — accept blindly so the create path can proceed.
		case strings.HasSuffix(path, "/volumes/create"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": "fake-volume"})

		// Network list — pretend the configured network exists.
		case strings.HasSuffix(path, "/networks"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Name": "crewship-test-net", "Id": "net-existing"},
			})

		// Image inspect — say the image is local so ensureImage doesn't pull.
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":          "sha256:fakeimg",
				"RepoDigests": []string{},
				"Config":      map[string]any{"Env": []string{}},
			})

		// Container start — accept.
		case strings.HasSuffix(path, "/start"):
			w.WriteHeader(http.StatusNoContent)

		case strings.HasSuffix(path, "/wait"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"StatusCode": 0})

		// Exec create / inspect — needed for the post-create hooks.
		case strings.HasSuffix(path, "/exec") && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "fake-exec-id"})

		case strings.Contains(path, "/exec/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Running":  false,
				"ExitCode": 0,
			})

		default:
			w.WriteHeader(http.StatusOK)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(handler))

	cli, err := client.New(
		client.WithHost(srv.URL),
		client.WithAPIVersion("1.43"),
	)
	if err != nil {
		srv.Close()
		t.Fatalf("docker client: %v", err)
	}

	p.client = cli

	t.Cleanup(func() {
		_ = cli.Close()
		srv.Close()
	})

	return p, calls
}

// extractContainerID pulls the ID out of /v*/containers/{id}/... so
// the call log can encode which container was acted on.
func extractContainerID(path string) string {
	const marker = "/containers/"
	idx := strings.Index(path, marker)
	if idx < 0 {
		return ""
	}
	rest := path[idx+len(marker):]
	if slash := strings.Index(rest, "/"); slash >= 0 {
		return rest[:slash]
	}
	return rest
}

// A stopped container may be replaced with the selected image; running
// containers are protected by TestImageChangePreservesRunningCrew.
func TestEnsureCrewRuntime_RecreatesStoppedContainerOnImageDrift(t *testing.T) {
	t.Parallel()

	const slug = "eng"
	const oldImg = "crewship-cache:OLD-sha"
	const newImg = "crewship-cache:NEW-sha"

	p, calls := newDriftFixtureState(t, "crewship-team-"+slug+"-crew-id-1", oldImg, map[string]any{"Status": "exited", "Running": false})

	_, err := p.EnsureCrewRuntime(context.Background(), provider.CrewConfig{
		ID:          "crew-id-1",
		Slug:        slug,
		MemoryMB:    1024,
		CPUs:        1.0,
		CachedImage: newImg, // post-provision rebuild handed us a new tag
	})
	if err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}

	snap := calls.snapshot()
	// Three things must hold:
	//   1. the stale container ID was removed,
	//   2. a fresh one was created,
	//   3. (1) happened BEFORE (2).
	// Presence alone (the pre-CodeRabbit assertion) was too loose:
	// a regression that called ContainerCreate first and then
	// ContainerRemove on the stale ID would still satisfy it,
	// leaving Docker briefly with two containers under the same
	// name (one of which the daemon would have rejected, but that
	// rejection happens at a different layer the test doesn't see).
	// Replacement never stops the runtime itself: this fixture was already
	// stopped, and removal must finish before creation.
	removeIdx := -1
	createIdx := -1
	for i, c := range snap {
		if removeIdx == -1 && strings.HasPrefix(c, "remove ") && strings.Contains(c, "stale-cid") {
			removeIdx = i
		}
		if createIdx == -1 && c == "create" {
			createIdx = i
		}
	}
	if removeIdx < 0 {
		t.Errorf("expected the stale container to be removed; got call log: %v", snap)
	}
	if createIdx < 0 {
		t.Errorf("expected a ContainerCreate after the remove; got call log: %v", snap)
	}
	if removeIdx >= 0 && createIdx >= 0 && removeIdx > createIdx {
		t.Errorf("remove (idx=%d) must happen before create (idx=%d); got call log: %v",
			removeIdx, createIdx, snap)
	}
}

// TestEnsureCrewRuntime_NoRecreateOnSameImage is the negative
// half: when the running container's image already matches what
// the manifest wants, EnsureCrewRuntime must short-circuit
// without any remove/create churn. This pins the no-op path so
// a future change to the drift check can't accidentally turn
// every dispatch into a container rebuild.
func TestEnsureCrewRuntime_NoRecreateOnSameImage(t *testing.T) {
	t.Parallel()

	const slug = "eng"
	const img = "crewship-cache:SAME-sha"

	p, calls := newDriftFixture(t, "crewship-team-"+slug+"-crew-id-1", img)

	id, err := p.EnsureCrewRuntime(context.Background(), provider.CrewConfig{
		ID:          "crew-id-1",
		Slug:        slug,
		MemoryMB:    1024,
		CPUs:        1.0,
		CachedImage: img, // matches what's running
	})
	if err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	if id != "stale-cid-0123456789ab" {
		t.Errorf("expected the existing container ID to be reused, got %q", id)
	}
	for _, c := range calls.snapshot() {
		if strings.HasPrefix(c, "remove ") || c == "create" {
			t.Errorf("no remove/create expected when image is identical; got %q", c)
		}
	}
}

// TestEnsureCrewRuntime_NoRecreateWhenCallerOmitsImage guards the assignment-path
// regression (exit 137 during lead delegation): a caller that passes neither
// CachedImage nor Image — e.g. the orchestrator's bare GetOrCreateContainer used
// by the assignment/query paths — must NOT trigger an image-drift recreate
// against the runtime-default image. The running container was provisioned to a
// crewship-cache:* tag; tearing it down because a bare-config caller resolved
// the default image clobbered a concurrent run (the lead's) with SIGKILL. The
// running container must be reused as-is.
func TestEnsureCrewRuntime_NoRecreateWhenCallerOmitsImage(t *testing.T) {
	t.Parallel()

	const slug = "eng"
	const runningImg = "crewship-cache:PROVISIONED-sha" // != cfg.RuntimeImage default

	p, calls := newDriftFixture(t, "crewship-team-"+slug+"-crew-id-1", runningImg)

	id, err := p.EnsureCrewRuntime(context.Background(), provider.CrewConfig{
		ID:   "crew-id-1",
		Slug: slug,
		// No CachedImage, no Image: desiredImage falls back to the runtime
		// default, which must NOT be treated as drift for a caller that never
		// asked for a specific image.
	})
	if err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	if id != "stale-cid-0123456789ab" {
		t.Errorf("expected the running container to be reused, got %q", id)
	}
	for _, c := range calls.snapshot() {
		if strings.HasPrefix(c, "remove ") || c == "create" {
			t.Errorf("bare-config caller must not recreate a running container; got %q", c)
		}
	}
}

func TestEnsureCrewRuntime_PinSameArtifactDoesNotRestart(t *testing.T) {
	t.Parallel()
	p, calls := newDriftFixture(t, "crewship-team-eng-crew-id-1", "crewship-cache:old-alias")
	id, err := p.EnsureCrewRuntime(context.Background(), provider.CrewConfig{ID: "crew-id-1", Slug: "eng", MemoryMB: 1024, CPUs: 1, CachedImage: "sha256:" + strings.Repeat("a", 64)})
	if err != nil || id != "stale-cid-0123456789ab" {
		t.Fatalf("pinning identical artifact replaced container: %q %v", id, err)
	}
	for _, call := range calls.snapshot() {
		if strings.HasPrefix(call, "remove ") || call == "create" {
			t.Fatalf("pinning same artifact caused %s", call)
		}
	}
}
