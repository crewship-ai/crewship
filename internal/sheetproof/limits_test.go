package sheetproof

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// grown runs f and returns how much it allocated.
func grown(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A small file or a short request can ask for far more work than its size.
// Each of these is refused as too large before that work is done.
func TestWorkIsBoundedBeforeItIsDone(t *testing.T) {
	base := pack(t, plainBook(t))
	many := func(n int, f func(int) string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(f(i))
		}
		return b.String()
	}
	sheet := func(s Sheet) Change {
		s.Name, s.From = "Data", "Data"
		return Change{Sheets: []Sheet{s, {Name: "Přehled", From: "Přehled"}}}
	}
	cells := make([]Cell, maxTouched+1)
	for i := range cells {
		cells[i] = Cell{Col: 1 + i%200, Row: 1 + i/200, Value: 1.0}
	}
	formats := make([]Format, 1500)
	for i := range formats {
		formats[i] = Format{Area: Area{1, 1, 1, 1}, Bold: yes()}
	}
	wide := Area{1, 1, 200, 600} // under the limit alone, over it twice
	for name, tc := range map[string]struct {
		candidate []byte
		change    Change
	}{
		"elements":   {pack(t, edit(t, plainBook(t), "xl/worksheets/sheet1.xml", "</sheetData>", many(maxNodes, func(int) string { return "<row/>" })+"</sheetData>")), Change{}},
		"attributes": {pack(t, edit(t, plainBook(t), "xl/worksheets/sheet1.xml", "</sheetData>", many(maxNodes/2, func(int) string { return `<row a="" b="" c="" d="" e=""/>` })+"</sheetData>")), Change{}},
		"prefixes": {pack(t, edit(t, plainBook(t), "xl/worksheets/sheet1.xml", "</sheetData>", "<row "+many(5000, func(i int) string { return fmt.Sprintf(` xmlns:p%d="u"`, i) })+">"+
			many(5000, func(int) string { return `<c xmlns:q="u"/>` })+"</row></sheetData>")), Change{}},
		"one font in many formats": {pack(t, edit(t, plainBook(t), "xl/styles.xml", `<font><i/></font>`, `<font><i/><name val="`+strings.Repeat("x", 1<<20)+`"/></font>`,
			"xl/styles.xml", "</cellXfs>", many(300, func(int) string { return `<xf numFmtId="0" fontId="2" fillId="0" borderId="0" xfId="0"/>` })+"</cellXfs>")), Change{}},
		"cells written":         {base, sheet(Sheet{Cells: cells})},
		"cells formatted":       {base, sheet(Sheet{Formats: []Format{{Area: wide, Bold: yes()}, {Area: wide, Italic: yes()}}})},
		"formats of two sheets": {base, Change{Sheets: []Sheet{{Name: "Data", From: "Data", Formats: []Format{{Area: wide, Bold: yes()}}}, {Name: "Přehled", From: "Přehled", Formats: []Format{{Area: wide, Bold: yes()}}}}}},
		"number of formats":     {base, sheet(Sheet{Formats: formats})},
		"an area upside down":   {base, sheet(Sheet{Formats: []Format{{Area: Area{5, 5, 1, 1}, Bold: yes()}, {Area: Area{1, 1, 16384, 1048576}, Bold: yes()}}})},
		"chart data":            {base, sheet(Sheet{ChangesCharts: true, Charts: []Chart{{Type: "bar", At: &Area{1, 1, 1, 1}, Title: text("T"), DataSheet: "Data", Data: Area{1, 1, 16384, 1048576}}}})},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			var err error
			bytes := grown(func() { err = Compare(t.Context(), base, tc.candidate, tc.change) })
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%v", err)
			}
			if took := time.Since(start); bytes > 400<<20 || took > 10*time.Second {
				t.Errorf("%d MiB in %v", bytes>>20, took)
			}
		})
	}
}

// Each series stays inside the data asked for, so only their sum shows how
// many points there are.
func TestChartPointsAreCountedTogether(t *testing.T) {
	var ser strings.Builder
	for i := 0; i < 300; i++ {
		ser.WriteString(`<c:ser><c:val><c:numRef><c:f>Data!$A$1:$A$1000</c:f></c:numRef></c:val></c:ser>`)
	}
	doc, err := parseXML([]byte(`<c:chartSpace xmlns:c="` + nsChart + `"><c:chart><c:plotArea><c:barChart><c:barDir val="col"/>` + ser.String() + `</c:barChart></c:plotArea></c:chart></c:chartSpace>`))
	if err != nil {
		t.Fatal(err)
	}
	c := &comparer{b: &book{sheets: []*sheet{{name: "Data"}}}}
	c.newChart(&part{doc: doc}, Chart{Type: "column", Title: text(""), DataSheet: "Data", Data: Area{1, 1, 1, 1000}})
	if !errors.Is(c.stopped, ErrTooLarge) {
		t.Fatal("300 series of 1000 points were compared")
	}
}

// Text given in many pieces is not copied once per piece.
func TestTextInPiecesIsNotCopiedOverAndOver(t *testing.T) {
	doc := []byte("<a>" + strings.Repeat("<b/> \n", 100_000) + "</a>")
	var err error
	if n := grown(func() { _, err = parseXML(doc) }); err != nil || n > 200<<20 {
		t.Fatalf("%d MiB, %v", n>>20, err)
	}
	if n := grown(func() { _, err = parseXML([]byte("<a>" + strings.Repeat("<![CDATA[xxxxxxxxxx]]>", 50_000) + "</a>")) }); err == nil && n > 200<<20 {
		t.Fatalf("%d MiB", n>>20)
	}
}

func TestComparingStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	base := pack(t, full())
	if err := Compare(ctx, base, base, Change{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
