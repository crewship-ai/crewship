package craftengine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type slowEngine struct {
	countingEngine
	name    string
	prepare time.Duration
	calls   atomic.Int32
	order   *[]string
	mu      *sync.Mutex
}

func (s *slowEngine) SHA256() string { return strings.Repeat("a", 64) }
func (s *slowEngine) Prepare(context.Context) error {
	s.calls.Add(1)
	s.mu.Lock()
	*s.order = append(*s.order, s.name+":start")
	s.mu.Unlock()
	time.Sleep(s.prepare)
	s.mu.Lock()
	*s.order = append(*s.order, s.name+":end")
	s.mu.Unlock()
	return nil
}
func (s *slowEngine) Run(context.Context, string, []string, io.Writer, io.Writer) error { return nil }

// warmerLog is written by the preparations and read by the test.
type warmerLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *warmerLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *warmerLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// settleWarmer waits until no preparation queued before runs any more. They
// run one at a time, so one queued last finishes after all of them.
func settleWarmer(t *testing.T) bool {
	t.Helper()
	last := &countingEngine{}
	p := engines.add(last, false)
	defer Forget(last)
	select {
	case <-p.done:
		return true
	case <-time.After(10 * time.Second):
		t.Error("a background preparation is still running")
		return false
	}
}

// setWarmer changes the warmer for one test. Its variables are only written
// while no preparation reads them, also when the test failed.
func setWarmer(t *testing.T, set func()) {
	t.Helper()
	if !settleWarmer(t) {
		t.FailNow()
	}
	logger, budget := engines.logger, engines.budget
	set()
	t.Cleanup(func() {
		if settleWarmer(t) {
			engines.logger, engines.budget = logger, budget
		}
	})
}

func captureWarmerLog(t *testing.T) *warmerLog {
	t.Helper()
	log := &warmerLog{}
	logger := slog.New(slog.NewTextHandler(log, nil))
	setWarmer(t, func() { engines.logger = func() *slog.Logger { return logger } })
	return log
}

// Background preparations run one at a time, in the order they were queued,
// and log when each starts and finishes.
func TestWarmPreparesEnginesOneAtATimeAndLogsIt(t *testing.T) {
	log := captureWarmerLog(t)
	var order []string
	var mu sync.Mutex
	a := &slowEngine{name: "a", prepare: 80 * time.Millisecond, order: &order, mu: &mu}
	b := &slowEngine{name: "b", prepare: 10 * time.Millisecond, order: &order, mu: &mu}
	Warm(a)
	Warm(b)
	for deadline := time.Now().Add(5 * time.Second); !(Prepared(a) && Prepared(b)); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("background preparation did not finish")
		}
	}
	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	if got != "a:start,a:end,b:start,b:end" {
		t.Fatalf("background preparations overlapped or ran out of order: %s", got)
	}
	if a.calls.Load() != 1 || b.calls.Load() != 1 || !Prepared(a) || !Prepared(b) {
		t.Fatalf("each engine must be prepared exactly once: a %d, b %d", a.calls.Load(), b.calls.Load())
	}
	for _, want := range []string{"Craft engine preparation started", "Craft engine preparation finished", "duration="} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
}

