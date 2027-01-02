//go:build unix

package runoutput

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

type hostFixtureExecutor struct {
	mu             sync.Mutex
	starts         int
	stops          int
	running        bool
	code           int
	stdout, stderr string
	stdoutErr      error // returned by stdout after its content, when set
	inspectErr     error
}

func (f *hostFixtureExecutor) Start(context.Context, HostCommand) (*HostExecution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	stdout := io.Reader(strings.NewReader(f.stdout))
	if f.stdoutErr != nil {
		stdout = io.MultiReader(stdout, iotest.ErrReader(f.stdoutErr))
	}
	return &HostExecution{ID: "owned-exec", Stdout: io.NopCloser(stdout), Stderr: io.NopCloser(strings.NewReader(f.stderr))}, nil
}
func (f *hostFixtureExecutor) Inspect(context.Context, string) (bool, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, f.code, f.inspectErr
}
func (f *hostFixtureExecutor) Stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "owned-exec" {
		return errors.New("wrong exec")
	}
	f.stops++
	f.running = false
	f.code = 137
	return nil
}
func hostFixtureInput(t *testing.T) HostInput {
	t.Helper()
	if uid := os.Geteuid(); os.Getenv("CREWSHIP_HOST_CAPTURE_REQUIRE_UNPRIVILEGED") == "1" && (uid == 0 || uid == 1001 || uid == 1002) {
		t.Fatal("required capture qualification needs distinct unprivileged host UID")
	}
	if uid := os.Geteuid(); uid == 1001 || uid == 1002 {
		// SKIP-WAIVER(#3055): these identities are the untrusted workloads;
		// every guarded fixture must run in the required distinct-UID lane.
		t.Skip("protected capture requires a host UID distinct from workload/sidecar; required qualification runs under a distinct unprivileged UID")
	}
	return hostFixtureInputUnchecked(t)
}
func hostFixtureInputUnchecked(t *testing.T) HostInput {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	// Temp roots may use system aliases such as Darwin's /var and /tmp.
	// Positive fixtures admit the real directory; rejection tests add their own alias.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return HostInput{Directory: filepath.Join(root, "run"), Deadline: time.Now().Add(5 * time.Second), MaxBytes: DefaultLimit, Command: HostCommand{ContainerID: "container", User: "1001:1001", Args: []string{"/fixture", "literal; $(never)"}}}
}
func createHostFixtureDir(t *testing.T, input HostInput) {
	t.Helper()
	if err := os.Mkdir(input.Directory, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestHostCaptureSeparatesStreamsScrubsAndRejectsDuplicate(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	secret := strings.Repeat("private-token-", 30)
	input.Secrets = []string{secret}
	executor := &hostFixtureExecutor{code: 7, stdout: "{\"text\":\"" + secret + "\"}\n", stderr: "diagnostic\n"}
	result, err := CaptureHost(t.Context(), input, executor)
	if err != nil || result.ExitCode != 7 || result.Reason != "exited" {
		t.Fatalf("capture=%+v %v", result, err)
	}
	var stdout, stderr strings.Builder
	_, complete, err := ReadCommitted(filepath.Join(input.Directory, "output"), 0, func(record Record) error {
		if record.Kind == "output" {
			if record.Stream == "stdout" {
				stdout.Write(record.Data)
			} else {
				stderr.Write(record.Data)
			}
		}
		return nil
	})
	if err != nil || !complete || strings.Contains(stdout.String(), secret) || !strings.Contains(stdout.String(), "[REDACTED") || stderr.String() != "diagnostic\n" {
		t.Fatalf("streams stdout=%q stderr=%q complete=%v err=%v", stdout.String(), stderr.String(), complete, err)
	}
	if _, err = CaptureHost(t.Context(), input, executor); !errors.Is(err, ErrClaimed) {
		t.Fatalf("duplicate=%v", err)
	}
	if executor.starts != 1 {
		t.Fatalf("launch count=%d", executor.starts)
	}
	identity, err := os.ReadFile(filepath.Join(input.Directory, "identity.json"))
	if err != nil || bytes.Contains(identity, []byte(secret)) || !bytes.Contains(identity, []byte("owned-exec")) {
		t.Fatalf("identity=%s %v", identity, err)
	}
}

// A capture error is recorded only after the provider was asked to stop the
// owned execution, exactly like the output cap. The orchestrator accepts the
// provider's whole-tree stop receipt for output_error on that premise (#4824).
func TestHostCaptureStreamErrorStopsOwnedExecutionBeforeOutputError(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	broken := errors.New("stdout pipe broke")
	executor := &hostFixtureExecutor{running: true, stdout: "partial\n", stdoutErr: broken}
	result, err := CaptureHost(t.Context(), input, executor)
	if !errors.Is(err, broken) || result.Reason != "output_error" || executor.stops != 1 {
		t.Fatalf("result=%+v stops=%d err=%v", result, executor.stops, err)
	}
	snapshot, err := Inspect(t.Context(), filepath.Join(input.Directory, "output"))
	if err != nil || !snapshot.Complete || snapshot.Result.Reason != "output_error" {
		t.Fatalf("snapshot=%+v %v", snapshot, err)
	}
}

// Writing more than is kept does not end a run. A stop after that ends only this
// run, and its end is kept together with the newest output.
func TestHostCaptureOverflowStopsOnlyOwnedExecutionAndRetainsTerminal(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%v", stopped), func(t *testing.T) {
			input := hostFixtureInput(t)
			createHostFixtureDir(t, input)
			input.MaxBytes = terminalReserve + chunkBytes*2
			executor := &hostFixtureExecutor{running: stopped, stdout: strings.Repeat("x", chunkBytes*8) + "\nend\n"}
			reason, stops := "exited", 0
			if stopped {
				input.Deadline = time.Now().Add(time.Second)
				reason, stops = "execution_cancelled", 1
			}
			result, err := CaptureHost(t.Context(), input, executor)
			if err != nil || result.Reason != reason || executor.stops != stops {
				t.Fatalf("result=%+v stops=%d err=%v", result, executor.stops, err)
			}
			output := filepath.Join(input.Directory, "output")
			snapshot, err := Inspect(t.Context(), output)
			if err != nil || !snapshot.Complete || snapshot.Result.Reason != reason {
				t.Fatalf("snapshot=%+v %v", snapshot, err)
			}
			logs, err := filepath.Glob(filepath.Join(output, "events*.jsonl"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("logs=%v %v", logs, err)
			}
			if info, err := os.Stat(logs[0]); err != nil || info.Size() > input.MaxBytes {
				t.Fatalf("spool exceeds limit: %v %v", info, err)
			}
		})
	}
}

