//go:build conformance

package docker

import (
	"context"
	"fmt"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// TestRuntimeConformanceExecState asks the runtime about the state of an exec
// after its process ends and after the container starts again. The command line
// is the one an agent without a terminal session is started with.
//
// What is required of every runtime:
//   - an exec whose process works is running, in the container it was made in,
//     also after the client that started it has gone;
//   - an exec whose process ended is not running and has its exit code, although
//     a background command it started is alive and still has its output open;
//   - after a stop or a restart of the container an old exec is never running;
//   - an unknown exec is an error.
//
// Whether the exec's own process becomes the command or waits for it depends on
// how the runtime starts an exec. That is logged, not judged.
//
// It runs with TestRuntimeConformance, against the runtime DOCKER_HOST names:
//
//	go test -tags conformance -run TestRuntimeConformance -v ./internal/provider/docker/
func TestRuntimeConformanceExecState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	image := conformanceImageRef()
	p, cleanup := newConformanceProvider(ctx, t)
	defer cleanup()
	t.Logf("runtime under test: %s %s", p.detected.Runtime, p.detected.Version)
	ensureConformanceImage(ctx, t, p, image)
	crew := provider.CrewConfig{ID: "conformance-exec-id", Slug: "execstate", MemoryMB: conformanceMemoryMB, CPUs: conformanceCPUs}
	dirs, err := p.prepareCrewDirs(crew)
	if err != nil {
		t.Fatalf("prepare crew dirs: %v", err)
	}
	ensureCrewVolumesOwned(ctx, t, p, image, crew, dirs)
	name := p.CrewContainerName(crew.ID, crew.Slug)
	remove := func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), time.Minute)
		defer rmCancel()
		_, _ = p.client.ContainerRemove(rmCtx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	remove()
	cfg, hostCfg, err := p.buildCrewContainerConfig(ctx, crew, name, image, "", conformanceMemoryMB, conformanceCPUs, dirs)
	if err != nil {
		t.Fatalf("build crew container config: %v", err)
	}
	created, err := p.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, Name: name})
	if err != nil {
		t.Fatalf("%s rejected the crew container: %v", p.detected.Runtime, err)
	}
	defer remove()
	id := created.ID
	if _, err := p.client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitForPID1(ctx, t, p, id)
	user, err := p.ContainerUser(ctx, id)
	if err != nil {
		t.Fatalf("container user: %v", err)
	}
	if label, err := execInContainer(ctx, p, id, "cat /proc/self/attr/current 2>/dev/null || echo none"); err == nil {
		t.Logf("security label of an exec: %s", strings.Trim(label, "\x00\n "))
	}

	// read waits for a file the command under test writes.
	read := func(t *testing.T, file string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if out, err := execInContainer(ctx, p, id, "cat "+file+" 2>/dev/null"); err == nil && strings.TrimSpace(out) != "" {
				return strings.TrimSpace(out)
			}
		}
		t.Fatalf("the command under test never wrote %s", file)
		return ""
	}
	runs := 0
	// startAs runs script as an agent's command and returns once it has started.
	// The script finds a path of its own in "$1".
	startAs := func(t *testing.T, script string, change func(*testing.T, []string)) (execID, file string, disconnect func()) {
		t.Helper()
		runs++
		run := fmt.Sprintf("conformance-%d-%d", time.Now().UnixNano(), runs)
		file = "/tmp/" + run
		argv := orchestrator.DirectRunCommand(run, []string{"sh", "-c", `echo "$PPID" > "$1.parent"; ` + script, "agent", file})
		if change != nil {
			change(t, argv)
		}
		ex, err := p.client.ExecCreate(ctx, id, client.ExecCreateOptions{User: user, Cmd: argv, AttachStdout: true, AttachStderr: true})
		if err != nil {
			t.Fatalf("create exec: %v", err)
		}
		att, err := p.client.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
		if err != nil {
			t.Fatalf("start exec: %v", err)
		}
		t.Cleanup(att.Close)
		read(t, file+".parent")
		return ex.ID, file, att.Close
	}
	start := func(t *testing.T, script string) (string, string, func()) {
		t.Helper()
		return startAs(t, script, nil)
	}
	running := func(t *testing.T, execID string) client.ExecInspectResult {
		t.Helper()
		got, err := p.client.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			t.Fatalf("inspect a working exec: %v", err)
		}
		if !got.Running || got.ContainerID != id {
			t.Fatalf("a working exec: running=%t container=%.12s, want running in %.12s", got.Running, got.ContainerID, id)
		}
		return got
	}

	for _, form := range []struct {
		name   string
		change func(t *testing.T, argv []string)
	}{
		{"as the runtime starts it", nil},
		{"waiting for the command", func(t *testing.T, argv []string) {
			// The command line picks its form inside the container. This takes
			// the other one.
			const own = `if [ "$own" = 1 ]`
			if !strings.Contains(argv[4], own) {
				t.Fatal("the command line no longer chooses between two forms here")
			}
			argv[4] = strings.Replace(argv[4], own, "if false", 1)
		}},
	} {
		t.Run("working, "+form.name, func(t *testing.T) {
			execID, file, disconnect := startAs(t, "sleep 600; true", form.change)
			// The parent of the exec's own process is outside the container: pid 0.
			t.Logf("FORM %s %s: parent of the command, seen in the container: %s", p.detected.Runtime, p.detected.Version, read(t, file+".parent"))
			running(t, execID)
			pid, err := p.ExecPID(ctx, execID)
			t.Logf("FORM pid reported by the runtime: %t err=%v", pid > 0, err)
			if goruntime.GOOS == "linux" && pid > 0 {
				t.Logf("FORM seen on the host by uid %d: %s", os.Getuid(), hostProcess(pid))
				again, err := p.ExecPID(ctx, execID)
				t.Logf("FORM the runtime reports the same pid again: %t err=%v", again == pid, err)
			}
			disconnect()
			time.Sleep(3 * time.Second)
			running(t, execID)
		})
	}

	for _, background := range []struct{ name, command string }{
		{"same group", "sleep 600"},
		{"own session", "setsid sleep 600"},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("ended, background command in %s, client gone %t", background.name, gone), func(t *testing.T) {
				// The command ends only when told to, so it is seen running first.
				execID, file, disconnect := start(t, background.command+` & echo $! > "$1.background"; while [ ! -e "$1.end" ]; do sleep 0.1; done; exit 7`)
				pid := read(t, file+".background")
				running(t, execID)
				if gone {
					disconnect()
				}
				if out, err := execInContainer(ctx, p, id, "touch "+file+".end && echo told"); err != nil || !strings.Contains(out, "told") {
					t.Fatalf("tell the command to end: %q %v", out, err)
				}
				told := time.Now()
				var got client.ExecInspectResult
				for {
					var err error
					if got, err = p.client.ExecInspect(ctx, execID, client.ExecInspectOptions{}); err != nil {
						t.Fatalf("inspect an ended exec: %v", err)
					}
					if !got.Running {
						break
					}
					if time.Since(told) > 10*time.Second {
						t.Fatal("the exec is still running 10 s after its process was told to end")
					}
					time.Sleep(100 * time.Millisecond)
				}
				t.Logf("not running %s after it was told to end", time.Since(told).Round(100*time.Millisecond))
				if got.ExitCode != 7 {
					t.Errorf("exit code %d, want 7", got.ExitCode)
				}
				// Without this the case would say nothing about background commands.
				if out, err := execInContainer(ctx, p, id, "tr '\\0' ' ' < /proc/"+pid+"/cmdline"); err != nil || !strings.Contains(out, "sleep 600") {
					t.Fatalf("the background command is not alive: %q %v", out, err)
				}
			})
		}
	}

	second := 1
	startAgain := func(t *testing.T) {
		t.Helper()
		if _, err := p.client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
			t.Fatalf("start again: %v", err)
		}
	}
	for _, again := range []struct {
		name string
		do   func(t *testing.T, stopped func())
	}{
		{"restart", func(t *testing.T, _ func()) {
			if _, err := p.client.ContainerRestart(ctx, id, client.ContainerRestartOptions{Timeout: &second}); err != nil {
				t.Fatalf("restart: %v", err)
			}
		}},
		{"stop and start", func(t *testing.T, stopped func()) {
			if _, err := p.client.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &second}); err != nil {
				t.Fatalf("stop: %v", err)
			}
			stopped()
			startAgain(t)
		}},
		{"kill and start", func(t *testing.T, stopped func()) {
			if _, err := p.client.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "KILL"}); err != nil {
				t.Fatalf("kill: %v", err)
			}
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				state, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
				if err == nil && state.Container.State != nil && !state.Container.State.Running {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the killed container did not stop: %v", err)
				}
			}
			stopped()
			startAgain(t)
		}},
	} {
		t.Run("old exec after "+again.name, func(t *testing.T) {
			old, _, _ := start(t, "sleep 600; true")
			running(t, old)
			notRunning := func(when string) {
				t.Helper()
				got, err := p.client.ExecInspect(ctx, old, client.ExecInspectOptions{})
				t.Logf("old exec %s: running=%t exit=%d not found=%t err=%v", when, got.Running, got.ExitCode, cerrdefs.IsNotFound(err), err)
				if err == nil && got.Running {
					t.Errorf("the old exec is running %s", when)
				}
			}
			again.do(t, func() { notRunning("while the container is stopped") })
			waitForPID1(ctx, t, p, id)
			// A new exec shows that the runtime answers for this container.
			fresh, _, _ := start(t, "sleep 600; true")
			running(t, fresh)
			notRunning("after the new start")
		})
	}

	t.Run("unknown", func(t *testing.T) {
		got, err := p.client.ExecInspect(ctx, strings.Repeat("0", 64), client.ExecInspectOptions{})
		if err == nil {
			t.Fatalf("an unknown exec is not an error: %+v", got)
		}
		t.Logf("unknown exec: not found=%t", cerrdefs.IsNotFound(err))
	})
}

// hostProcess describes process pid of this host: its name, and whether it leads
// its session and its process group.
func hostProcess(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "stat not readable: " + err.Error()
	}
	// The name stands in parentheses and may hold any character.
	stat := string(raw)
	open, end := strings.Index(stat, "("), strings.LastIndex(stat, ")")
	if open < 0 || end < open {
		return "stat not understood"
	}
	// After the name: state, parent, process group, session.
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 4 {
		return "stat not understood"
	}
	self := strconv.Itoa(pid)
	return fmt.Sprintf("name=%q leads its session=%t leads its group=%t", stat[open+1:end], fields[3] == self, fields[2] == self)
}
