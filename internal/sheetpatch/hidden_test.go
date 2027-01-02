package sheetpatch

import (
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// zeroHeight hides every row the file does not list. A row listed without
// hidden="1" shows, so a new one opens a row the person had hidden.
func TestNewRowsStayHiddenWhereMissingRowsAre(t *testing.T) {
	file, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	odd := edited(t, file, sheet1, `defaultRowHeight="15" />`, `defaultRowHeight="15" zeroHeight="1" />`)
	_, err = Apply(t.Context(), odd, on(t, odd, sheetproof.Sheet{Formats: []sheetproof.Format{{Area: area("A40:B41"), Bold: p(true)}}}))
	if err == nil || !strings.Contains(err.Error(), "row 40 would show") {
		t.Errorf("%v", err)
	}
	// Without rows of its own to write, the sheet takes the format.
	if _, err := Apply(t.Context(), odd, on(t, odd, sheetproof.Sheet{Formats: []sheetproof.Format{{Area: area("A1:B1"), Bold: p(true)}}})); err != nil {
		t.Error(err)
	}
}
