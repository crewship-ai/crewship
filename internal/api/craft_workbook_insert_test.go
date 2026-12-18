package api

import (
	"bytes"
	"strings"
	"testing"
)

func TestCraftBlankSheetInsertedBeforeScopedName(t *testing.T) {
	base := craftChartAddFixture(t, "base.xlsx")
	base = craftRezip(t, base, func(name string, b []byte) []byte {
		if name == "xl/workbook.xml" {
			return bytes.Replace(b, []byte("</sheets>"), []byte(`</sheets><definedNames><definedName name="Amount" localSheetId="0">Sales!$B$2</definedName></definedNames>`), 1)
		}
		return b
	}, nil)
	const part = "xl/worksheets/sheet2.xml"
	next := craftRezip(t, base, func(name string, b []byte) []byte {
		s := string(b)
		switch name {
		case "xl/workbook.xml":
			s = strings.Replace(s, `<sheets>`, `<sheets><sheet name="Graf" sheetId="2" r:id="rIdCrewSheet2"/>`, 1)
			s = strings.Replace(s, `localSheetId="0"`, `localSheetId="1"`, 1)
		case craftWorkbookRelsPart:
			s = strings.Replace(s, "</Relationships>", `<Relationship Id="rIdCrewSheet2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/></Relationships>`, 1)
		case craftContentTypesPart:
			s = strings.Replace(s, "</Types>", `<Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`, 1)
		}
		return []byte(s)
	}, map[string]string{part: craftBlankSheet})
	check := func(candidate []byte) bool {
		return craftWorkbookPartsLost(t.Context(), base, candidate, craftWorkbookHumanEdits(nil)) == nil
	}
	if !check(next) {
		t.Fatal("valid insertion refused")
	}
	if craftWorkbookPartsLost(t.Context(), base, next, craftWorkbookEdits{}) == nil {
		t.Fatal("cell path accepted structural change")
	}
	for _, key := range []string{"xl/workbook.xml", part, "xl/worksheets/sheet1.xml", craftContentTypesPart, craftWorkbookRelsPart, "xl/styles.xml"} {
		tampered := craftRezip(t, next, func(name string, b []byte) []byte {
			if name != key {
				return b
			}
			if name == "xl/workbook.xml" {
				return bytes.Replace(b, []byte(`localSheetId="1"`), []byte(`localSheetId="0"`), 1)
			}
			return append(b, ' ')
		}, nil)
		if check(tampered) {
			t.Errorf("accepted unrelated change to %s", key)
		}
	}
}
