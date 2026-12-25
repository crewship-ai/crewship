package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
	"github.com/crewship-ai/crewship/internal/writerlease"
)

func TestRoutineCompareResume(t *testing.T) {
	guardCLIState(t)
	dir := t.TempDir()
	file, path := filepath.Join(dir, "cases.json"), filepath.Join(dir, "state.json")
	const data = `[{"id":"private-id","inputs":{"x":"private-input"},"expected_output":"private-output"}]`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var keys []string
	history, readFailure, mismatch := false, true, false
	const root = "/api/v1/workspaces/" + covWorkspaceID
	const routine = root + "/pipelines/example"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.Method + " " + r.URL.Path {
		case "GET " + routine + "/versions/1", "GET " + routine + "/versions/2", "GET " + routine + "/versions/3":
			v := int(r.URL.Path[len(r.URL.Path)-1] - '0')
			send(map[string]any{"version": v, "definition_hash": fmt.Sprintf("hash%d", v)})
		case "POST " + routine + "/run":
			key := r.Header.Get("Idempotency-Key")
			keys = append(keys, key)
			var body struct {
				Version int               `json:"pinned_version"`
				Hash    string            `json:"expected_definition_hash"`
				Inputs  map[string]string `json:"inputs"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Version != len(keys) || body.Hash != fmt.Sprintf("hash%d", len(keys)) || body.Inputs["x"] != "private-input" || key == "" || r.Header.Get("Prefer") != "respond-async" {
				t.Error("wrong comparison request")
			}
			if len(keys) == 1 {
				w.WriteHeader(502)
				return
			}
			send(map[string]string{"run_id": "r2"})
		case "GET " + routine + "/run-records":
			if !history {
				send([]string{})
				return
			}
			send([]map[string]string{{"id": "r1", "idempotency_key": keys[0]}})
		case "GET " + root + "/pipeline-runs/r1", "GET " + root + "/pipeline-runs/r2":
			if readFailure {
				readFailure = false
				w.WriteHeader(503)
				return
			}
			v := 1
			status := "failed"
			if strings.HasSuffix(r.URL.Path, "r2") {
				v = 2
				status = "completed"
			}
			run := map[string]any{"id": fmt.Sprintf("r%d", v), "workspace_id": covWorkspaceID, "pipeline_slug": "example", "pipeline_version": v, "definition_hash": fmt.Sprintf("hash%d", v), "status": status, "idempotency_key": keys[v-1], "output": "private-output"}
			if v == 2 {
				run["cost_usd"] = 0.25
				run["duration_ms"] = 120
			}
			if mismatch {
				run["definition_hash"] = "wrong"
			}
			send(run)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	covSetupCli10(t, server.URL)
	flagServer = server.URL
	flagWorkspace = covWorkspaceID
	flagFormat = "json"
	cmd := routineCompareCmd
	old := cmd.Context()
	cmd.SetContext(context.Background())
	t.Cleanup(func() { cmd.SetContext(old) })
	for k, v := range map[string]string{"left": "1", "right": "2", "cases": file, "state": path, "yes": "true"} {
		covSetFlagCli5(t, cmd, k, v)
	}
	run := func(want string) string {
		t.Helper()
		out, err := captureStdoutCov(t, func() error { return runRoutineCompare(cmd, []string{"example"}) })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %q, got %v", want, err)
		}
		return out
	}
	run("start unconfirmed")
	run("start unconfirmed")
	mu.Lock()
	history = true
	mu.Unlock()
	run("cannot read accepted run")
	for range 2 {
		out := run("did not complete")
		var rows []comparisonRow
		if json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 || rows[0].Cost != nil || rows[0].Duration != nil || rows[1].Cost == nil || *rows[1].Cost != 0.25 || rows[1].Match == nil || !*rows[1].Match || strings.Contains(out, "private-output") {
			t.Fatal("incorrect result or private output")
		}
	}
	mu.Lock()
	mismatch = true
	mu.Unlock()
	run("mismatch")
	covSetFlagCli5(t, cmd, "right", "3")
	run("changed")
	covSetFlagCli5(t, cmd, "right", "1")
	run("distinct")
	covSetFlagCli5(t, cmd, "right", "2")
	if err := os.WriteFile(file, []byte(data+" "), 0600); err != nil {
		t.Fatal(err)
	}
	run("changed")
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == keys[1] {
		t.Fatal("duplicate dispatch or key")
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "private") {
		t.Fatal("checkpoint missing or contains case data")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe state file")
	}
}

func TestRoutineCompareGuard(t *testing.T) {
	guardCLIState(t)
	stub := covSetupCli5(t)
	cmd := routineCompareCmd
	dir := t.TempDir()
	file, path := filepath.Join(dir, "cases"), filepath.Join(dir, "state")
	for k, v := range map[string]string{"left": "1", "right": "2", "cases": file, "state": path} {
		covSetFlagCli5(t, cmd, k, v)
	}
	const one = `{"id":"one","inputs":{}}`
	for _, text := range []string{"[]", "[" + one + "," + one + "]", "[" + strings.Repeat(one+",", 20) + one + "]", `[{"id":"x"}]`} {
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := runRoutineCompare(cmd, []string{"example"}); err == nil {
			t.Fatal("bad cases accepted")
		}
	}
	if err := os.WriteFile(file, []byte("["+one+"]"), 0600); err != nil {
		t.Fatal(err)
	}
	old := routineApprovalConfirm
	t.Cleanup(func() { routineApprovalConfirm = old })
	routineApprovalConfirm = func(string) (bool, error) { return false, fmt.Errorf("non-interactive") }
	var err error
	out := covCaptureAll(t, func() { err = runRoutineCompare(cmd, []string{"example"}) })
	if err == nil || !strings.Contains(err.Error(), "--yes") || !strings.Contains(out, "2 live runs") {
		t.Fatal("missing count or confirmation")
	}
	lease, err := writerlease.Acquire(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	covSetFlagCli5(t, cmd, "yes", "true")
	if err = runRoutineCompare(cmd, []string{"example"}); err == nil || !strings.Contains(err.Error(), "lock") || len(stub.Calls()) != 0 {
		t.Fatal("concurrent comparison was not stopped")
	}
}

func TestRoutineCompareFirstSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint")
	first := comparisonState{Batch: "first"}
	if err := first.save(path, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("checkpoint permissions = %o", info.Mode().Perm())
	}
	other := comparisonState{Batch: "second"}
	if err := other.save(path, true); !errors.Is(err, os.ErrExist) {
		t.Fatalf("competing initial save = %v, want file exists", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved comparisonState
	if err := json.Unmarshal(data, &saved); err != nil || saved.Batch != first.Batch {
		t.Fatalf("initial checkpoint changed: batch %q, error %v", saved.Batch, err)
	}
}

func TestRoutineCompareSyncFailure(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			stub := clitest.NewStubServer()
			defer stub.Close()
			path := filepath.Join(t.TempDir(), "state")
			s, err := loadComparison(path, "input", 2)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.syncFile = func(f *os.File) error {
				calls++
				if calls == failAt {
					return fmt.Errorf("injected sync failure")
				}
				return f.Sync()
			}
			err = s.dispatch(cli.NewClient(stub.URL(), "", ""), path, "/api/v1/workspaces/ws/pipelines/example", 0, comparisonCase{}, comparisonRow{}, "hash")
			if err == nil || !strings.Contains(err.Error(), "injected sync failure") || len(stub.Calls()) != 0 {
				t.Fatal("attempted paid start without durable checkpoint")
			}
		})
	}
}

func TestRoutineCompareBusy(t *testing.T) {
	stub := clitest.NewStubServer()
	defer stub.Close()
	c := cli.NewClient(stub.URL(), "", "")
	path := filepath.Join(t.TempDir(), "state")
	const routine = "/api/v1/workspaces/ws/pipelines/example"
	dispatch := func(want string) {
		t.Helper()
		s, err := loadComparison(path, "input", 2)
		if err != nil {
			t.Fatal(err)
		}
		err = s.dispatch(c, path, routine, 0, comparisonCase{}, comparisonRow{}, "hash")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
	stub.OnPost(routine+"/run", clitest.ErrorResponse(429, "concurrency limit reached for this pipeline"))
	dispatch("start refused")
	stub.OnPost(routine+"/run", clitest.JSONResponse(202, map[string]any{"status": "SCHEDULED", "pending_id": "pending-1", "queued": true, "reason": "concurrency_limit"}))
	dispatch("pending-1")
	stub.OnGet(routine+"/run-records", clitest.JSONResponse(200, []string{}))
	dispatch("start unconfirmed")
	calls := stub.CallsFor("POST", routine+"/run")
	if len(calls) != 2 || calls[0].Headers.Get("Idempotency-Key") != calls[1].Headers.Get("Idempotency-Key") {
		t.Fatal("unsafe retry")
	}
	for _, call := range calls {
		var body map[string]any
		clitest.MustDecodeJSONBody(call.Body, &body)
		if body["queue_if_busy"] != false {
			t.Fatal("start may be deferred")
		}
	}
}
