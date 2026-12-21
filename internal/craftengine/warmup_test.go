package craftengine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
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

func captureWarmerLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil))
	old := engines.logger
	engines.logger = func() *slog.Logger { return logger }
	t.Cleanup(func() { engines.logger = old })
	return &buf
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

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
	var order []string
	var mu sync.Mutex
	e := &slowEngine{name: "e", prepare: 300 * time.Millisecond, order: &order, mu: &mu}
	Warm(e)
	if err := WaitPrepared(t.Context(), e, 20*time.Millisecond); !errors.Is(err, ErrPreparing) {
		t.Fatalf("err = %v, want ErrPreparing", err)
	}
	if err := WaitPrepared(t.Context(), e, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if e.calls.Load() != 1 {
		t.Fatalf("prepared %d times, want one shared preparation", e.calls.Load())
	}
	if err := WaitPrepared(t.Context(), &countingEngine{}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

// A preparation past its budget is named in a warning and still completes.
func TestWarmWarnsPastItsBudget(t *testing.T) {
	log := captureWarmerLog(t)
	old := engines.budget
	engines.budget = 20 * time.Millisecond
	t.Cleanup(func() { engines.budget = old })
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
