package logcollector

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeRawLog(t *testing.T, raw string) *Reader {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "crews", "crew-1", "agents", "agent-1", "current.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	return NewReader(dir)
}

func logLine(t *testing.T, e LogEntry) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func contents(entries []LogEntry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Content)
	}
	return out
}

func TestTailReturnsTheNewestLinesInOrder(t *testing.T) {
	var raw strings.Builder
	for i := 1; i <= 1000; i++ {
		raw.WriteString(logLine(t, LogEntry{Event: "text", Content: fmt.Sprintf("line %d", i)}))
	}
	r := writeRawLog(t, raw.String())
	got, err := r.ReadAgentLogsTail("crew-1", "agent-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"line 998", "line 999", "line 1000"}; !reflect.DeepEqual(contents(got), want) {
		t.Fatalf("tail = %q, want %q", contents(got), want)
	}
	all, err := r.ReadAgentLogsTail("crew-1", "agent-1", 0)
	if err != nil || len(all) != 1000 {
		t.Fatalf("limit 0 = %d entries, %v; want all 1000", len(all), err)
	}
}

// Whatever the log holds, the tail is the end of what a full read returns:
// lines of every length around the block size, blank and damaged lines, lines
// over the limit, and a last line that is still being written.
func TestTailMatchesTheEndOfAFullRead(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 60; round++ {
		var raw strings.Builder
		for i := 0; i < 40; i++ {
			switch rng.Intn(12) {
			case 0:
				raw.WriteString("\n")
			case 1:
				raw.WriteString("{damaged\n")
			case 2:
				raw.WriteString(logLine(t, LogEntry{Content: strings.Repeat("č", tailBlock/2-rng.Intn(60))}))
			case 3:
				if round%10 == 0 {
					raw.WriteString(logLine(t, LogEntry{Content: strings.Repeat("x", maxLogLine+rng.Intn(9))}))
				}
			default:
				raw.WriteString(logLine(t, LogEntry{Content: fmt.Sprintf("%d-%s", i, strings.Repeat("y", rng.Intn(3000)))}))
			}
		}
		if round%3 == 0 {
			raw.WriteString(`{"content":"half writ`)
		}
		r := writeRawLog(t, raw.String())
		all, err := r.ReadAgentLogs("crew-1", "agent-1", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{1, 2, 7, len(all), len(all) + 5} {
			if limit == 0 {
				continue
			}
			got, err := r.ReadAgentLogsTail("crew-1", "agent-1", limit)
			if err != nil {
				t.Fatal(err)
			}
			if want := all[max(0, len(all)-limit):]; !reflect.DeepEqual(contents(got), contents(want)) {
				t.Fatalf("round %d limit %d: tail differs from the end of a full read", round, limit)
			}
		}
	}
}

type countingReaderAt struct {
	io.ReaderAt
	read    int64
	largest int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.read += int64(len(p))
	c.largest = max(c.largest, len(p))
	return c.ReaderAt.ReadAt(p, off)
}

func TestTailDoesNotReadTheWholeLog(t *testing.T) {
	line := logLine(t, LogEntry{Content: strings.Repeat("z", 200)})
	raw := strings.Repeat(line, (32<<20)/len(line))
	c := &countingReaderAt{ReaderAt: strings.NewReader(raw)}
	got, err := tailJSONL(c, int64(len(raw)), 100)
	if err != nil || len(got) != 100 {
		t.Fatalf("tail = %d entries, %v; want 100", len(got), err)
	}
	if c.read > 4*tailBlock {
		t.Errorf("read %d of %d bytes for 100 short lines", c.read, len(raw))
	}

	// One huge line is looked through, but never held in memory.
	huge := logLine(t, LogEntry{Content: strings.Repeat("z", 32<<20)}) + line
	c = &countingReaderAt{ReaderAt: strings.NewReader(huge)}
	got, err = tailJSONL(c, int64(len(huge)), 100)
	if err != nil || len(got) != 2 {
		t.Fatalf("tail = %d entries, %v; want 2", len(got), err)
	}
	if c.largest > tailBlock {
		t.Errorf("one read took %d bytes", c.largest)
	}
}

func TestALongLineIsShortenedAndHidesNoOther(t *testing.T) {
	long := LogEntry{Level: "info", Agent: "agent-1", Event: "tool_result", Content: strings.Repeat("a\"č", 1<<20), Tool: "bash"}
	r := writeRawLog(t, logLine(t, LogEntry{Content: "before"})+logLine(t, long)+logLine(t, LogEntry{Content: "after"}))
	for name, read := range map[string]func() ([]LogEntry, error){
		"from the end":       func() ([]LogEntry, error) { return r.ReadAgentLogsTail("crew-1", "agent-1", 10) },
		"from the beginning": func() ([]LogEntry, error) { return r.ReadAgentLogs("crew-1", "agent-1", 0, 10) },
	} {
		got, err := read()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != 3 || got[0].Content != "before" || got[2].Content != "after" {
			t.Fatalf("%s: %d entries, want the long line between its neighbours", name, len(got))
		}
		e := got[1]
		if e.Event != "tool_result" || e.Level != "info" || e.Agent != "agent-1" {
			t.Errorf("%s: lost the fields before the content: %+v", name, LogEntry{Level: e.Level, Agent: e.Agent, Event: e.Event})
		}
		if !strings.HasPrefix(e.Content, `a"ča"č`) || !strings.Contains(e.Content, "[log line shortened: ") {
			t.Errorf("%s: content starts %.20q and ends %q", name, e.Content, e.Content[max(0, len(e.Content)-60):])
		}
		if len(e.Content) > shortenedLogLine+100 {
			t.Errorf("%s: %d bytes kept", name, len(e.Content))
		}
	}
}

// A cut can fall anywhere, also inside an escape or a character.
func TestShortenedEntryAtEveryCut(t *testing.T) {
	content := "a\"\\č\u2028€😀\x01b"
	line := strings.TrimSuffix(logLine(t, LogEntry{Event: "text", Content: content, Metadata: map[string]any{"k": "v"}}), "\n")
	start := strings.Index(line, `"content":"`) + len(`"content":"`)
	for cut := start; cut < len(line); cut++ {
		e, ok := shortenedEntry([]byte(line[:cut]))
		if !ok || e.Event != "text" {
			t.Fatalf("cut %d: entry lost", cut)
		}
		if !utf8.ValidString(e.Content) || !strings.HasPrefix(content, e.Content) {
			t.Errorf("cut %d: content %q is not a beginning of %q", cut, e.Content, content)
		}
	}
}