func TestHostCaptureRefusesWorkloadWritableOrSymlinkDirectory(t *testing.T) {
	for _, kind := range []string{"public", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			input := hostFixtureInputUnchecked(t)
			createHostFixtureDir(t, input)
			if kind == "public" {
				if err := os.Chmod(input.Directory, 0777); err != nil {
					t.Fatal(err)
				}
			} else {
				actual := input.Directory
				input.Directory = filepath.Join(filepath.Dir(actual), "alias")
				if err := os.Symlink(actual, input.Directory); err != nil {
					t.Fatal(err)
				}
			}
			executor := &hostFixtureExecutor{}
			if _, err := CaptureHost(t.Context(), input, executor); err == nil {
				t.Fatal("unsafe host directory admitted")
			}
			if executor.starts != 0 {
				t.Fatal("unsafe directory started workload")
			}
		})
	}
}

// This executor exists only in the subprocess fixture. The production helper
// uses its independently admitted Docker adapter, not arbitrary host commands.
type hostLocalExecutor struct {
	cmd  *exec.Cmd
	mu   sync.Mutex
	done bool
	code int
}

func (f *hostLocalExecutor) Start(ctx context.Context, c HostCommand) (*HostExecution, error) {
	f.cmd = exec.CommandContext(ctx, c.Args[0], c.Args[1:]...)
	f.cmd.Env = c.Env
	stdout, err := f.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := f.cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err = f.cmd.Start(); err != nil {
		return nil, err
	}
	return &HostExecution{ID: "local-exec", Stdout: stdout, Stderr: stderr}, nil
}
func (f *hostLocalExecutor) Inspect(context.Context, string) (bool, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.done {
		_ = f.cmd.Wait()
		f.done = true
		f.code = f.cmd.ProcessState.ExitCode()
	}
	return false, f.code, nil
}
func (f *hostLocalExecutor) Stop(context.Context, string) error { return f.cmd.Process.Kill() }

func TestHostCaptureSubprocess(t *testing.T) {
	if os.Getenv("CREWSHIP_HOST_CAPTURE_TEST_CHILD") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" && i+1 < len(os.Args) {
			input, err := ReadHostInput(os.Stdin)
			if err != nil {
				os.Exit(126)
			}
			if os.Args[i+1] == "helper" {
				_, err = CaptureHost(context.Background(), input, &hostLocalExecutor{})
				// Terminal source fsync precedes final capacity accounting. Let
				// the fixture await all helper writes before deleting its spool.
				_ = os.WriteFile(filepath.Join(filepath.Dir(input.Directory), "helper-complete"), nil, 0600)
				if err != nil {
					os.Exit(125)
				}
				os.Exit(0)
			}
			executable, _ := os.Executable()
			helper := []string{executable, "-test.run=^TestHostCaptureSubprocess$", "--", "helper"}
			_, err = StartHost(context.Background(), input, helper, []string{"CREWSHIP_HOST_CAPTURE_TEST_CHILD=1"})
			if err != nil {
				os.Exit(124)
			}
			// The parent kills this controller after observing captured first output.
			select {}
		}
	}
	os.Exit(123)
}

