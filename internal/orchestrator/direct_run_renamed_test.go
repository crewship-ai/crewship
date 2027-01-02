//go:build linux

package orchestrator

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A program chooses its own process name. A space or a bracket in it must not
// hide the process from the stop.
func TestDirectRun_StopReachesAProgramThatRenamedItself(t *testing.T) {
	for _, name := range []string{"plain", "agent --print", "a) b (c) d"} {
		t.Run(name, func(t *testing.T) {
			id := fmt.Sprintf("renamed-%d", time.Now().UnixNano())
			argv := directRunCommand(id, []string{"bash", "-c", `printf '%s' "$1" > /proc/$$/comm && while :; do read -r -t 1 <> <(:); done`, "agent", name})
			cmd := exec.Command(argv[0], argv[1:]...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = os.Remove(directRunPIDFile(id)) })
			probe := func(stop bool) string {
				out, err := exec.Command("sh", "-c", directRunProbe(id, stop)+"echo MISSING").CombinedOutput()
				if err != nil {
					t.Fatalf("probe: %v %s", err, out)
				}
				return strings.TrimSpace(string(out))
			}
			pid, comm := "", ""
			for end := time.Now().Add(5 * time.Second); comm != name && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				raw, _ := os.ReadFile(directRunPIDFile(id))
				pid, _, _ = strings.Cut(string(raw), " ")
				got, _ := os.ReadFile("/proc/" + pid + "/comm")
				comm = strings.TrimSuffix(string(got), "\n")
			}
			if comm != name {
				t.Fatalf("the program is called %q, want %q", comm, name)
			}
			if got := probe(false); got != "PRESENT" {
				t.Fatalf("a living program is %s", got)
			}
			probe(true)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the stop did not reach the program")
			}
			if got := probe(false); got != "ABSENT" {
				t.Fatalf("after the stop: %s", got)
			}
		})
	}
}
