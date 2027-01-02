package cadcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// plan is a DXF as CADCraft writes one: its extents (none when nothing is
// drawn), one model view and the entities.
func plan(ext []float64, x, y, height float64, entities string) string {
	var s strings.Builder
	s.WriteString("  0\nSECTION\n  2\nHEADER\n")
	if ext != nil {
		fmt.Fprintf(&s, "  9\n$EXTMIN\n 10\n%v\n 20\n%v\n 30\n0.0\n  9\n$EXTMAX\n 10\n%v\n 20\n%v\n 30\n0.0\n", ext[0], ext[1], ext[2], ext[3])
	}
	fmt.Fprintf(&s, "  9\n$VIEWCTR\n 10\n%v\n 20\n%v\n  9\n$VIEWSIZE\n 40\n%v\n  0\nENDSEC\n", x, y, height)
	fmt.Fprintf(&s, "  0\nSECTION\n  2\nTABLES\n  0\nTABLE\n  2\nVPORT\n  0\nVPORT\n  5\nA\n  2\n*Active\n 12\n%v\n 22\n%v\n 17\n0.0\n 27\n0.0\n 40\n%v\n 41\n1.6\n 51\n0.0\n  0\nENDTAB\n  0\nENDSEC\n", x, y, height)
	s.WriteString("  0\nSECTION\n  2\nENTITIES\n" + entities + "  0\nENDSEC\n  0\nEOF\n")
	return s.String()
}

const plate = "  0\nLINE\n  5\n1F\n 10\n0.0\n 20\n0.0\n 11\n100.0\n 21\n50.0\n"

func TestASavedDrawingOpensOnWhatWasDrawn(t *testing.T) {
	sheet := []float64{0, 0, 100, 50}
	for name, c := range map[string]struct {
		before, after string
		moved         bool
	}{
		"the first shapes of an empty drawing": {plan(nil, 7925, 3400, 10890, ""), plan(sheet, 7925, 3400, 10890, plate), true},
		"a drawing already saved out of view":  {plan(sheet, 7925, 3400, 500, plate), plan(sheet, 7925, 3400, 500, plate), true},
		"a speck in a huge view":               {plan(sheet, 0, 0, 10890, plate), plan(sheet, 0, 0, 10890, plate), true},
		"a drawing that grew out of its view":  {plan(sheet, 50, 25, 100, plate), plan([]float64{0, 0, 4000, 50}, 50, 25, 100, plate), true},
		"a drawing still seen whole":           {plan(sheet, 50, 25, 100, plate), plan([]float64{0, 0, 110, 60}, 50, 25, 100, plate), false},
		"a detail someone left it at":          {plan(sheet, 10, 10, 5, plate), plan([]float64{0, 0, 200, 50}, 10, 10, 5, plate), false},
		"nothing drawn":                        {plan(nil, 7925, 3400, 10890, ""), plan(nil, 7925, 3400, 10890, ""), false},
	} {
		got := string(fitView([]byte(c.before), []byte(c.after)))
		if !c.moved {
			if got != c.after {
				t.Errorf("%s: the view moved", name)
			}
			continue
		}
		if _, shown := OpensOnDrawing([]byte(got)); !shown {
			t.Errorf("%s: does not open on the drawing", name)
		}
		// Header and record agree, and nothing but the view's numbers changed.
		was, is := strings.Split(c.after, "\n"), strings.Split(got, "\n")
		changed := 0
		for i := range is {
			if was[i] != is[i] {
				changed++
			}
		}
		if len(was) != len(is) || changed == 0 || changed > 6 {
			t.Errorf("%s: %d of %d lines changed", name, changed, len(is))
		}
	}
}

