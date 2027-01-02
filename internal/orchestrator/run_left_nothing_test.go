package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

type lookProc struct {
	env, comm, state string
	closed           bool
	uid, ppid, start int
}

func writeLookProc(t *testing.T, root string, pid int, p lookProc) {
	t.Helper()
	if p.uid == 0 {
		p.uid = os.Getuid()
	}
	for text, def := range map[*string]string{&p.state: "S", &p.comm: "x"} {
		if *text == "" {
			*text = def
		}
	}
	if p.start == 0 {
		p.start = 500
	}
	dir := filepath.Join(root, fmt.Sprint(pid))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"status": fmt.Sprintf("Name:\t%s\nState:\t%s (x)\nUid:\t%d\t%d\t%d\t%d\n", p.comm, p.state, p.uid, p.uid, p.uid, p.uid),
		"stat":   fmt.Sprintf("%d (%s) %s %d %d %d%s %d 0 0\n", pid, p.comm, p.state, p.ppid, pid, pid, strings.Repeat(" 0", 15), p.start),
	}
	if !p.closed { // else it cannot be opened, also not by root
		files["environ"] = p.env
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The look runs as a real shell over a made-up process table: process 1 and
// what the case adds from number 100 on. The run's CLI started at 400.
func TestLeftProcessProbe(t *testing.T) {
	const run = "run_left_1"
	home := "HOME=/crew/runs/eva/" + run + "\x00PATH=/bin\x00"
	other, script := NewRunID(), t.TempDir() // both at work
	for file, record := range map[string]string{directRunPIDFile(other): "50 200\n", filepath.Join(script, "pid"): "50"} {
		if err := os.WriteFile(file, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(file) })
	}
	other = "HOME=/crew/runs/eva/" + other + "\x00"
	ended := "HOME=/crew/runs/eva/" + NewRunID() + "\x00"
	stranger := os.Getuid() + 1
	for _, tc := range []struct {
		name  string
		procs []lookProc
		want  string
	}{
		{"nobody", nil, "NOTHING"},
		{"another run", []lookProc{{env: other, ppid: 1}}, "NOTHING"},
		{"a routine's script", []lookProc{{env: "A=1\x00" + ScriptControlEnv + "=" + script + "\x00", ppid: 1}}, "NOTHING"},
		{"a script that has ended", []lookProc{{env: "A=1\x00" + ScriptControlEnv + "=" + script + "-gone\x00", ppid: 1}}, "UNKNOWN"},
		{"an ended run's mark on a later process", []lookProc{{env: ended, ppid: 1}}, "UNKNOWN"},
		{"a server from an earlier run", []lookProc{{env: ended, ppid: 1, start: 300}}, "NOTHING"},
		{"a session in the terminal server of an earlier run", []lookProc{{env: ended, ppid: 1, start: 300, comm: "tmux: server"}, {env: ended, ppid: 100}}, "UNKNOWN"},
		{"a detached command of the run", []lookProc{{env: other, ppid: 1}, {env: home, ppid: 1}}, "LEFT"},
		{"one with an empty environment", []lookProc{{env: "PATH=/bin\x00", ppid: 1}}, "UNKNOWN"},
		{"one with a HOME of its own", []lookProc{{env: "HOME=/workspace/db\x00", ppid: 1}}, "UNKNOWN"},
		{"one that wrote over its environment", []lookProc{{ppid: 1}}, "UNKNOWN"},
		{"its child", []lookProc{{env: other, ppid: 1}, {ppid: 100}}, "UNKNOWN"},
		{"a helper older than the run", []lookProc{{ppid: 1, start: 399}}, "NOTHING"},
		{"another user's helper", []lookProc{{env: "A=1\x00", ppid: 1, uid: stranger}}, "NOTHING"},
		{"another exec and its child", []lookProc{{env: "A=1\x00"}, {env: "A=1\x00", ppid: 100}}, "NOTHING"},
		{"one of ours is closed to us", []lookProc{{closed: true, ppid: 1}}, "UNKNOWN"},
		{"an ended one", []lookProc{{closed: true, ppid: 1, state: "Z"}}, "NOTHING"},
		{"another user's is closed", []lookProc{{closed: true, ppid: 1, uid: stranger}}, "NOTHING"},
		{"closed and left", []lookProc{{closed: true, ppid: 1}, {env: home, ppid: 1}}, "LEFT"},
		{"the shared terminal server and another run's pane", []lookProc{{env: home, ppid: 1, comm: "tmux: server"}, {env: other, ppid: 100}}, "NOTHING"},
		{"a command in its session", []lookProc{{env: home, ppid: 1, comm: "tmux: server"}, {env: home, ppid: 100}}, "LEFT"},
		{"a variable that quotes a run at work", []lookProc{{env: "NOTE=dump\n" + strings.TrimSuffix(other, "\x00") + "\nend\x00", ppid: 1}}, "UNKNOWN"},
		{"one behind an environment without an end", []lookProc{{env: strings.TrimSuffix(other, "\x00"), ppid: 1}, {env: "PATH=/bin\x00", ppid: 1}}, "UNKNOWN"},
		{"a name that breaks the table", []lookProc{{env: other, ppid: 1, comm: "a\nb"}}, "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
			writeLookProc(t, root, 50, lookProc{start: 200, state: "R"}) // the other run's CLI
			for i, p := range tc.procs {
				writeLookProc(t, root, 100+i, p)
			}
			out, err := exec.Command("sh", "-c", "crewship_since=400\n"+LeftProcessProbe(run, root)).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("%q, %v; want %s", out, err, tc.want)
			}
		})
	}
	t.Run("nobody knows when the run started", func(t *testing.T) {
		for start, want := range map[int]string{100: "NOTHING", 500: "UNKNOWN"} {
			root := t.TempDir()
			writeLookProc(t, root, 1, lookProc{start: 10})
			writeLookProc(t, root, 100, lookProc{ppid: 1, start: start})
			out, err := exec.Command("sh", "-c", LeftProcessProbe(run, root)).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != want {
				t.Fatalf("started at %d: %q, %v; want %s", start, out, err, want)
			}
		}
	})
	t.Run("the environments cannot be read to the end", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		writeLookProc(t, root, 1, lookProc{start: 10})
		writeLookProc(t, root, 50, lookProc{start: 200})
		writeLookProc(t, root, 100, lookProc{env: other, ppid: 1})
		if err := os.WriteFile(filepath.Join(bin, "tr"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		c := exec.Command("/bin/sh", "-c", "crewship_since=400\n"+LeftProcessProbe(run, root))
		c.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
		if out, err := c.Output(); err != nil || strings.TrimSpace(string(out)) != "UNKNOWN" {
			t.Fatalf("%q, %v", out, err)
		}
	})
	t.Run("an image without the tools", func(t *testing.T) {
		for _, missing := range []string{"id", "tr", "grep", "cat", "awk"} {
			root, bin := t.TempDir(), t.TempDir()
			for _, tool := range []string{"id", "tr", "grep", "cat", "awk"} {
				if path, err := exec.LookPath(tool); err != nil {
					t.Fatal(err)
				} else if tool != missing {
					if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
						t.Fatal(err)
					}
				}
			}
			c := exec.Command("/bin/sh", "-c", LeftProcessProbe(run, root))
			c.Env = []string{"PATH=" + bin}
			if out, err := c.Output(); err != nil || strings.TrimSpace(string(out)) != "UNKNOWN" {
				t.Fatalf("without %s: %q, %v", missing, out, err)
			}
		}
	})
}

