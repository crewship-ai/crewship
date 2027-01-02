package cadcraft

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
)

func plottedPDF(t *testing.T, contents ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	for i := range contents {
		fmt.Fprintf(&b, "%d 0 obj\n<</Type/Page/Resources 1 0 R/MediaBox[0 0 200 100]/Parent 1 0 R/Contents %d 0 R>>\nendobj\n", 10+i, 20+i)
	}
	for i, c := range contents {
		fmt.Fprintf(&b, "%d 0 obj\n<</Length 1/Filter/FlateDecode>>\nstream\n", 20+i)
		z := zlib.NewWriter(&b)
		_, _ = z.Write([]byte(c))
		_ = z.Close()
		b.WriteString("\nendstream\nendobj\n")
	}
	return b.Bytes()
}

const plotClip = "q 10 10 m 190 10 l 190 90 l 10 90 l\nh\nW\nn"

func TestReadPlotFindsInkPastTheEdge(t *testing.T) {
	pages, err := readPlot(t.Context(), plottedPDF(t,
		plotClip+"/OC/oc0 BDC\nq 0 0 0 RG 0.7 w 20 20 m 180 80 l\nS\nQ\nEMC\nQ",
		// A letter that starts left of the clip, as the text of a dimension does.
		plotClip+"\nq 24 0 0 -24 -2 50 cm 0 0 0 rg\nBT 0 Tr/f0 1 Tf 1 0 0 -1 0 0 Tm(\\000\\))Tj\nET\nQ\nQ",
		plotClip+"\nQ",
	))
	if err != nil || len(pages) != 3 {
		t.Fatalf("pages %v, %v", pages, err)
	}
	if p := pages[0]; !p.drawn || !p.clip.holds(p.ink) || p.ink != (box{20, 20, 180, 80}) {
		t.Errorf("first page %+v", p)
	}
	if p := pages[1]; !p.drawn || p.clip.holds(p.ink) || p.ink.x0 != -2 || p.ink.y1 != 74 {
		t.Errorf("cut page %+v", p)
	}
	if pages[2].drawn {
		t.Error("an empty sheet counts as drawn")
	}
}

