package craftengine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The worker tests re-execute the test binary as the worker process, so the
// real process boundary, pipes and kill are exercised without a compiled engine.
func TestMain(m *testing.M) {
	if os.Getenv("CRAFTENGINE_TEST_SELFKILL") == "1" {
		killSelf()
	}
	if os.Getenv("CRAFTENGINE_TEST_WORKER") == "1" {
		os.Exit(WorkerMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// wasiPrinting returns a module that writes msg to stdout and exits 0.
func wasiPrinting(msg string) []byte { return wasiPrintingExit(msg, 0) }

// wasiPrintingExit writes msg to stdout and exits with code (0..63).
func wasiPrintingExit(msg string, exitCode byte) []byte {
	return wasiPrintingProgram(msg, exitCode, false)
}

func wasiPrintingProgram(msg string, exitCode byte, waitForInput bool) []byte {
	types := section(1, []byte{3},
		[]byte{0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f},
		[]byte{0x60, 1, 0x7f, 0},
		[]byte{0x60, 0, 0})
	imports := section(2, []byte{3},
		name("wasi_snapshot_preview1"), name("fd_write"), []byte{0, 0},
		name("wasi_snapshot_preview1"), name("proc_exit"), []byte{0, 1},
		name("wasi_snapshot_preview1"), name("fd_read"), []byte{0, 0})
	funcs := section(3, []byte{1, 2})
	memory := section(5, []byte{1, 0}, uleb(1))
	exports := section(7, []byte{2}, name("memory"), []byte{2, 0}, name("_start"), []byte{0, 3})
	var code []byte
	if waitForInput {
		// fd_read(0, iovec at 8, 1, bytes read at 256) blocks for the request.
		code = append(code, 0x41, 0, 0x41, 8, 0x41, 1, 0x41, 0x80, 0x02, 0x10, 2, 0x1a)
	}
	code = append(code, writeHello...)
	code = append(code, 0x41, exitCode, 0x10, 1)
	body := append([]byte{0}, append(code, 0x0b)...)
	codeSec := section(10, []byte{1}, uleb(uint32(len(body))), body)
	iov := append([]byte{16, 0, 0, 0}, byte(len(msg)), 0, 0, 0)
	data := append(append(iov, 128, 0, 0, 0, 1, 0, 0, 0), msg...) // byte buffer at 128, length 1
	dataSec := section(11, []byte{1, 0, 0x41, 0, 0x0b}, uleb(uint32(len(data))), data)
	return bytes.Join([][]byte{{0, 'a', 's', 'm', 1, 0, 0, 0}, types, imports, funcs, memory, exports, codeSec, dataSec}, nil)
}

func startTestWorker(t *testing.T, module []byte, sha string) (*Worker, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "engine.wasm")
	if err := os.WriteFile(path, module, 0o600); err != nil {
		t.Fatal(err)
	}
	if sha == "" {
		sum := sha256.Sum256(module)
		sha = hex.EncodeToString(sum[:])
	}
	return StartWorker(WorkerSpec{
		Exe: os.Args[0], Env: []string{"CRAFTENGINE_TEST_WORKER=1"},
		Application: "gridcraft", ModulePath: path, SHA256: sha, Dir: dir,
		EngineArgs: []string{"mcp"},
	})
}

func TestWorkerAnswersOneRequestOverStdio(t *testing.T) {
	w, err := startTestWorker(t, wasiPrintingProgram(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`+"\n", 0, true), "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := w.Call(ctx, "ping", nil)
	if err != nil || string(res) != `{"ok":true}` {
		t.Fatalf("call: %s %v, worker stderr: %s", res, err, w.Stderr())
	}
}

func TestWorkerDrainsRepliesAfterProcessExit(t *testing.T) {
	w := &Worker{lines: make(chan []byte, 3), done: make(chan struct{})}
	close(w.done)
	w.readLines(strings.NewReader("first\nsecond\nfinal reply\n"), 256)
	for _, want := range []string{"first", "second", "final reply"} {
		select {
		case got := <-w.lines:
			if string(got) != want {
				t.Fatalf("buffered reply %q, want %q", got, want)
			}
		default:
			t.Fatalf("missing buffered reply %q", want)
		}
	}
}

// A run that never answers must be killed hard when its deadline passes, even
// though the engine inside runs without close-on-context-done checks.
func TestWorkerIsKilledWhenItMissesTheDeadline(t *testing.T) {
	w, err := startTestWorker(t, wasiModule(spin, 1), "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = w.Call(ctx, "ping", nil)
	if !errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-w.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("worker process still alive after the deadline")
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("took %s", time.Since(started))
	}
	if _, err = w.Call(context.Background(), "ping", nil); !errors.Is(err, ErrFailed) {
		t.Fatalf("a dead worker answered: %v", err)
	}
}

func TestWorkerRefusesAModuleWithTheWrongDigest(t *testing.T) {
	w, err := startTestWorker(t, wasiModule(spin, 1), string(bytes.Repeat([]byte("0"), 64)))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err = w.Call(ctx, "ping", nil); !errors.Is(err, ErrFailed) {
		t.Fatalf("tampered module answered: %v", err)
	}
	select {
	case <-w.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("worker kept running a module with the wrong digest")
	}
}

func TestWorkerCapsAResponseLine(t *testing.T) {
	long := `{"jsonrpc":"2.0","id":1,"result":"` + string(bytes.Repeat([]byte("x"), 200)) + `"}` + "\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "engine.wasm")
	module := wasiPrinting(long[:120])
	_ = os.WriteFile(path, module, 0o600)
	sum := sha256.Sum256(module)
	w, err := StartWorker(WorkerSpec{Exe: os.Args[0], Env: []string{"CRAFTENGINE_TEST_WORKER=1"}, Application: "gridcraft", ModulePath: path,
		SHA256: hex.EncodeToString(sum[:]), Dir: dir, EngineArgs: []string{"mcp"}, MaxLineBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err = w.Call(ctx, "ping", nil); !errors.Is(err, ErrFailed) {
		t.Fatalf("oversized line: %v", err)
	}
}

func newTestProcess(t *testing.T, module []byte, limits Limits) *Process {
	t.Helper()
	sum := sha256.Sum256(module)
	p, err := NewProcess("gridcraft", hex.EncodeToString(sum[:]), os.Args[0], nil, func() ([]byte, error) { return module, nil }, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	return p.WithEnv("CRAFTENGINE_TEST_WORKER=1")
}

func TestProcessEngineRunsACommandAndReturnsItsOutput(t *testing.T) {
	p := newTestProcess(t, wasiPrinting("hello\n"), Limits{})
	var out, errb bytes.Buffer
	if err := p.Run(context.Background(), t.TempDir(), []string{"convert"}, &out, &errb); err != nil || out.String() != "hello\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	if p.Runtime() != RuntimeProcess || p.Root("x") != GuestRoot || p.Application() != "gridcraft" {
		t.Fatal("engine identity")
	}
}

func TestProcessEngineKillsARunawayGuestAtTheDeadline(t *testing.T) {
	p := newTestProcess(t, wasiModule(spin, 1), Limits{Timeout: 300 * time.Millisecond})
	started := time.Now()
	err := p.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{})
	if !errors.Is(err, ErrFailed) || errors.Is(err, ErrRefused) || time.Since(started) > 5*time.Second {
		t.Fatalf("%v after %s", err, time.Since(started))
	}
}

func TestProcessEngineFailsOnANonZeroExitAndOnARefusedWrite(t *testing.T) {
	p := newTestProcess(t, wasiModule(exitThree, 1), Limits{})
	if err := p.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrFailed) || !errors.Is(err, ErrRefused) {
		t.Fatalf("exit 3: %v", err)
	}
	broken := newTestProcess(t, []byte("no module"), Limits{})
	if err := broken.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrFailed) || errors.Is(err, ErrRefused) {
		t.Fatalf("a module that does not compile: %v", err)
	}
	q := newTestProcess(t, wasiPrinting(strings.Repeat("x", 200)), Limits{})
	if err := q.Run(context.Background(), t.TempDir(), nil, &refusingWriter{}, &bytes.Buffer{}); !errors.Is(err, ErrFailed) {
		t.Fatalf("refused output: %v", err)
	}
}

// A module that could not be read or written once is not lost until a restart:
// a person's run tries again, work in the background waits.
func TestProcessEngineRecoversFromAFailedLoad(t *testing.T) {
	module := wasiPrinting("hello\n")
	sum := sha256.Sum256(module)
	loads := 0
	p, err := NewProcess("gridcraft", hex.EncodeToString(sum[:]), os.Args[0], nil, func() ([]byte, error) {
		if loads++; loads == 1 {
			return nil, errors.New("disk")
		}
		return module, nil
	}, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })
	p.WithEnv("CRAFTENGINE_TEST_WORKER=1")
	run := func(ctx context.Context) error { return p.Run(ctx, t.TempDir(), nil, io.Discard, io.Discard) }
	for range 2 {
		if err := errors.Join(p.Prepare(t.Context()), run(Background(t.Context()))); !errors.Is(err, ErrUnavailable) || loads != 1 {
			t.Fatalf("in the background: %v after %d loads", err, loads)
		}
	}
	for _, ctx := range []context.Context{t.Context(), Background(t.Context())} {
		if err := run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if loads != 2 {
		t.Fatalf("%d loads", loads)
	}
}

// wasiArgs prints its arguments, each ended by a zero byte.
func wasiArgs() []byte {
	types := section(1, []byte{3},
		[]byte{0x60, 2, 0x7f, 0x7f, 1, 0x7f},
		[]byte{0x60, 4, 0x7f, 0x7f, 0x7f, 0x7f, 1, 0x7f},
		[]byte{0x60, 0, 0})
	imports := section(2, []byte{3},
		name("wasi_snapshot_preview1"), name("args_sizes_get"), []byte{0, 0},
		name("wasi_snapshot_preview1"), name("args_get"), []byte{0, 0},
		name("wasi_snapshot_preview1"), name("fd_write"), []byte{0, 1})
	code := []byte{0,
		0x41, 0, 0x41, 4, 0x10, 0, 0x1a, // args_sizes_get(count at 0, bytes at 4)
		0x41, 0x80, 0x08, 0x41, 0x80, 0x10, 0x10, 1, 0x1a, // args_get(pointers at 1024, text at 2048)
		0x41, 12, 0x41, 4, 0x28, 2, 0, 0x36, 2, 0, // the iovec at 8 takes the size
		0x41, 1, 0x41, 8, 0x41, 1, 0x41, 0, 0x10, 2, 0x1a, 0x0b}
	return bytes.Join([][]byte{{0, 'a', 's', 'm', 1, 0, 0, 0}, types, imports,
		section(3, []byte{1, 2}), section(5, []byte{1, 0}, uleb(40)),
		section(7, []byte{2}, name("memory"), []byte{2, 0}, name("_start"), []byte{0, 3}),
		section(10, []byte{1}, uleb(uint32(len(code))), code),
		section(11, []byte{1, 0, 0x41, 8, 0x0b}, uleb(4), []byte{0, 8, 0, 0})}, nil)
}

// A document can travel as one argument, larger than a system lets a process
// be started with (Linux: 128 KiB). The worker still runs it, and keeps serving.
func TestProcessEngineTakesAnArgumentLargerThanTheSystemAllows(t *testing.T) {
	p := newTestProcess(t, wasiArgs(), Limits{})
	inProcess := &stubEngine{sha: p.SHA256()}
	f, err := NewFallback(p, inProcess, func(reason string, cause error) { t.Errorf("fell back: %s: %v", reason, cause) })
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"run", "--cmd", "open " + strings.Repeat("d", 2<<20), "", "Příčka \"1\"\nb\xff"},
		{"commands", "--compact"},
	} {
		var out bytes.Buffer
		want := "gridcraft-cli\x00" + strings.Join(args, "\x00") + "\x00"
		if err := f.Run(context.Background(), t.TempDir(), args, &out, io.Discard); err != nil || out.String() != want {
			t.Fatalf("%d bytes back, want %d: %v", out.Len(), len(want), err)
		}
	}
	if st := f.Status(); inProcess.calls != 0 || st.Degraded || st.Runtime != RuntimeProcess {
		t.Fatalf("%d runs outside the worker, %+v", inProcess.calls, st)
	}
}

type refusingWriter struct{}

func (refusingWriter) Write([]byte) (int, error) { return 0, errors.New("limit") }

func TestProcessEngineRefusesAModuleWithTheWrongDigestAndReportsUnavailable(t *testing.T) {
	module := wasiPrinting("hi")
	p, err := NewProcess("gridcraft", strings.Repeat("0", 64), os.Args[0], nil, func() ([]byte, error) { return module, nil }, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close(context.Background())
	p.WithEnv("CRAFTENGINE_TEST_WORKER=1")
	if err = p.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("tampered module: %v", err)
	}
}

func TestProcessEngineSlotsAreReleasedAndACancelledWaiterDoesNotBlock(t *testing.T) {
	p := newTestProcess(t, wasiModule(spin, 1), Limits{Concurrency: 1, Timeout: 700 * time.Millisecond})
	done := make(chan struct{})
	go func() {
		_ = p.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{})
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Run(ctx, t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, ErrFailed) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	<-done
}

type stubEngine struct {
	sha   string // "" is one every stub shares
	err   error
	calls int
}

func (s *stubEngine) Application() string { return "gridcraft" }
func (s *stubEngine) Runtime() string     { return "stub" }
func (s *stubEngine) SHA256() string      { return cmp.Or(s.sha, strings.Repeat("a", 64)) }
func (s *stubEngine) Root(string) string  { return GuestRoot }
func (s *stubEngine) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	s.calls++
	return s.err
}

func TestFallbackUsesTheSecondEngineOnlyWhenTheFirstCannotRunAtAll(t *testing.T) {
	for name, c := range map[string]struct {
		first      error
		wantSecond int
		wantErrIs  error
	}{
		"unavailable falls back": {ErrUnavailable, 1, nil},
		"a failed run is final":  {ErrFailed, 0, ErrFailed},
		"success":                {nil, 0, nil},
	} {
		first, second := &stubEngine{err: c.first}, &stubEngine{}
		f, err := NewFallback(first, second, nil)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard)
		if second.calls != c.wantSecond || (c.wantErrIs != nil && !errors.Is(err, c.wantErrIs)) || (c.wantErrIs == nil && err != nil) {
			t.Errorf("%s: second=%d err=%v", name, second.calls, err)
		}
	}
	if _, err := NewFallback(&stubEngine{}, nil, nil); err == nil {
		t.Error("nil secondary accepted")
	}
}

// A fallback is never quiet: it warns with the cause, and Status says which runtime served
// the last run and why the worker was not used.
func TestFallbackIsVisibleInStatusAndWarns(t *testing.T) {
	first, second := &processStub{err: ErrUnavailable}, &stubEngine{}
	var warns []string
	f, _ := NewFallback(first, second, func(reason string, cause error) {
		if !errors.Is(cause, ErrUnavailable) {
			t.Errorf("cause %v", cause)
		}
		warns = append(warns, reason)
	})
	if st := f.Status(); st.Runtime != RuntimeProcess || st.Degraded {
		t.Fatalf("before any run: %+v", st)
	}
	for i := 0; i < 3; i++ {
		if err := f.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	st := f.Status()
	if st.Runtime != "stub" || !st.Degraded || st.Reason == "" || st.FallbackRuns != 3 || f.Runtime() != "stub" {
		t.Fatalf("after fallback: %+v", st)
	}
	if len(warns) != 1 {
		t.Fatalf("warned %d times", len(warns))
	}
	// a worker that works is reported as such
	ok := &processStub{}
	g, _ := NewFallback(ok, &stubEngine{}, nil)
	_ = g.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard)
	if st := g.Status(); st.Runtime != RuntimeProcess || st.Degraded || st.FallbackRuns != 0 {
		t.Fatalf("worker run: %+v", st)
	}
	// degraded from the start: the in-process engine, said so, warned at first use
	var w2 []string
	d, _ := NewDegraded(&stubEngine{}, "no worker binary", nil, func(r string, _ error) { w2 = append(w2, r) })
	_ = d.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard)
	if st := d.Status(); !st.Degraded || st.Reason != "no worker binary" || st.Runtime != "stub" || len(w2) != 1 || w2[0] != "no worker binary" {
		t.Fatalf("degraded: %+v %v", st, w2)
	}
}

// Work in the background never runs in the server's own process and does not
// use up the tries of people's runs. It finds a worker that works again.
func TestFallbackKeepsTheBackgroundInTheWorker(t *testing.T) {
	worker, inProcess := &processStub{err: ErrUnavailable}, &stubEngine{}
	warned := 0
	f, err := NewFallback(worker, inProcess, func(string, error) { warned++ })
	if err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context) error { return f.Run(ctx, t.TempDir(), nil, io.Discard, io.Discard) }
	for range maxPrimaryFailures + 1 {
		if err := run(Background(t.Context())); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	}
	if inProcess.calls != 0 || warned != 0 || f.Status().Degraded {
		t.Fatalf("%d runs in the process, %d warnings, %+v", inProcess.calls, warned, f.Status())
	}
	// People have used up their tries.
	clock := time.Now()
	f.now = func() time.Time { return clock }
	for range maxPrimaryFailures {
		if err := run(t.Context()); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(24 * time.Hour)
	}
	worker.err = nil
	calls := worker.calls
	if err := run(t.Context()); err != nil || worker.calls != calls {
		t.Fatalf("not given up: %v", err)
	}
	if err := errors.Join(f.Prepare(Background(t.Context())), run(Background(t.Context())), run(t.Context())); err != nil || worker.calls != calls+2 || f.Status().Degraded {
		t.Fatalf("a worker that works again: %v, %d calls, %+v", err, worker.calls-calls, f.Status())
	}
	served := inProcess.calls
	d, err := NewDegraded(inProcess, "no worker binary", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{d.Prepare(Background(t.Context())), d.Run(Background(t.Context()), t.TempDir(), nil, io.Discard, io.Discard)} {
		if !errors.Is(err, ErrUnavailable) || inProcess.calls != served {
			t.Fatalf("without a worker: %v", err)
		}
	}
}

// A server that could not start a worker when it started gets one later, from
// work in the background, and people use it from then on.
func TestDegradedGetsAWorkerLater(t *testing.T) {
	worker, inProcess := &processStub{}, &stubEngine{}
	var made Engine
	starts := 0
	f, err := NewDegraded(inProcess, "slow start", func(context.Context) (Engine, error) {
		if starts++; made == nil {
			return nil, ErrUnavailable
		}
		return made, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	f.now = func() time.Time { return clock }
	background := func(want int) error {
		t.Helper()
		err := errors.Join(f.Prepare(Background(t.Context())), f.Run(Background(t.Context()), t.TempDir(), nil, io.Discard, io.Discard))
		if starts != want {
			t.Fatalf("%d starts, want %d", starts, want)
		}
		return err
	}
	if err := background(0); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	clock = clock.Add(2 * primaryPause)
	if err := background(1); !errors.Is(err, ErrUnavailable) || !f.Status().Degraded {
		t.Fatal(err)
	}
	// People do not wait for a start.
	clock = clock.Add(2 * primaryPause)
	if err := f.Run(t.Context(), t.TempDir(), nil, io.Discard, io.Discard); err != nil || starts != 1 || inProcess.calls != 1 {
		t.Fatalf("a person's run: %v, %d starts", err, starts)
	}
	made = &stubEngine{sha: strings.Repeat("9", 64)}
	if err := background(2); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("another engine: %v", err)
	}
	made, clock = worker, clock.Add(2*primaryPause)
	if err := background(3); err != nil || worker.calls != 1 {
		t.Fatalf("%v, %d calls", err, worker.calls)
	}
	if err := f.Run(t.Context(), t.TempDir(), nil, io.Discard, io.Discard); err != nil || worker.calls != 2 || inProcess.calls != 1 {
		t.Fatalf("people after that: %v", err)
	}
	if st := f.Status(); st.Degraded || st.Reason != "" || st.Runtime != RuntimeProcess {
		t.Fatalf("%+v", st)
	}
}

// One failed start does not end the worker, and a worker that never starts is
// not tried without end.
func TestFallbackTriesTheWorkerAgainWithinLimits(t *testing.T) {
	clock := time.Unix(0, 0)
	worker, inProcess := &processStub{}, &stubEngine{}
	warned := 0
	f, err := NewFallback(worker, inProcess, func(string, error) { warned++ })
	if err != nil {
		t.Fatal(err)
	}
	f.now = func() time.Time { return clock }
	run := func(wantWorker bool, what string) {
		t.Helper()
		before := worker.calls
		if err := f.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		if tried := worker.calls > before; tried != wantWorker {
			t.Fatalf("%s: worker tried %v", what, tried)
		}
	}
	worker.err = ErrUnavailable
	run(true, "first failure")
	run(false, "during the pause")
	worker.err = nil
	clock = clock.Add(primaryPause)
	run(true, "after the pause")
	if st := f.Status(); st.Degraded || st.Reason != "" || st.Runtime != RuntimeProcess || st.FallbackRuns != 2 {
		t.Fatalf("recovered: %+v", st)
	}
	run(true, "recovered")

	worker.err = ErrUnavailable
	warned = 0
	for i := range maxPrimaryFailures {
		run(true, "failure in a row")
		run(false, "pause in a row")
		clock = clock.Add(primaryPause << i)
	}
	clock = clock.Add(1000 * time.Hour)
	run(false, "given up")
	if st := f.Status(); !st.Degraded || !strings.Contains(st.Reason, "restarts") || warned != maxPrimaryFailures {
		t.Fatalf("given up: %+v, warned %d times", st, warned)
	}
}

type processStub struct {
	stubEngine
	err error
}

func (p *processStub) Runtime() string { return RuntimeProcess }
func (p *processStub) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	p.calls++
	return p.err
}

func TestProcessEngineSurvivesAKilledOrOverLimitWorker(t *testing.T) {
	p := newTestProcess(t, wasiPrinting("ok\n"), Limits{})
	// the worker is SIGKILLed mid-run (what an OOM killer does): the run fails, the next one works
	p.WithEnv("CRAFTENGINE_TEST_SELFKILL=1")
	if err := p.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard); !errors.Is(err, ErrFailed) {
		t.Fatalf("killed worker: %v", err)
	}
	p.env = []string{"CRAFTENGINE_TEST_WORKER=1"}
	var out bytes.Buffer
	if err := p.Run(context.Background(), t.TempDir(), nil, &out, io.Discard); err != nil || out.String() != "ok\n" {
		t.Fatalf("after the kill: %q %v", out.String(), err)
	}
	// a guest that wants more memory than its limit does not start; the server side stays up
	big := newTestProcess(t, wasiModule(writeHello, 32), Limits{MemoryMiB: 1})
	if err := big.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard); !errors.Is(err, ErrFailed) {
		t.Fatalf("over the memory limit: %v", err)
	}
}

func TestWorkerRPCOnlyTransfersCompleteLines(t *testing.T) {
	w := &Worker{rpcOnly: true, lines: make(chan []byte, 2), done: make(chan struct{})}
	first, second := strings.Repeat("x", 130<<10), strings.Repeat("y", 130<<10)
	w.readLines(strings.NewReader(first+"\r\n"+second+"\n"+"unfinished"), len(first)+2)
	if len(w.lines) != 2 || string(<-w.lines) != first || string(<-w.lines) != second || w.last != nil {
		t.Fatal("RPC worker lost or retained a reply")
	}
}
