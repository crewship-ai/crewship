package api

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// lockedWorkbook is the foreign workbook with a lock on its first sheet, on its
// structure, or both.
func lockedWorkbook(t *testing.T, sheet, structure string) []byte {
	t.Helper()
	base, err := os.ReadFile("testdata/craft-foreign/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	parts, set := sitParts(t, base), map[string]string{}
	if sheet != "" {
		set["xl/worksheets/sheet1.xml"] = strings.Replace(string(parts["xl/worksheets/sheet1.xml"]), "</sheetData>", "</sheetData>"+sheet, 1)
	}
	if structure != "" {
		set["xl/workbook.xml"] = strings.Replace(string(parts["xl/workbook.xml"]), "<bookViews>", structure+"<bookViews>", 1)
	}
	return workbookEdited(t, base, "", set)
}

// lockCases: what each lock forbids. Excel writes an attribute only where it
// differs from what the format says a protected sheet locks.
var lockCases = []struct {
	name, sheet, structure         string
	chart, columns, rows, newSheet string
}{
	{name: "none"},
	{name: "as Excel protects", sheet: `<sheetProtection sheet="1" objects="1" scenarios="1"/>`, chart: "add_charts", columns: "columns", rows: "rows"},
	{name: "objects allowed", sheet: `<sheetProtection sheet="1" scenarios="1"/>`, columns: "columns", rows: "rows"},
	{name: "formats allowed", sheet: `<sheetProtection sheet="1" objects="1" formatColumns="0" formatRows="0"/>`, chart: "add_charts"},
	{name: "written as true", sheet: `<sheetProtection sheet="true" objects="true" formatColumns="false"/>`, chart: "add_charts", rows: "rows"},
	{name: "switched off", sheet: `<sheetProtection objects="1"/>`},
	{name: "switched off by a word", sheet: `<sheetProtection sheet="false" objects="1"/>`},
	{name: "unknown value", sheet: `<sheetProtection sheet="maybe" objects="maybe" formatColumns="maybe" formatRows=""/>`, chart: "add_charts", columns: "columns", rows: "rows"},
	{name: "unknown and allowed", sheet: `<sheetProtection sheet="" objects="0" formatColumns="0" formatRows="false"/>`},
	{name: "structure allowed", structure: `<workbookProtection lockStructure="0"/>`},
	{name: "structure unknown", structure: `<workbookProtection lockStructure="maybe"/>`, newSheet: "sheets"},
	{name: "structure", structure: `<workbookProtection lockStructure="1"/>`, newSheet: "sheets"},
}

func TestCraftWorkbookLocked(t *testing.T) {
	for _, c := range lockCases {
		base := lockedWorkbook(t, c.sheet, c.structure)
		for _, change := range []struct{ class, kind, sheet, want string }{
			{"add_charts", "format", "Data", c.chart}, {"lines", "columns", "Data", c.columns}, {"lines", "rows", "Data", c.rows}, {"sheets", "sheet", "New", c.newSheet},
			{"add_charts", "format", "Souhrn", ""}, {"lines", "columns", "Souhrn", ""},
		} {
			got, err := craftWorkbookLocked(base, change.class, change.kind, change.sheet)
			if err != nil || got != change.want {
				t.Errorf("%s, %s %s on %s: %q %v, want %q", c.name, change.class, change.kind, change.sheet, got, err, change.want)
			}
		}
	}
	if _, err := craftWorkbookLocked(lockedWorkbook(t, "", ""), "add_charts", "format", "No such"); err == nil {
		t.Error("a sheet that is not there has no lock")
	}
	r := gridCraftStructuralWhy(gridCraftAgentRefusal(CraftSheetReasonProtected), "insert_chart", nil, "add_charts")
	if r.Reason != "not_savable" || !strings.Contains(r.Message, "locks objects") || !strings.Contains(r.Hint, "Do not work around it") {
		t.Errorf("%+v", r)
	}
}

// What the file says is what the request is held to: the lock of a cell comes
// from its own format, then its row's, then its column's.
func TestLocksOfAWorkbookAreRead(t *testing.T) {
	base := lockedWorkbook(t, `<sheetProtection sheet="1" objects="1" formatColumns="0"/>`, `<workbookProtection lockStructure="1"/>`)
	styles := string(sitParts(t, base)["xl/styles.xml"])
	i := strings.Index(styles, "</cellXfs>")
	if i < 0 {
		t.Fatal("no cell formats")
	}
	n := strings.Count(styles[strings.Index(styles, "<cellXfs"):i], "<xf ")
	styles = regexp.MustCompile(`<cellXfs count="\d+"`).ReplaceAllString(styles[:i]+`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0" applyProtection="1"><protection locked="0"/></xf>`+styles[i:], `<cellXfs count="`+strconv.Itoa(n+1)+`"`)
	sheet := string(sitParts(t, base)["xl/worksheets/sheet1.xml"])
	sheet = strings.Replace(sheet, "</sheetData>", `<row r="90" s="`+strconv.Itoa(n)+`" customFormat="1"/><row r="91"><c r="B91" s="`+strconv.Itoa(n)+`"/></row></sheetData>`, 1)
	sheet = regexp.MustCompile(`<dimension ref="[^"]*"`).ReplaceAllString(sheet, `<dimension ref="A1:Z99"`)
	book, err := sheetproof.Read(t.Context(), workbookEdited(t, base, "", map[string]string{"xl/styles.xml": styles, "xl/worksheets/sheet1.xml": sheet}))
	if err != nil {
		t.Fatal(err)
	}
	l := book.Sheets[0].Locks
	if !book.Locked || !l.On || !l.Formats || l.Columns || !l.Objects || book.Sheets[1].Locks.On {
		t.Errorf("%v %+v", book.Locked, l)
	}
	for cell, want := range map[[2]int]bool{{1, 1}: true, {3, 90}: false, {2, 91}: false, {1, 91}: true, {5, 200}: true} {
		if l.Cell(cell[0], cell[1]) != want {
			t.Errorf("column %d row %d: locked %v", cell[0], cell[1], !want)
		}
	}
	if free := book.Sheets[1].Locks; free.Cell(1, 1) {
		t.Error("a cell of a sheet without protection is locked")
	}
}

// A protection nobody can read refuses every write before an engine opens the
// workbook, because the engine would take it for none.
func TestWritesRefuseAnUnknownProtection(t *testing.T) {
	for _, c := range []struct {
		sheet, structure string
		known            bool
	}{
		{"", "", true},
		{`<sheetProtection sheet="1"/>`, `<workbookProtection lockStructure="1"/>`, true},
		{`<sheetProtection sheet="on"/>`, `<workbookProtection lockStructure="false"/>`, true},
		{`<sheetProtection objects="1"/>`, `<workbookProtection/>`, true},
		{`<sheetProtection sheet="maybe"/>`, "", false},
		{`<sheetProtection sheet=""/>`, "", false},
		{"", `<workbookProtection lockStructure="maybe"/>`, false},
	} {
		base := lockedWorkbook(t, c.sheet, c.structure)
		if known, err := craftWorkbookLocksKnown(base); err != nil || known != c.known {
			t.Errorf("%s %s: known %v, %v", c.sheet, c.structure, known, err)
		}
		if c.known {
			continue
		}
		engine := &oneCellEngine{value: "5"}
		_, g, b, ctx := editScenario(t, base, engine)
		head := b.Document.Head
		for tool, params := range map[string]string{
			"write_range":     `{"range":"Data!A1","values":[[5]]}`,
			"set_cell":        `{"cell":"Data!A1","input":"5"}`,
			gridCraftEditTool: `{"sheets":[{"sheet":"Souhrn","cells":[{"at":"A1","values":[[5]]}]}]}`,
		} {
			raw, _ := json.Marshal(map[string]any{"name": tool, "arguments": json.RawMessage(params)})
			if _, reason := parseGridCraftMCPTool(raw, true); tool != gridCraftEditTool && reason != "" {
				t.Fatalf("%s: %s", tool, reason)
			}
			offered := editTool
			if tool != gridCraftEditTool {
				offered = craftagent.Tool{Name: tool, Access: craftagent.AccessWrite, Class: craftagent.ClassContent}
			}
			out, err := g.Commit(ctx, b, offered, craftagent.Call{Tool: tool, BaseVersion: head, RequestID: tool, Params: json.RawMessage(params)})
			if refusal := craftagent.AsRefusal(err); refusal != nil {
				out.Refusal = refusal
			} else if err != nil {
				t.Errorf("%s: %v", tool, err)
			}
			if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable {
				t.Errorf("%s with %s%s: %+v", tool, c.sheet, c.structure, out)
			}
		}
		if state, err := g.store.Read(ctx, g.e.grant.Scope); err != nil || state.LatestVersion != head || engine.runs != 0 {
			t.Errorf("version %d, %v, %d runs", state.LatestVersion, err, engine.runs)
		}
	}
}

// One locked cell refuses the whole batch before the engine runs, also when the
// named style of its format says the opposite.
func TestEditWorkbookRefusesABatchWithOneLockedCell(t *testing.T) {
	base := lockedWorkbook(t, `<sheetProtection sheet="1"/>`, "")
	parts := sitParts(t, base)
	styles, sheet := string(parts["xl/styles.xml"]), string(parts["xl/worksheets/sheet1.xml"])
	add := func(list, xfs string) (first int) {
		m := regexp.MustCompile(`<` + list + ` count="(\d+)"`).FindStringSubmatch(styles)
		if m == nil {
			t.Fatalf("no %s", list)
		}
		first, _ = strconv.Atoi(m[1])
		styles = strings.Replace(styles, m[0], `<`+list+` count="`+strconv.Itoa(first+strings.Count(xfs, "<xf "))+`"`, 1)
		styles = strings.Replace(styles, "</"+list+">", xfs+"</"+list+">", 1)
		return first
	}
	const core = `<xf numFmtId="0" fontId="0" fillId="0" borderId="0"`
	const locked, open = `<protection locked="1"/></xf>`, `<protection locked="0"/></xf>`
	style := add("cellStyleXfs", core+` applyProtection="1">`+open+core+` applyProtection="1">`+locked)
	of := func(i int) string { return ` xfId="` + strconv.Itoa(style+i) + `" applyProtection="1">` }
	first := add("cellXfs", core+of(1)+open+core+of(0)+locked+core+of(1)+`<protection locked="maybe"/></xf>`)
	s := func(i int) string { return `s="` + strconv.Itoa(first+i) + `"` }
	sheet = strings.Replace(sheet, "</sheetData>", `<row r="90"><c r="A90" `+s(0)+`/><c r="B90" `+s(1)+`/><c r="C90" `+s(2)+`/></row></sheetData>`, 1)
	sheet = regexp.MustCompile(`<dimension ref="[^"]*"`).ReplaceAllString(sheet, `<dimension ref="A1:Z99"`)
	base = workbookEdited(t, base, "", map[string]string{"xl/styles.xml": styles, "xl/worksheets/sheet1.xml": sheet})
	book, err := sheetproof.Read(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if l := book.Sheets[0].Locks; l.Cell(1, 90) || !l.Cell(2, 90) || !l.Cell(3, 90) {
		t.Fatalf("locked: %v %v %v", l.Cell(1, 90), l.Cell(2, 90), l.Cell(3, 90))
	}
	engine := &oneCellEngine{value: "5"}
	_, g, b, ctx := editScenarioMadeHere(t, base, engine)
	head := b.Document.Head
	for values, cell := range map[string]string{`[[1,2]]`: "B90", `[[1,null]]`: "B90"} {
		params := `{"sheets":[{"sheet":"Data","cells":[{"at":"A90","values":` + values + `}]}]}`
		out, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: head, RequestID: params, Params: json.RawMessage(params)})
		if err != nil || out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable {
			t.Errorf("%s: %+v %v", values, out, err)
			continue
		}
		if detail, _ := json.Marshal(out.Refusal.Detail); !strings.Contains(string(detail), cell+" is a locked cell") {
			t.Errorf("%s: %s", values, detail)
		}
	}
	if engine.runs != 0 {
		t.Errorf("the engine ran %d times", engine.runs)
	}
	if state, err := g.store.Read(ctx, g.e.grant.Scope); err != nil || state.LatestVersion != head {
		t.Errorf("version %d, %v", state.LatestVersion, err)
	}
}

