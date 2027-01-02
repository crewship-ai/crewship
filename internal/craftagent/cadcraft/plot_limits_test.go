package cadcraft

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// expiring is a context whose time is up after it was looked at a few times.
type expiring struct {
	context.Context
	looks int
}

func (e *expiring) Err() error {
	if e.looks--; e.looks < 0 {
		return context.DeadlineExceeded
	}
	return nil
}

func entities(body string) []byte {
	return []byte("0\nSECTION\n2\nENTITIES\n" + body + "0\nENDSEC\n0\nEOF\n")
}

func TestTallyDXFReadsALongTextOnce(t *testing.T) {
	const parts = 20_000
	dxf := entities("0\nMTEXT\n" + strings.Repeat("3\nabcd\n", parts))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	has, err := tallyDXF(t.Context(), dxf)
	runtime.ReadMemStats(&after)
	if err != nil || has.texts != 1 {
		t.Fatalf("%+v, %v", has, err)
	}
	// Joined part by part it takes 800 MB.
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("%d bytes for %d of drawing", used, len(dxf))
	}
}

// A drawing past a limit is refused as too large, which its author is told. It
// is never compared or shown in part.
func TestPlotRefusesTextsPastTheLimits(t *testing.T) {
	long := entities("0\nMTEXT\n" + strings.Repeat("3\n"+strings.Repeat("a", 250)+"\n", maxPlotText/250+1))
	many := strings.Repeat("0\nTEXT\n1\n"+strings.Repeat("7", 1000)+"\n", 1000)
	shared := []byte("0\nSECTION\n2\nBLOCKS\n0\nBLOCK\n2\n*D1\n" + many + "0\nENDBLK\n0\nENDSEC\n" +
		string(entities(strings.Repeat("0\nDIMENSION\n2\n*D1\n", 50))))
	for name, dxf := range map[string][]byte{"one text": long, "one block in many dimensions": shared} {
		if _, err := Plot(t.Context(), nil, dxf); !errors.Is(err, ErrPlotTooLarge) || errors.Is(err, ErrPlotSource) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The data of a 3D body is not a text: such a drawing is plotted without it.
func TestTallyDXFTakesALargeBody(t *testing.T) {
	has, err := tallyDXF(t.Context(), entities("0\n3DSOLID\n"+strings.Repeat("1\n"+strings.Repeat("a", 250)+"\n", maxPlotText/100)))
	if err != nil || has.missing[MissingSolid] != 1 {
		t.Errorf("%+v, %v", has, err)
	}
}

// Blank lines at the end are looked at once, not after every group.
func TestTallyDXFPassesABlankEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dxf := append(entities(strings.Repeat("0\nLINE\n", 200_000)), strings.Repeat("\n", 16<<20)...)
	if _, err := tallyDXF(ctx, dxf); err != nil {
		t.Error(err)
	}
}

func TestPlotStopsWhenItsTimeIsUp(t *testing.T) {
	lines, wanted := make([]string, 100), make([]string, 100)
	for i := range wanted {
		lines[i], wanted[i] = "x", fmt.Sprint(i)
	}
	for name, work := range map[string]func(context.Context) error{
		"reading the drawing": func(ctx context.Context) error {
			_, err := tallyDXF(ctx, entities(strings.Repeat("0\nLINE\n", 5*checkEvery)))
			return err
		},
		"its dimensions": func(ctx context.Context) error {
			_, _, _, err := tally{dimensioned: make([]dimension, 100)}.expected(ctx)
			return err
		},
		"reading the PDF": func(ctx context.Context) error {
			_, err := readPlot(ctx, plottedPDF(t, plotClip+strings.Repeat(" 20 20 m 180 80 l S", checkEvery)+" Q"))
			return err
		},
		"comparing": func(ctx context.Context) error {
			if n := len(lacking(ctx, lines, wanted)); n > 3 {
				return fmt.Errorf("%d texts were compared", n)
			}
			return ctx.Err()
		},
	} {
		if err := work(&expiring{t.Context(), 3}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Plot(&expiring{t.Context(), 2}, nil, entities(strings.Repeat("0\nLINE\n", 5*checkEvery))); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPlotSource) {
		t.Errorf("the drawing is blamed for the time: %v", err)
	}
}
