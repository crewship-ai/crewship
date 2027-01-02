//go:build linux || darwin

package runoutput

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const trimTestLimit = terminalReserve + chunkBytes*8

func trimLine(i int) string { return fmt.Sprintf("line %05d %s", i, strings.Repeat("x", 90)) }

// writeTrimLines writes lines [from, to) in chunks that do not end with a line.
func writeTrimLines(t *testing.T, s *Store, stream string, from, to int) {
	t.Helper()
	var b bytes.Buffer
	for i := from; i < to; i++ {
		b.WriteString(trimLine(i) + "\n")
	}
	for data := b.Bytes(); len(data) > 0; {
		n := min(len(data), 1237)
		if _, err := s.Write(stream, data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
}

// checkTrimLines wants whole lines in order, each once, a note wherever some are
// missing, and the newest line.
func checkTrimLines(t *testing.T, lines []Line, newest int) (notes int) {
	t.Helper()
	next, missing := 0, false
	for _, line := range lines {
		if string(line.Data) == droppedNote {
			notes++
			missing = true
			continue
		}
		if line.Stream != "stdout" {
			continue
		}
		var i int
		if _, err := fmt.Sscanf(string(line.Data), "line %d", &i); err != nil || string(line.Data) != trimLine(i) {
			t.Fatalf("a torn line: %q", line.Data)
		}
		if i < next || i > next && !missing {
			t.Fatalf("line %d after %d, note=%v", i, next-1, missing)
		}
		next, missing = i+1, false
	}
	if next != newest+1 {
		t.Fatalf("the last line is %d, want %d", next-1, newest)
	}
	return notes
}

func trimTestStore(t *testing.T) (string, *Store) {
	t.Helper()
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	s, err := Create(filepath.Join(input.Directory, "output"), trimTestLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return input.Directory, s
}

func TestLongOutputKeepsItsNewestLines(t *testing.T) {
	dir, s := trimTestStore(t)
	writeTrimLines(t, s, "stdout", 0, 6000)
	// A stream that wrote nothing near the cut loses nothing of its next line.
	if err := s.Finish(0, "exited"); err != nil {
		t.Fatal(err)
	}
	var lines []Line
	snapshot, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error { lines = append(lines, l); return nil }, func(Snapshot) error { return nil })
	if err != nil || !snapshot.Complete || snapshot.Result.Reason != "exited" {
		t.Fatalf("%+v %v", snapshot, err)
	}
	if notes := checkTrimLines(t, lines, 5999); notes != 1 {
		t.Errorf("%d notes of missing output, want 1", notes)
	}
	kept := len(lines) * len(trimLine(0))
	if kept < trimTestLimit/4 || kept > trimTestLimit {
		t.Errorf("kept %d bytes of a limit of %d", kept, trimTestLimit)
	}
	// Nothing is delivered twice, and an old finished run is still collected.
	if _, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error { return fmt.Errorf("again: %q", l.Data) }, func(Snapshot) error { return fmt.Errorf("end again") }); err != nil {
		t.Fatal(err)
	}
	if done, err := CollectHost(t.Context(), dir, time.Now().Add(time.Hour)); err != nil || !done {
		t.Fatalf("collected=%v %v", done, err)
	}
}

// The history is read while the agent writes, and again by a new server.
func TestLongOutputReadWhileItIsTrimmed(t *testing.T) {
	for _, every := range []int{50, 700, 2500} {
		t.Run(fmt.Sprint(every), func(t *testing.T) {
			dir, s := trimTestStore(t)
			var lines []Line
			replay := func() {
				t.Helper()
				if _, err := ReplayHostBatches(t.Context(), dir, 1<<20, 7, func(l []Line) error { lines = append(lines, l...); return nil }, func(Snapshot) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			for from := 0; from < 7500; from += every {
				writeTrimLines(t, s, "stdout", from, min(from+every, 7500))
				replay()
			}
			if err := s.Finish(0, "exited"); err != nil {
				t.Fatal(err)
			}
			replay()
			notes := checkTrimLines(t, lines, 7499)
			if every == 50 && notes != 0 {
				t.Errorf("a reader that kept up was told %d times that output is missing", notes)
			}
			if every == 2500 && notes == 0 {
				t.Error("a reader that fell behind was not told that output is missing")
			}
		})
	}
}

func TestLiveReaderFollowsATrimmedLog(t *testing.T) {
	dir, s := trimTestStore(t)
	writeTrimLines(t, s, "stdout", 0, 3000)
	var lines []Line
	decoder, err := NewLineDecoder(1<<20, func(l Line) error { lines = append(lines, l); return nil })
	if err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { read <- Follow(t.Context(), filepath.Join(dir, "output"), 0, decoder.Push) }()
	for from := 3000; from < 9000; from += 100 {
		writeTrimLines(t, s, "stdout", from, from+100)
	}
	if err := s.Finish(0, "exited"); err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	checkTrimLines(t, lines, 8999)
}

// The result of an agent is one line of stdout. A flood on stderr before it must
// not take it along.
func TestTrimmedFloodLeavesTheOtherStreamWhole(t *testing.T) {
	dir, s := trimTestStore(t)
	writeTrimLines(t, s, "stdout", 0, 1)
	writeTrimLines(t, s, "stderr", 0, 5000)
	writeTrimLines(t, s, "stdout", 1, 2)
	if err := s.Finish(0, "exited"); err != nil {
		t.Fatal(err)
	}
	var out []string
	if _, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error {
		if l.Stream == "stdout" {
			out = append(out, string(l.Data))
		}
		return nil
	}, func(Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0] != trimLine(1) {
		t.Fatalf("stdout=%q", out)
	}
}

func TestDamagedCutIsRefused(t *testing.T) {
	dir, s := trimTestStore(t)
	writeTrimLines(t, s, "stdout", 0, 3000)
	logs, _ := filepath.Glob(filepath.Join(dir, "output", "events-*.jsonl"))
	if len(logs) != 1 {
		t.Fatalf("logs=%v", logs)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"kind":"dropped"`), []byte(`"kind":"skipped"`), 1)
	if err := os.WriteFile(logs[0], data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), filepath.Join(dir, "output")); err == nil {
		t.Fatal("a log without its cut was read")
	}
}

// A crash in the middle of trimming leaves the log as it was before: the new
// file counts only once the checkpoint names it.
func TestCrashWhileTrimmingLosesNothing(t *testing.T) {
	for name, prepare := range map[string]func(output string) error{
		"before the checkpoint": func(o string) error { return os.Mkdir(filepath.Join(o, "checkpoint.tmp"), 0700) },
		"the new file is present": func(o string) error {
			return os.WriteFile(filepath.Join(o, "events-1.jsonl"), []byte("half a li"), 0600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, s := trimTestStore(t)
			output := filepath.Join(dir, "output")
			writeTrimLines(t, s, "stdout", 0, 500)
			if s.checkpoint.File != 0 {
				t.Fatal("the log was trimmed too early for this test")
			}
			if err := prepare(output); err != nil {
				t.Fatal(err)
			}
			if err := s.trimLocked(chunkBytes); err == nil {
				t.Fatal("the crash was not simulated")
			}
			var lines []Line
			if _, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error { lines = append(lines, l); return nil }, func(Snapshot) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if notes := checkTrimLines(t, lines, 499); notes != 0 {
				t.Fatalf("%d notes of missing output", notes)
			}
		})
	}
}

// A crash after the checkpoint moved leaves the old file behind. It is ignored,
// and goes with the rest.
func TestCrashBeforeTheOldLogIsRemoved(t *testing.T) {
	dir, s := trimTestStore(t)
	output := filepath.Join(dir, "output")
	writeTrimLines(t, s, "stdout", 0, 400)
	old, err := os.ReadFile(filepath.Join(output, eventsFile(0)))
	if err != nil {
		t.Fatal(err)
	}
	writeTrimLines(t, s, "stdout", 400, 3000)
	if err := os.WriteFile(filepath.Join(output, eventsFile(0)), old, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(0, "exited"); err != nil {
		t.Fatal(err)
	}
	var lines []Line
	if _, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error { lines = append(lines, l); return nil }, func(Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
	checkTrimLines(t, lines, 2999)
	if done, err := CollectHost(t.Context(), dir, time.Now().Add(time.Hour)); err != nil || !done {
		t.Fatalf("collected=%v %v", done, err)
	}
}