// Every confirmed stop a person asked for looks once for what it left behind.
func TestStopAdmitsWhatItCannotRuleOut(t *testing.T) {
	loc := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-1"}
	for _, tc := range []struct {
		name, answer string
		err          error
		asked, left  bool
	}{
		{"nothing is left", "NOTHING", nil, true, false},
		{"a process is left", "LEFT", nil, true, true},
		{"it is not clear", "UNKNOWN", nil, true, true},
		{"no answer", "", nil, true, true},
		{"nobody can look", "", errors.New("exec failed"), true, true},
		{"nobody asked for the stop", "LEFT", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var signalled, looks atomic.Int32
			o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if script := strings.Join(cfg.Cmd, " "); strings.Contains(script, "crewship_left=") {
					looks.Add(1)
					if strings.Contains(script, "kill ") {
						t.Error("the look sends a signal")
					}
					return covResult("look", tc.answer), tc.err
				} else if strings.Contains(script, "crewship_since=$crewship_stamp") {
					signalled.Add(1)
				}
				return covResult("stop", "ABSENT"), nil
			}}, newMemState(), covQuietLogger())
			if tc.asked {
				o.stopRequests.request(loc.RunID)
			}
			for range 2 {
				if stopped, err := o.StopRunAt(t.Context(), loc); err != nil || !stopped {
					t.Fatalf("stopped %v, %v", stopped, err)
				}
			}
			if got := o.StopLeftCommands(loc.RunID); got != tc.left {
				t.Fatalf("admitted %v, want %v", got, tc.left)
			}
			if (looks.Load() > 0) != tc.asked || (signalled.Load() > 0) != tc.asked || (tc.answer == "NOTHING" && looks.Load() != 1) {
				t.Fatalf("%d looks, %d stops from the start of the run", looks.Load(), signalled.Load())
			}
		})
	}
}

