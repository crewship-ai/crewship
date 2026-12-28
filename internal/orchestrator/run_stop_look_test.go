package orchestrator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// lookAsShell runs script over the made-up process table in root and returns
// its answer and how many programs it started. The shell enters itself there.
func lookAsShell(t *testing.T, root, script string) (answer []string, programs int) {
	t.Helper()
	bin := t.TempDir()
	count := filepath.Join(bin, "count")
	for _, tool := range []string{"awk", "tr", "cat", "sed", "grep", "id"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\necho "+tool+" >> "+count+"\nexec "+path+" \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self := `mkdir "` + root + `/$$"; echo "$$ (sh) S 1 $$ $$` + strings.Repeat(" 0", 15) + ` 950 0 0" > "` + root + `/$$/stat"; `
	c := exec.Command("/bin/sh", "-c", self+script)
	c.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	raw, _ := os.ReadFile(count)
	return strings.Fields(string(out)), strings.Count(string(raw), "\n")
}

// What a person's stop takes for a detached command of the run. Its CLI had
// number 899990, started at 400 and is gone. Nothing is signalled.
func TestStopRecognisesTheRunsOwnEnvironment(t *testing.T) {
	const run = "run_left_1"
	home := "HOME=" + agentHomeDir("eva", run)
	pidFile := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(pidFile, []byte("899990 400\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, env string
		own       bool
	}{
		{"its own", "A=1\x00" + home + "\x00", true},
		{"its own, the last one without an end", "A=1\x00" + home, true},
		{"a neighbour with a copy of it in a variable", "NOTE=dump\n" + home + "\nend\x00HOME=/crew/runs/bob/run_other\x00", false},
		{"a longer HOME", home + "0\x00", false},
		{"a session of the terminal server", home + "\x00TMUX=/tmp/x,1,0\x00", false},
		{"nothing", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
			for pid := range 60 { // each belongs to somebody else and has no end of its own
				writeLookProc(t, root, 700+pid, lookProc{env: "HOME=/crew/runs/bob/run_other", ppid: 1})
			}
			writeLookProc(t, root, 800, lookProc{env: tc.env, ppid: 1})
			writeLookProc(t, root, 801, lookProc{env: "PATH=/bin\x00", ppid: 1})
			script := strings.ReplaceAll(runTreeStopProbe(pidFile, agentHomeDir("eva", run), noStopSignal, []string{sinceRunStart}), "/proc/", root+"/")
			answer, programs := lookAsShell(t, root, script)
			if got := slices.Contains(answer, "800:500"); got != tc.own {
				t.Fatalf("taken for its own: %v; %q", got, answer)
			}
			for _, word := range answer {
				if strings.HasSuffix(word, ":500") && word != "800:500" {
					t.Fatalf("a neighbour is among them: %q", answer)
				}
			}
			// One reads each environment, once although the table is read again.
			if programs > 62+15 {
				t.Fatalf("%d programs for 62 processes", programs)
			}
		})
	}
}

// The helpers of the stop itself are young processes too.
func TestStopDoesNotJudgeItsOwnHelpers(t *testing.T) {
	table := ""
	for _, p := range []struct{ pid, ppid, sess, start int }{{1, 0, 1, 10}, {50, 0, 50, 500}, {51, 50, 50, 500}, {52, 51, 50, 500}, {60, 1, 60, 500}} {
		table += fmt.Sprintf("%d (sh) S %d %d %d%s %d 0 0\n", p.pid, p.ppid, p.pid, p.sess, strings.Repeat(" 0", 15), p.start)
	}
	c := exec.Command("awk", "-v", "self=50", "-v", "root=10", "-v", "stamp=100", "-v", "want=", "-v", "since=400", runTreeAwk)
	c.Stdin = strings.NewReader(table)
	out, err := c.CombinedOutput()
	if err != nil || !slices.Contains(strings.Fields(string(out)), "+60:500") || strings.Count(string(out), "+") != 1 {
		t.Fatalf("%q, %v", out, err)
	}
}

// A crew can run many processes; the look has a short limit.
func TestLeftProcessLookReadsEachEnvironmentOnce(t *testing.T) {
	other := NewRunID()
	if err := os.WriteFile(directRunPIDFile(other), []byte("50 200\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(directRunPIDFile(other)) })
	root := t.TempDir()
	writeLookProc(t, root, 1, lookProc{start: 10})
	writeLookProc(t, root, 50, lookProc{start: 200})
	for pid := range 60 {
		writeLookProc(t, root, 100+pid, lookProc{env: "HOME=/crew/runs/eva/" + other + "\x00", ppid: 1})
	}
	answer, programs := lookAsShell(t, root, "crewship_since=400\n"+LeftProcessProbe("run_left_1", root))
	if len(answer) != 1 || answer[0] != "NOTHING" || programs > 60+15 {
		t.Fatalf("%q with %d programs", answer, programs)
	}
}

// Two owners confirm the same stop: the run itself and the agent's stop. The
// second one waits for the look of the first instead of calling the stop clean.
func TestSecondConfirmationWaitsForTheLook(t *testing.T) {
	loc := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-1"}
	looking, goOn := make(chan struct{}, 8), make(chan struct{})
	o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "crewship_left=") {
			looking <- struct{}{}
			<-goOn
			return covResult("look", "LEFT"), nil
		}
		return covResult("stop", "ABSENT"), nil
	}}, newMemState(), covQuietLogger())
	o.stopRequests.request(loc.RunID)
	confirm := func() <-chan bool {
		left := make(chan bool, 1)
		go func() {
			_, _ = o.StopRunAt(t.Context(), loc)
			left <- o.StopLeftCommands(loc.RunID)
		}()
		return left
	}
	first := confirm()
	<-looking
	second := confirm()
	select {
	case left := <-second:
		t.Errorf("answered while the first one still looks: may still finish = %v", left)
	case <-time.After(300 * time.Millisecond):
	}
	close(goOn)
	if !<-first {
		t.Error("the first confirmation is clean")
	}
	if !t.Failed() && !<-second {
		t.Error("the second confirmation is clean")
	}
}
