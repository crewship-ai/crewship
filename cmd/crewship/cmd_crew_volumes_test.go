package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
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
		_, _ = io.WriteString(w, `{"dry_run":`+map[string]string{"would_remove": "true", "removed": "false"}[action]+`,"prefix":"crewship","scanned":3,"items":[{"name":"crewship-home-ops-cmx77rl4p0047fe71d9a7","crew_id":"cmx77rl4p0047fe71d9a7","kind":"crew-home","labelled":true,"created_at":"2026-12-03T08:00:00Z","in_use":false,"reason":"no_crew","action":"`+action+`"}],"skipped_live_crew":2,"skipped_other_installation":0}`)
	}))
	defer srv.Close()
	cliCfg = &cli.CLIConfig{Server: srv.URL, Token: "volumes-test-token"}
	flagServer, flagWorkspace = "", ""

	if err := func() error {
		cmd := crewVolumesPruneCmd
		_ = cmd.Flags().Set("orphaned", "false")
		return cmd.RunE(cmd, nil)
	}(); err == nil || !strings.Contains(err.Error(), "--orphaned") {
		t.Fatalf("prune without --orphaned: %v", err)
	}

	out := runCrewVolumePruneTest(t, "--orphaned", "--dry-run")
	if len(bodies) != 1 || bodies[0]["dry_run"] != true || bodies[0]["orphaned"] != true {
		t.Fatalf("dry run requests %v", bodies)
	}
	if !strings.Contains(out, "crewship-home-ops-cmx77rl4p0047fe71d9a7") || !strings.Contains(out, "would_remove") {
		t.Fatalf("dry run output:\n%s", out)
	}

	bodies = nil
	out = runCrewVolumePruneTest(t, "--orphaned", "--yes")
	if len(bodies) != 2 || bodies[0]["dry_run"] != true || bodies[1]["dry_run"] != false || bodies[1]["orphaned"] != true {
		t.Fatalf("remove requests %v", bodies)
	}
	targets, _ := bodies[1]["targets"].([]any)
	if len(targets) != 1 {
		t.Fatalf("expected one target, got %v", targets)
	}
	target, _ := targets[0].(map[string]any)
	if target["name"] != "crewship-home-ops-cmx77rl4p0047fe71d9a7" || target["created_at"] != "2026-12-03T08:00:00Z" {
		t.Fatalf("target differs from preview: %v", target)
	}
	if !strings.Contains(out, "removed") {
		t.Fatalf("remove output:\n%s", out)
	}
}

func runCrewVolumePruneTest(t *testing.T, args ...string) string {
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

func TestCrewVolumesPruneBatchesOnlyTheApprovedTargets(t *testing.T) {
	saveCLIState(t)
	const count = 900
	preview := crewVolumePruneResult{DryRun: true, Prefix: "crewship", Scanned: count + 1}
	var want []resourcelifecycle.CrewVolumeTarget
	for i := range count {
		name := fmt.Sprintf("crewship-home-%s-%020d", strings.Repeat("x", 120), i)
		target := resourcelifecycle.CrewVolumeTarget{Name: name, CreatedAt: "2026-12-03T08:00:00Z"}
		want = append(want, target)
		preview.Items = append(preview.Items, crewVolumePruneItem{
			Name: name, CreatedAt: target.CreatedAt, Labelled: true, Action: "would_remove",
		})
	}
	preview.Items = append(preview.Items, crewVolumePruneItem{Name: "legacy", Action: "kept_unverified"})
	unbatched, err := json.Marshal(crewVolumePruneBatch{Orphaned: true, Targets: want})
	if err != nil || len(unbatched) <= resourcelifecycle.CrewVolumePruneRequestMaxBytes {
		t.Fatalf("fixture never crosses API limit: %d bytes, err=%v", len(unbatched), err)
	}

	var mu sync.Mutex
	var got []resourcelifecycle.CrewVolumeTarget
	var dryRuns, postBatches int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != crewVolumesPrunePath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request crewVolumePruneBatch
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resourcelifecycle.CrewVolumePruneRequestMaxBytes))
		if err != nil || json.Unmarshal(body, &request) != nil || !request.Orphaned {
			t.Errorf("invalid or oversized request: %d bytes, err=%v", len(body), err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.DryRun {
			dryRuns++
			_ = json.NewEncoder(w).Encode(preview)
			return
		}
		postBatches++
		got = append(got, request.Targets...)
		reply := crewVolumePruneResult{Prefix: preview.Prefix, Scanned: preview.Scanned}
		for _, target := range request.Targets {
			reply.Items = append(reply.Items, crewVolumePruneItem{Name: target.Name, Labelled: true, Action: "removed"})
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	cliCfg = &cli.CLIConfig{Server: server.URL, Token: "volumes-test-token"}
	flagServer, flagWorkspace = "", ""
	out := runCrewVolumePruneTest(t, "--orphaned", "--yes")

	mu.Lock()
	defer mu.Unlock()
	if dryRuns != 1 || postBatches < 2 || !slices.Equal(got, want) {
		t.Fatalf("dry runs=%d, batches=%d, got %d selected targets (want %d in preview order)", dryRuns, postBatches, len(got), len(want))
	}
	if !strings.Contains(out, "900 removed") || !strings.Contains(out, "Scanned 901 crew volume(s)") {
		t.Fatalf("summary does not aggregate results: %q", out[strings.LastIndex(out, "\nScanned")+1:])
	}
}
