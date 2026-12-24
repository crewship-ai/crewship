package api

import (
	"os"
	"strings"
	"testing"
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
