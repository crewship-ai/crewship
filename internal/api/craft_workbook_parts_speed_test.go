package api

import (
	"archive/zip"
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// craftSpeedSheet is one worksheet of rows×6 cells: numbers, inline text and a plain
// formula per row (C = A*2). cells replaces the XML of the named cells.
func craftSpeedSheet(rows int, cells map[string]string) string {
	var b strings.Builder
	b.WriteString(`<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData>`)
	seed := uint32(rows)
	next := func() int { seed = seed*1664525 + 1013904223; return int(seed >> 12) }
	for r := 1; r <= rows; r++ {
		row := strconv.Itoa(r)
		b.WriteString(`<row r="` + row + `">`)
		a := r
		for _, c := range []struct{ col, xml string }{
			{"A", `<c r="A` + row + `"><v>` + strconv.Itoa(a) + `</v></c>`},
			{"B", `<c r="B` + row + `" t="inlineStr"><is><t>item ` + strconv.Itoa(next()) + `</t></is></c>`},
			{"C", `<c r="C` + row + `"><f>A` + row + `*2</f><v>` + strconv.Itoa(2*a) + `</v></c>`},
			{"D", `<c r="D` + row + `" s="1"><v>` + strconv.Itoa(next()) + `.25</v></c>`},
			{"E", `<c r="E` + row + `" t="b"><v>` + strconv.Itoa(r%2) + `</v></c>`},
			{"F", `<c r="F` + row + `"><v>` + strconv.Itoa(next()%1000) + `</v></c>`},
		} {
			if v, ok := cells[c.col+row]; ok {
				b.WriteString(v)
				continue
			}
			b.WriteString(c.xml)
		}
		b.WriteString(`</row>`)
	}
	b.WriteString(`</sheetData></worksheet>`)
	return b.String()
}

func craftSpeedPart(n int) string { return "xl/worksheets/sheet" + strconv.Itoa(n) + ".xml" }

// craftSpeedWorkbook is an xlsx with sheets S1…Sn of the given XML.
func craftSpeedWorkbook(tb testing.TB, sheets []string) []byte {
	tb.Helper()
	var names, rels strings.Builder
	for i := range sheets {
		n := strconv.Itoa(i + 1)
		names.WriteString(`<sheet name="S` + n + `" sheetId="` + n + `" r:id="rId` + n + `"/>`)
		rels.WriteString(`<Relationship Id="rId` + n + `" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet` + n + `.xml"/>`)
	}
	parts := [][2]string{
		{"[Content_Types].xml", `<Types><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`},
		{"xl/workbook.xml", `<workbook xmlns="` + craftSpreadsheetNS + `" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>` + names.String() + `</sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + rels.String() + `</Relationships>`},
	}
	for i, sheet := range sheets {
		parts = append(parts, [2]string{craftSpeedPart(i + 1), sheet})
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, part := range parts {
		w, err := zw.Create(part[0])
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := w.Write([]byte(part[1])); err != nil {
			tb.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

// craftSpeedPair is a base of n sheets and a candidate whose sheet i (1-based) has the
// cells in edits[i] replaced. Every other sheet keeps its bytes.
func craftSpeedPair(tb testing.TB, n, rows int, edits map[int]map[string]string) (base, candidate []byte) {
	tb.Helper()
	before := make([]string, n)
	after := make([]string, n)
	for i := range before {
		before[i] = craftSpeedSheet(rows, nil)
		after[i] = before[i]
		if cells := edits[i+1]; cells != nil {
			after[i] = craftSpeedSheet(rows, cells)
		}
	}
	return craftSpeedWorkbook(tb, before), craftSpeedWorkbook(tb, after)
}

func craftSpeedEdits(addresses ...string) craftWorkbookEdits {
	var edits craftWorkbookEdits
	for _, a := range addresses {
		edits.add(a)
	}
	return edits
}

var craftSpeedModes = []struct {
	name string
	opts craftWorkbookPartsOptions
}{
	{"full", craftWorkbookPartsOptions{}},
	{"skip identical sheet XML", craftWorkbookPartsOptions{skipIdenticalSheetXML: true}},
	{"person's save", craftWorkbookPartsOptions{skipIdenticalSheetXML: true, candidateValidated: true}},
}

// A save that keeps five of six sheets byte for byte, and edits one allowed cell of the
// sixth, passes with or without the base XML of the identical sheets; only the one changed
// sheet is parsed on its base side when the identical ones are skipped.
func TestCraftWorkbookPartsLostSkipsOnlyTheXMLOfIdenticalSheets(t *testing.T) {
	base, candidate := craftSpeedPair(t, 6, 50, map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`}})
	for _, mode := range craftSpeedModes {
		t.Run(mode.name, func(t *testing.T) {
			var timing craftWorkbookPartsTiming
			mode.opts.timing = &timing
			if lost := craftWorkbookPartsLostWith(t.Context(), base, candidate, craftSpeedEdits("'S1'!A1"), mode.opts); lost != nil {
				t.Fatalf("an allowed edit was refused: %v", lost)
			}
			if timing.changedSheets != 1 || timing.unchangedSheets != 5 {
				t.Fatalf("changed %d, unchanged %d", timing.changedSheets, timing.unchangedSheets)
			}
			if timing.zipHash <= 0 || timing.baseXML <= 0 || timing.candidateXML <= 0 {
				t.Fatalf("phases not measured: %+v", timing)
			}
		})
	}
}

