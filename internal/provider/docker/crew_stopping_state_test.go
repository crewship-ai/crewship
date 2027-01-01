package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// stoppingShapes is what Podman answers while a container is being stopped:
// Running is already false, but the process is there until the grace period
// ends. 5.4.2 passes its own word through, 5.7.0 translates it to "running".
var stoppingShapes = map[string]string{"Podman 5.4.2": "stopping", "Podman 5.7.0": "running"}

func covStateInspect(t *testing.T, state map[string]any) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(covHealthyInspect(covRuntimeRef)), &body); err != nil {
		t.Fatal(err)
	}
	body["State"] = state
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A crew start that meets its container on the way down waits for the end and
// starts the same container: it neither hands out the dying one nor makes a
// second one.
func TestEnsureCrewRuntime_WaitsForStoppingContainer(t *testing.T) {
	t.Parallel()
	for name, status := range stoppingShapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := covRTConfig(t)
			covCrewBindDirs(t, cfg)
			stopping := covStateInspect(t, map[string]any{"Status": status, "Running": false, "Pid": 42})
			exited := covStateInspect(t, map[string]any{"Status": "exited", "Running": false, "Pid": 0})
			running := covStateInspect(t, map[string]any{"Status": "running", "Running": true, "Pid": 43})
			f := &covRT{listBody: covExistingList(status)}
			ended, started, early := false, false, false
			f.inspectFn = func(call int) (string, int) {
				switch {
				case started:
					return running, http.StatusOK
				case call > 2:
					ended = true
					return exited, http.StatusOK
				}
				return stopping, http.StatusOK
			}
			f.startFn = func(string) int {
				early = early || !ended
				started = true
				return http.StatusNoContent
			}
			id, err := f.provider(t, cfg).EnsureCrewRuntime(t.Context(), covTeam())
			if err != nil {
				t.Fatalf("EnsureCrewRuntime: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if id != "old-cid" || !slices.Equal(f.starts, []string{"old-cid"}) || early {
				t.Errorf("id = %q, starts = %v, started before its end = %v; want old-cid started once after it ended", id, f.starts, early)
			}
			if len(f.creates) != 0 || len(f.deletes) != 0 {
				t.Errorf("creates = %d, deletes = %v; want the same container kept", len(f.creates), f.deletes)
			}
		})
	}
}

// A stop that does not end must not hang the start past its deadline, and must
// not be answered with a second container.
func TestEnsureCrewRuntime_StopThatNeverEnds(t *testing.T) {
	t.Parallel()
	for name, status := range stoppingShapes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := covRTConfig(t)
			covCrewBindDirs(t, cfg)
			stopping := covStateInspect(t, map[string]any{"Status": status, "Running": false, "Pid": 42})
			f := &covRT{listBody: covExistingList(status), inspectFn: func(int) (string, int) { return stopping, http.StatusOK }}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			id, err := f.provider(t, cfg).EnsureCrewRuntime(ctx, covTeam())
			if err == nil {
				t.Errorf("a stopping container was handed out as ready: %q", id)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.starts) != 0 || len(f.creates) != 0 || len(f.deletes) != 0 {
				t.Errorf("starts = %v, creates = %d, deletes = %v; want none", f.starts, len(f.creates), f.deletes)
			}
		})
	}
}

// Without a deadline of the caller's own, the wait has one.
func TestEnsureCrewRuntime_StopWaitIsBounded(t *testing.T) {
	t.Parallel()
	cfg := covRTConfig(t)
	covCrewBindDirs(t, cfg)
	stopping := covStateInspect(t, map[string]any{"Status": "stopping", "Running": false, "Pid": 42})
	f := &covRT{listBody: covExistingList("stopping"), inspectFn: func(int) (string, int) { return stopping, http.StatusOK }}
	p := f.provider(t, cfg)
	p.stopSettle = 300 * time.Millisecond
	if _, err := p.EnsureCrewRuntime(t.Context(), covTeam()); err == nil || !strings.Contains(err.Error(), "still stopping") {
		t.Fatalf("err = %v, want the unfinished stop named", err)
	}
}

// A container removed at the end of its stop leaves its name free, so exactly
// one new container is created.
func TestEnsureCrewRuntime_StoppingContainerIsRemoved(t *testing.T) {
	t.Parallel()
	cfg := covRTConfig(t)
	covCrewBindDirs(t, cfg)
	stopping := covStateInspect(t, map[string]any{"Status": "stopping", "Running": false, "Pid": 42})
	running := covStateInspect(t, map[string]any{"Status": "running", "Running": true, "Pid": 43})
	f := &covRT{listBody: covExistingList("stopping")}
	f.inspectFn = func(call int) (string, int) {
		switch {
		case len(f.creates) > 0:
			return running, http.StatusOK
		case call > 1:
			return `{"message":"no such container"}`, http.StatusNotFound
		}
		return stopping, http.StatusOK
	}
	id, err := f.provider(t, cfg).EnsureCrewRuntime(t.Context(), covTeam())
	if err != nil {
		t.Fatalf("EnsureCrewRuntime: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	crews := 0
	for _, name := range f.createNames { // volume preparation creates unnamed helpers
		if name == "crewship-team-alpha-crew1" {
			crews++
		}
	}
	if id == "old-cid" || crews != 1 {
		t.Errorf("id = %q, created = %q; want one new crew container", id, f.createNames)
	}
}
