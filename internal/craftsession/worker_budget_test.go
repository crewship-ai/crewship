package craftsession

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

func TestWorkerBudgetDisallowsHostedAndLegacyResidencyTogether(t *testing.T) {
	var budget WorkerBudget
	var workers []*craftengine.Worker
	legacyLaunch := fakeLauncher(1 << 20)
	launch := func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
		for _, worker := range workers {
			select {
			case <-worker.Done():
			default:
				t.Error("a worker in the other mode was still live at launch")
			}
		}
		worker, err := legacyLaunch(ctx, dir, args)
		if err == nil {
			workers = append(workers, worker)
		}
		return worker, err
	}
	makeManager := func(hosted bool) *Manager {
		return newMgr(t, func(c *Config) {
			c.HostedGridcraft, c.WorkerBudget, c.Launch = hosted, &budget, launch
		})
	}
	legacy, hosted := makeManager(false), makeManager(true)
	ctx := t.Context()
	key := HostedWorkbookKey{WorkspaceID: "w", PageID: "hosted-chat-sheet", Version: 1, EnginePin: "pin"}
	workbook := hostedBudgetWorkbook(t)
	load := func() ([]byte, error) { return workbook, nil }

	legacySession, releaseLegacy, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc(""))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLegacy()
	if _, release, err := hosted.OpenHostedWrite(ctx, key, load); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("active legacy operation, wanted busy, got %v", err)
	}
	if !legacySession.Alive() {
		t.Fatal("hosted admission killed an active legacy worker")
	}
	releaseLegacy()

	write, releaseWrite, err := hosted.OpenHostedWrite(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	if legacySession.Alive() || !write.Alive() {
		t.Fatal("idle legacy worker was not replaced by the hosted writer")
	}
	if _, release, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc("")); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("active hosted operation, wanted busy, got %v", err)
	}
	releaseWrite()
	if write.Alive() {
		t.Fatal("hosted write release returned before worker exit")
	}

	read, releaseRead, err := hosted.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	releaseRead()
	again, releaseAgain, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc(""))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAgain()
	if read.Alive() || !again.Alive() || len(workers) != 4 {
		t.Fatal("legacy retry did not evict the idle hosted reader and open one worker")
	}
}

func hostedBudgetWorkbook(t *testing.T) []byte {
	t.Helper()
	var workbook bytes.Buffer
	zipper := zip.NewWriter(&workbook)
	for name, body := range map[string]string{
		"[Content_Types].xml": `<Types><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`,
		"xl/workbook.xml":     "<workbook/>",
	} {
		file, err := zipper.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = file.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	return workbook.Bytes()
}

func TestHostedHandoffRevokesAllReaderHandlesAndReleasesBudget(t *testing.T) {
	var budget WorkerBudget
	var launches int
	launch := fakeLauncher(1 << 20)
	manager := newMgr(t, func(c *Config) {
		c.HostedGridcraft, c.WorkerBudget = true, &budget
		c.Launch = func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			launches++
			return launch(ctx, dir, args)
		}
	})
	key := HostedWorkbookKey{WorkspaceID: "w", PageID: "sheet", Version: 1, EnginePin: "pin"}
	book := hostedBudgetWorkbook(t)
	load := func() ([]byte, error) { return book, nil }
	ctx := t.Context()
	reader, release, err := manager.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	copied := *reader
	second, releaseSecond, err := manager.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	release()
	if _, _, err := manager.OpenHostedWriteFromRead(ctx, key, load); !errors.Is(err, ErrBusy) || !second.Alive() {
		t.Fatalf("held reader must exclude handoff: %v", err)
	}
	releaseSecond()
	if budget.managers[manager] != 0 || launches != 1 {
		t.Fatal("released reads must share one worker and leave admission available")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := manager.OpenHostedWriteFromRead(canceled, key, load); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled handoff: %v", err)
	}
	writer, closeWriter, err := manager.OpenHostedWriteFromRead(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWriter()
	if launches != 1 || !writer.Alive() {
		t.Fatalf("warm handoff launched another worker, launches=%d", launches)
	}
	for _, old := range []*HostedReader{reader, second, &copied} {
		for _, method := range []string{"crewship.info", "crewship.apply"} {
			if _, err := old.HostedCall(ctx, method, struct{}{}); !errors.Is(err, ErrDiscarded) {
				t.Fatalf("released handle retained access to %s: %v", method, err)
			}
		}
	}
	if _, _, err := manager.AcquireHostedReader(ctx, key, load); !errors.Is(err, ErrBusy) {
		t.Fatalf("new reader during a write: %v", err)
	}
	closeWriter()
	if writer.Alive() || manager.Len() != 0 || budget.managers[manager] != 0 {
		t.Fatal("writer must exit before admitting another operation")
	}
	reopened, closeReopened, err := manager.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer closeReopened()
	if launches != 2 || !reopened.Alive() {
		t.Fatal("a closed writer must not reenter the read pool")
	}
}

func TestHostedHandoffRequiresIdenticalScopeAndBytes(t *testing.T) {
	for _, field := range []string{"workspace", "page", "version", "engine", "bytes"} {
		t.Run(field, func(t *testing.T) {
			var budget WorkerBudget
			var launches int
			launch := fakeLauncher(1 << 20)
			manager := newMgr(t, func(c *Config) {
				c.HostedGridcraft, c.WorkerBudget = true, &budget
				c.Launch = func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
					launches++
					return launch(ctx, dir, args)
				}
			})
			key := HostedWorkbookKey{WorkspaceID: "workspace", PageID: "sheet", Version: 1, EnginePin: "pin"}
			book := hostedBudgetWorkbook(t)
			_, release, err := manager.AcquireHostedReader(t.Context(), key, func() ([]byte, error) { return book, nil })
			if err != nil {
				t.Fatal(err)
			}
			release()
			switch field {
			case "workspace":
				key.WorkspaceID = "other"
			case "page":
				key.PageID = "other"
			case "version":
				key.Version = 2
			case "engine":
				key.EnginePin = "other"
			case "bytes":
				book = append(bytes.Clone(book), 0)
			}
			writer, closeWriter, err := manager.OpenHostedWriteFromRead(t.Context(), key, func() ([]byte, error) { return book, nil })
			if err != nil {
				t.Fatal(err)
			}
			defer closeWriter()
			if launches != 2 || !writer.Alive() {
				t.Fatalf("mismatched %s inherited the old worker", field)
			}
		})
	}
}

