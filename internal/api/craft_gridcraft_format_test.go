package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestGridCraftFormatAppendsStylesAndPreservesCellInputs(t *testing.T) {
	const styles = `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><fonts count="1"><font><name val="Calibri"/><color theme="1"/></font></fonts><fills count="1"><fill><patternFill patternType="none"/></fill></fills><cellStyleXfs count="1"><xf fontId="0"/></cellStyleXfs><cellXfs count="1"><xf fontId="0" fillId="0" numFmtId="0" borderId="0" xfId="0"><alignment horizontal="center"/></xf></cellXfs></styleSheet>`
	const sheet = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="8"><c r="A8"><v>3</v></c><c r="B8"><f>A8+1</f><v>4</v></c><c r="C8" t="inlineStr"><is><t>hello</t></is></c></row></sheetData></worksheet>`
	area, ok := nativeAgentEngineRange(json.RawMessage(`"B8:C8"`))
	if !ok {
		t.Fatal("invalid test range")
	}
	on := true
	format := gridCraftRangeFormat{Bold: &on, Italic: &on, FillColor: "#336699", NumberFormat: "0.00"}
	editedStyles, editedSheet, count, err := formatGridCraftSheet(t.Context(), []byte(styles), []byte(sheet), area, format)
	if err != nil || count != 2 {
		t.Fatalf("format failed with %d changed cells and error %v", count, err)
	}
	for _, want := range []string{
		`<font><name val="Calibri"/><color theme="1"/></font>`,
		`<font><b/><i/><name val="Calibri"/><color theme="1"/></font>`,
		`<fgColor rgb="FF336699"/>`, `fontId="1" fillId="1" numFmtId="2"`,
		`borderId="0" xfId="0" applyFont="1" applyFill="1" applyNumberFormat="1"><alignment horizontal="center"/>`,
	} {
		if !bytes.Contains(editedStyles, []byte(want)) {
			t.Errorf("missing style XML %q", want)
		}
	}
	withoutStyles := strings.ReplaceAll(string(editedSheet), ` s="1"`, "")
	if withoutStyles != sheet || bytes.Count(editedSheet, []byte(` s="1"`)) != 2 {
		t.Fatal("format changed cells beyond the two style indices")
	}
	repeatStyles, repeatSheet, repeatCount, err := formatGridCraftSheet(t.Context(), editedStyles, editedSheet, area, format)
	if err != nil || repeatCount != 0 || !bytes.Equal(editedStyles, repeatStyles) || !bytes.Equal(editedSheet, repeatSheet) {
		t.Fatalf("applying the same format to the same cells was not a no-op: count=%d error=%v", repeatCount, err)
	}

	protected := strings.Replace(sheet, "</worksheet>", `<sheetProtection sheet="1"/></worksheet>`, 1)
	_, _, _, err = formatGridCraftSheet(t.Context(), []byte(styles), []byte(protected), area, format)
	if !errors.Is(err, errGridCraftFormatUnsupported) {
		t.Fatal("protected worksheet accepted an agent formatting operation")
	}

	parentFont := strings.Replace(styles, `<fonts count="1">`, `<fonts count="2"><font><color rgb="FFFF0000"/></font>`, 1)
	parentFont = strings.Replace(parentFont, `<cellStyleXfs count="1"><xf fontId="0"/>`, `<cellStyleXfs count="1"><xf fontId="1"/>`, 1)
	for _, inherited := range []string{
		strings.Replace(parentFont, `borderId="0" xfId="0"`, `borderId="0" xfId="0" applyFont="0"`, 1),
		parentFont,
	} {
		_, _, _, err := formatGridCraftSheet(t.Context(), []byte(inherited), []byte(sheet), area, format)
		if !errors.Is(err, errGridCraftFormatUnsupported) {
			t.Fatal("format accepted an inherited font with unproven effective properties")
		}
	}
}