func TestHostCaptureSurvivesActualControllerKill(t *testing.T) {
	input := hostFixtureInput(t)
	input.Deadline = time.Now().Add(15 * time.Second)
	root := filepath.Dir(input.Directory)
	release, starts := filepath.Join(root, "release"), filepath.Join(root, "starts")
	// Large initial output flushes the scrubber overlap while the workload waits.
	input.Command.Args = []string{"/bin/sh", "-c", `printf x >> "$2"; printf 'before\n'; printf '%0200d\n' 0; while [ ! -f "$1" ]; do /bin/sleep 0.02; done; printf 'after\n'; exit 7`, "fixture", release, starts}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	controller := exec.Command(executable, "-test.run=^TestHostCaptureSubprocess$", "--", "controller")
	controller.Env = []string{"CREWSHIP_HOST_CAPTURE_TEST_CHILD=1"}
	controller.Stdin = bytes.NewReader(data)
	if err = controller.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = controller.Process.Kill(); _ = controller.Wait(); _ = os.WriteFile(release, nil, 0600) }()
	t.Cleanup(func() {
		until := time.Now().Add(20 * time.Second)
		for time.Now().Before(until) {
			if _, err := os.Stat(filepath.Join(root, "helper-complete")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("detached fixture helper did not finish before spool cleanup")
	})
	waitUntil := func(check func() bool) {
		t.Helper()
		until := time.Now().Add(10 * time.Second)
		for time.Now().Before(until) {
			if check() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("host capture condition timed out")
	}
	waitUntil(func() bool {
		data, _ := os.ReadFile(filepath.Join(input.Directory, "output", "events.jsonl"))
		return bytes.Contains(data, []byte(`"kind":"output"`))
	})
	if err = controller.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = controller.Wait()
	if err = os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitUntil(func() bool {
		snapshot, err := Inspect(t.Context(), filepath.Join(input.Directory, "output"))
		return err == nil && snapshot.Complete
	})
	snapshot, err := Inspect(t.Context(), filepath.Join(input.Directory, "output"))
	if err != nil || snapshot.Result.ExitCode != 7 {
		t.Fatalf("lost terminal=%+v %v", snapshot, err)
	}
	_, err = StartHost(t.Context(), input, []string{executable}, nil)
	if !errors.Is(err, ErrClaimed) {
		t.Fatalf("duplicate controller launch=%v", err)
	}
	count, err := os.ReadFile(starts)
	if err != nil || string(count) != "x" {
		t.Fatalf("duplicate workload count=%q %v", count, err)
	}
}

func TestHostCaptureInspectFailureNeverInventsTerminal(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	want := errors.New("daemon unavailable")
	executor := &hostFixtureExecutor{stdout: "structured output\n", inspectErr: want}
	if _, err := CaptureHost(t.Context(), input, executor); !errors.Is(err, want) {
		t.Fatalf("inspect uncertainty lost: %v", err)
	}
	snapshot, err := Inspect(t.Context(), filepath.Join(input.Directory, "output"))
	if err != nil || snapshot.Complete || snapshot.Result != nil {
		t.Fatalf("invented terminal on inspect failure: %+v %v", snapshot, err)
	}
}

type hostLateCompletionExecutor struct {
	*hostFixtureExecutor
	cancel context.CancelFunc
}

func (e hostLateCompletionExecutor) Inspect(context.Context, string) (bool, int, error) {
	e.cancel()
	return false, 0, nil
}

func TestHostCaptureNaturalCompletionWinsLateCancellation(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := &hostFixtureExecutor{stdout: "completed\n"}
	result, err := CaptureHost(ctx, input, hostLateCompletionExecutor{fixture, cancel})
	if err != nil || result.Reason != "exited" || result.ExitCode != 0 || fixture.stops != 0 {
		t.Fatalf("late cancellation replaced completion: %+v stops=%d err=%v", result, fixture.stops, err)
	}
}

func TestHostCaptureHonorsHostUIDBoundary(t *testing.T) {
	input := hostFixtureInputUnchecked(t)
	createHostFixtureDir(t, input)
	executor := &hostFixtureExecutor{}
	result, err := CaptureHost(t.Context(), input, executor)
	if uid := os.Geteuid(); uid == 1001 || uid == 1002 {
		if err == nil || executor.starts != 0 {
			t.Fatalf("unsafe host UID admitted: result=%+v err=%v starts=%d", result, err, executor.starts)
		}
	} else if err != nil || executor.starts != 1 || result.Reason != "exited" || result.ExitCode != 0 {
		t.Fatalf("trusted host UID refused: result=%+v err=%v starts=%d", result, err, executor.starts)
	}
}