func TestWorkerBudgetShutdownCancelsOpeningAndRemovesAdmission(t *testing.T) {
	var budget WorkerBudget
	entered := make(chan struct{})
	manager := NewManager(Config{
		WorkerBudget: &budget,
		Launch: func(ctx context.Context, _ string, _ []string) (*craftengine.Worker, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	outcome := make(chan error, 1)
	go func() {
		_, release, err := manager.Acquire(t.Context(), "in-progress", doc(""))
		if release != nil {
			release()
		}
		outcome <- err
	}()
	select {
	case <-entered:
	case err := <-outcome:
		manager.Close()
		t.Fatalf("launch did not start: %v", err)
	}
	manager.Close()
	if err := <-outcome; !errors.Is(err, context.Canceled) {
		t.Fatalf("closing manager left the launch in progress: %v", err)
	}
	if _, release, err := manager.Acquire(t.Context(), "new", doc("")); !errors.Is(err, ErrLost) {
		if release != nil {
			release()
		}
		t.Fatalf("closed manager admitted a new worker: %v", err)
	}
	if len(budget.managers) != 0 || manager.Len() != 0 {
		t.Fatal("closing left a budget registration or an opening worker")
	}
}

func TestWorkerBudgetKeepsAdmissionAndIdleWorkerExitOrdered(t *testing.T) {
	var budget WorkerBudget
	var first *craftengine.Worker
	launch := fakeLauncher(1 << 20)
	launchedNext := make(chan struct{})
	legacy := newMgr(t, func(c *Config) {
		c.WorkerBudget = &budget
		c.IdleTTL = time.Hour
		c.Launch = func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			if first != nil {
				select {
				case <-first.Done():
				default:
					t.Error("new worker launched while the retired worker was still running")
				}
				close(launchedNext)
			}
			w, err := launch(ctx, dir, args)
			if first == nil {
				first = w
			}
			return w, err
		}
	})
	old, release, err := legacy.Acquire(t.Context(), "old", doc(""))
	if err != nil {
		t.Fatal(err)
	}
	release()
	old.mu.Lock()
	old.last = time.Now().Add(-2 * time.Hour)
	old.mu.Unlock()

	// Reserve a new acquisition, then run the idle reaper before it accesses
	// the session map. That reservation must protect the registered worker.
	admitted, err := budget.acquire(legacy)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted()
	legacy.reapIdle()
	if legacy.Len() != 1 || !old.Alive() {
		t.Fatal("reaper retired a worker after admission of a same-manager acquisition")
	}
	admitted()

	// Pause the old worker's Close before its process exits. Once the reaper
	// removes it from the table, new admission must still wait for that exit.
	closing, allowExit := make(chan struct{}), make(chan struct{})
	unpause := sync.OnceFunc(func() { close(allowExit) })
	defer unpause()
	go old.done.Do(func() {
		close(closing)
		<-allowExit
		_ = old.w.Close()
		old.onClose()
	})
	<-closing
	go legacy.reapIdle()
	deadline := time.After(2 * time.Second)
	for legacy.Len() != 0 {
		select {
		case <-deadline:
			t.Fatal("reaper did not retire the idle entry")
		case <-time.After(time.Millisecond):
		}
	}
	finished := make(chan error, 1)
	go func() {
		_, release, err := legacy.Acquire(t.Context(), "next", doc(""))
		if release != nil {
			release()
		}
		finished <- err
	}()
	select {
	case <-launchedNext:
		t.Fatal("launcher did not wait for the old worker exit")
	case <-time.After(25 * time.Millisecond):
	}
	unpause()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