// A person protected the workbook in the editor: the call says what is locked,
// runs no engine and saves nothing.
func TestEditWorkbookKeepsTheLocks(t *testing.T) {
	engine := &oneCellEngine{value: "5"}
	s, g, b, ctx := editScenarioMadeHere(t, lockedWorkbook(t, `<sheetProtection sheet="1" objects="1"/>`, `<workbookProtection lockStructure="1"/>`), engine)
	head := b.Document.Head
	for params, want := range map[string]string{
		`{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[5]]}]}]}`:   "A1 is a locked cell",
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A1","bold":true}]}]}`: "locks the format of cells",
		`{"sheets":[{"sheet":"Data","widths":[{"columns":"A","chars":9}]}]}`:   "locks column widths",
		`{"sheets":[{"sheet":"Data","charts":[{"chart":1,"delete":true}]}]}`:   "locks objects",
		`{"sheets":[{"name":"New"}]}`:                                          "structure of this workbook is protected",
	} {
		out, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: head, RequestID: params, Params: json.RawMessage(params)})
		if err != nil || out.Refusal == nil {
			t.Errorf("%s: %+v %v", params, out, err)
			continue
		}
		detail, _ := json.Marshal(out.Refusal.Detail)
		if out.Refusal.Reason != craftagent.ReasonNotSavable || !strings.Contains(string(detail), want) || !strings.Contains(out.Refusal.Message, "Nothing was changed") || !strings.Contains(out.Refusal.Hint, "Do not work around it") {
			t.Errorf("%s: %+v %s", params, out.Refusal, detail)
		}
	}
	if engine.runs != 0 {
		t.Errorf("the engine ran %d times", engine.runs)
	}
	if state, err := g.store.Read(ctx, g.e.grant.Scope); err != nil || state.LatestVersion != head {
		t.Errorf("version %d, %v", state.LatestVersion, err)
	}
	_ = s
}
