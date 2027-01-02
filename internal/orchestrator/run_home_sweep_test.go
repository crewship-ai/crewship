package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

// sweepContainer runs the sweep's own scripts on a temporary tree. A run is
// alive when it is named in alive.
func sweepContainer(t *testing.T, root string, alive *[]string) *covContainer {
	t.Helper()
	return &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		script := cfg.Cmd[2]
		if script != listRunHomesScript && !strings.HasPrefix(script, "rm -rf ") {
			for _, id := range *alive {
				if strings.Contains(script, id) {
					return covResult("probe", "PRESENT\n"), nil
				}
			}
			return covResult("probe", "ABSENT\n"), nil
		}
		script = strings.NewReplacer(containerRunHomeRoot, root+containerRunHomeRoot, "/secrets", root+"/secrets").Replace(script)
		out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Errorf("%s: %v\n%s", script, err, out)
		}
		return covResult("sh", string(out)), nil
	}}
}

// twoContainers is the crew's container and the one it had before.
type twoContainers struct {
	*covContainer
	earlier string // state of the earlier one; empty: it is gone
}

func (c *twoContainers) ContainerStatus(ctx context.Context, id string) (*provider.ContainerStatus, error) {
	if id == "crew" {
		return c.covContainer.ContainerStatus(ctx, id)
	}
	if c.earlier == "" {
		return nil, provider.ErrContainerNotFound
	}
	return &provider.ContainerStatus{ID: id, State: c.earlier}, nil
}

func TestSweepRemovesOnlyTheFilesOfRunsProvenOver(t *testing.T) {
	root := t.TempDir()
	alive := []string{"run-alive"}
	c := &twoContainers{sweepContainer(t, root, &alive), "unknown"}
	o := New(c, newMemState(), covQuietLogger())
	record := func(run RunState) {
		run.AgentID, run.AgentSlug = "agent", "ada"
		if run.ContainerID == "" {
			run.ContainerID = "crew"
		}
		raw, _ := json.Marshal(run)
		if err := o.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
			t.Fatal(err)
		}
	}
	memory := filepath.Join(root, "crew/agents/ada/.memory")
	if err := os.MkdirAll(memory, 0o700); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		_, err := os.Stat(filepath.Join(root, "crew/runs/ada", id, openCodeMCPValueDir, "0"))
		return err == nil
	}
	record(RunState{ID: "run-crashed", Status: "cancelled"})
	record(RunState{ID: "run-collected", Status: "completed", Output: &RunOutputState{Version: 2, RetainedResult: &runoutput.Snapshot{}}})
	record(RunState{ID: "run-recovering", Status: "running"})
	record(RunState{ID: "run-alive", Status: "error"})
	record(RunState{ID: "run-mine", Status: "error"})
	record(RunState{ID: "run-other-container", Status: "error", ContainerID: "earlier"})
	retainRunHome("crew", "ada", "run-mine")
	t.Cleanup(func() { releaseRunHome("crew", "ada", "run-mine") })
	all := []string{"run-crashed", "run-collected", "run-no-record", "run-recovering", "run-alive", "run-mine", "run-other-container"}
	for _, id := range all {
		for _, dir := range []string{filepath.Join("crew/runs/ada", id, openCodeMCPValueDir), filepath.Join("secrets/ada", id)} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, dir, "0"), []byte("value"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(memory, filepath.Join(root, "crew/runs/ada", id, ".memory")); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := o.SweepDeadRunHomes(t.Context())
	if err != nil || removed != 3 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	gone := []string{"run-crashed", "run-collected", "run-no-record"}
	for _, id := range all {
		if exists(id) == slices.Contains(gone, id) {
			t.Errorf("%s: kept = %v", id, exists(id))
		}
		_, err := os.Stat(filepath.Join(root, "secrets/ada", id))
		if kept := err == nil; kept == slices.Contains(gone, id) {
			t.Errorf("%s: secrets kept = %v", id, kept)
		}
	}
	if _, err := os.Stat(memory); err != nil {
		t.Errorf("the agent's memory went with the run: %v", err)
	}

	// What was undecided is looked at again once recovery has ended it.
	record(RunState{ID: "run-recovering", Status: "cancelled"})
	c.earlier = ""
	alive = nil
	if removed, err := o.SweepDeadRunHomes(t.Context()); err != nil || removed != 3 {
		t.Fatalf("second pass removed %d, %v", removed, err)
	}
	if !exists("run-mine") {
		t.Error("a run this server answers for lost its HOME")
	}
	// Nothing undecided is left, so the container is not asked any more.
	calls := len(c.snapshotCalls())
	if _, err := o.SweepDeadRunHomes(t.Context()); err != nil || len(c.snapshotCalls()) != calls {
		t.Errorf("a clean container was looked at again: %v", err)
	}
}

func TestSweepKeepsEverythingWithoutAnAnswer(t *testing.T) {
	for name, out := range map[string]string{"cut list": "ada/run-1\n", "no probe answer": "ada/run-1\nEND\n"} {
		t.Run(name, func(t *testing.T) {
			c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if cfg.Cmd[2] == listRunHomesScript {
					return covResult("list", out), nil
				}
				if strings.HasPrefix(cfg.Cmd[2], "rm ") {
					t.Error("files were removed without proof")
				}
				return covResult("probe", ""), nil
			}}
			o := New(c, newMemState(), covQuietLogger())
			o.runHomeSweep.note("crew")
			if removed, _ := o.SweepDeadRunHomes(t.Context()); removed != 0 || len(o.runHomeSweep.pending()) != 1 {
				t.Errorf("removed %d, pending %v", removed, o.runHomeSweep.pending())
			}
		})
	}
}

// Whatever lies at the folder's name is replaced, never written through.
func TestOpenCodeMCPValuesReplaceTheirFolder(t *testing.T) {
	home := t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(home, openCodeMCPValueDir)); err != nil {
		t.Fatal(err)
	}
	req := AgentRunRequest{AgentSlug: "ada", RunID: "run-1"}
	c := &covContainer{}
	if err := writeOpenCodeMCPValues(t.Context(), c, "ct", req, []string{"printf x > '" + openCodeMCPValuePath(req) + "/0'"}); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(covStdin(c.snapshotCalls()[0]), agentHomeDir("ada", "run-1"), home)
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
		t.Error("the values were written through a link")
	}
	if info, err := os.Lstat(filepath.Join(home, openCodeMCPValueDir, "0")); err != nil || info.Mode() != 0o600 {
		t.Errorf("value file: %v %v", info, err)
	}
}
