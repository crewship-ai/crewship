package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// A runtime confirmed idle under the exclusive gate has no run to flush. Where
// SIGTERM cannot reach the container's processes, every stop runs to its full
// timeout, so the idle path must not reuse the 30 s window that protects a
// running agent. A plain StopCrewRuntime keeps that window.
func TestIdleRuntimeStopUsesTheShortGrace(t *testing.T) {
	var mu sync.Mutex
	var timeouts []string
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
			mu.Lock()
			timeouts = append(timeouts, r.URL.Query().Get("t"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = "installation"
	p.SetRuntimeIdleVerifier(func(context.Context, string, string) error { return nil })

	if stopped, err := p.StopUnusedCrewRuntime(t.Context(), "crew", "runtime"); !stopped || err != nil {
		t.Fatalf("idle stop: stopped=%v err=%v", stopped, err)
	}
	if err := p.StopCrewRuntime(t.Context(), "runtime"); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	// Literals, not the constants: a constant compared with itself passes
	// whatever value it is given.
	if len(timeouts) != 2 || timeouts[0] != "10" || timeouts[1] != "30" {
		t.Fatalf("stop timeouts = %q, want idle stop 10 s and plain stop 30 s", timeouts)
	}
}
