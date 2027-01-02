package sheetproof

import (
	"strings"
	"testing"
)

// Excel calls a file with its elements out of order damaged; the engine doesn't.
func TestElementsOutOfOrder(t *testing.T) {
	merges := `<mergeCells count="1"><mergeCell ref="A6:C6"/></mergeCells>`
	if !strings.Contains(full()[s1], merges) {
		t.Fatal("the sample changed")
	}
	swapped := []string{s1, merges, ``, s1, `<sheetData>`, merges + `<sheetData>`}
	for name, edits := range map[string][]string{
		"a sheet": swapped,
		"styles":  {st, `<fonts `, `<colors/><fonts `},
	} {
		if err := Compare(t.Context(), pack(t, full()), pack(t, edit(t, full(), edits...)), Change{}); err == nil || !strings.Contains(err.Error(), "order Excel needs") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A file that came that way can still be changed.
	odd := pack(t, edit(t, full(), swapped...))
	if err := Compare(t.Context(), odd, odd, Change{}); err != nil {
		t.Error(err)
	}

	// An old fault on one sheet hides no new one on another, whatever files the
	// two are in.
	fault := []string{s2, `<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup orientation="portrait"/>`, `<pageSetup orientation="portrait"/><pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/>`}
	both := append([]string{s1, `<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup orientation="landscape"/>`, `<pageSetup orientation="landscape"/><pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/>`}, fault...)
	names := []string{wb, `name="Data" sheetId="1" r:id="rId1"`, `name="Data" sheetId="1" r:id="rId2"`, wb, `name="Přehled" sheetId="2" r:id="rId2"`, `name="Přehled" sheetId="2" r:id="rId1"`}
	// moved puts each sheet into the file of the other.
	moved := func(parts map[string]string) map[string]string {
		parts[s1], parts[s2] = parts[s2], parts[s1]
		r1, r2 := "xl/worksheets/_rels/sheet1.xml.rels", "xl/worksheets/_rels/sheet2.xml.rels"
		parts[r1], parts[r2] = parts[r2], parts[r1]
		return edit(t, parts, names...)
	}
	before := pack(t, edit(t, full(), fault...))
	if err := Compare(t.Context(), before, pack(t, moved(edit(t, full(), fault...))), Change{}); err != nil {
		t.Errorf("the same fault in a file of another name: %v", err)
	}
	for name, after := range map[string]map[string]string{"same files": edit(t, full(), both...), "files swapped": moved(edit(t, full(), both...))} {
		err := Compare(t.Context(), before, pack(t, after), Change{})
		if err == nil || !strings.Contains(err.Error(), `sheet "Data": its parts are not in the order Excel needs, pageMargins stands after pageSetup`) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
