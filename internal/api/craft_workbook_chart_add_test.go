package api

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures were written by the pinned GridCraft engine with the prototype preserving
// writer (package_edit::write_package_edits), see ARCHITEKTURA-craft-nastroje.md:
//   - base.xlsx: the Sales table packaged as Excel 365 does (shared strings, styles, a shared
//     formula, printer settings, mc/x14ac attributes, an unknown extLst, a sensitivity label in
//     customXml and docProps/custom.xml);
//   - chart.xlsx: base after the official insert_chart Sales!A1:D5 in the hosted worker;
//   - cells.xlsx: chart.xlsx after a save of B1 = "Quarter 1", the first series' name, through
//     the hosted cell path (its strCache refreshed, nothing else in the chart).
func craftChartAddFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "craft-chart-add", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// craftRezip copies a package, letting edit replace or drop (nil) each part, then adds extra.
func craftRezip(t *testing.T, src []byte, edit func(name string, b []byte) []byte, extra map[string]string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	write := func(name string, b []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			b = edit(f.Name, b)
		}
		if b != nil {
			write(f.Name, b)
		}
	}
	for name, b := range extra {
		write(name, []byte(b))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func craftReplaceIn(part, old, nu string) func(string, []byte) []byte {
	return func(name string, b []byte) []byte {
		if name == part {
			return []byte(strings.Replace(string(b), old, nu, 1))
		}
		return b
	}
}

func TestCraftWorkbookChartAddLost_AcceptsThePreservingWriter(t *testing.T) {
	ctx := context.Background()
	base, chart := craftChartAddFixture(t, "base.xlsx"), craftChartAddFixture(t, "chart.xlsx")
	if lost := craftWorkbookChartAddLost(ctx, base, chart); lost != nil {
		t.Fatalf("refused: %+v", lost)
	}
	// Today's cell-only check refuses the same change.
	if lost := craftWorkbookPartsLost(ctx, base, chart, craftWorkbookEdits{}); lost == nil {
		t.Error("the cell-only parts check accepted a chart")
	}
}

func TestCraftWorkbookChartAddLost_Refuses(t *testing.T) {
	ctx := context.Background()
	base, chart := craftChartAddFixture(t, "base.xlsx"), craftChartAddFixture(t, "chart.xlsx")
	sheet := "xl/worksheets/sheet1.xml"
	cases := []struct {
		name, check string
		base        []byte
		candidate   []byte
	}{
		{"customXml dropped", "part_removed", base, craftRezip(t, chart, func(n string, b []byte) []byte {
			if n == "customXml/item1.xml" {
				return nil
			}
			return b
		}, nil)},
		{"cell changed with the chart", "part_changed", base, craftRezip(t, chart, craftReplaceIn(sheet, "<v>120</v>", "<v>121</v>"), nil)},
		{"unknown extLst dropped", "part_changed", base, craftRezip(t, chart, func(n string, b []byte) []byte {
			if n == sheet {
				s := string(b)
				return []byte(s[:strings.Index(s, "<extLst>")] + "</worksheet>")
			}
			return b
		}, nil)},
		{"mc:Ignorable attribute dropped", "part_changed", base, craftRezip(t, chart, craftReplaceIn(sheet, ` mc:Ignorable="x14ac xr"`, ""), nil)},
		{"styles changed", "part_changed", base, craftRezip(t, chart, craftReplaceIn("xl/styles.xml", "<b/>", "<i/>"), nil)},
		{"shared strings changed", "part_changed", base, craftRezip(t, chart, craftReplaceIn("xl/sharedStrings.xml", "North", "Nord"), nil)},
		{"document properties changed", "part_changed", base, craftRezip(t, chart, craftReplaceIn("docProps/core.xml", "Jana", "GridCraft"), nil)},
		{"shared formula expanded", "part_changed", base, craftRezip(t, chart, craftReplaceIn(sheet, `<f t="shared" si="0"/><v>435`, `<f>SUM(B3:E3)</f><v>435`), nil)},
		{"macro project added", "part_added", base, craftRezip(t, chart, nil, map[string]string{"xl/vbaProject.bin": "x"})},
		{"external target from the drawing", "relationships", base, craftRezip(t, chart, craftReplaceIn("xl/drawings/_rels/drawing1.xml.rels", `Target="../charts/chart1.xml"`, `Target="https://example.invalid/c.xml" TargetMode="External"`), nil)},
		{"drawing inside sheetData", "worksheet", base, craftRezip(t, chart, func(n string, b []byte) []byte {
			if n == sheet {
				s := strings.Replace(string(b), `<drawing r:id="rId2"/>`, "", 1)
				return []byte(strings.Replace(s, `<row r="2"`, `<drawing r:id="rId2"/><row r="2"`, 1))
			}
			return b
		}, nil)},
		{"no chart at all", "worksheet", base, base},
		{"second drawing on a sheet that has one", "worksheet", chart, craftRezip(t, chart, craftReplaceIn(sheet, `<extLst>`, `<drawing r:id="rId3"/><extLst>`), nil)},
		{"existing chart removed", "part_removed", chart, craftRezip(t, chart, func(n string, b []byte) []byte {
			if n == "xl/charts/chart1.xml" {
				return nil
			}
			return b
		}, nil)},
	}
	for _, c := range cases {
		lost := craftWorkbookChartAddLost(ctx, c.base, c.candidate)
		if len(lost) == 0 || lost[0].Check != c.check {
			t.Errorf("%s: got %+v, want check %s", c.name, lost, c.check)
		}
	}
}

// B6: after the chart, a person's cell save refreshes the chart's cached points. The parts
// check accepts a chart part that differs only inside numCache/strCache, nothing else.
func TestCraftWorkbookPartsLost_ChartCacheRefresh(t *testing.T) {
	ctx := context.Background()
	chart, cells := craftChartAddFixture(t, "chart.xlsx"), craftChartAddFixture(t, "cells.xlsx")
	part := func(file []byte, name string) []byte {
		_, files, ok := craftWorkbookPartFiles(file)
		if !ok {
			t.Fatal("unreadable fixture")
		}
		b, ok := craftReadPart(files, name)
		if !ok {
			t.Fatal(name)
		}
		return b
	}
	const name = "xl/charts/chart1.xml"
	// The engine's own refresh, from the person's save of B1.
	if !craftChartCachesOnly(name, part(chart, name), part(cells, name)) || bytes.Equal(part(chart, name), part(cells, name)) {
		t.Fatal("the engine changed the chart outside its caches")
	}
	// The parts check: the same cache change alone is accepted; any other chart change is not.
	refreshed := craftRezip(t, chart, craftReplaceIn(name, "<c:v>120</c:v>", "<c:v>999</c:v>"), nil)
	if lost := craftWorkbookPartsLost(ctx, chart, refreshed, craftWorkbookEdits{}); lost != nil {
		t.Fatalf("refused: %+v", lost)
	}
	styled := craftRezip(t, refreshed, craftReplaceIn(name, "<c:legend>", "<c:legend><c:legendEntry><c:idx val=\"0\"/><c:delete val=\"1\"/></c:legendEntry>"), nil)
	if lost := craftWorkbookPartsLost(ctx, chart, styled, craftWorkbookEdits{}); lost == nil {
		t.Error("a chart change outside its caches was accepted")
	}
	if craftChartCachesOnly("xl/drawings/drawing1.xml", part(chart, name), part(cells, name)) {
		t.Error("the cache class applies to chart parts only")
	}
}

// The person's save of B1 = "Quarter 1" (a styled shared-string header that the engine writes
// back as inline text and that a chart series names) passes the host's cell check when the save
// names the cell the way the editor does (X-Craft-Touched ["'Sales'!B1"]). The refusal seen in the
// prototype (ARCHITEKTURA 11.5) came from a probe that built the scope from "Sales!B1": not an
// address the host reads, so the scope stayed empty. Over HTTP such an address is a 400.
func TestCraftWorkbookPartsLost_StyledSharedStringSeriesName(t *testing.T) {
	ctx := context.Background()
	chart, cells := craftChartAddFixture(t, "chart.xlsx"), craftChartAddFixture(t, "cells.xlsx")
	touched := func(header string) craftWorkbookEdits {
		raw, ok := craftWorkbookTouched([]string{header})
		if !ok {
			t.Fatalf("X-Craft-Touched %s refused", header)
		}
		return craftWorkbookHumanEdits(raw)
	}
	if lost := craftWorkbookPartsLost(ctx, chart, cells, touched(`["'Sales'!B1"]`)); lost != nil {
		t.Fatalf("the person's B1 save was refused: %+v", lost)
	}
	if _, ok := craftWorkbookTouched([]string{`["Sales!B1"]`}); ok {
		t.Fatal("an unquoted sheet must be refused, not read as an empty scope")
	}
	var probe craftWorkbookEdits
	if probe.add("Sales!B1") {
		t.Fatal("the host reads only quoted sheet addresses")
	}
	if lost := craftWorkbookPartsLost(ctx, chart, cells, touched(`["'Sales'!C1"]`)); len(lost) != 1 || lost[0].Check != "outside_edit_scope" {
		t.Fatalf("a save that names another cell must not cover B1: %+v", lost)
	}
}