// A request that needs an engine joins the preparation already running; it
// is told the engine is preparing when that takes longer than it may wait.
func TestWaitPreparedJoinsTheRunningPreparation(t *testing.T) {
	captureWarmerLog(t)
	var now, most atomic.Int32
	var order []*gatedEngine
	e := &gatedEngine{begun: make(chan struct{}), let: make(chan struct{}), now: &now, most: &most, order: &order}
	Warm(e)
	if err := WaitPrepared(t.Context(), e, 20*time.Millisecond); !errors.Is(err, ErrPreparing) {
		t.Fatalf("err = %v, want ErrPreparing", err)
	}
	close(e.let)
	if err := WaitPrepared(t.Context(), e, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 {
		t.Fatalf("prepared %d times, want one shared preparation", len(order))
	}
	// An engine without setup is not waited for.
	if err := WaitPrepared(t.Context(), struct{ Engine }{&countingEngine{}}, 0); err != nil {
		t.Fatal(err)
	}
}

// A preparation past its budget is named in a warning and still completes.
func TestWarmWarnsPastItsBudget(t *testing.T) {
	log := captureWarmerLog(t)
	setWarmer(t, func() { engines.budget = 20 * time.Millisecond })
	var order []string
	var mu sync.Mutex
	e := &slowEngine{name: "slow", prepare: 150 * time.Millisecond, order: &order, mu: &mu}
	if err := WaitPrepared(t.Context(), e, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "taking longer than expected") {
		t.Fatalf("no budget warning:\n%s", log)
	}
}

type uncompiledEngine struct{ countingEngine }

func (*uncompiledEngine) Prepare(context.Context) error { return ErrNotCompiled }

// A preparation that leaves nothing compiled says so instead of "finished".
func TestWarmSaysWhenNothingWasCompiled(t *testing.T) {
	log := captureWarmerLog(t)
	e := &uncompiledEngine{}
	if err := WaitPrepared(t.Context(), e, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "without a compiled module") || strings.Contains(log.String(), "preparation finished") {
		t.Fatalf("log does not say nothing was compiled:\n%s", log)
	}
	Forget(e)
	if Prepared(e) {
		t.Fatal("a forgotten engine still counts as prepared")
	}
}

// gatedEngine's preparation lasts until the test lets it go.
type gatedEngine struct {
	countingEngine
	begun chan struct{}
	let   chan struct{}
	now   *atomic.Int32
	most  *atomic.Int32
	order *[]*gatedEngine
}

func (g *gatedEngine) Prepare(context.Context) error {
	if n := g.now.Add(1); n > g.most.Load() {
		g.most.Store(n)
	}
	*g.order = append(*g.order, g)
	close(g.begun)
	<-g.let
	g.now.Add(-1)
	return nil
}

// A request made while another engine is prepared in the background starts no
// second preparation: the running one finishes, then the wanted engine comes
// before those nobody waits for, and background work gets no such priority.
func TestARequestGoesAheadInTheOneQueue(t *testing.T) {
	captureWarmerLog(t)
	var now, most atomic.Int32
	var order []*gatedEngine
	gated := func() *gatedEngine {
		return &gatedEngine{begun: make(chan struct{}), let: make(chan struct{}), now: &now, most: &most, order: &order}
	}
	running, other, listed, wanted, dropped, unknown := gated(), gated(), gated(), gated(), gated(), gated()
	Warm(running)
	<-running.begun
	Warm(other)
	Warm(listed)
	Warm(wanted)
	Warm(dropped)
	if err := WaitPrepared(Background(t.Context()), listed, time.Millisecond); !errors.Is(err, ErrPreparing) {
		t.Fatalf("background work: %v", err)
	}
	for _, e := range []*gatedEngine{wanted, unknown, wanted} {
		if err := WaitPrepared(t.Context(), e, time.Millisecond); !errors.Is(err, ErrPreparing) {
			t.Fatalf("a request: %v", err)
		}
	}
	select {
	case <-wanted.begun:
		t.Fatal("a request started a second preparation beside the running one")
	case <-time.After(50 * time.Millisecond):
	}
	waiting := make(chan error, 1)
	go func() { waiting <- WaitPrepared(Background(t.Context()), dropped, time.Minute) }()
	time.Sleep(20 * time.Millisecond)
	Forget(dropped)
	if err := <-waiting; err != nil {
		t.Fatalf("waiting for a dropped engine: %v", err)
	}
	want := []*gatedEngine{running, wanted, unknown, other, listed}
	for _, e := range want {
		close(e.let)
		if err := WaitPrepared(Background(t.Context()), e, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(order, want) {
		t.Fatalf("prepared in a different order: %d engines", len(order))
	}
	if most.Load() != 1 {
		t.Fatalf("%d preparations ran at the same time", most.Load())
	}
	if Prepared(dropped) {
		t.Fatal("a dropped engine was prepared")
	}
}

// workersEngine records how many compile workers its preparation may use.
type workersEngine struct {
	countingEngine
	begun   chan struct{}
	let     chan struct{}
	workers int
}

func (e *workersEngine) Prepare(ctx context.Context) error {
	e.workers = compileWorkers(ctx)
	close(e.begun)
	<-e.let
	return nil
}

// Only the engine a request waits for is compiled with more workers. What
// nobody waits for, background work included, stays at one.
func TestOnlyAWaitedForEngineGetsMoreWorkers(t *testing.T) {
	log := captureWarmerLog(t)
	before := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(before)
	made := func() *workersEngine {
		return &workersEngine{begun: make(chan struct{}), let: make(chan struct{})}
	}
	running, quiet, wanted := made(), made(), made()
	Warm(running)
	<-running.begun
	Warm(quiet)
	Warm(wanted)
	if err := WaitPrepared(Background(t.Context()), quiet, time.Millisecond); !errors.Is(err, ErrPreparing) {
		t.Fatalf("background work: %v", err)
	}
	if err := WaitPrepared(t.Context(), wanted, time.Millisecond); !errors.Is(err, ErrPreparing) {
		t.Fatalf("a request: %v", err)
	}
	for _, e := range []*workersEngine{running, wanted, quiet} {
		close(e.let)
		if err := WaitPrepared(Background(t.Context()), e, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if running.workers != 1 || quiet.workers != 1 || wanted.workers != 4 {
		t.Fatalf("workers: running %d, quiet %d, wanted %d", running.workers, quiet.workers, wanted.workers)
	}
	if got := strings.Count(log.String(), "waited_for=true"); got != 2 { // started and finished
		t.Fatalf("waited_for=true %d times:\n%s", got, log)
	}
}

// A small host keeps processors for its other requests.
func TestWaitedCompileWorkersLeaveHalfOfTheProcessors(t *testing.T) {
	before := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(before)
	for procs, want := range map[int]int{1: 1, 2: 1, 3: 1, 4: 2, 6: 3, 8: 4, 32: 4} {
		runtime.GOMAXPROCS(procs)
		if got := waitedCompileWorkers(); got != want {
			t.Fatalf("%d processors: %d workers, want %d", procs, got, want)
		}
	}
}

// The largest modules keep one worker, so that no compile needs more memory than
// the largest one already does.
func TestALargeModuleKeepsOneCompileWorker(t *testing.T) {
	for size, want := range map[int]int{1 << 20: 4, maxManyWorkersModule: 4, maxManyWorkersModule + 1: 1, 99 << 20: 1} {
		if got := workersFor(size, 4); got != want {
			t.Fatalf("module of %d bytes: %d workers, want %d", size, got, want)
		}
	}
}

// The compiled entry does not depend on the number of workers, and a worker
// process accepts the one made for a waiting request.
func TestAWaitedForCompileMakesTheSameEntry(t *testing.T) {
	module := wasiPrinting("hello\n")
	compiled := func(ctx context.Context) []byte {
		withCompileCache(t)
		p := newTestProcess(t, module, Limits{})
		if err := p.Prepare(ctx); err != nil {
			t.Fatal(err)
		}
		path, _, _, ok := activeCompileCache().entry(p.sha, p.path, 1)
		if !ok {
			t.Fatal("no entry")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		runHello(t, p, "hello\n")
		return raw
	}
	before := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(before)
	alone := compiled(t.Context())
	if waited := compiled(context.WithValue(t.Context(), waitedKey{}, true)); !bytes.Equal(alone, waited) {
		t.Fatal("the compiled entry differs")
	}
}
