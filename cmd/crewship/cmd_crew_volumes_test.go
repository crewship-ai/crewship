package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// `crew volumes prune --orphaned` asks for a dry run first; --dry-run stops
// there, and --yes goes on to the removal with the same selection.
func TestCrewVolumesPruneDryRunThenRemove(t *testing.T) {
	saveCLIState(t)
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != crewVolumesPrunePath {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		action := "would_remove"
		if body["dry_run"] == false {
			action = "removed"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"dry_run":`+map[string]string{"would_remove": "true", "removed": "false"}[action]+`,"prefix":"crewship","scanned":3,"items":[{"name":"crewship-home-ops-cmx77rl4p0047fe71d9a7","crew_id":"cmx77rl4p0047fe71d9a7","kind":"crew-home","labelled":false,"in_use":false,"reason":"no_crew","action":"`+action+`"}],"skipped_live_crew":2,"skipped_other_installation":0}`)
	}))
	defer srv.Close()
	cliCfg = &cli.CLIConfig{Server: srv.URL, Token: "volumes-test-token"}
	flagServer, flagWorkspace = "", ""

	run := func(args ...string) string {
		t.Helper()
		cmd := crewVolumesPruneCmd
		for _, f := range []string{"orphaned", "dry-run", "yes"} {
			_ = cmd.Flags().Set(f, "false")
		}
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		cmd.SetOut(&out)
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}

	if err := func() error {
		cmd := crewVolumesPruneCmd
		_ = cmd.Flags().Set("orphaned", "false")
		return cmd.RunE(cmd, nil)
	}(); err == nil || !strings.Contains(err.Error(), "--orphaned") {
		t.Fatalf("prune without --orphaned: %v", err)
	}

	out := run("--orphaned", "--dry-run")
	if len(bodies) != 1 || bodies[0]["dry_run"] != true || bodies[0]["orphaned"] != true {
		t.Fatalf("dry run requests %v", bodies)
	}
	if !strings.Contains(out, "crewship-home-ops-cmx77rl4p0047fe71d9a7") || !strings.Contains(out, "would_remove") {
		t.Fatalf("dry run output:\n%s", out)
	}

	bodies = nil
	out = run("--orphaned", "--yes")
	if len(bodies) != 2 || bodies[0]["dry_run"] != true || bodies[1]["dry_run"] != false || bodies[1]["orphaned"] != true {
		t.Fatalf("remove requests %v", bodies)
	}
	if !strings.Contains(out, "removed") {
		t.Fatalf("remove output:\n%s", out)
	}
}
