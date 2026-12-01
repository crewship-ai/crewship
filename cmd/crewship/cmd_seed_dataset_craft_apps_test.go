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
			if (err != nil) != tc.wantErr || len(rows) != 2 || rows[0].Status != tc.wantSheet || rows[1].Status != tc.wantWord || patches != tc.wantPatches || (uploads == 2) != tc.fromFile {
				t.Fatalf("rows=%+v err=%v patches=%d", rows, err, patches)
			}
		})
	}
}
