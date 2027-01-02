package api

import (
	"context"
	"strings"
	"testing"
)

const craftLinesSheet = "xl/worksheets/sheet1.xml"

// craftLinesCandidate is base.xlsx as the preserving writer's lines class writes it (the shapes
// asserted byte for byte by the engine tests in package_edit::lines): column B at 140 px gets a
// <cols> before <sheetData>, row 1 at 30 pt gets ht/customHeight in its start tag, and row 7,
// which had no element, gets an empty one.
func craftLinesCandidate(t *testing.T, edit func(string) string) []byte {
	t.Helper()
	base := craftChartAddFixture(t, "base.xlsx")
	return craftRezip(t, base, func(name string, b []byte) []byte {
		if name != craftLinesSheet {
			return b
		}
		s := string(b)
		s = strings.Replace(s, "<sheetData>", `<cols><col min="2" max="2" width="20.00390625" customWidth="1"/></cols><sheetData>`, 1)
		s = strings.Replace(s, `<row r="1" spans="1:6" x14ac:dyDescent="0.25">`, `<row r="1" spans="1:6" ht="30" customHeight="1" x14ac:dyDescent="0.25">`, 1)
		s = strings.Replace(s, "</sheetData>", `<row r="7" ht="22.5" customHeight="1"/></sheetData>`, 1)
		if edit != nil {
			s = edit(s)
		}
		return []byte(s)
	}, nil)
}

func TestCraftWorkbookLinesLost_AcceptsColumnWidthAndRowHeight(t *testing.T) {
	ctx := context.Background()
	base := craftChartAddFixture(t, "base.xlsx")
	if lost := craftWorkbookLinesLost(ctx, base, craftLinesCandidate(t, nil)); lost != nil {
		t.Fatalf("refused: %+v", lost)
	}
	// A second step over the result: widen B again and hide nothing else.
	first := craftLinesCandidate(t, nil)
	second := craftRezip(t, first, craftReplaceIn(craftLinesSheet, `width="20.00390625"`, `width="28.57421875"`), nil)
	if lost := craftWorkbookLinesLost(ctx, first, second); lost != nil {
		t.Fatalf("second step refused: %+v", lost)
	}
	// The cell-only check refuses the same change: lines are their own class.
	if lost := craftWorkbookPartsLost(ctx, base, craftLinesCandidate(t, nil), craftWorkbookEdits{}); lost == nil {
		t.Error("the cell-only parts check accepted a column width")
	}
}

func TestCraftWorkbookLinesLost_Refuses(t *testing.T) {
	ctx := context.Background()
	base := craftChartAddFixture(t, "base.xlsx")
	sheet := func(old, nu string) func(string) string {
		return func(s string) string {
			if !strings.Contains(s, old) {
				t.Fatalf("fixture lacks %q", old)
			}
			return strings.Replace(s, old, nu, 1)
		}
	}
	cases := []struct {
		name, check string
		candidate   []byte
	}{
		{"a cell value", "outside_lines", craftLinesCandidate(t, sheet(`<c r="B2"><v>120</v>`, `<c r="B2"><v>121</v>`))},
		{"a cell style", "outside_lines", craftLinesCandidate(t, sheet(`<c r="B2">`, `<c r="B2" s="1">`))},
		{"a row style", "outside_lines", craftLinesCandidate(t, sheet(`<row r="2" spans="1:6"`, `<row r="2" spans="1:6" s="1" customFormat="1"`))},
		{"a column style", "column_attributes", craftLinesCandidate(t, sheet(`customWidth="1"/>`, `customWidth="1" style="1"/>`))},
		{"a styled empty row", "outside_lines", craftLinesCandidate(t, sheet(`<row r="7" ht="22.5"`, `<row r="7" s="1" ht="22.5"`))},
		{"an extension dropped", "outside_lines", craftLinesCandidate(t, func(s string) string {
			i, j := strings.Index(s, "<extLst>"), strings.Index(s, "</extLst>")
			return s[:i] + s[j+len("</extLst>"):]
		})},
		{"a default size", "outside_lines", craftLinesCandidate(t, sheet(`defaultRowHeight="15"`, `defaultRowHeight="18"`))},
		{"a second cols", "worksheet_xml", craftLinesCandidate(t, sheet("<sheetData>", `<cols><col min="3" max="3" width="9"/></cols><sheetData>`))},
		{"an overlapping col", "worksheet_xml", craftLinesCandidate(t, sheet(`</cols>`, `<col min="2" max="3" width="9"/></cols>`))},
		{"the styles part", "part_changed", craftRezip(t, craftLinesCandidate(t, nil), craftReplaceIn("xl/styles.xml", "</styleSheet>", "<!-- x --></styleSheet>"), nil)},
		{"an added part", "part_added", craftRezip(t, craftLinesCandidate(t, nil), nil, map[string]string{"xl/extra.xml": "<x/>"})},
		{"a removed part", "part_removed", craftRezip(t, craftLinesCandidate(t, nil), func(name string, b []byte) []byte {
			if name == "docProps/custom.xml" {
				return nil
			}
			return b
		}, map[string]string{"xl/extra.xml": "<x/>"})},
		{"nothing", "no_change", base},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lost := craftWorkbookLinesLost(ctx, base, c.candidate)
			if len(lost) != 1 || lost[0].Check != c.check {
				t.Fatalf("got %+v, want check %q", lost, c.check)
			}
		})
	}
}
