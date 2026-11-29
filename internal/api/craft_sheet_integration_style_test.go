//go:build linux && real_gridcraft_engine

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestHostedGridcraftPreservesInheritedStyles(t *testing.T) {
	const contentTypes = "[Content_Types].xml"
	const workbook = "xl/workbook.xml"
	const rels = "xl/_rels/workbook.xml.rels"
	const worksheet = "xl/worksheets/sheet1.xml"
	const data = "xl/worksheets/sheet2.xml"
	const styles = "xl/styles.xml"
	const row = `<row r="2" s="3" customFormat="1">`
	const blankRow = `<row r="3" s="3" customFormat="1" ht="22" customHeight="1"`
	const disabledRow = `<row r="4" s="3" customFormat="0"`
	const cols = `<cols><col min="3" max="5" style="2" width="18" customWidth="1"/></cols>`
	const styleSheet = `<styleSheet xmlns="` + craftSpreadsheetNS + `"><cellXfs count="4"><xf numFmtId="0"/><xf numFmtId="2" applyNumberFormat="1"/><xf numFmtId="3" applyNumberFormat="1"/><xf numFmtId="2" applyNumberFormat="1"/></cellXfs></styleSheet>`
	base := realSheetTestNamedWorkbook(t, "Report", sitCells{"A2": "anchor"})
	parts := sitParts(t, base)
	source := realSheetTestNamedWorkbook(t, "Source Data", sitCells{
		"A2": "yes", "A3": "no", "A4": "yes", "B2": "3", "B3": "8", "B4": "5",
	})
	withContentTypes := strings.Replace(string(parts[contentTypes]), "</Types>",
		`<Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`, 1)
	withRelationships := strings.Replace(string(parts[rels]), "</Relationships>",
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/><Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`, 1)
	base = workbookEdited(t, base, "", map[string]string{
		contentTypes: withContentTypes,
		workbook:     strings.Replace(string(parts[workbook]), "</sheets>", `<sheet name="Source Data" sheetId="2" r:id="rId2"/></sheets>`, 1),
		rels:         withRelationships,
		data:         string(sitParts(t, source)[worksheet]),
		styles:       styleSheet,
		worksheet: `<worksheet xmlns="` + craftSpreadsheetNS + `"><dimension ref="A2:F4"/>` + cols +
			`<sheetData>` + row + `<c r="A2"><v>1</v></c><c r="B2"/><c r="D2" s="2"/><c r="E2"/><c r="F2" s="0"/></row>` +
			blankRow + "/>" + disabledRow + `/></sheetData></worksheet>`,
	})

	count := `=COUNTIFS('Source Data'!A2:A4,"yes")`
	sum := `=SUMIFS('Source Data'!B2:B4,'Source Data'!A2:A4,"yes")`
	manager := newRealSheetManager(t, nil, true)
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "styled", Version: 1, EnginePin: "test"}
	revision := func() ([]byte, error) { return base, nil }
	reader, release, err := manager.AcquireHostedReader(t.Context(), key, revision)
	if err != nil {
		t.Fatal(err)
	}
	for _, formula := range []string{count, sum} {
		raw, err := reader.HostedCall(t.Context(), "crewship.read", map[string]any{
			"name": "evaluate_formula", "arguments": map[string]any{"formula": formula},
		})
		if err != nil || !bytes.Contains(raw, []byte(`"ok":true`)) || !bytes.Contains(raw, []byte(`"isError":false`)) {
			t.Fatalf("evaluate: %s (%v)", raw, err)
		}
	}
	unique, err := reader.HostedCall(t.Context(), "crewship.read", map[string]any{
		"name":      "evaluate_formula",
		"arguments": map[string]any{"formula": `=TEXTJOIN("|",TRUE,UNIQUE('Source Data'!A2:A4))`},
	})
	if err != nil || !bytes.Contains(unique, []byte(CraftSheetReasonFormula)) {
		t.Fatalf("nested UNIQUE: %s (%v)", unique, err)
	}
	release()

	const address = "'Report'!B2:F4"
	snapshot := hostedGridcraftStyleWrite(t, manager, base, address, [][]any{
		{"count", count, "format", nil, "default"},
		{"sum", sum, 2, nil, 4},
		{5, 6, 7, 8, 9},
	})
	exported := sitParts(t, snapshot)
	xml := string(exported[worksheet])
	for _, want := range []string{row, blankRow + ">", disabledRow + ">", cols, `r="B2" s="3"`, `r="C2" s="3"`,
		`r="D2" s="2"`, `r="F2" s="0"`, `r="C3" s="3"`, `r="C4" s="2"`, `r="B4"><v>5</v>`} {
		if !strings.Contains(xml, want) {
			t.Errorf("export is missing %s", want)
		}
	}
	if !strings.Contains(xml, `<c r="E2"/>`) || strings.Contains(xml, `r="E3"`) {
		t.Error("literal null changed the representation of a blank cell")
	}
	if !bytes.Equal(exported[styles], []byte(styleSheet)) ||
		!bytes.Equal(exported[data], sitParts(t, source)[worksheet]) {
		t.Fatal("write changed the style part or the source worksheet")
	}
	engine := newRealSheetEngine(t)
	reopened, closeReopened, err := engine.Open(t.Context(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer closeReopened()
	for address, want := range map[string]float64{"'Report'!C2": 2, "'Report'!C3": 8, "'Report'!C4": 6} {
		cell, err := reopened.GetCell(t.Context(), address)
		if err != nil || cell.Value != want {
			t.Errorf("cold %s = %v, want %v (%v)", address, cell.Value, want, err)
		}
	}
}

func TestHostedGridcraftRecoversDependentFormulaCaches(t *testing.T) {
	const sheet = "xl/worksheets/sheet1.xml"
	const numericFormula = `<f>1/B2</f>`
	const textFormula = `<f>IF(B2&gt;0,"",1/B2)</f>`
	const untouched = `<c r="F2" t="e"><f>1/A2</f><v>#DIV/0!</v></c>`
	base := realSheetTestNamedWorkbook(t, "Report", sitCells{"A2": "0", "B2": "0"})
	worksheet := `<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData><row r="2"><c r="A2"><v>0</v></c><c r="B2"><v>0</v></c>` +
		`<c r="D2" t="e">` + numericFormula + `<v>#DIV/0!</v></c><c r="E2" t="e">` + textFormula + `<v>#DIV/0!</v></c>` +
		untouched + `</row></sheetData></worksheet>`
	base = workbookEdited(t, base, "", map[string]string{sheet: worksheet})
	manager := newRealSheetManager(t, nil, true)
	candidate := hostedGridcraftStyleWrite(t, manager, base, "'Report'!B2", [][]any{{2}})
	snapshot := sitParts(t, candidate)[sheet]
	for _, want := range []string{
		`<c r="D2" t="n">` + numericFormula + `<v>0.5</v></c>`,
		`<c r="E2" t="str">` + textFormula + `<v></v></c>`,
		untouched,
	} {
		if !bytes.Contains(snapshot, []byte(want)) {
			t.Errorf("snapshot is missing %s", want)
		}
	}
	reopened, release, err := newRealSheetEngine(t).Open(t.Context(), candidate)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for address, want := range map[string]any{"'Report'!D2": 0.5, "'Report'!E2": ""} {
		got, err := reopened.GetCell(t.Context(), address)
		if err != nil {
			t.Errorf("reopened %s: %v", address, err)
		} else if got.Value != want {
			t.Errorf("reopened %s: got %v, want %v", address, got.Value, want)
		}
	}
}

func hostedGridcraftStyleWrite(t *testing.T, manager *craftsession.Manager, base []byte, address string, values [][]any) []byte {
	t.Helper()
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "style-write", Version: 1, EnginePin: "test"}
	ctx := t.Context()
	writer, release, err := manager.OpenHostedWrite(ctx, key, func() ([]byte, error) { return base, nil })
	if err != nil {
		t.Fatalf("open hosted writer: %v", err)
	}
	defer release()
	call := map[string]any{"name": "write_range", "arguments": map[string]any{"range": address, "values": values}}
	prepared, err := writer.HostedCall(ctx, "crewship.prepare", call)
	var reply struct {
		OK   bool
		Plan json.RawMessage
	}
	if err != nil || json.Unmarshal(prepared, &reply) != nil || !reply.OK || len(reply.Plan) == 0 {
		t.Fatalf("prepare hosted write: %s (%v)", prepared, err)
	}
	call["plan"] = reply.Plan
	if raw, err := writer.HostedCall(ctx, "crewship.apply", call); err != nil || !bytes.Contains(raw, []byte(`"ok":true`)) {
		t.Fatalf("hosted write: %s (%v)", raw, err)
	}
	snapshot, err := writer.Snapshot(ctx)
	if err != nil {
		var refusal *craftsession.FidelityLossError
		if errors.As(err, &refusal) {
			t.Fatalf("snapshot hosted write: %+v", refusal.Parts)
		}
		t.Fatalf("snapshot hosted write: %v", err)
	}
	edits := craftWorkbookEdits{}
	if !edits.add(address) {
		t.Fatal("invalid edit scope")
	}
	if loss := craftWorkbookPartsLost(ctx, base, snapshot, edits); len(loss) != 0 {
		t.Fatalf("verify hosted write: %+v", loss)
	}
	return snapshot
}
