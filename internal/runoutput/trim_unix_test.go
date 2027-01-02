//go:build linux || darwin

package runoutput

import (
	"bytes"
	"encoding/json"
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
		if string(line.Data) == tornNote {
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
	if kept < trimTestLimit/6 || kept > trimTestLimit {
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

// A crash while the new file is written leaves a part of it. Nobody reads that.
func TestHalfWrittenCutIsIgnored(t *testing.T) {
	dir, s := trimTestStore(t)
	writeTrimLines(t, s, "stdout", 0, 400)
	if err := os.WriteFile(filepath.Join(dir, "output", eventsFile(1)), []byte("half a li"), 0600); err != nil {
		t.Fatal(err)
	}
	h := history{}
	h.replay(t, dir, 1)
	if notes := checkTrimLines(t, h.lines, 399); notes != 0 {
		t.Fatalf("%d notes of missing output", notes)
	}
	if done, err := CollectHost(t.Context(), dir, time.Now().Add(time.Hour)); err != nil || done {
		t.Fatalf("collected=%v %v", done, err)
	}
}

// A crash in the middle of trimming leaves the log as it was before: the new
// file counts only once the checkpoint names it.
func TestCrashWhileTrimmingLosesNothing(t *testing.T) {
	for name, prepare := range map[string]func(output string) error{
		"before the checkpoint": func(o string) error { return os.Mkdir(filepath.Join(o, "checkpoint.tmp"), 0700) },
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

// history keeps lines as the journal does: a key that comes again must bring the
// same content, and counts once.
type history struct {
	seen  map[lineKey]string
	lines []Line
}

func (h *history) add(lines []Line) error {
	if h.seen == nil {
		h.seen = map[lineKey]string{}
	}
	for _, l := range lines {
		content := l.Stream + ":" + string(l.Data)
		if old, ok := h.seen[l.key()]; ok {
			if old != content {
				return fmt.Errorf("line %v was %q and now is %q", l.key(), old, content)
			}
			continue
		}
		h.seen[l.key()] = content
		h.lines = append(h.lines, l)
	}
	return nil
}

func (h *history) replay(t *testing.T, dir string, batch int) {
	t.Helper()
	if _, err := ReplayHostBatches(t.Context(), dir, 1<<20, batch, h.add, func(Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func (h *history) data() (all []string) {
	for _, l := range h.lines {
		all = append(all, l.Stream+":"+string(l.Data))
	}
	return all
}

func write(t *testing.T, s *Store, stream, data string) {
	t.Helper()
	if _, err := s.Write(stream, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

// cutAll drops everything that is written so far.
func cutAll(t *testing.T, s *Store) {
	t.Helper()
	if err := s.trimLocked(s.limit); err != nil {
		t.Fatal(err)
	}
}

func equalLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The lines after one that began in dropped output keep their numbers. With
// others, a reader that has the first would take the next for known.
func TestLinesAfterATornOneKeepTheirNumbers(t *testing.T) {
	for _, known := range []bool{true, false} {
		t.Run(fmt.Sprintf("known=%v", known), func(t *testing.T) {
			dir, s := trimTestStore(t)
			write(t, s, "stdout", "the ")
			var acknowledged []string
			if known {
				write(t, s, "stdout", "end\nA\nB\n")
				stop := fmt.Errorf("stopped")
				h := history{}
				if _, err := ReplayHost(t.Context(), dir, 1<<20, func(l Line) error {
					if len(h.lines) == 1 {
						return stop
					}
					return h.add([]Line{l})
				}, func(Snapshot) error { return nil }); err == nil {
					t.Fatal("the reader was not stopped after its first line")
				}
				acknowledged = h.data()
				equalLines(t, acknowledged, "stdout:the end")
			}
			// Cut between the two parts of the line.
			if known {
				cutAfter(t, s, 2)
			} else {
				cutAll(t, s)
				write(t, s, "stdout", "end\nA\nB\n")
			}
			h := history{}
			h.replay(t, dir, 1)
			if known {
				equalLines(t, h.data(), "stdout:A", "stdout:B")
			} else {
				equalLines(t, h.data(), "stderr:"+tornNote, "stdout:A", "stdout:B")
			}
			if h.lines[len(h.lines)-1].Index != 2 {
				t.Errorf("B has index %d", h.lines[len(h.lines)-1].Index)
			}
			h.replay(t, dir, 1)
			if err := s.Finish(0, "exited"); err != nil {
				t.Fatal(err)
			}
			h.replay(t, dir, 1)
		})
	}
}

// cutAfter drops the records up to sequence.
func cutAfter(t *testing.T, s *Store, sequence uint64) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, eventsFile(s.checkpoint.File)))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(data, []byte{'\n'})
	kept := int64(len(bytes.Join(lines[sequence:], nil)))
	if err := s.trimLocked(s.limit/3 - cutHeadBytes - kept); err != nil {
		t.Fatal(err)
	}
	_, _, err = ReadCommitted(s.dir, 0, func(r Record) error {
		if r.Kind == droppedKind && r.Sequence != sequence {
			return fmt.Errorf("cut after %d, want %d", r.Sequence, sequence)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A reader that has everything before the cut is not told that output is missing.
func TestNoNoteWhenNothingIsMissing(t *testing.T) {
	dir, s := trimTestStore(t)
	write(t, s, "stdout", "one\ntwo\n")
	write(t, s, "stderr", "three\n")
	h := history{}
	h.replay(t, dir, 1)
	cutAll(t, s)
	write(t, s, "stdout", "four\n")
	h.replay(t, dir, 1)
	cutAll(t, s)
	cutAll(t, s)
	write(t, s, "stdout", "five\n")
	h.replay(t, dir, 1)
	equalLines(t, h.data(), "stdout:one", "stdout:two", "stderr:three", "stdout:four", "stdout:five")
	// A new reader lacks it.
	var fresh []string
	decoder, err := NewLineDecoder(1<<20, func(l Line) error { fresh = append(fresh, l.Stream+":"+string(l.Data)); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadCommitted(filepath.Join(dir, "output"), 0, decoder.Push); err != nil {
		t.Fatal(err)
	}
	equalLines(t, fresh, "stderr:"+droppedNote, "stdout:five")
}

// A line that is unfinished at the cut is missing later, also for a reader that
// meanwhile has lines of the other stream from after the cut.
func TestALineAcrossTheCutIsReportedMissing(t *testing.T) {
	for name, end := range map[string]string{"ended by a newline": "rest\n", "ended by the run": "rest"} {
		t.Run(name, func(t *testing.T) {
			dir, s := trimTestStore(t)
			h := history{}
			write(t, s, "stdout", "whole\n")
			write(t, s, "stdout", "begins ")
			h.replay(t, dir, 1)
			cutAll(t, s)
			write(t, s, "stderr", "other\n")
			h.replay(t, dir, 1)
			write(t, s, "stdout", end)
			h.replay(t, dir, 1)
			if err := s.Finish(0, "exited"); err != nil {
				t.Fatal(err)
			}
			h.replay(t, dir, 1)
			h.replay(t, dir, 1)
			equalLines(t, h.data(), "stdout:whole", "stderr:other", "stderr:"+tornNote)
		})
	}
}

// The server falls between writing a batch to the history and its confirmation,
// and the log is cut before the next server reads it.
func TestCrashBetweenHistoryAndConfirmation(t *testing.T) {
	for _, batch := range []int{1, 7, 200} {
		for _, grow := range []int{1, 300, 900, 4000} {
			t.Run(fmt.Sprintf("batch=%d grow=%d", batch, grow), func(t *testing.T) {
				dir, s := trimTestStore(t)
				h := history{}
				to := 0
				for round := 0; round < 6; round++ {
					writeTrimLines(t, s, "stdout", to, to+grow)
					to += grow
					calls := 0
					_, err := ReplayHostBatches(t.Context(), dir, 1<<20, batch, func(l []Line) error {
						if err := h.add(l); err != nil {
							t.Fatal(err)
						}
						if calls++; calls == 2 || grow < batch {
							return fmt.Errorf("crash")
						}
						return nil
					}, func(Snapshot) error { return nil })
					if err == nil && grow > 2*batch {
						t.Fatal("the crash was not simulated")
					}
				}
				if err := s.Finish(0, "exited"); err != nil {
					t.Fatal(err)
				}
				h.replay(t, dir, batch)
				checkTrimLines(t, h.lines, to-1)
			})
		}
	}
}

// Both files together stay within what the run has reserved, in the moment of the
// exchange and with the end of the run.
func TestTrimmingStaysWithinTheReservation(t *testing.T) {
	size := func(t *testing.T, dir string) (total int64) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				t.Fatal(err)
			}
			total += info.Size()
		}
		return total
	}
	for _, limit := range []int64{terminalReserve + chunkBytes*2, trimTestLimit, trimTestLimit * 3} {
		for _, chunk := range []int{1, 100, chunkBytes} {
			t.Run(fmt.Sprintf("limit=%d chunk=%d", limit, chunk), func(t *testing.T) {
				input := hostFixtureInput(t)
				createHostFixtureDir(t, input)
				output := filepath.Join(input.Directory, "output")
				s, err := Create(output, limit)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				cuts := 0
				s.switched = func() {
					cuts++
					if got := size(t, output); got > limit {
						t.Errorf("both files take %d bytes of %d", got, limit)
					}
				}
				data := strings.Repeat("x", chunk-1) + "\n"
				for cuts < 3 {
					write(t, s, "stdout", data)
				}
				// Fill it up to just before the next cut, the worst moment to end.
				for before := cuts; cuts == before; {
					next, _ := json.Marshal(Record{Sequence: s.checkpoint.Sequence + 1, Kind: "output", Stream: "stdout", Data: []byte(data)})
					if s.checkpoint.Bytes+int64(len(next))+1 > limit/3*2 {
						break
					}
					write(t, s, "stdout", data)
				}
				if err := s.Finish(255, strings.Repeat("r", 512)); err != nil {
					t.Fatal(err)
				}
				if got := size(t, output); got > limit {
					t.Errorf("with its end the run takes %d bytes of %d", got, limit)
				}
			})
		}
	}
}

// An old log that cannot be removed does not end the run, and goes with a later
// cut.
func TestOldLogThatStaysDoesNotEndTheRun(t *testing.T) {
	dir, s := trimTestStore(t)
	output := filepath.Join(dir, "output")
	stuck := filepath.Join(output, eventsFile(0))
	s.switched = func() {
		s.switched = nil
		// A directory that is not empty cannot be removed like a file.
		if err := os.Remove(stuck); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(filepath.Join(stuck, "x"), 0700); err != nil {
			t.Error(err)
		}
	}
	writeTrimLines(t, s, "stdout", 0, 3000)
	if s.checkpoint.File < 2 {
		t.Fatalf("the log was cut %d times only", s.checkpoint.File)
	}
	if _, err := os.Stat(stuck); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(stuck, "x")); err != nil {
		t.Fatal(err)
	}
	writeTrimLines(t, s, "stdout", 3000, 6000)
	logs, _ := filepath.Glob(filepath.Join(output, "events*"))
	if len(logs) != 1 || filepath.Base(logs[0]) != eventsFile(s.checkpoint.File) {
		t.Fatalf("logs=%v", logs)
	}
	if err := s.Finish(0, "exited"); err != nil {
		t.Fatal(err)
	}
	h := history{}
	h.replay(t, dir, 50)
	checkTrimLines(t, h.lines, 5999)
}

// The run ends with an unfinished line of one stream and a torn one of the other.
// The note comes before the line also when a batch ends between them.
func TestTornLineAtTheEndKeepsItsNote(t *testing.T) {
	for torn, whole := range map[string]string{"stderr": "stdout", "stdout": "stderr"} {
		t.Run(torn, func(t *testing.T) {
			dir, s := trimTestStore(t)
			write(t, s, torn, "begins ")
			cutAll(t, s)
			write(t, s, torn, "rest")
			write(t, s, whole, "last words")
			if err := s.Finish(0, "exited"); err != nil {
				t.Fatal(err)
			}
			h := history{}
			h.replay(t, dir, 1)
			h.replay(t, dir, 1)
			equalLines(t, h.data(), "stderr:"+tornNote, whole+":last words")
			want := uint32(0)
			if torn == "stdout" {
				want = 1 // after the number of the torn line
			}
			if got := h.lines[1].Index; got != want {
				t.Errorf("the last line has index %d, want %d", got, want)
			}
		})
	}
}