// Without the word of the runtime the run's own exec has to be ruled out too.
func TestLookAtExecs(t *testing.T) {
	const run = "run_left_1"
	home := "HOME=/crew/runs/eva/" + run + "\x00"
	other := NewRunID()
	if err := os.WriteFile(directRunPIDFile(other), []byte("50 200\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(directRunPIDFile(other)) })
	for _, tc := range []struct {
		name  string
		procs []lookProc
		want  string
	}{
		{"nobody", nil, "NOTHING"},
		{"the agent", []lookProc{{env: home}}, "LEFT"},
		{"the agent closed to us", []lookProc{{closed: true}}, "UNKNOWN"},
		{"the agent without its environment", []lookProc{{}}, "UNKNOWN"},
		{"the agent from the first moment of the container", []lookProc{{closed: true, start: 11}}, "UNKNOWN"},
		{"a child of its closed exec", []lookProc{{closed: true, state: "Z"}, {env: "A=1\x00", ppid: 100}}, "UNKNOWN"},
		{"another protected agent", []lookProc{{env: "HOME=/crew/runs/eva/" + NewRunID() + "\x00"}}, "UNKNOWN"},
		{"another run at work", []lookProc{{env: "HOME=/crew/runs/eva/" + other + "\x00"}}, "NOTHING"},
		{"an ended exec", []lookProc{{closed: true, state: "Z"}}, "NOTHING"},
		{"a service of another user", []lookProc{{env: "A=1\x00", uid: os.Getuid() + 1}}, "NOTHING"},
		{"a helper of the container", []lookProc{{env: "A=1\x00", ppid: 1, start: 11}}, "NOTHING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
			writeLookProc(t, root, 50, lookProc{env: "HOME=/crew/runs/eva/" + other + "\x00", start: 200, state: "R"})
			for i, p := range tc.procs {
				writeLookProc(t, root, 100+i, p)
			}
			out, err := exec.Command("sh", "-c", lookAtExecs+LeftProcessProbe(run, root)).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("%q, %v; want %s", out, err, tc.want)
			}
		})
	}
}

// The environment of the container must not choose where the look begins or what
// it leaves out.
func TestLookIgnoresTheEnvironmentOfTheContainer(t *testing.T) {
	root := t.TempDir()
	writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
	writeLookProc(t, root, 100, lookProc{closed: true, ppid: 1})
	c := exec.Command("sh", "-c", lookAtExecs+LeftProcessProbe("run_left_1", root))
	c.Env = append(os.Environ(), "crewship_since=99999", "crewship_execs=")
	if out, err := c.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "UNKNOWN" {
		t.Errorf("strict look: %q, %v", out, err)
	}
	var script string
	o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		script = cfg.Cmd[len(cfg.Cmd)-1]
		return covResult("look", "NOTHING"), nil
	}}, newMemState(), covQuietLogger())
	if !o.runLeftNothing(t.Context(), RunState{ID: "run-1", AgentSlug: "eva", ContainerID: "c"}) {
		t.Fatal("the look found something")
	}
	if !strings.HasPrefix(script, "crewship_since=''; crewship_execs=''\n") {
		t.Errorf("look after a stop starts with %.60q", script)
	}
}

