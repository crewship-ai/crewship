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
}
