package sheetedit

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

func blankWorkbook(t *testing.T) []byte {
	t.Helper()
	_, blank, ok := craftapps.Blank(craftapps.Sheet)
	if !ok {
		t.Fatal("no blank workbook")
	}
	return blank
}