// A process that is there but cannot be read may be the one in question.
func TestLookDoesNotSkipWhatItCannotRead(t *testing.T) {
	stranger := os.Getuid() + 1
	for _, tc := range []struct {
		name string
		proc lookProc
		gone []string // files of the process that cannot be read
		want string
	}{
		{"no stat", lookProc{}, []string{"stat"}, "UNKNOWN"},
		{"no status", lookProc{}, []string{"status"}, "UNKNOWN"},
		{"no stat of another user's", lookProc{uid: stranger}, []string{"stat"}, "UNKNOWN"},
		{"readable and another user's", lookProc{uid: stranger}, nil, "NOTHING"},
		{"ended meanwhile", lookProc{}, []string{"stat", "status", "environ", ""}, "NOTHING"},
	} {
		for _, loadavg := range []string{"", "0.00 0.00 0.00 1/2 100\n"} { // whether new numbers can be followed
			for prefix, kind := range map[string]string{lookAtExecs: "exec", "crewship_since=400\n": "after a stop"} {
				t.Run(tc.name+", "+kind+map[bool]string{true: ", no last number"}[loadavg == ""], func(t *testing.T) {
					root := t.TempDir()
					writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
					tc.proc.ppid = 1
					writeLookProc(t, root, 100, tc.proc)
					for _, file := range tc.gone {
						path := filepath.Join(root, "100", file)
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
						if tc.want == "UNKNOWN" { // there, but reading it fails for root too
							if err := os.Mkdir(path, 0o755); err != nil {
								t.Fatal(err)
							}
						}
					}
					if loadavg != "" {
						if err := os.WriteFile(filepath.Join(root, "loadavg"), []byte(loadavg), 0o644); err != nil {
							t.Fatal(err)
						}
					}
					out, err := exec.Command("sh", "-c", prefix+LeftProcessProbe("run_left_1", root)).CombinedOutput()
					if err != nil || strings.TrimSpace(string(out)) != tc.want {
						t.Fatalf("%q, %v; want %s", out, err, tc.want)
					}
				})
			}
		}
	}
}

// Podman shows the look, the agent's exec and every other one in session 0. That
// makes none of them part of the look.
func TestLookTellsItsOwnProcessesWithoutASession(t *testing.T) {
	const run = "run_left_1"
	for name, tc := range map[string]struct{ env, want string }{
		"the agent":            {"HOME=/crew/runs/eva/" + run + "\x00", "LEFT"},
		"one nobody can judge": {"A=1\x00", "UNKNOWN"},
		"only the look":        {"", "NOTHING"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			stat := func(pid, parent string) string {
				return pid + " (sh) S " + parent + " 0 0" + strings.Repeat(" 0", 15) + " 500 0 0"
			}
			writeLookProc(t, root, 1, lookProc{env: "PATH=/bin\x00", start: 10})
			if tc.env != "" {
				writeLookProc(t, root, 100, lookProc{env: tc.env})
				if err := os.WriteFile(filepath.Join(root, "100", "stat"), []byte(stat("100", "0")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// The look itself and a helper of it, which is nobody's business.
			own := "for crewship_t in \"$$ 0\" \"999 $$\"; do set -- $crewship_t; mkdir " + root + "/$1; echo \"" + stat("$1", "$2") + "\" >" + root + "/$1/stat; " +
				"printf 'Uid:\\t%s\\n' \"$(id -u)\" >" + root + "/$1/status; printf 'A=1\\000' >" + root + "/$1/environ; done\n"
			out, err := exec.Command("sh", "-c", own+lookAtExecs+LeftProcessProbe(run, root)).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("%q, %v; want %s", out, err, tc.want)
			}
		})
	}
}
