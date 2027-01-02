//go:build linux

package orchestrator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercises the generated protocol against real processes, not a fake that
// always answers ABSENT. A sibling process group must survive the stop.
func TestDirectRun_StopTargetsOnlyItsProcessGroup(t *testing.T) {
	start := func(label string) (string, *exec.Cmd, chan error) {
		id := fmt.Sprintf("review-%s-%d", label, time.Now().UnixNano())
		argv := directRunCommand(id, []string{"sleep", "60"})
		cmd := exec.Command(argv[0], argv[1:]...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = os.Remove(directRunPIDFile(id)) })
		return id, cmd, done
	}
	probe := func(id string, stop bool) string {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "sh", "-c", directRunProbe(id, stop)+"echo MISSING").CombinedOutput()
		if err != nil {
			t.Fatalf("probe: %v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	a, _, done := start("a")
	b, _, _ := start("b")
	deadline := time.Now().Add(3 * time.Second)
	for probe(a, false) != "PRESENT" || probe(b, false) != "PRESENT" {
		if time.Now().After(deadline) {
			t.Fatal("process identities never became present")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = probe(a, true)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not terminate direct exec")
	}
	if got := probe(a, false); got != "ABSENT" {
		t.Fatalf("stopped run: %s", got)
	}
	if got := probe(b, false); got != "PRESENT" {
		t.Fatalf("sibling damaged: %s", got)
	}
}

func TestDirectRun_PreservesStdinAndLiteralArguments(t *testing.T) {
	id := fmt.Sprintf("stdin-%d", time.Now().UnixNano())
	defer os.Remove(directRunPIDFile(id))
	argv := directRunCommand(id, []string{"sh", "-c", `printf '%s\n' "$1"; cat`, "arg0", "literal $(false) ' value"})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader("prompt\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if string(out) != "literal $(false) ' value\nprompt\n" {
		t.Fatalf("argv/stdin corrupted: %q", out)
	}
}

func TestManagedDirectRun_GroupProbeNeverTreatsUtilityOrPermissionFailureAsAbsence(t *testing.T) {
	for _, mode := range []string{"unsupported", "permission", "absent"} {
		t.Run(mode, func(t *testing.T) {
			id := fmt.Sprintf("group-probe-%s-%d", mode, time.Now().UnixNano())
			if err := os.WriteFile(directRunPIDFile(id), []byte("999999999 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(directRunPIDFile(id))
			utility := filepath.Join(t.TempDir(), "kill")
			errorText := "Operation not permitted"
			if mode == "absent" {
				errorText = "No such process"
			}
			script := "#!/bin/sh\ntarget=\"$2\"; [ \"$target\" = -- ] && target=\"$3\"\nif [ \"$target\" = -999999999 ]; then echo 'kill: " + errorText + "' >&2; exit 1; fi\nexit 0\n"
			if mode == "unsupported" {
				script = "#!/bin/sh\ncase \"$2\" in -*) echo 'kill: unsupported group option' >&2; exit 1;; esac\nexit 0\n"
			}
			if err := os.WriteFile(utility, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			probe := strings.ReplaceAll(managedDirectRunProbe(id, false), "/bin/kill", utility)
			out, err := exec.Command("sh", "-c", probe).CombinedOutput()
			if err != nil {
				t.Fatalf("probe error: %v %s", err, out)
			}
			want := "UNKNOWN"
			if mode == "absent" {
				want = "ABSENT"
			}
			if strings.TrimSpace(string(out)) != want {
				t.Fatalf("%s failure inferred absence: %q", mode, out)
			}
		})
	}
}

func TestDirectRun_GroupProbeNeverTreatsUtilityOrPermissionFailureAsAbsence(t *testing.T) {
	for _, mode := range []string{"unsupported", "permission", "absent"} {
		t.Run(mode, func(t *testing.T) {
			id := fmt.Sprintf("group-probe-%s-%d", mode, time.Now().UnixNano())
			if err := os.WriteFile(directRunPIDFile(id), []byte("999999999 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(directRunPIDFile(id))
			utility := filepath.Join(t.TempDir(), "kill")
			errorText := "Operation not permitted"
			if mode == "absent" {
				errorText = "No such process"
			}
			script := "#!/bin/sh\ntarget=\"$2\"; [ \"$target\" = -- ] && target=\"$3\"\nif [ \"$target\" = -999999999 ]; then echo 'kill: " + errorText + "' >&2; exit 1; fi\nexit 0\n"
			if mode == "unsupported" {
				script = "#!/bin/sh\ncase \"$2\" in -*) echo 'kill: unsupported group option' >&2; exit 1;; esac\nexit 0\n"
			}
			if err := os.WriteFile(utility, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			probe := strings.ReplaceAll(directRunProbe(id, false), "/bin/kill", utility)
			out, err := exec.Command("sh", "-c", probe).CombinedOutput()
			if err != nil {
				t.Fatalf("probe error: %v %s", err, out)
			}
			want := "UNKNOWN"
			if mode == "absent" {
				want = "ABSENT"
			}
			if strings.TrimSpace(string(out)) != want {
				t.Fatalf("%s failure inferred absence: %q", mode, out)
			}
		})
	}
}

// The runtime can end only the exec's own process, so that has to be the CLI
// itself and not a wrapper waiting for it. An exec leads its own session.
func TestDirectRun_TheExecsOwnProcessIsTheProgram(t *testing.T) {
	id := fmt.Sprintf("own-%d", time.Now().UnixNano())
	argv := directRunCommand(id, []string{"sleep", "60"})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = os.Remove(directRunPIDFile(id)) })
	comm := ""
	for end := time.Now().Add(5 * time.Second); comm != "sleep" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", cmd.Process.Pid))
		comm = strings.TrimSpace(string(raw))
	}
	raw, _ := os.ReadFile(directRunPIDFile(id))
	if pid, _, _ := strings.Cut(string(raw), " "); comm != "sleep" || pid != fmt.Sprint(cmd.Process.Pid) {
		t.Fatalf("exec process %d is %q, the recorded program is %s", cmd.Process.Pid, comm, pid)
	}
}

// AppArmor on rootful Podman may refuse even signal 0 inside a container. A
// group that does not exist is still told from one that does, so the end of a
// run can be proven there, and only its end.
func TestDirectRun_ProbeProvesTheEndWhereSignalsAreRefused(t *testing.T) {
	utility := filepath.Join(t.TempDir(), "kill")
	if err := os.WriteFile(utility, []byte("#!/bin/sh\n/bin/kill \"$@\" || exit 1\necho 'kill: Permission denied' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// Podman leaves the probe in a group outside the container, shown as 0.
	outside := filepath.Join(t.TempDir(), "stat")
	if err := os.WriteFile(outside, []byte("7 (sh) S 0 0 0 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, argv := range map[string][]string{
		"ended":               {"true"},
		"at work":             {"sleep", "60"},
		"left a command":      {"sh", "-c", "sleep 60 >/dev/null 2>&1 &"},
		"ended by the signal": {"sh", "-c", "kill -KILL $$"},
	} {
		t.Run(name, func(t *testing.T) {
			id := NewRunID()
			cmd := exec.Command("sh", append([]string{"-c", `"$@"`, "x"}, directRunCommand(id, argv)...)...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			if name == "at work" {
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
					if raw, _ := os.ReadFile(directRunPIDFile(id)); len(raw) > 0 {
						break
					}
				}
			} else {
				<-done
			}
			raw, err := os.ReadFile(directRunPIDFile(id))
			if err != nil {
				t.Fatal(err)
			}
			pid, _, _ := strings.Cut(string(raw), " ")
			t.Cleanup(func() {
				_ = exec.Command("/bin/kill", "-KILL", "--", "-"+pid).Run()
				<-done
				_ = os.Remove(directRunPIDFile(id))
			})
			ended := strings.HasPrefix(name, "ended")
			for _, kill := range []string{"/bin/kill", utility} {
				for _, stat := range []string{"/proc/$$/stat", outside} {
					probe := strings.NewReplacer("/bin/kill", kill, "/proc/$$/stat", stat).Replace(directRunProbe(id, false))
					out, err := exec.Command("sh", "-c", probe).CombinedOutput()
					if got := strings.TrimSpace(string(out)); err != nil || (got == "ABSENT") != ended {
						t.Errorf("%s, %s: %q %v", kill, stat, got, err)
					}
				}
			}
		})
	}
}
