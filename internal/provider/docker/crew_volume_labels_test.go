package docker

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// A crew's home and tools volumes must name their installation and crew. With
// only managed-by=crewship, a volume whose crew row was lost (database restore,
// reset) matched no cleanup and stayed on disk for good.
func TestCrewPersistentVolumesCarryOwnerLabels(t *testing.T) {
	var mu sync.Mutex
	created := map[string]map[string]string{}
	p, cleanup := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no such volume"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/volumes/create"):
			var body struct {
				Name   string
				Labels map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode volume create: %v", err)
			}
			mu.Lock()
			created[body.Name] = body.Labels
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": body.Name, "Labels": body.Labels})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Cleanup(cleanup)
	p.cfg.InstanceID = "installation"

	names, err := p.ensureCrewPersistentVolumes(t.Context(), "cmcrew0001", "engineering")
	if err != nil {
		t.Fatalf("ensure volumes: %v", err)
	}
	want := map[string]string{
		p.homeVolumeName("cmcrew0001", "engineering"):  "crew-home",
		p.toolsVolumeName("cmcrew0001", "engineering"): "crew-tools",
	}
	if len(names) != 2 {
		t.Fatalf("volumes = %v, want home and tools", names)
	}
	mu.Lock()
	defer mu.Unlock()
	for name, kind := range want {
		labels, ok := created[name]
		if !ok {
			t.Fatalf("volume %s was not created", name)
		}
		for key, value := range map[string]string{
			"managed-by":                    "crewship",
			resourcelifecycle.InstanceLabel: "installation",
			"crewship.crew-id":              "cmcrew0001",
			"crewship.crew":                 "engineering",
			"crewship.kind":                 kind,
		} {
			if labels[key] != value {
				t.Errorf("volume %s label %s = %q, want %q", name, key, labels[key], value)
			}
		}
	}
}

// Sidecar teardown removes volumes by crew id and kind. A crew's home and tools
// volumes carry the same crew id now, so the kinds must stay distinct or a
// crew delete would start removing them through that path.
func TestCrewPersistentVolumeKindsAreNotSidecarVolumes(t *testing.T) {
	for _, kind := range []string{crewHomeVolumeKind, crewToolsVolumeKind} {
		labels := crewPersistentVolumeLabels("cmcrew0001", "engineering", kind, "installation")
		if sidecarMatchesCrew(labels, "cmcrew0001", sidecarVolumeKind) {
			t.Errorf("%s volume matches the sidecar volume teardown", kind)
		}
	}
}
