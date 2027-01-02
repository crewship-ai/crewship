package craftengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RuntimeProcess names an engine that runs in a separate worker process.
const RuntimeProcess = "wasm-process"

// Process is an Engine whose every Run is one engine command in its own worker
// process (WorkerMain). The in-process WASM engine has to poll its context, which
// made a real 235 000 cell workbook 4.6 times slower to open (122 s against 26 s)
// and so too slow for the 60 s deadline of a save or an agent run; a worker
// process is stopped by killing it, which also ends a guest stuck in a loop, and
// costs nothing while it runs. The guest is the same module, with no network and
// one working directory.
type Process struct {
	application string
	sha         string
	exe         string
	exeArgs     []string
	load        func() ([]byte, error)
	limits      Limits
	tempRoot    string
	env         []string

	slots places
	// mu guards what follows. dir and path do not change once path is set.
	mu     sync.Mutex
	dir    string
	path   string
	closed bool
	// failed is why the module file could not be written, until retryAt.
	failed  error
	retryAt time.Time
	runs    sync.WaitGroup // runs in flight; added to under mu, never after closed
}

// NewProcess prepares the engine. exe and exeArgs re-execute the program that
// calls WorkerMain (the server binary and its worker flag). The module bytes
// come from load on the first run, must hash to sha256Hex and are written to a
// private file once.
func NewProcess(application, sha256Hex, exe string, exeArgs []string, load func() ([]byte, error), limits Limits) (*Process, error) {
	if load == nil || len(sha256Hex) != 64 || exe == "" {
		return nil, ErrUnavailable
	}
	limits = limits.resolved()
	return &Process{application: application, sha: sha256Hex, exe: exe, exeArgs: append([]string(nil), exeArgs...), load: load, limits: limits, slots: newPlaces(limits.Concurrency)}, nil
}

// WithEnv adds environment entries to the worker (tests; production passes none).
func (p *Process) WithEnv(entries ...string) *Process {
	p.env = append(p.env, entries...)
	return p
}

func (p *Process) Application() string { return p.application }
func (p *Process) Runtime() string     { return RuntimeProcess }
func (p *Process) SHA256() string      { return p.sha }
func (p *Process) Root(string) string  { return GuestRoot }

// modulePause is how long a module file that could not be written stays so for
// work nobody waits for.
const modulePause = time.Minute

// materialize writes the module file unless it is there. After a failure a
// person's run tries again at once, and work in the background after a pause:
// on a full disk it would write the file over and over.
func (p *Process) materialize(background bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if p.path != "" {
		return nil
	}
	if background && time.Now().Before(p.retryAt) {
		return p.failed
	}
	if err := p.writeModule(); err != nil {
		p.failed, p.retryAt = err, time.Now().Add(modulePause)
		return err
	}
	return nil
}

func (p *Process) writeModule() error {
	module, err := p.load()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if sum := sha256.Sum256(module); hex.EncodeToString(sum[:]) != p.sha {
		return fmt.Errorf("%w: module digest mismatch", ErrUnavailable)
	}
	dir, path, err := WriteModule(p.tempRoot, module)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	p.dir, p.path, p.load = dir, path, nil
	return nil
}

// killWriter stops the process the moment its output is refused (a limit), so
// a guest that keeps printing cannot sit blocked on a full pipe until the deadline.
type killWriter struct {
	w    io.Writer
	kill func()
}

func (k *killWriter) Write(b []byte) (int, error) {
	n, err := k.w.Write(b)
	if err != nil {
		k.kill()
	}
	return n, err
}

// Run executes one engine command (args as for the WASM engine) and returns
// when the process ends or ctx or the run limit is reached, in which case the
// process is killed. Output written to stdout and stderr is the engine's own.
func (p *Process) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	if err := p.materialize(inBackground(ctx)); err != nil {
		return err
	}
	if err := p.begin(); err != nil {
		return err
	}
	defer p.runs.Done()
	slots := p.slots.of(ctx)
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", ErrFailed, ctx.Err())
	}
	defer func() { <-slots }()
	ctx, cancel := context.WithTimeout(ctx, p.limits.Timeout)
	defer cancel()
	full := append(append([]string{}, p.exeArgs...), "--app", p.application, "--module", p.path, "--sha", p.sha, "--dir", dir, "--mem", strconv.Itoa(p.limits.MemoryMiB))
	full = append(append(full, workerCacheArgs(p.sha, p.path)...), "--args-stdin", "--mark-refusal")
	var input bytes.Buffer
	if err := writeWorkerArgs(&input, args); err != nil {
		return fmt.Errorf("%w: engine arguments: %v", ErrFailed, err)
	}
	cmd := exec.Command(p.exe, full...)
	cmd.Stdin = &input
	cmd.Env = append([]string{"LANG=C.UTF-8"}, p.env...)
	cmd.Dir = dir
	setWorkerProcAttr(cmd)
	var killOnce sync.Once
	kill := func() {
		killOnce.Do(func() {
			if cmd.Process != nil {
				killWorkerProcess(cmd)
			}
		})
	}
	cmd.Stdout = &killWriter{stdout, kill}
	cmd.Stderr = &killWriter{stderr, kill}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &exit) && exit.ExitCode() == workerExitRefused:
			return ErrRefused
		}
		return ErrFailed
	case <-ctx.Done():
		kill()
		<-done
		return fmt.Errorf("%w: %v", ErrFailed, ctx.Err())
	}
}

// Prepare writes the module file and fills the server's compile cache entry for
// it, the work the first Run would otherwise do before starting its worker.
// Without an entry (no compile cache, or its compile failed) the module file is
// ready but every worker compiles on its own: ErrNotCompiled says so.
func (p *Process) Prepare(ctx context.Context) error {
	if err := p.materialize(true); err != nil {
		return err
	}
	if workerCacheArgsWith(p.sha, p.path, compileWorkers(ctx)) == nil {
		return ErrNotCompiled
	}
	return nil
}

// begin counts a run in, so Close does not remove the module file under it.
func (p *Process) begin() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	p.runs.Add(1)
	return nil
}

// Close refuses new runs, waits for the ones in flight and removes the private
// module file. When ctx ends first the file stays (the next server start removes
// it, see RemoveLeftovers). Closing again is harmless.
func (p *Process) Close(ctx context.Context) error {
	// mu orders Close with the module file being written: a background
	// preparation still writing it finishes first, one not yet started
	// refuses (ErrClosed) and leaves no directory behind.
	p.mu.Lock()
	p.closed = true
	dir := p.dir
	p.mu.Unlock()
	idle := make(chan struct{})
	go func() { p.runs.Wait(); close(idle) }()
	select {
	case <-idle:
	case <-ctx.Done():
		return ctx.Err()
	}
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

// ProbeProcess reports whether exe, started with exeArgs and ProbeFlag, answers as an engine
// worker. A binary that does not (a test binary, an older build) answers something else and
// the in-process engine is used instead.
func ProbeProcess(ctx context.Context, exe string, exeArgs []string, env ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append(append([]string{}, exeArgs...), ProbeFlag)...)
	cmd.Env = append([]string{"LANG=C.UTF-8"}, env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || strings.TrimSpace(out.String()) != ProbeAnswer {
		return ErrUnavailable
	}
	return nil
}