func TestAnArrangedViewIsLeftAlone(t *testing.T) {
	before, after := plan(nil, 7925, 3400, 10890, ""), plan([]float64{0, 0, 100, 50}, 7925, 3400, 10890, plate)
	record := after[strings.Index(after, "  0\nVPORT\n"):strings.Index(after, "  0\nENDTAB\n")]
	for name, dxf := range map[string]string{
		"tiled":   strings.Replace(after, record, record+record, 1),
		"turned":  strings.Replace(after, " 51\n0.0", " 51\n30.0", 1),
		"no view": strings.Replace(after, record, "", 1),
		"not DXF": "x",
	} {
		if got := fitView([]byte(before), []byte(dxf)); string(got) != dxf {
			t.Errorf("%s: changed", name)
		}
	}
	crlf := strings.ReplaceAll(after, "\n", "\r\n")
	got := fitView([]byte(before), []byte(crlf))
	if _, shown := OpensOnDrawing(got); !shown || bytes.Count(got, []byte("\r\n")) != bytes.Count(got, []byte("\n")) {
		t.Error("a file with CRLF lines is not kept as one")
	}
}

// A view of the apartment is someone's own: an edit keeps it.
func TestAnEditKeepsTheDrawingsView(t *testing.T) {
	saved := fixture(t, "stretch-door.dxf")
	if !bytes.Equal(fitView(saved, saved), saved) {
		t.Fatal("the view moved")
	}
}

// drawer stands in for the engine: it answers a run that saves with before,
// or with after when the run has a command of its own.
type drawer struct{ before, after string }

func (*drawer) Application() string { return craftapps.CAD }
func (*drawer) Runtime() string     { return craftengine.RuntimeWASM }
func (*drawer) SHA256() string      { return strings.Repeat("c", 64) }
func (*drawer) Root(string) string  { return craftengine.GuestRoot }
func (d *drawer) Run(_ context.Context, _ string, args []string, stdout, _ io.Writer) error {
	if args[0] == "commands" {
		_, err := io.WriteString(stdout, `[{"id":"line","params":"{points}"}]`)
		return err
	}
	saved := d.before
	if strings.Contains(strings.Join(args, "\n"), "\nline {") {
		saved = d.after
	}
	_, err := fmt.Fprintf(stdout, "{}\n{\"skipped\":{\"count\":0}}\n")
	if err == nil && saved == d.after {
		_, err = fmt.Fprintln(stdout, "{}")
	}
	if err == nil {
		err = json.NewEncoder(stdout).Encode(map[string]any{"data": base64.StdEncoding.EncodeToString([]byte(saved)), "bytes": len(saved)})
	}
	return err
}

func TestTheFirstDrawingInABlankFileIsInView(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.CAD)
	if v, ok := readView(bytes.Split(blank, []byte("\n"))); !ok || v.drawn || !v.view.contains(viewBox{0, 0, 420, 297}) || v.view.y1-v.view.y0 > 1000 {
		t.Fatalf("the empty drawing opens at %+v (%v)", v.view, ok)
	}
	d := &drawer{plan(nil, 7925, 3400, 10890, ""), plan([]float64{0, 0, 100, 50}, 7925, 3400, 10890, plate)}
	doc := craftagent.Document{App: craftapps.CAD, Format: "dxf"}
	call := craftagent.Call{Tool: "line", Params: json.RawMessage(`{"points":[[0,0],[100,50]]}`)}
	base := []byte(d.before)
	cand, err := New(d).Write(context.Background(), doc, call, base)
	if err != nil || len(cand.Losses) != 0 {
		t.Fatalf("%v %+v", err, cand.Losses)
	}
	if _, shown := OpensOnDrawing(cand.Bytes); !shown {
		t.Fatal("the saved drawing does not open on what was drawn")
	}
	if err := New(d).Verify(context.Background(), doc, craftagent.Tool{Name: "line"}, call, base, cand.Bytes); err != nil {
		t.Fatal(err)
	}
}

// CADCraft writes no extents for an empty drawing; the blank file has them.
func TestADrawingWithoutExtentsLosesNothing(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.CAD)
	text := string(blank)
	from, to := strings.Index(text, "  9\n$EXTMIN"), strings.Index(text, "  9\n$INSBASE")
	if from < 0 || to < from {
		t.Fatal("the empty drawing has no extents")
	}
	if err := verify("layer.new", nil, blank, []byte(text[:from]+text[to:])); err != nil {
		t.Fatalf("%+v", craftagent.AsRefusal(err).Detail)
	}
}
