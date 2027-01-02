package craftengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"
)

// A background preparation may still be compiling when the engine is closed
// (a router shutting down, a replaced engine). Close waits for it instead of
// closing the runtime underneath the compile, which panics in wazero.
func TestWASMCloseDuringPreparation(t *testing.T) {
	module := wasiModule(writeHello, 1)
	sum := sha256.Sum256(module)
	loading, release := make(chan struct{}), make(chan struct{})
	e, err := NewLazyWASM("wordcraft", hex.EncodeToString(sum[:]), func() ([]byte, error) {
		close(loading)
		<-release
		return module, nil
	}, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() { prepared <- e.Prepare(context.Background()) }()
	<-loading // the runtime exists and the compile is about to start
	closed := make(chan error, 1)
	go func() { closed <- e.Close(context.Background()) }()
	select {
	case <-closed:
		t.Fatal("Close returned while the preparation was still compiling")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-prepared; err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := e.Run(context.Background(), t.TempDir(), nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("a closed engine still runs")
	}
}

// A preparation queued before Close but started after it compiles nothing.
func TestWASMPrepareAfterCloseCompilesNothing(t *testing.T) {
	module := wasiModule(writeHello, 1)
	sum := sha256.Sum256(module)
	loaded := false
	e, err := NewLazyWASM("wordcraft", hex.EncodeToString(sum[:]), func() ([]byte, error) {
		loaded = true
		return module, nil
	}, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Prepare(context.Background()); !errors.Is(err, ErrClosed) || loaded {
		t.Fatalf("prepare after close: %v (module loaded: %v)", err, loaded)
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// Warm in the background, Close right after, many times: never a panic or a race.
func TestWASMWarmThenClose(t *testing.T) {
	for range 20 {
		e := newTestWASM(t, wasiModule(writeHello, 1), Limits{})
		Warm(e)
		_ = e.Close(context.Background())
		Forget(e)
	}
}

// The worker engine orders Close with writing its module file the same way:
// a preparation started after Close leaves no directory behind.
func TestProcessCloseDuringPreparation(t *testing.T) {
	module := wasiModule(writeHello, 1)
	sum := sha256.Sum256(module)
	loading, release := make(chan struct{}), make(chan struct{})
	p, err := NewProcess("gridcraft", hex.EncodeToString(sum[:]), os.Args[0], nil, func() ([]byte, error) {
		close(loading)
		<-release
		return module, nil
	}, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() { prepared <- p.materialize(false) }()
	<-loading
	closed := make(chan error, 1)
	go func() { closed <- p.Close(context.Background()) }()
	select {
	case <-closed:
		t.Fatal("Close returned while the module file was being written")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}
	<-closed
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) {
		t.Fatalf("module directory left behind after Close: %v", err)
	}
	fresh, _ := NewProcess("gridcraft", hex.EncodeToString(sum[:]), os.Args[0], nil, func() ([]byte, error) { return module, nil }, Limits{})
	_ = fresh.Close(context.Background())
	if err := fresh.Prepare(context.Background()); !errors.Is(err, ErrClosed) || fresh.dir != "" {
		t.Fatalf("prepare after close: %v, dir %q", err, fresh.dir)
	}
}
