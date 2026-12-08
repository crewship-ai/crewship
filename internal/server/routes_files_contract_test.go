package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestCrewFileRoutes_WriteAndListContracts pins the two path shapes the crew
// file routes take, which lib/crew-files/paths.ts mirrors for the web client:
//
//   - content routes (save) take "<crewId>/…" or "shared/…";
//   - the listing's subdir is relative to the crew's output root, or
//     "shared/…" for the shared tree.
//
// A listing answers with storage keys ("<crewId>/…", "crews/<crewId>/shared/…").
// The web panel used to strip the crew id before saving (400) and the dock
// used to send the storage key as subdir (the id joined twice, an empty
// folder). Both mistakes are asserted here as the server's answer to them.
func TestCrewFileRoutes_WriteAndListContracts(t *testing.T) {
	s, _ := newFileServer(t)

	save := func(path string) int {
		t.Helper()
		req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path="+url.QueryEscape(path), strings.NewReader("x"))
		req.SetPathValue("id", "crewX")
		rec := httptest.NewRecorder()
		s.ipcMux.ServeHTTP(rec, req)
		return rec.Code
	}
	list := func(subdir string) []string {
		t.Helper()
		req := httptest.NewRequest("GET", "/crews/crewX/files?subdir="+url.QueryEscape(subdir), nil)
		req.SetPathValue("id", "crewX")
		rec := httptest.NewRecorder()
		s.ipcMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %q: status %d", subdir, rec.Code)
		}
		var body struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("list %q: %v", subdir, err)
		}
		var paths []string
		for _, f := range body.Files {
			paths = append(paths, f.Path)
		}
		return paths
	}

	for _, path := range []string{"crewX/alex/x.txt", "crewX/alex/reports/q1/y.txt", "shared/inbox/z.txt"} {
		if code := save(path); code != http.StatusOK {
			t.Fatalf("save %q: status %d, want 200", path, code)
		}
	}
	if code := save("alex/x.txt"); code != http.StatusBadRequest {
		t.Errorf("save without the crew id: status %d, want 400", code)
	}

	cases := []struct {
		subdir string
		want   string
	}{
		{"alex", "crewX/alex/x.txt"},
		{"alex/reports/q1", "crewX/alex/reports/q1/y.txt"},
		{"shared/inbox", "crews/crewX/shared/inbox/z.txt"},
	}
	for _, c := range cases {
		got := list(c.subdir)
		found := false
		for _, p := range got {
			found = found || p == c.want
		}
		if !found {
			t.Errorf("list subdir %q = %v, want it to hold %q", c.subdir, got, c.want)
		}
	}
	if got := list("crewX/alex"); len(got) != 0 {
		t.Errorf("a storage key as subdir joins the crew id twice and must list nothing, got %v", got)
	}
}
