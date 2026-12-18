package docker

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// spoofEngine stands in for an engine on which a non-runtime container (a
// sandbox, a helper, a temporary devcontainer) is created from an image that
// declares another crew's identity. Like Docker, it starts the container's
// labels from the image's and lets each key the create request sets win.
type spoofEngine struct {
	t       *testing.T
	victim  string
	runtime string // name of the victim's real runtime

	mu     sync.Mutex
	merged map[string]string // labels of the spoofing container
	execs  int
}

func (e *spoofEngine) handler(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	w.Header().Set("Content-Type", "application/json")
	e.mu.Lock()
	defer e.mu.Unlock()
	imageLabels := map[string]string{
		crewCrewIDLabel: e.victim, crewKindLabel: crewRuntimeKind, crewCrewLabel: "victim",
		resourcelifecycle.InstanceLabel: "installation",
	}
	running := map[string]any{"Running": true, "Status": "running"}
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/images/spoof/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:spoof", "Config": map[string]any{"Labels": imageLabels}})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create"):
		var req container.CreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			e.t.Errorf("decode create: %v", err)
		}
		e.merged = maps.Clone(imageLabels)
		maps.Copy(e.merged, req.Labels)
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "spoof"})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/"+e.runtime+"/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "real", "State": running, "Config": map[string]any{"Labels": map[string]string{
			crewCrewIDLabel: e.victim, crewKindLabel: crewRuntimeKind, resourcelifecycle.InstanceLabel: "installation"}}})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/spoof/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "spoof", "State": running, "Config": map[string]any{"Labels": e.merged}})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
		items := []map[string]any{{"Id": "real", "Labels": map[string]string{
			crewCrewIDLabel: e.victim, crewKindLabel: crewRuntimeKind, resourcelifecycle.InstanceLabel: "installation"}}}
		if e.merged[crewCrewIDLabel] == e.victim { // the engine's label filter
			items = append(items, map[string]any{"Id": "spoof", "Labels": e.merged})
		}
		_ = json.NewEncoder(w).Encode(items)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/spoof/exec"):
		e.execs++
		http.Error(w, "no exec in this test", http.StatusInternalServerError)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/spoof/stop"):
		w.WriteHeader(http.StatusNoContent)
	default:
		e.t.Errorf("unexpected request %s %s", r.Method, path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}
}

// A container created from an image that declares another crew's identity
// labels is neither counted as that crew's runtime (two runtimes would make
// every network change of the crew fail) nor read for that crew's audit
// records. Every Crewship create goes through dockerutil.CreateContainer.
func TestImageCannotClaimAnotherCrewsRuntime(t *testing.T) {
	const victim = "victim-crew"
	e := &spoofEngine{t: t, victim: victim}
	p := newCovProviderTCP(t, Config{InstanceID: "installation"}, e.handler)
	e.runtime = p.CrewContainerName(victim, "victim")
	var sunk []string
	p.SetGatewayAuditSink(func(_ context.Context, crewID string, _ []byte) error {
		sunk = append(sunk, crewID)
		return nil
	}, "/tmp/test-sidecar-state")

	// The create of, for example, a qualification sandbox: its own labels only.
	if _, err := dockerutil.CreateContainer(t.Context(), p.client, client.ContainerCreateOptions{
		Config: &container.Config{Image: "spoof", Labels: map[string]string{
			resourcelifecycle.InstanceLabel: "installation", sandboxInstanceLabel: "s1", sandboxKindLabel: "offline-v1"}},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	id, err := p.networkRuntimeID(t.Context(), victim, "victim")
	if err != nil || id != "real" {
		t.Fatalf("networkRuntimeID = %q, %v; want the victim's own runtime only", id, err)
	}
	if err := p.StopCrewRuntime(t.Context(), "spoof"); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(sunk) != 0 || e.execs != 0 {
		t.Fatalf("spool of the spoofing container read %d times, drained into %v", e.execs, sunk)
	}
}
