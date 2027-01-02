package craftengine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// A preview never waits for the places of people, and never takes one.
func TestABackgroundRunHasItsOwnPlace(t *testing.T) {
	p := newTestProcess(t, wasiPrinting("hello\n"), Limits{Concurrency: 1})
	run := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var out bytes.Buffer
		return p.Run(ctx, t.TempDir(), nil, &out, io.Discard)
	}
	p.slots.people <- struct{}{}
	if err := run(Background(t.Context())); err != nil {
		t.Fatalf("a preview waited for a person's run: %v", err)
	}
	<-p.slots.people
	p.slots.background <- struct{}{}
	if err := run(t.Context()); err != nil {
		t.Fatalf("a person's run waited for a preview: %v", err)
	}
	ctx, cancel := context.WithTimeout(Background(t.Context()), 50*time.Millisecond)
	defer cancel()
	if err := p.Run(ctx, t.TempDir(), nil, io.Discard, io.Discard); !errors.Is(err, ErrFailed) {
		t.Fatalf("two previews at once: %v", err)
	}
}

// Workers take turns at one engine, and only there.
func TestTurnsAtOneEngine(t *testing.T) {
	one, other := &stubEngine{sha: strings.Repeat("1", 64)}, &stubEngine{sha: strings.Repeat("2", 64)}
	done, err := Turn(t.Context(), one)
	if err != nil {
		t.Fatal(err)
	}
	if free, err := Turn(t.Context(), other); err != nil {
		t.Fatal(err)
	} else {
		free()
	}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	// The same engine by another value: it is what it runs that counts.
	if _, err := Turn(short, &stubEngine{sha: one.sha}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("two at once: %v", err)
	}
	done()
	done() // ends one turn, not the next one's
	next, err := Turn(t.Context(), one)
	if err != nil {
		t.Fatal(err)
	}
	defer next()
	done()
	short, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := Turn(short, one); err == nil {
		t.Fatal("an ended turn ended another one")
	}
}
