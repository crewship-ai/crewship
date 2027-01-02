package craftengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func leftoverProcess(t *testing.T) (*Process, string) {
	t.Helper()
	module := wasiModule(writeHello, 1)
	sum := sha256.Sum256(module)
	p, err := NewProcess("gridcraft", hex.EncodeToString(sum[:]), os.Args[0], nil, func() ([]byte, error) { return module, nil }, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	p.tempRoot = t.TempDir()
	return p, p.tempRoot
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

// The engine the server really holds is the Fallback; closing it removes the
// worker's module file, twice is harmless and nothing runs afterwards.
func TestFallbackCloseRemovesModuleFile(t *testing.T) {
	p, root := leftoverProcess(t)
	wasm := newTestWASM(t, wasiModule(writeHello, 1), Limits{})
	p.sha, p.application = wasm.SHA256(), wasm.Application()
	f, err := NewFallback(p, wasm, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.materialize(false); err != nil {
		t.Fatal(err)
	}
	if len(entries(t, root)) != 1 {
		t.Fatal("the module file was not written")
	}
	for range 2 {
		if err := f.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if left := entries(t, root); len(left) != 0 {
		t.Fatalf("left behind after Close: %v", left)
	}
	if err := f.Run(context.Background(), t.TempDir(), nil, io.Discard, io.Discard); !errors.Is(err, ErrClosed) {
		t.Fatalf("run after Close = %v, want ErrClosed", err)
	}
	if f.Status().FallbackRuns != 0 {
		t.Fatal("a closed worker fell back to the in-process engine")
	}
}

// Close waits for a run in flight; when its time is up the file stays for the
// next start to remove rather than disappearing under the run.
func TestProcessCloseWaitsForRuns(t *testing.T) {
	p, root := leftoverProcess(t)
	if err := p.materialize(false); err != nil {
		t.Fatal(err)
	}
	if err := p.begin(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close during a run = %v", err)
	}
	if len(entries(t, root)) != 1 {
		t.Fatal("the module file disappeared under a run")
	}
	closed := make(chan error, 1)
	go func() { closed <- p.Close(context.Background()) }()
	select {
	case <-closed:
		t.Fatal("Close returned during a run")
	case <-time.After(30 * time.Millisecond):
	}
	p.runs.Done()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if left := entries(t, root); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestRemoveLeftovers(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mkdir := func(name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "engine.wasm"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mkdir("crewship-craft-engine-123")
	mkdir("crewship-craft-engine-4")
	mkdir("crewship-sheet-engine-31")
	mkdir("crewship-sheet-engine-x")
	mkdir("crewship-craft-engine-")
	mkdir("crewship-craft-engine-12a")
	mkdir("crewship-craft-engine-1-2")
	mkdir("x-crewship-craft-engine-1")
	mkdir("other/crewship-craft-engine-5")
	if err := os.WriteFile(filepath.Join(root, "crewship-craft-engine-77"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "crewship-craft-engine-88")); err != nil {
		t.Fatal(err)
	}
	// A link inside a leftover is removed, never what it points at.
	if err := os.Symlink(outside, filepath.Join(root, "crewship-craft-engine-123", "link")); err != nil {
		t.Fatal(err)
	}
	found, err := FindLeftovers(root)
	if err != nil {
		t.Fatal(err)
	}
	// An engine that starts before the removal ran keeps its directory.
	mkdir("crewship-craft-engine-6")
	if n, err := found.Remove(context.Background()); n != 3 || err != nil {
		t.Fatalf("removed %d, %v; want 3", n, err)
	}
	for _, name := range []string{"crewship-craft-engine-", "crewship-craft-engine-12a", "crewship-craft-engine-1-2", "x-crewship-craft-engine-1", "crewship-sheet-engine-x", "crewship-craft-engine-6",
		"other/crewship-craft-engine-5/engine.wasm", "crewship-craft-engine-77", "crewship-craft-engine-88"} {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(entries(t, outside)) != 1 {
		t.Fatal("removed a file behind a symbolic link")
	}
	link := filepath.Join(t.TempDir(), "tmp")
	mkdir("crewship-craft-engine-9")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := FindLeftovers(link); err == nil {
		t.Fatal("followed a linked directory")
	}
	if _, err := FindLeftovers(filepath.Join(root, "missing")); err == nil {
		t.Fatal("no error for a missing directory")
	}
	// A server that stops early leaves the rest for the next start.
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if found, err = FindLeftovers(root); err != nil {
		t.Fatal(err)
	}
	if n, err := found.Remove(stopped); n != 0 || err != nil {
		t.Fatalf("removed %d after the stop, %v", n, err)
	}
	if found, err = FindLeftovers(root); err != nil || len(found.names) != 2 {
		t.Fatalf("the next start found %v, %v", found, err)
	}
	_, _ = found.Remove(context.Background())
}

// A server that got its worker only later (NewDegraded) closes that one too,
// and gets none once it is closed, not even one that was just starting.
func TestFallbackCloseCoversAWorkerStartedLater(t *testing.T) {
	for _, closing := range []string{"after", "during", "before"} {
		t.Run(closing, func(t *testing.T) {
			p, root := leftoverProcess(t)
			wasm := newTestWASM(t, wasiModule(writeHello, 1), Limits{})
			p.sha, p.application = wasm.SHA256(), wasm.Application()
			var f *Fallback
			starts := 0
			f, err := NewDegraded(wasm, "slow start", func(ctx context.Context) (Engine, error) {
				starts++
				if closing == "during" {
					if err := f.Close(ctx); err != nil {
						t.Error(err)
					}
				}
				return p, nil
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.now = func() time.Time { return time.Now().Add(time.Hour) }
			ctx := Background(t.Context())
			if closing == "before" {
				if err := f.Close(ctx); err != nil {
					t.Fatal(err)
				}
			}
			err = f.Prepare(ctx)
			if closing == "after" {
				if !errors.Is(err, ErrNotCompiled) || len(entries(t, root)) != 1 {
					t.Fatalf("prepare: %v, %v", err, entries(t, root))
				}
				if err := f.Close(ctx); err != nil {
					t.Fatal(err)
				}
				err = f.Run(ctx, t.TempDir(), nil, io.Discard, io.Discard)
			}
			if want := map[string]int{"after": 1, "during": 1, "before": 0}[closing]; !errors.Is(err, ErrClosed) || starts != want {
				t.Fatalf("closed: %v, %d starts, want %d", err, starts, want)
			}
			if err := p.materialize(false); closing != "before" && !errors.Is(err, ErrClosed) {
				t.Fatalf("the worker stayed open: %v", err)
			}
			if left := entries(t, root); closing != "before" && len(left) != 0 {
				t.Fatalf("left behind: %v", left)
			}
		})
	}
}
