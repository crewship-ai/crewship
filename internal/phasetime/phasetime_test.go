package phasetime

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestSpansMarkConsecutivePhases(t *testing.T) {
	clock := time.Unix(0, 0)
	s := newWithClock(func() time.Time { return clock })
	clock = clock.Add(120 * time.Millisecond)
	s.Mark("create")
	clock = clock.Add(30 * time.Millisecond)
	s.Mark("start")
	clock = clock.Add(5 * time.Millisecond)
	got := s.Attrs()
	want := []any{"create_ms", int64(120), "start_ms", int64(30), "total_ms", int64(155)}
	if len(got) != len(want) {
		t.Fatalf("attrs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("attrs = %v, want %v", got, want)
		}
	}
}

func TestNilSpansIgnoreEverything(t *testing.T) {
	var s *Spans
	s.Mark("x")
	s.Log(slog.Default(), "nothing")
	if s.Attrs() != nil {
		t.Fatal("nil spans must have no attrs")
	}
	if From(With(context.Background(), nil)) != nil {
		t.Fatal("With(nil) must not attach anything")
	}
}

func TestSpansTravelInTheContext(t *testing.T) {
	s := New()
	if From(With(context.Background(), s)) != s {
		t.Fatal("From must return the spans With attached")
	}
	if From(context.Background()) != nil {
		t.Fatal("a bare context carries no spans")
	}
}

func TestSpansLogOneLine(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	s := New()
	s.Mark("probe")
	s.Log(logger, "crew runtime ensure timings", "path", "created")
	line := buf.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "path=created") || !strings.Contains(line, "probe_ms=") || !strings.Contains(line, "total_ms=") {
		t.Fatalf("log line = %q", line)
	}
}
