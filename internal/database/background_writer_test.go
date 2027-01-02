package database

import (
	"path/filepath"
	"testing"
	"time"
)

func TestOpenBackgroundWriterIsOneConnectionOnTheSameFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "main.db")
	main, err := Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { main.Close() })
	if _, err := main.Exec(`CREATE TABLE t(v INTEGER)`); err != nil {
		t.Fatal(err)
	}

	writer, err := OpenBackgroundWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	if got := writer.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("max open connections = %d, want 1", got)
	}
	if got := writer.Synchronous(); got != SynchronousFull {
		t.Fatalf("synchronous = %s, want FULL", got)
	}
	if writer.ManagedWAL() {
		t.Fatal("background writer must not turn off autocheckpoint on its own")
	}
	before := handleSnapshot(t, HandleBackground)
	tx, err := writer.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO t(v) VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := main.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("main handle sees %d rows, %v", n, err)
	}
	if after := handleSnapshot(t, HandleBackground); after.WriteHeld.Count < before.WriteHeld.Count+1 {
		t.Fatalf("write not recorded under %q", HandleBackground)
	}

	if _, err := OpenBackgroundWriter("  "); err == nil {
		t.Fatal("empty path accepted")
	}
}

func handleSnapshot(t *testing.T, name string) HandleSnapshot {
	t.Helper()
	for _, h := range HandleMetrics() {
		if h.Handle == name {
			return h
		}
	}
	t.Fatalf("no handle metrics for %q", name)
	return HandleSnapshot{}
}

func TestDurationHistogramUsesDatabaseBuckets(t *testing.T) {
	var h DurationHistogram
	h.Observe(2 * time.Millisecond)
	h.Observe(time.Minute)
	s := h.Snapshot()
	if s.Count != 2 || s.Cumulative[0] != 0 || s.Cumulative[1] != 1 || s.Cumulative[len(s.Cumulative)-1] != 1 {
		t.Fatalf("snapshot %+v", s)
	}
}