// A change outside the allowed edits is caught the same way in both modes: on the edited
// sheet itself, and on another sheet that nothing allowed to change.
func TestCraftWorkbookPartsLostSkipStillCatchesChangesOutsideEdits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits map[int]map[string]string
	}{
		{"same sheet", map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`, "B2": `<c r="B2" t="inlineStr"><is><t>sneaked</t></is></c>`}}},
		{"other sheet", map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`}, 3: {"B2": `<c r="B2" t="inlineStr"><is><t>sneaked</t></is></c>`}}},
		{"other sheet only", map[int]map[string]string{4: {"D3": `<c r="D3" s="1"><v>1.5</v></c>`}}},
	} {
		base, candidate := craftSpeedPair(t, 6, 20, tc.edits)
		var want []any
		for _, mode := range craftSpeedModes {
			lost := craftWorkbookPartsLostWith(t.Context(), base, candidate, craftSpeedEdits("'S1'!A1"), mode.opts)
			if len(lost) != 1 || lost[0].Code != "worksheet" || lost[0].Check != "outside_edit_scope" {
				t.Fatalf("%s, %s: %+v", tc.name, mode.name, lost)
			}
			want = append(want, lost)
		}
		if !reflect.DeepEqual(want[0], want[1]) || !reflect.DeepEqual(want[0], want[2]) {
			t.Fatalf("%s: modes disagree: %+v", tc.name, want)
		}
	}
}

// The formula proof is verified only for a complete projection of formulas on exactly one
// sheet, with or without the skip: a formula edit of one sheet proves, of two sheets does not,
// and an edit the candidate never made does not.
func TestCraftWorkbookPartsLostSkipKeepsTheFormulaProof(t *testing.T) {
	const one = `<c r="C1"><f>A1*3</f><v>3</v></c>`
	const two = `<c r="C1"><f>A1*5</f><v>5</v></c>`
	for _, tc := range []struct {
		name     string
		edits    map[int]map[string]string
		plan     map[string]string
		verified bool
	}{
		{"one sheet", map[int]map[string]string{1: {"C1": one}}, map[string]string{"'S1'!C1": "=A1*3"}, true},
		{"one sheet, formula on the second", map[int]map[string]string{2: {"C1": one}}, map[string]string{"'S2'!C1": "=A1*3"}, true},
		{"two sheets", map[int]map[string]string{1: {"C1": one}, 2: {"C1": two}}, map[string]string{"'S1'!C1": "=A1*3", "'S2'!C1": "=A1*5"}, false},
		{"planned but not made", nil, map[string]string{"'S1'!C1": "=A1*3"}, false},
		{"wrong formula", map[int]map[string]string{1: {"C1": two}}, map[string]string{"'S1'!C1": "=A1*3"}, false},
	} {
		base, candidate := craftSpeedPair(t, 4, 20, tc.edits)
		for _, mode := range craftSpeedModes {
			var plan craftFormulaInputs
			for address, formula := range tc.plan {
				if !plan.record(address, [][]any{{formula}}) {
					t.Fatal("plan")
				}
			}
			proof := &craftFormulaProjection{expected: plan}
			ctx := context.WithValue(t.Context(), craftFormulaProjectionKey{}, proof)
			if lost := craftWorkbookPartsLostWith(ctx, base, candidate, plan.coverage, mode.opts); lost != nil {
				t.Fatalf("%s, %s: planned formula cells refused: %v", tc.name, mode.name, lost)
			}
			if proof.verified != tc.verified || proof.matches(candidate) != tc.verified {
				t.Fatalf("%s, %s: verified %v, want %v", tc.name, mode.name, proof.verified, tc.verified)
			}
		}
	}
}

// The diagnosis of a workbook the engine cannot open compares the same bytes on both sides
// and must still name an unreadable worksheet: craftWorkbookPartsLost keeps the full check.
func TestCraftWorkbookPartsLostDiagnosisStillReadsIdenticalSheets(t *testing.T) {
	sheets := []string{craftSpeedSheet(5, nil), `<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData><row r="2"/><row r="1"/></sheetData></worksheet>`}
	raw := craftSpeedWorkbook(t, sheets)
	lost := craftWorkbookPartsLost(t.Context(), raw, raw, craftSpeedEdits("'S1'!A1"))
	if len(lost) != 1 || lost[0].Code != "package" {
		t.Fatalf("an unreadable identical sheet was not reported: %+v", lost)
	}
	// Only the explicit option of a person's save leaves that sheet's XML out.
	if lost := craftWorkbookPartsLostWith(t.Context(), raw, raw, craftSpeedEdits("'S1'!A1"), craftWorkbookPartsOptions{skipIdenticalSheetXML: true}); lost != nil {
		t.Fatalf("skip mode: %+v", lost)
	}
}

