package sheetproof

import (
	"errors"
	"testing"
)

// What an agent tells a person of the two losses files from other programs meet
// most: the words name the thing, not how the file stores it.
func TestLossesInWords(t *testing.T) {
	rich := `<si><r><rPr><b/></rPr><t>tučně</t></r><r><t xml:space="preserve"> dál</t></r></si>`
	for want, c := range map[string]struct{ before, after []string }{
		"a part of its text has a format of its own, and saving would change that": {nil, []string{ss, rich, `<si><t>tučně dál</t></si>`}},
		"it shares one formula with other cells, and saving would write it out for each cell": {
			[]string{s1, `<c r="B5" s="1"><f>SUM(B2:B4)</f>`, `<c r="B5" s="1"><f t="shared" ref="B5" si="0">SUM(B2:B4)</f>`}, nil},
	} {
		err := Compare(t.Context(), pack(t, edit(t, full(), c.before...)), pack(t, edit(t, full(), c.after...)), Change{})
		var differs Differences
		if !errors.As(err, &differs) || differs[0].What != want {
			t.Errorf("%v, want %q", err, want)
		}
	}
}