func TestReadPlotRefusesWhatItCannotFollow(t *testing.T) {
	for name, pdf := range map[string][]byte{
		"no pages": []byte("%PDF-1.7\n"),
		"no clip":  plottedPDF(t, "20 20 m 180 80 l S"),
		"operands": plottedPDF(t, plotClip+" 20 m S"),
		"stack":    plottedPDF(t, plotClip+" Q Q"),
	} {
		if _, err := readPlot(t.Context(), pdf); !errors.Is(err, errPlotPDF) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The page is wider than the window, so the window is centred in it.
func TestPlotPageSourceIsInDrawingUnits(t *testing.T) {
	page := plotPage{clip: box{10, 10, 190, 90}, ink: box{60, 10, 150, 90}}
	got := page.source(box{0, 0, 1000, 1000})
	want := box{0, 0, 1125, 1000}
	for i, d := range []float64{got.x0 - want.x0, got.y0 - want.y0, got.x1 - want.x1, got.y1 - want.y1} {
		if math.Abs(d) > 1e-6 {
			t.Fatalf("side %d: got %+v, want %+v", i, *got, want)
		}
	}
}

func TestTallyDXFCountsModelSpaceAndWhatIsNotDrawn(t *testing.T) {
	has, err := tallyDXF(t.Context(), []byte(hardDrawing()))
	if err != nil {
		t.Fatal(err)
	}
	if has.dimensions != 5 || has.texts != 1 {
		t.Errorf("dimensions %d, texts %d", has.dimensions, has.texts)
	}
	if m := has.missing; m[MissingImage] != 1 || m[MissingSolid] != 1 || m[MissingOther] != 1 || m[MissingExternal] != 0 {
		t.Errorf("missing %v", m)
	}
	has, err = tallyDXF(t.Context(), []byte(groups(0, "SECTION", 2, "BLOCKS", 0, "BLOCK", 2, "SITE", 70, 4, 1, "site.dwg", 0, "ENDBLK", 0, "ENDSEC",
		0, "SECTION", 2, "ENTITIES", 0, "TEXT", 67, 1, 1, "on a sheet", 0, "ENDSEC", 0, "EOF")))
	if err != nil || has.missing[MissingExternal] != 1 || has.texts != 0 {
		t.Errorf("external drawing: %+v, %v", has, err)
	}
	for _, bad := range []string{"", "not a drawing", "AutoCAD Binary DXF\r\n\x1a\x00", "0\nEOF\n",
		groups(0, "SECTION", 2, "ENTITIES", 0, "LINE", 10, "1O.5", 0, "ENDSEC")} {
		if _, err := tallyDXF(t.Context(), []byte(bad)); !errors.Is(err, errNotDXF) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func groups(pairs ...any) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		fmt.Fprintf(&b, "%v\n%v\n", pairs[i], pairs[i+1])
	}
	return b.String()
}

// The circle of hardDrawing has a radius of 15, its lines are 100 and 60 long
// and meet at a right angle: what each kind of dimension says is known.
func TestDimensionMeasuresWhatItsPointsGive(t *testing.T) {
	has, err := tallyDXF(t.Context(), []byte(hardDrawing()))
	if err != nil || len(has.dimensioned) != 5 {
		t.Fatalf("%d dimensions, %v", len(has.dimensioned), err)
	}
	for i, stored := range []float64{100, 15, 30, math.Pi / 2, 100} {
		d := has.dimensioned[i]
		if d.at[42] < stored-1e-9 || d.at[42] > stored+1e-9 || !d.measures() {
			t.Errorf("kind %d: stored %v does not match", d.kind&7, d.at[42])
		}
		for _, wrong := range []float64{stored * 1.01, stored * 2.7} {
			if d.at[42] = wrong; d.measures() {
				t.Errorf("kind %d: %v accepted for %v", d.kind&7, wrong, stored)
			}
		}
		delete(d.at, 42)
		if !d.measures() {
			t.Errorf("kind %d without a stored value", d.kind&7)
		}
	}
	// 60 high and 80 across: aligned 100, turned by 90 degrees 60, two lines at a right angle.
	slope := map[int]float64{13: 0, 23: 0, 14: 80, 24: 60}
	for _, c := range []struct {
		kind          int
		angle, stored float64
	}{{33, 0, 100}, {32, 0, 80}, {32, 90, 60}} {
		slope[50], slope[42] = c.angle, c.stored
		if !(dimension{kind: c.kind, at: slope}).measures() {
			t.Errorf("%+v", c)
		}
	}
	lines := map[int]float64{13: 0, 23: 0, 14: 10, 24: 0, 15: 5, 25: 5, 10: 5, 20: 15, 42: math.Pi / 2}
	if d := (dimension{kind: 34, at: lines}); !d.measures() {
		t.Error("two lines at a right angle")
	}
	if lines[42] = 1; (dimension{kind: 34, at: lines}).measures() {
		t.Error("a wrong angle of two lines")
	}
}

func TestDimensionTextIsLookedForAsItsCADDrewIt(t *testing.T) {
	drawn := map[string][]string{"*D1": {`\A1;{\fArial|b0;7000}`}, "*D2": {`{\H2.5;%%c30,50}\Pcca 2 ks`}, "*D3": {`\A1;1\S1/2;`}}
	for _, c := range []struct {
		d    dimension
		want string
	}{
		{dimension{block: "*D1", text: "ignored"}, "7000"},
		{dimension{block: "*d2"}, "30.5|cca2ks"},
		{dimension{block: "*D3"}, "1"},
		{dimension{text: "cca 99"}, "cca99"},
		{dimension{text: "<> mm"}, "mm"},
		{dimension{text: " "}, ""},
		{dimension{}, ""},
	} {
		if got := strings.Join(c.d.shows(drawn), "|"); got != c.want {
			t.Errorf("%+v: %q, want %q", c.d, got, c.want)
		}
	}
	lines := []string{comparable("R15.00"), comparable("17000"), comparable("∅30,50"), comparable("5000")}
	for wanted, ok := range map[string]bool{"R15": true, "7000": false, "30.5": true, "30": false, "5000": true, "5000|5000": false, "": true} {
		if got := len(lacking(t.Context(), lines, strings.FieldsFunc(wanted, func(r rune) bool { return r == '|' }))) == 0; got != ok {
			t.Errorf("%q: %v", wanted, got)
		}
	}
}

func TestTallyDXFKnowsHiddenDimensions(t *testing.T) {
	has, err := tallyDXF(t.Context(), []byte(groups(0, "SECTION", 2, "TABLES", 0, "TABLE", 2, "LAYER", 0, "LAYER", 2, "OFF", 62, -7, 0, "LAYER", 2, "FROZEN", 70, 1, 0, "LAYER", 2, "ON", 62, 7, 0, "ENDTAB", 0, "ENDSEC",
		0, "SECTION", 2, "BLOCKS", 0, "BLOCK", 2, "*D7", 0, "MTEXT", 3, "12", 1, "50", 0, "ENDBLK", 0, "ENDSEC",
		0, "SECTION", 2, "ENTITIES", 0, "DIMENSION", 8, "ON", 2, "*D7", 3, "ISO-25", 70, 32, 0, "DIMENSION", 8, "ON", 60, 1, 0, "ENDSEC")))
	if err != nil || !has.hidden["OFF"] || !has.hidden["FROZEN"] || has.hidden["ON"] || len(has.dimensioned) != 2 {
		t.Fatalf("%+v, %v", has, err)
	}
	if d := has.dimensioned[0]; d.hidden || d.text != "" || strings.Join(d.shows(has.drawn), "") != "1250" {
		t.Errorf("%+v", d)
	}
	if !has.dimensioned[1].hidden {
		t.Error("an invisible dimension counts as shown")
	}
}

func TestDimensionsAreNamedForTheirAuthor(t *testing.T) {
	e := &DimensionError{}
	e.add(dimension{kind: 37, at: map[int]float64{42: math.Pi / 2}, layer: "KOTY\x00"}, dimension{kind: 37, at: map[int]float64{42: math.Pi / 2}}.stored())
	e.add(dimension{kind: 36, at: map[int]float64{42: 15.00004}}, dimension{kind: 36, at: map[int]float64{42: 15.00004}}.stored())
	for range 9 {
		e.add(dimension{}, strings.Repeat("ř", 100))
	}
	if len(e.Dimensions) != maxWrongDimensions || e.Dimensions[0] != (WrongDimension{"angle", "90", "KOTY"}) || e.Dimensions[1].Kind != "radius" || e.Dimensions[1].Value != "15" || len([]rune(e.Dimensions[2].Value)) != 61 {
		t.Fatalf("%+v", e.Dimensions)
	}
	drawn := map[string][]string{"*D1": {"100"}}
	for _, c := range []struct {
		d    dimension
		want bool
	}{{dimension{}, true}, {dimension{text: "<> mm"}, true}, {dimension{text: "99"}, false}, {dimension{block: "*D1"}, false}, {dimension{at: map[int]float64{42: 5}}, false}, {dimension{at: map[int]float64{42: 0}}, true}} {
		if got := c.d.unchecked(drawn); got != c.want {
			t.Errorf("%+v: %v", c.d, got)
		}
	}
}

// hardDrawing has every kind of dimension, a hidden and a switched-off layer, a
// block in a block, Czech text in its Windows code page, and three records the
// engine does not draw.
func hardDrawing() string {
	layer := func(name string, color, flags int) string {
		return groups(0, "LAYER", 100, "AcDbSymbolTableRecord", 100, "AcDbLayerTableRecord", 2, name, 70, flags, 62, color, 6, "CONTINUOUS")
	}
	ent := func(kind, layer string, more ...any) string {
		return groups(0, kind, 100, "AcDbEntity", 8, layer) + groups(more...)
	}
	// x and y place the dimension: its line, its circle's centre or its arc, by kind.
	dim := func(kind int, sub string, x, y int, more ...any) string {
		return ent("DIMENSION", "KOTY", 100, "AcDbDimension", 10, x, 20, y, 30, 0, 70, kind, 3, "STANDARD") + groups(100, sub) + groups(more...)
	}
	return groups(0, "SECTION", 2, "HEADER", 9, "$ACADVER", 1, "AC1015", 9, "$DWGCODEPAGE", 3, "ANSI_1250", 9, "$INSUNITS", 70, 4, 0, "ENDSEC") +
		groups(0, "SECTION", 2, "TABLES", 0, "TABLE", 2, "LAYER", 70, 4) +
		layer("0", 7, 0) + layer("KOTY", 1, 0) + layer("SKRYTA", 3, 1) + layer("VYPNUTA", -5, 0) + groups(0, "ENDTAB", 0, "TABLE", 2, "DIMSTYLE", 70, 1, 0, "DIMSTYLE", 100, "AcDbSymbolTableRecord", 100, "AcDbDimStyleTableRecord", 2, "STANDARD", 70, 0, 41, 2.5, 42, 1, 44, 1.5, 140, 3, 147, 1, 271, 2, 0, "ENDTAB", 0, "ENDSEC") +
		groups(0, "SECTION", 2, "BLOCKS") +
		groups(0, "BLOCK", 100, "AcDbEntity", 8, "0", 100, "AcDbBlockBegin", 2, "STROM", 70, 0, 10, 0, 20, 0, 30, 0, 3, "STROM") + ent("CIRCLE", "0", 100, "AcDbCircle", 10, 0, 20, 0, 40, 5) + groups(0, "ENDBLK", 100, "AcDbEntity", 8, "0", 100, "AcDbBlockEnd") +
		groups(0, "BLOCK", 100, "AcDbEntity", 8, "0", 100, "AcDbBlockBegin", 2, "HAJ", 70, 0, 10, 0, 20, 0, 30, 0, 3, "HAJ") + ent("INSERT", "0", 100, "AcDbBlockReference", 2, "STROM", 10, 0, 20, 0) + ent("INSERT", "0", 100, "AcDbBlockReference", 2, "STROM", 10, 12, 20, 0) + groups(0, "ENDBLK", 100, "AcDbEntity", 8, "0", 100, "AcDbBlockEnd", 0, "ENDSEC") +
		groups(0, "SECTION", 2, "ENTITIES") +
		ent("LINE", "0", 100, "AcDbLine", 10, 0, 20, 0, 11, 100, 21, 0) + ent("LINE", "0", 100, "AcDbLine", 10, 0, 20, 0, 11, 0, 21, 60) +
		ent("LINE", "SKRYTA", 100, "AcDbLine", 10, 0, 20, 50, 11, 100, 21, 50) + ent("LINE", "VYPNUTA", 100, "AcDbLine", 10, 0, 20, 55, 11, 100, 21, 55) +
		ent("CIRCLE", "0", 100, "AcDbCircle", 10, 50, 20, 30, 40, 15) +
		ent("INSERT", "0", 100, "AcDbBlockReference", 2, "HAJ", 10, 80, 20, 45) +
		ent("TEXT", "0", 100, "AcDbText", 10, 5, 20, 40, 40, 4, 1, "P\xf8\xedli\x9a \x9elu\x9dou\xe8k\xfd k\xf9\xf2", 100, "AcDbText") +
		dim(32, "AcDbAlignedDimension", 0, -10, 42, 100, 13, 0, 23, 0, 14, 100, 24, 0) + groups(50, 0, 100, "AcDbRotatedDimension") +
		dim(36, "AcDbRadialDimension", 50, 30, 42, 15, 15, 65, 25, 30, 40, 5) +
		dim(35, "AcDbDiametricDimension", 50, 15, 42, 30, 15, 50, 25, 45, 40, 5) +
		dim(37, "AcDb3PointAngularDimension", 15, 15, 42, 1.5707963267949, 13, 100, 23, 0, 14, 0, 24, 60, 15, 0, 25, 0) +
		dim(102, "AcDbOrdinateDimension", 0, 0, 42, 100, 13, 100, 23, 0, 14, 110, 24, 10) +
		ent("IMAGE", "0", 100, "AcDbRasterImage", 90, 0, 10, 10, 20, 10, 30, 0, 11, 1, 21, 0, 31, 0, 12, 0, 22, 1, 32, 0, 13, 20, 23, 20, 340, "FF") +
		ent("3DSOLID", "0", 100, "AcDbModelerGeometry", 70, 1, 1, "x") +
		ent("MYSTERY_ENTITY", "0", 100, "AcDbMystery", 10, 1, 20, 1) +
		groups(0, "ENDSEC", 0, "EOF")
}
