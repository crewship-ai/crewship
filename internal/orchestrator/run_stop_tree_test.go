package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

func statLine(pid, name, state, parent, group, start string) string {
	return sessionLine(pid, name, state, parent, group, "0", start)
}

func sessionLine(pid, name, state, parent, group, session, start string) string {
	return pid + " (" + name + ") " + state + " " + parent + " " + group + " " + session + strings.Repeat(" 0", 15) + " " + start + " 0 0\n"
}

// The selection from a process table: whole tree, own groups and strange names
// included; no zombie, no reused number, no neighbour.
func TestRunTreeSelectsExactlyTheRun(t *testing.T) {
	table := statLine("1", "init", "S", "0", "1", "1") +
		statLine("10", "agent) (x --print", "S", "1", "10", "100") +
		statLine("11", "rg", "S", "10", "10", "110") +
		statLine("12", "bash", "S", "10", "12", "120") +
		statLine("13", "sleep", "S", "12", "12", "130") +
		statLine("14", "ended", "Z", "12", "14", "140") +
		statLine("20", "crewship-sidecar", "S", "1", "20", "200") +
		statLine("21", "other agent", "S", "1", "21", "210") +
		statLine("30", "reused", "S", "1", "30", "999") +
		statLine("40", "orphan", "S", "1", "40", "400") +
		statLine("41", "its child", "S", "40", "41", "410") +
		statLine("50", "sh", "S", "0", "50", "500")
	pick := func(table, self, root, stamp, want string) []string {
		cmd := exec.Command("awk", "-v", "self="+self, "-v", "root="+root, "-v", "stamp="+stamp, "-v", "want="+want, "-v", "since=205", runTreeAwk)
		cmd.Stdin = strings.NewReader(table)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		got := strings.Fields(string(out))
		slices.Sort(got)
		return got
	}
	sessions := sessionLine("1", "init", "S", "0", "1", "1", "1") +
		sessionLine("10", "agent", "S", "1", "10", "10", "100") +
		sessionLine("12", "bash", "S", "10", "12", "12", "120") +
		sessionLine("15", "left by its parent", "S", "1", "14", "12", "150") +
		sessionLine("16", "its session's leader ended", "S", "1", "16", "11", "160") +
		sessionLine("20", "server of an earlier command", "S", "1", "20", "19", "170") +
		sessionLine("50", "sh", "S", "0", "50", "50", "500")
	for _, tc := range []struct {
		name, table, self, root, stamp, known string
		want                                  []string
	}{
		{"the living run", table, "50", "10", "100", "30:300 40:400", []string{"+21:210", "+30:999", "10:100:group", "11:110:group", "12:120:below", "13:130:below", "40:400:below", "41:410:below", "s10:100"}},
		{"its number belongs to somebody else", table, "50", "10", "99", "", []string{"+21:210", "+30:999", "+40:400", "+41:410"}},
		{"the leader is gone, its command is not", table, "50", "12345", "7", "12:120", []string{"+21:210", "+30:999", "+40:400", "+41:410", "12:120:below", "13:130:below", "s12345:0"}},
		{"the table hides this shell", table, "77", "10", "100", "", []string{"UNREADABLE"}},
		{"a child left in a session of the run", sessions, "50", "10", "100", "s11:0", []string{"10:100:group", "12:120:below", "15:150:below", "16:160:below", "s10:100", "s11:0", "s12:120"}},
		{"a session's number used again", sessions, "50", "10", "100", "s20:3", []string{"10:100:group", "12:120:below", "15:150:below", "s10:100", "s12:120"}},
	} {
		if got := pick(tc.table, tc.self, tc.root, tc.stamp, tc.known); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The stop's answer from the same shell the container runs, with the process
// table and the kernel's answer for the group replaced.
func TestStopAnswerNeedsTheTableAndTheKernel(t *testing.T) {
	dir := t.TempDir()
	pidFile := dir + "/run.pid"
	if err := os.WriteFile(pidFile, []byte("10 100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	others := statLine("1", "init", "S", "0", "1", "1")
	agent := statLine("10", "agent", "S", "1", "10", "100")
	broken := dir + "/broken.pid"
	if err := os.WriteFile(broken, []byte("10 $(id)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, table, group, direct, pane string
		leaderStart                      int
	}{
		{"the record is broken", others, "echo 'No such process' >&2; return 1", "DIRECT UNKNOWN", "NEXT", 0},
		{"gone", others, "echo 'No such process' >&2; return 1", "DIRECT ABSENT", "NEXT", 0},
		{"alive", others + agent, "return 0", "ROOT DIRECT PRESENT", "ROOT PRESENT", 0},
		{"missed by the table", others, "return 0", "DIRECT UNKNOWN", "UNKNOWN", 0},
		{"same leader visible only on recheck", others, "return 0", "DIRECT UNKNOWN", "UNKNOWN", 100},
		{"leader number reused on recheck", others, "return 0", "DIRECT ABSENT", "NEXT", 200},
		{"the group cannot be asked for", others, "echo 'Permission denied' >&2; return 1", "DIRECT UNKNOWN", "UNKNOWN", 0},
		{"the table hides process 1", agent, "echo 'No such process' >&2; return 1", "DIRECT UNKNOWN", "UNKNOWN", 0},
		{"awk fails silently", others, "echo 'No such process' >&2; return 1", "DIRECT UNKNOWN", "UNKNOWN", 0},
		{"the image has no awk", others, "echo 'No such process' >&2; return 1", "DIRECT UNKNOWN", "NEXT", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The group recheck reads stat directly, independently of the
			// mocked table. PID 10 on the host may belong to another process.
			root := t.TempDir()
			if tc.leaderStart != 0 {
				writeLookProc(t, root, 10, lookProc{ppid: 1, start: tc.leaderStart})
			}
			pidFile := pidFile
			if tc.name == "the record is broken" {
				pidFile = broken
			}
			for kind, want := range map[string]string{"direct": tc.direct, "pane": tc.pane} {
				probe := runTreeStopProbe(pidFile, "/home/run", noStopSignal, nil, false)
				if kind == "pane" {
					probe = runPaneStopProbe(pidFile, "/home/run", noStopSignal, nil)
				}
				probe = strings.ReplaceAll(probe, "/proc/", root+"/")
				script := "kill() { " + tc.group + "; }\ncat() { printf '%s' '" + tc.table + "'; echo \"$$ (sh) S 0 $$" + strings.Repeat(" 0", 16) + " 500 0 0\"; }\n" + probe + "echo NEXT"
				if tc.name == "awk fails silently" {
					script = "awk() { return 2; }\n" + script
				}
				if tc.name == "the image has no awk" {
					script = "command() { return 1; }\nawk() { return 127; }\n" + script
				}
				out, err := exec.Command("sh", "-c", script).CombinedOutput()
				if err != nil {
					t.Fatalf("%v %s", err, out)
				}
				got := strings.Join(strings.Fields(runTreeLine.ReplaceAllString(string(out), "")), " ")
				if got != want {
					t.Errorf("%s: %q, want %q", kind, got, want)
				}
			}
		})
	}
}

// What one attempt found is signalled by the next one, also after its parent
// has ended. A broken answer does not erase it, and nothing but numbers ever
// gets into the script.
func TestStopRemembersTheTreeBetweenAttempts(t *testing.T) {
	answers := []string{"TREE 10:100\nTREE 12:120\nTREE s10:100\nTREE @77\nPRESENT\n", "UNKNOWN\n", "TREE 12:120\nTREE 9:$(id)\nPRESENT\n", "ABSENT\n"}
	var scripts []string
	o := New(&mockContainer{execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		scripts = append(scripts, strings.Join(cfg.Cmd, " "))
		return covResult("stop", answers[len(scripts)-1]), nil
	}}, newMemState(), covQuietLogger())
	location := RunLocation{ContainerID: "c", AgentSlug: "eva", RunID: "run-tree"}
	for i, want := range []string{`crewship_known=''; crewship_since=''`, `crewship_known='10:100 12:120 s10:100'; crewship_since='77'`, `crewship_known='10:100 12:120 s10:100'; crewship_since='77'`, ""} {
		stopped, err := o.StopRunAt(context.Background(), location)
		if stopped != (i == 3) || (err != nil) != (i == 1) {
			t.Fatalf("attempt %d: stopped=%v err=%v", i, stopped, err)
		}
		if !strings.Contains(scripts[i], want) || strings.Contains(scripts[i], "$(id)") {
			t.Fatalf("attempt %d does not follow %q:\n%s", i, want, scripts[i])
		}
	}
	if _, kept := o.stopEscalations.Load("run-tree"); kept {
		t.Fatal("the stop of a gone run is still remembered")
	}
}

// Recovery has only the durable managed marker. A conflicting start time
// invalidates the record even when an earlier attempt learned the real PID.
func TestManagedStopRejectsConflictingLeader(t *testing.T) {
	loc := RunLocation{ContainerID: "test", AgentSlug: "eva", RunID: NewRunID()}
	state := RunState{ID: loc.RunID, ContainerID: loc.ContainerID, AgentSlug: loc.AgentSlug, ManagedLaunch: &managedlaunch.Descriptor{}}
	for _, tc := range []struct {
		name        string
		known       []string
		recheckOnly bool
	}{
		{"wrong stamp", nil, false},
		{"previously seen leader", []string{"35:81812"}, false},
		{"leader appears on group recheck", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeLookProc(t, root, 1, lookProc{start: 1})
			writeLookProc(t, root, 35, lookProc{start: 81812})
			if err := os.WriteFile(root+"/pid", []byte("35 81813\n"), 0600); err != nil {
				t.Fatal(err)
			}
			o := New(nil, newMemState(), covQuietLogger())
			probe, err := o.managedRunProbeFromStateSignal(loc, state, nil, "TERM", tc.known)
			if err != nil {
				t.Fatal(err)
			}
			probe = strings.NewReplacer(directRunPIDFile(loc.RunID), root+"/pid", "/proc/", root+"/").Replace(probe)
			// Record every signal, including STOP and CONT, outside the probe pipes.
			script := `kill() { if [ "$1" = -0 ]; then return 0; fi; echo "$@" >> "` + root + `/signals"; return 1; }
`
			if tc.recheckOnly {
				script += "cat() { command cat \"$@\" | grep -v '^35 '; }\n"
			}
			answer, _ := lookAsShell(t, root, script+probe+"echo NEXT")
			if got := strings.Join(answer, " "); !strings.HasSuffix(" "+got, " DIRECT UNKNOWN") {
				t.Errorf("conflicting leader: %q, want UNKNOWN", got)
			}
			if signals, err := os.ReadFile(root + "/signals"); !os.IsNotExist(err) {
				t.Errorf("unexpected signals %q (read error %v)", signals, err)
			}
		})
	}
}
