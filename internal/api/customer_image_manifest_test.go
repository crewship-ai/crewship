package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/manifest"
)

// scripts/ci/smoke-customer-image.sh applies this file to the built image, on a
// runner with Docker only. The same file and expectations run here on every PR.
func TestCustomerImageManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci", "customer-image", "crew.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	misspelled := strings.Replace(string(raw), "\n  mise:", "\n  mice:", 1)
	if _, err := manifest.Load([]byte(misspelled)); err == nil || !strings.Contains(err.Error(), `unknown field "spec.mice"`) {
		t.Fatalf("misspelled field: %v", err)
	}

	s := newManifestServer(t)
	b, err := manifest.Load([]byte(strings.Replace(string(raw), "ghcr.io/", s.registry+"/", 1)))
	if err != nil {
		t.Fatal(err)
	}
	s.apply(t, b)
	crew := s.object(t, "crew", "settings", "settings")
	for key, want := range map[string]any{
		"name": "Settings from Git", "description": "Applied from a file", "icon": "wrench", "color": "#3B82F6",
	} {
		if crew[key] != want {
			t.Errorf("%s = %v, want %v", key, crew[key], want)
		}
	}
	plan := s.apply(t, b)
	if created, updated, unchanged, deleted := plan.Summary(); created != 0 || updated != 0 || unchanged != 2 || deleted != 0 {
		t.Errorf("second apply: %d created, %d updated, %d unchanged, %d deleted\n%s", created, updated, unchanged, deleted, plan.Render())
	}
}

// The App the same script creates, so that a new rule of the format is noticed here.
func TestCustomerImageApp(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci", "customer-image", "app.json"))
	if err != nil {
		t.Fatal(err)
	}
	result := appkit.CheckFiles(map[string]artifacts.VersionFile{
		"app.json":       {MediaType: "application/json", Content: raw},
		"dashboard.json": {MediaType: "application/json", Content: []byte(`{"schema_version":1,"collections":["visits"]}`)},
	})
	if len(result.Errors) != 0 || len(result.Warnings) != 0 {
		t.Fatalf("%+v", result)
	}
}
