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
			script := strings.ReplaceAll(runTreeStopProbe(pidFile, agentHomeDir("eva", run), noStopSignal, []string{sinceRunStart}, false), "/proc/", root+"/")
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

// A detached command changes while the stop reads: it hands over to a child, or
// is just being replaced by exec. Its CLI had number 899990 and is gone. Nobody
// may call such a run ended, and a neighbour that does the same is no reason to
// doubt it, unless it leaves orphans all the time: they could be the run's.
func TestStopDoesNotMissACommandThatChangesWhileItIsRead(t *testing.T) {
	const run = "run_left_1"
	pidFile := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(pidFile, []byte("899990 400\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	const (
		own, other     = "eva/" + run, "bob/run_other"
		listed, judged = `*/1/stat) hop;;`, `"$root/$n/environ") hop;;`
		always         = 1000
	)
	for _, tc := range []struct {
		name, when, home string
		last             int // number the kernel gave out, 0: it does not tell
		hops, parent     int
		want             string
	}{
		{"after the list of processes was made", listed, own, 800, always, 1, "PRESENT"},
		{"after the list, once, and the numbers start again", listed, own, 30000, 1, 1, "PRESENT"},
		{"after the list, once, and nobody tells the numbers", listed, own, 0, 1, 1, "PRESENT"},
		{"after each list, and nobody tells the numbers", listed, own, 0, always, 1, "UNKNOWN"},
		// Every new scan must see a gap beyond the catch-up limit.
		{"after the list, and too many numbers are gone", `*/1/stat) hop; echo "0 0 0 1/9 $((800+(m-800)*9000))" > "$root/loadavg";;`, own, 800, always, 1, "UNKNOWN"},
		{"before its environment is read", judged, own, 800, always, 1, "UNKNOWN"},
		{"while exec replaces it", `"$root/$n/environ") [ -e "$root/full" ] || { mv "$root/$n/environ" "$root/full"; : > "$root/$n/environ"; "$cat" "$1"; "$cat" "$root/full" > "$root/$n/environ"; exit 0; };;`, own, 800, always, 1, "PRESENT"},
		{"a neighbour's command", judged, other, 800, always, 700, "ABSENT"},
		{"a neighbour's orphans without end", judged, other, 800, always, 1, "UNKNOWN"},
		{"a neighbour's orphans for a while", judged, other, 800, 5, 1, "ABSENT"},
		{"nobody tells the numbers and nothing changes", `never) ;;`, other, 0, 0, 1, "ABSENT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			look := func(script func(root string) string) string {
				root, bin := t.TempDir(), t.TempDir()
				writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
				writeLookProc(t, root, 700, lookProc{env: "HOME=/crew/runs/bob/run_other\x00", ppid: 1, start: 20})
				writeLookProc(t, root, 800, lookProc{env: "HOME=" + containerRunHomeRoot + "/" + tc.home + "\x00", ppid: tc.parent})
				files := map[string]string{"now": "800\n"}
				if tc.last != 0 {
					files["loadavg"] = fmt.Sprintf("0 0 0 1/9 %d\n", tc.last)
				}
				for name, text := range files {
					if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				// The list is in the arguments already when this runs.
				hook := "#!/bin/sh\nroot='" + root + "'; cat='" + cat + "'; read -r n < \"$root/now\"\n" + `hop() {
 m=$((n+1)); [ "$n" -lt ` + fmt.Sprint(800+tc.hops) + ` ] || return
 mkdir "$root/$m"; mv "$root/$n/environ" "$root/$m/environ"
 sed "s/^$n /$m /" "$root/$n/stat" > "$root/$m/stat"; "$cat" "$root/$n/status" > "$root/$m/status"
 rm "$root/$n/stat" "$root/$n/status"; rmdir "$root/$n"
 [ ! -e "$root/loadavg" ] || echo "0 0 0 1/9 $m" > "$root/loadavg"; echo "$m" > "$root/now"
}
case "$1" in ` + tc.when + ` esac
exec "$cat" "$@"
`
				if err := os.WriteFile(filepath.Join(bin, "cat"), []byte(hook), 0o700); err != nil {
					t.Fatal(err)
				}
				self := `mkdir "` + root + `/$$"; echo "$$ (sh) S 1 $$ $$` + strings.Repeat(" 0", 15) + ` 950 0 0" > "` + root + `/$$/stat"; `
				c := exec.Command("/bin/sh", "-c", self+script(root))
				c.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
				began := time.Now()
				out, err := c.CombinedOutput()
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				if took := time.Since(began); took > 20*time.Second {
					t.Errorf("one look took %s", took)
				}
				answer := strings.Fields(string(out))
				if len(answer) == 0 {
					t.Fatal("no answer")
				}
				return answer[len(answer)-1]
			}
			home, known := agentHomeDir("eva", run), []string{sinceRunStart}
			for kind, probe := range map[string]string{
				"direct":  runTreeStopProbe(pidFile, home, noStopSignal, known, false),
				"managed": runTreeStopProbe(pidFile, home, noStopSignal, known, true),
				"pane":    runPaneStopProbe(pidFile, home, noStopSignal, known),
			} {
				want := tc.want
				if kind == "pane" && want == "ABSENT" {
					want = "NEXT" // the terminal server is asked too
				}
				got := look(func(root string) string {
					return strings.ReplaceAll(probe, "/proc/", root+"/") + "echo NEXT"
				})
				if got != want {
					t.Errorf("%s: the answer is %q, want %s", kind, got, want)
				}
			}
			if tc.home == own {
				if got := look(func(root string) string { return "crewship_since=400\n" + LeftProcessProbe(run, root) }); got == "NOTHING" {
					t.Error("the look for what is left found nothing")
				}
			}
		})
	}
}