// Observers must see every sheet they address, identical or not: with an observer the
// base projection runs even in skip mode, and the realtime merge (its own projections)
// still reads the cells of an identical sheet.
func TestCraftWorkbookPartsLostSkipKeepsObservers(t *testing.T) {
	base, candidate := craftSpeedPair(t, 3, 10, map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`}})
	edits := craftSpeedEdits("'S1'!A1", "'S2'!A2")
	seen := map[string]int{}
	edits.observe = func(sheet string, _, _ int, _ [32]byte) error { seen[sheet]++; return nil }
	if lost := craftWorkbookPartsLostWith(t.Context(), base, candidate, edits, craftWorkbookPartsOptions{skipIdenticalSheetXML: true}); lost != nil {
		t.Fatalf("refused: %v", lost)
	}
	if seen["S2"] == 0 {
		t.Fatalf("the observer did not see the identical sheet: %v", seen)
	}
	formulas := map[string]int{}
	edits.observe = nil
	edits.observeFormula = func(sheet string, _, _ int, _ craftCellXML) error { formulas[sheet]++; return nil }
	if lost := craftWorkbookPartsLostWith(t.Context(), base, candidate, edits, craftWorkbookPartsOptions{skipIdenticalSheetXML: true}); lost != nil {
		t.Fatalf("refused: %v", lost)
	}
	if formulas["S2"] == 0 {
		t.Fatalf("the formula observer did not see the identical sheet: %v", formulas)
	}
	inputs, err := craftRealtimeInputs(base, craftSpeedEdits("'S2'!A2"), craftRealtimeCellLimit)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("realtime inputs of an identical sheet: %v %v", inputs, err)
	}
	if changed, err := craftRealtimeChangedCells(base, candidate, craftSpeedEdits("'S1'!A1", "'S2'!A2")); err != nil || len(changed) != 1 || changed[0].sheet != "S1" {
		t.Fatalf("realtime changed cells: %+v %v", changed, err)
	}
}

// BenchmarkCraftWorkbookPartsLost: six sheets of 20 000 rows, one cell edited on one
// sheet, as a person's save sends it. Every mode first runs the save's own archive check of
// the candidate, as saveWorkbook does; "full" is the save's check before this change.
func BenchmarkCraftWorkbookPartsLost(b *testing.B) {
	base, candidate := craftSpeedPair(b, 6, 20_000, map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`}})
	edits := craftWorkbookHumanEdits([]byte(`[{"command":"touched","params":{"range":"'S1'!A1"}}]`))
	b.Logf("xlsx %d bytes", len(base))
	for _, mode := range craftSpeedModes {
		b.Run(strings.NewReplacer(" ", "_", "'", "").Replace(mode.name), func(b *testing.B) {
			var timing craftWorkbookPartsTiming
			opts := mode.opts
			opts.timing = &timing
			ctx := context.Background()
			b.SetBytes(int64(len(candidate)))
			b.ResetTimer()
			for b.Loop() {
				if err := craftWorkbookValidate(ctx, candidate); err != nil {
					b.Fatal(err)
				}
				if lost := craftWorkbookPartsLostWith(ctx, base, candidate, edits, opts); lost != nil {
					b.Fatal(lost)
				}
			}
			n := float64(b.N)
			b.ReportMetric(float64(timing.packageCheck.Milliseconds())/n, "package_check_ms/op")
			b.ReportMetric(float64(timing.zipHash.Milliseconds())/n, "zip_hash_ms/op")
			b.ReportMetric(float64(timing.baseXML.Milliseconds())/n, "base_xml_ms/op")
			b.ReportMetric(float64(timing.candidateXML.Milliseconds())/n, "candidate_xml_ms/op")
		})
	}
}

// A person's save writes one debug timing line with the fidelity phases, the sheet counts
// and the client's attempt id as op_id; without an attempt id the server names the save.
func TestWorkbookSaveTimingLineSplitsTheFidelityCheck(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	base, candidate := craftSpeedPair(t, 3, 10, map[int]map[string]string{1: {"A1": `<c r="A1"><v>42</v></c>`}})
	rig := workbookDocumentsFixture(t, base)
	scope := `["'S1'!A1"]`
	rig.touched = &scope
	if w := rig.saveAttempt(candidate, "1", workbookHash(candidate), "doc-1:8", "attempt-0001"); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `msg="sheet save timing"`) {
			line = l
		}
	}
	for _, field := range []string{"op_id=attempt-0001", "outcome=saved", "changed_sheets=1", "unchanged_sheets=2",
		"touched_sheets_ms=", "package_check_ms=", "zip_hash_ms=", "base_xml_ms=", "candidate_xml_ms=", "formula_check_ms=", "scalar_cache_ms=", "parts_lost_ms="} {
		if !strings.Contains(line, field) {
			t.Fatalf("timing line lacks %s: %q", field, line)
		}
	}
	if id := craftWorkbookSaveOpID(""); !strings.HasPrefix(id, "srv-") || id == craftWorkbookSaveOpID("") {
		t.Fatalf("generated op_id: %q", id)
	}
}
