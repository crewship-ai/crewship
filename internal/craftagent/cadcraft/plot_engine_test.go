//go:build real_craft_engines

package cadcraft

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// plotEngine is the WASI module CRAFT_CADCRAFT_ENGINE names (engine_test.go).
func plotEngine(t *testing.T) craftengine.Engine {
	t.Helper()
	module, err := os.ReadFile(os.Getenv("CRAFT_CADCRAFT_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := craftengine.NewWASM(craftapps.CAD, module, "", craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestPlotShowsWholeDrawings(t *testing.T) {
	e := plotEngine(t)
	apartment, err := os.ReadFile("../../../public/craft-samples/apartment.dxf")
	if err != nil {
		t.Fatal(err)
	}
	hard := hardDrawing()
	// A frame with its title on the first sheet.
	sheet := strings.Replace(hard, "MYSTERY_ENTITY", "MTEXT", 1)
	sheet = strings.Replace(sheet, groups(0, "ENDSEC", 0, "EOF"), groups(0, "LINE", 100, "AcDbEntity", 67, 1, 410, "Layout1", 8, "0", 100, "AcDbLine", 10, 10, 20, 10, 11, 200, 21, 10)+groups(0, "ENDSEC", 0, "EOF"), 1)
	for name, c := range map[string]struct {
		dxf     string
		pages   int
		missing map[string]int
	}{
		"apartment": {string(apartment), 1, map[string]int{}},
		"hard":      {hard, 1, map[string]int{MissingImage: 1, MissingSolid: 1, MissingOther: 1}},
		"sheet":     {sheet, 2, map[string]int{MissingImage: 1, MissingSolid: 1}},
	} {
		p, err := Plot(t.Context(), e, []byte(c.dxf))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		pages, err := readPlot(t.Context(), p.PDF)
		if err != nil || len(pages) != c.pages || p.Pages != c.pages {
			t.Errorf("%s: %d pages (%d reported), %v", name, len(pages), p.Pages, err)
			continue
		}
		if !pages[0].clip.holds(pages[0].ink) {
			t.Errorf("%s is cut off: %+v", name, pages[0])
		}
		if len(p.Missing) != len(c.missing) {
			t.Errorf("%s: missing %v", name, p.Missing)
		}
		for kind, n := range c.missing {
			if p.Missing[kind] != n {
				t.Errorf("%s: missing %v", name, p.Missing)
			}
		}
	}
}

// The engine shows what it measures and ignores the value a file stores.
func TestPlotShowsTheDimensionsOfTheFile(t *testing.T) {
	e := plotEngine(t)
	hard := hardDrawing()
	p, err := Plot(t.Context(), e, []byte(hard))
	if err != nil {
		t.Fatal(err)
	}
	pages, err := readPlot(t.Context(), p.PDF)
	if err != nil || len(lacking(t.Context(), pages[0].lines, []string{"100", "100", "R15", "30", "90"})) != 0 || p.Unchecked != 0 {
		t.Fatalf("the PDF says %q, %v", pages[0].lines, err)
	}
	apartment, err := os.ReadFile("../../../public/craft-samples/apartment.dxf")
	if err != nil {
		t.Fatal(err)
	}
	change := func(dxf, from, to string) string {
		if !strings.Contains(dxf, from) {
			t.Fatalf("the drawing has no %q", from)
		}
		return strings.Replace(dxf, from, to, 1)
	}
	note := groups(100, "AcDbRadialDimension")
	p, err = Plot(t.Context(), e, []byte(change(hard, groups(42, 15), "")))
	if err != nil || p.Unchecked != 1 {
		t.Errorf("a dimension without a value: %d unchecked, %v", p.Unchecked, err)
	}
	var wrong *DimensionError
	if _, err := Plot(t.Context(), e, []byte(change(hard, groups(42, 15), groups(42, 16)))); !errors.As(err, &wrong) || len(wrong.Dimensions) != 1 || wrong.Dimensions[0] != (WrongDimension{"radius", "16", "KOTY"}) {
		t.Errorf("%+v", wrong)
	}
	for name, c := range map[string]struct {
		dxf  string
		want error
	}{
		"stored length":   {change(hard, groups(42, 100), groups(42, 77.5)), ErrPlotDimension},
		"stored radius":   {change(hard, groups(42, 15), groups(42, 16)), ErrPlotDimension},
		"stored diameter": {change(hard, groups(42, 30), groups(42, 15)), ErrPlotDimension},
		"stored angle":    {change(hard, groups(42, 1.5707963267949), groups(42, 1)), ErrPlotDimension},
		"written by hand": {change(hard, note, groups(1, "R cca 15,5")+note), nil},
		"no text":         {change(hard, note, groups(1, " ")+note), nil},
		// The text its own CAD drew for the first dimension.
		"drawn text": {strings.NewReplacer("\n7000\n", "\n7001\n", "\n7000\r\n", "\n7001\r\n").Replace(string(apartment)), ErrPlotDimension},
	} {
		if _, err := Plot(t.Context(), e, []byte(c.dxf)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPlotTellsABadDrawingFromATimeout(t *testing.T) {
	e := plotEngine(t)
	damaged := groups(0, "SECTION", 2, "ENTITIES", 0, "LINE", 10, "not a number", 0, "ENDSEC")
	for name, dxf := range map[string]string{"text": "not a drawing", "empty": groups(0, "SECTION", 2, "ENTITIES", 0, "ENDSEC", 0, "EOF"), "damaged": damaged} {
		if _, err := Plot(t.Context(), e, []byte(dxf)); !errors.Is(err, ErrPlotSource) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	if _, err := Plot(ctx, e, []byte(hardDrawing())); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
}
