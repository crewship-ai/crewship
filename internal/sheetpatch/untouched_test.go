package sheetpatch

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

var styleNumber = regexp.MustCompile(` s="[0-9]+"`)

// Formats over cells with a text formatted in parts, newer data bars and
// sparklines: the text, the bars and their settings keep every byte, and so does
// all else in the sheet but the style numbers of its cells.
func TestWhatFormatsMustNotTouch(t *testing.T) {
	file, err := os.ReadFile("testdata/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	was := partsOfFile(t, file)
	out, err := Apply(t.Context(), file, on(t, file, sheetproof.Sheet{Formats: []sheetproof.Format{{Area: area("A1:D8"), Bold: p(true), Fill: p("FFE699")}, {Area: area("A11:D15"), Size: p(13.0)}}}))
	if err != nil {
		t.Fatal(err)
	}
	is := partsOfFile(t, out)
	if !strings.Contains(was["xl/sharedStrings.xml"], "<rPr><i/>") || is["xl/sharedStrings.xml"] != was["xl/sharedStrings.xml"] {
		t.Error("a text formatted in parts changed")
	}
	const end = "</sheetData>"
	before, after := was[sheet1], is[sheet1]
	tail := before[strings.Index(before, end):]
	for _, needs := range []string{"x14:dataBar ", "x14:negativeFillColor", "x14:axisColor", "x14:sparklineGroup "} {
		if !strings.Contains(tail, needs) {
			t.Fatalf("the sample has no %s", needs)
		}
	}
	if after[strings.Index(after, end):] != tail {
		t.Error("what follows the cells changed")
	}
	// Each cell there was keeps its text or formula, whatever its new format.
	cells := regexp.MustCompile(`(?s)<c [^>]*[^/]>.*?</c>`)
	old, now := cells.FindAllString(before, -1), strings.Join(cells.FindAllString(styleNumber.ReplaceAllString(after, ""), -1), "\n")
	if len(old) < 20 {
		t.Fatalf("%d cells", len(old))
	}
	for _, c := range old {
		if !strings.Contains(now, styleNumber.ReplaceAllString(c, "")) {
			t.Errorf("%s changed", c)
		}
	}
}
