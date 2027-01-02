package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetCraftAppsTurnsSheetAndWordOnOnce(t *testing.T) {
	t.Parallel()
	type app struct{ desired, state string }
	for _, tc := range []struct {
		name        string
		start       map[string]app
		installs    bool
		wantSheet   string
		wantWord    string
		wantErr     bool
		wantPatches int
		fromFile    bool
	}{
		{"fresh install", map[string]app{"gridcraft": {"disabled", "unavailable"}, "wordcraft": {"disabled", "unavailable"}}, true, "CREATED", "CREATED", false, 2, false},
		{"already ready", map[string]app{"gridcraft": {"enabled", "ready"}, "wordcraft": {"enabled", "ready"}}, true, "EXISTING", "EXISTING", false, 0, false},
		{"component never arrives", map[string]app{"gridcraft": {"disabled", "unavailable"}, "wordcraft": {"disabled", "unavailable"}}, false, "MISSING", "PREREQ", true, 2, false},
		{"installed from verified files", map[string]app{"gridcraft": {"disabled", "unavailable"}, "wordcraft": {"disabled", "unavailable"}}, false, "CREATED", "CREATED", false, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			apps := map[string]app{}
			for k, v := range tc.start {
				apps[k] = v
			}
			patches, uploads := 0, 0
			dir := ""
			if tc.fromFile {
				dir = t.TempDir()
				for _, id := range []string{"gridcraft", "wordcraft"} {
					if err := os.WriteFile(filepath.Join(dir, "crewship-craft-"+id+".craftpkg"), []byte("package-"+id), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == datasetCraftAppsPath:
					var rows []map[string]any
					for id, a := range apps {
						rows = append(rows, map[string]any{"id": id, "desired": a.desired, "state": a.state, "reason": "component_not_installed", "component": map[string]any{"available": a.state == "ready", "reason": "component_not_installed"}})
					}
					json.NewEncoder(w).Encode(map[string]any{"applications": rows})
				case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, datasetCraftAppsPath+"/"):
					id := strings.TrimPrefix(r.URL.Path, datasetCraftAppsPath+"/")
					patches++
					a := apps[id]
					a.desired = "enabled"
					if tc.installs {
						a.state = "ready"
					}
					apps[id] = a
					w.Write([]byte(`{}`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/install"):
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, datasetCraftAppsPath+"/"), "/install")
					body, _ := io.ReadAll(r.Body)
					if r.Header.Get("Content-Type") != "application/octet-stream" || string(body) != "package-"+id {
						t.Errorf("install %s: %q %q", id, r.Header.Get("Content-Type"), body)
					}
					uploads++
					a := apps[id]
					a.state = "ready"
					apps[id] = a
					w.Write([]byte(`{}`))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			rows, err := seedDatasetCraftApps(context.Background(), cli.NewClient(srv.URL, "owner", ""), 10*time.Millisecond, dir)
			if (err != nil) != tc.wantErr || len(rows) != 6 || rows[2].Status != "PREREQ" || rows[3].Status != "PREREQ" || rows[4].Status != "PREREQ" || rows[0].Status != tc.wantSheet || rows[1].Status != tc.wantWord || patches != tc.wantPatches || (uploads == 2) != tc.fromFile {
				t.Fatalf("rows=%+v err=%v patches=%d", rows, err, patches)
			}
		})
	}
}

func TestSeedDatasetCraftAppsFilePackages(t *testing.T) {
	enabled := map[string]bool{"gridcraft": true, "wordcraft": true}
	var patches []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == datasetCraftAppsPath {
			var apps []datasetCraftApp
			for _, id := range []string{"gridcraft", "wordcraft", "cadcraft", "figcraft", "pdfcraft", "deckcraft"} {
				a := datasetCraftApp{ID: id, Desired: "disabled", State: "unavailable"}
				switch {
				case enabled[id]:
					a.Desired, a.State = "enabled", "ready"
				case id == "pdfcraft" || id == "deckcraft":
					a.Component.Reason = "component_missing"
				default:
					a.Component.Reason = "component_not_installed"
				}
				apps = append(apps, a)
			}
			json.NewEncoder(w).Encode(map[string]any{"applications": apps})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, datasetCraftAppsPath+"/")
		if r.Method != http.MethodPatch || (id != "cadcraft" && id != "figcraft") || enabled[id] {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		enabled[id] = true
		patches = append(patches, id)
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	for _, want := range []string{"CREATED", "EXISTING"} {
		rows, err := seedDatasetCraftApps(t.Context(), cli.NewClient(srv.URL, "owner", ""), time.Second, "")
		if err != nil || len(rows) != 6 || rows[2].Status != want || rows[3].Status != want || rows[4].Status != "PREREQ" || rows[5].Status != "PREREQ" {
			t.Fatalf("rows=%+v err=%v", rows, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(patches) != 2 {
		t.Fatalf("enabled %v", patches)
	}
}

// An editor turned on earlier whose download failed, did not verify or never
// ran is installed again; the seed does not wait out a state it can recover.
func TestSeedDatasetCraftAppsRetriesFailedInstall(t *testing.T) {
	for _, reason := range []string{"component_not_installed", "component_install_failed", "component_integrity"} {
		t.Run(reason, func(t *testing.T) {
			var mu sync.Mutex
			installs, ready := 0, false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodGet && r.URL.Path == datasetCraftAppsPath {
					apps := []datasetCraftApp{
						{ID: "gridcraft", Desired: "enabled", State: "ready"},
						{ID: "wordcraft", Desired: "enabled", State: "ready"},
					}
					cad := datasetCraftApp{ID: "cadcraft", Desired: "enabled", State: "unavailable", Reason: reason}
					cad.Component.Reason = reason
					if ready {
						cad = datasetCraftApp{ID: "cadcraft", Desired: "enabled", State: "ready"}
					}
					apps = append(apps, cad)
					for _, id := range []string{"figcraft", "pdfcraft", "deckcraft"} {
						a := datasetCraftApp{ID: id, Desired: "disabled", State: "unavailable"}
						a.Component.Reason = "component_missing"
						apps = append(apps, a)
					}
					json.NewEncoder(w).Encode(map[string]any{"applications": apps})
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != datasetCraftAppsPath+"/cadcraft/install" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				installs++
				ready = true
				io.WriteString(w, "{}")
			}))
			defer srv.Close()
			rows, err := seedDatasetCraftApps(t.Context(), cli.NewClient(srv.URL, "owner", ""), time.Second, "")
			if err != nil || len(rows) != 6 || rows[2].Status != "CREATED" {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if installs != 1 {
				t.Fatalf("installs = %d, want 1", installs)
			}
		})
	}
}
