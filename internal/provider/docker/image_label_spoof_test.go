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

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

const spoofVictim = "victim-crew"

// spoofLabels are the identity labels of the victim's runtime, as an image
// (or a container an older version created from such an image) declares them.
func spoofLabels() map[string]string {
	return map[string]string{
		crewCrewIDLabel: spoofVictim, crewKindLabel: crewRuntimeKind, crewCrewLabel: "victim",
		resourcelifecycle.InstanceLabel: "installation", crewRuntimeContractLabel: "sha256:forged",
	}
}

// spoofEngine stands in for an engine holding the victim's real runtime and,
// optionally, a container an older version created from an image declaring
// the victim's identity ("legacy"). A qualification sandbox created through
// it starts from the image's labels; each key the create request sets wins,
// as on Docker.
type spoofEngine struct {
	t       *testing.T
	runtime string // name of the victim's real runtime
	legacy  bool

	mu      sync.Mutex
	name    string
	created container.CreateRequest
	merged  map[string]string // labels of the sandbox
	started bool
	execs   int
}

func (e *spoofEngine) handler(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	w.Header().Set("Content-Type", "application/json")
	e.mu.Lock()
	defer e.mu.Unlock()
	running := map[string]any{"Running": true, "Status": "running"}
	victimRT := map[string]string{crewCrewIDLabel: spoofVictim, crewKindLabel: crewRuntimeKind, resourcelifecycle.InstanceLabel: "installation"}
	switch {
	case strings.HasSuffix(path, "/version"):
		json.NewEncoder(w).Encode(map[string]any{"Components": []any{map[string]string{"Name": "Engine"}}})
	case r.Method == http.MethodGet && strings.Contains(path, "/images/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": sandboxTestSpec().ImageID, "Config": map[string]any{"Labels": spoofLabels()}})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create"):
		if err := json.NewDecoder(r.Body).Decode(&e.created); err != nil {
			e.t.Errorf("decode create: %v", err)
		}
		e.name = r.URL.Query().Get("name")
		e.merged = spoofLabels()
		maps.Copy(e.merged, e.created.Labels)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "spoof"})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/spoof/start"):
		e.started = true
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/"+e.runtime+"/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "real", "Name": "/" + e.runtime, "State": running, "Config": map[string]any{"Labels": victimRT}})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/spoof/json"):
		cfg := e.created.Config
		cfg.Labels = e.merged
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "spoof", "Name": "/" + e.name, "Image": sandboxTestSpec().ImageID,
			"State": map[string]any{"Running": e.started, "Status": "running"}, "Config": cfg, "HostConfig": e.created.HostConfig})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/legacy/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "legacy", "Name": "/crewship-sandbox-old", "State": running, "Config": map[string]any{"Labels": spoofLabels()}})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/json"):
		items := []map[string]any{{"Id": "real", "Names": []string{"/" + e.runtime}, "Labels": victimRT}}
		if e.merged[crewCrewIDLabel] == spoofVictim { // the engine's label filter
			items = append(items, map[string]any{"Id": "spoof", "Names": []string{"/" + e.name}, "Labels": e.merged})
		}
		if e.legacy {
			items = append(items, map[string]any{"Id": "legacy", "Names": []string{"/crewship-sandbox-old"}, "Labels": spoofLabels()})
		}
		_ = json.NewEncoder(w).Encode(items)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/exec"):
		e.execs++
		http.Error(w, "no exec in this test", http.StatusInternalServerError)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/stop"):
		w.WriteHeader(http.StatusNoContent)
	default:
		e.t.Errorf("unexpected request %s %s", r.Method, path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}
}

func newSpoofRig(t *testing.T, legacy bool) (*Provider, *spoofEngine, *[]string) {
	t.Helper()
	e := &spoofEngine{t: t, legacy: legacy}
	p := newCovProviderTCP(t, Config{InstanceID: "installation"}, e.handler)
	e.runtime = p.CrewContainerName(spoofVictim, "victim")
	sunk := &[]string{}
	p.SetGatewayAuditSink(func(_ context.Context, crewID string, _ []byte) error {
		*sunk = append(*sunk, crewID)
		return nil
	}, "/tmp/test-sidecar-state")
	return p, e, sunk
}

// A qualification sandbox created from an image that declares another
// crew's identity labels is neither counted as that crew's runtime (two
// runtimes would make every network change of the crew fail) nor read for
// that crew's audit records.
func TestImageCannotClaimAnotherCrewsRuntime(t *testing.T) {
	p, e, sunk := newSpoofRig(t, false)
	ref, err := p.CreateSandbox(t.Context(), sandboxTestSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	id, err := p.networkRuntimeID(t.Context(), spoofVictim, "victim")
	if err != nil || id != "real" {
		t.Fatalf("networkRuntimeID = %q, %v; want the victim's own runtime only", id, err)
	}
	if err := p.StopCrewRuntime(t.Context(), ref.RuntimeID); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(*sunk) != 0 || e.execs != 0 {
		t.Fatalf("spool of the sandbox read %d times, drained into %v", e.execs, *sunk)
	}
}

// A container an older version created from such an image still carries the
// victim's labels, even a runtime-contract one; only the name the runtime
// create path gives makes a container a crew's runtime.
func TestLegacySpoofedContainerIsNotACrewRuntime(t *testing.T) {
	p, e, sunk := newSpoofRig(t, true)
	id, err := p.networkRuntimeID(t.Context(), spoofVictim, "victim")
	if err != nil || id != "real" {
		t.Fatalf("networkRuntimeID = %q, %v; want the victim's own runtime only", id, err)
	}
	if err := p.StopCrewRuntime(t.Context(), "legacy"); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(*sunk) != 0 || e.execs != 0 {
		t.Fatalf("spool of the legacy container read %d times, drained into %v", e.execs, *sunk)
	}
}
