package sheetpatch

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// Whatever a sheet has before its cells, what is put in comes in the order the
// format asks for: read from the file itself, not by the proof.
func TestPiecesInOrder(t *testing.T) {
	file, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	body := partsOfFile(t, file)[sheet1]
	from, to := strings.Index(body, "<sheetData"), strings.Index(body, "</sheetData>")
	open := body[strings.Index(body, "<worksheet"):]
	open = open[:strings.Index(open, ">")+1]
	tail := body[to+len("</sheetData>"):]
	order := []string{"sheetPr", "dimension", "sheetViews", "sheetFormatPr", "cols", "sheetData"}
	pieces := []string{`<sheetPr/>`, `<dimension ref="A1:Z99"/>`, `<sheetViews><sheetView workbookViewId="0"/></sheetViews>`, `<sheetFormatPr defaultRowHeight="15"/>`, `<cols><col min="2" max="3" width="12" customWidth="1"/></cols>`}
	tops := regexp.MustCompile(`<(sheetPr|dimension|sheetViews|sheetFormatPr|cols|sheetData)[ />]`)
	all := changes()
	asked := map[string]sheetproof.Sheet{}
	for i := 1; i < 8; i++ { // every choice of formats, widths and frozen rows
		var s sheetproof.Sheet
		if i&1 != 0 {
			s.Formats = all["formats"].Formats
		}
		if i&2 != 0 {
			s.Widths = all["widths"].Widths
		}
		if i&4 != 0 {
			s.Freeze = &sheetproof.Freeze{Rows: 1}
		}
		asked[strings.Repeat("|", i)] = s
	}
	for has := 0; has < 1<<len(pieces); has++ {
		for _, cells := range []string{body[from : to+len("</sheetData>")], `<sheetData/>`} {
			head := open
			for i, piece := range pieces {
				if has&(1<<i) != 0 {
					head += piece
				}
			}
			odd := edited(t, file, sheet1, body[strings.Index(body, "<worksheet"):], head+cells+tail)
			for name, s := range asked {
				out, err := Apply(t.Context(), odd, on(t, odd, s))
				if err != nil {
					t.Errorf("%s %s: %v", head[len(open):], name, err)
					continue
				}
				last := -1
				for _, m := range tops.FindAllStringSubmatch(partsOfFile(t, out)[sheet1], -1) {
					i := slices.Index(order, m[1])
					if i <= last {
						t.Errorf("%s %s: %s stands after %s", head[len(open):], name, m[1], order[last])
					}
					last = i
				}
			}
		}
	}
}

// A protection written in another way, or in words nobody knows, locks.
func TestUnclearProtectionsLock(t *testing.T) {
	file, err := os.ReadFile("testdata/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	all := changes()
	for lock, open := range map[string]bool{`sheet="on"`: false, `sheet="maybe"`: false, `sheet="true" formatCells="maybe" formatColumns="maybe"`: false,
		`sheet="1" formatCells="" formatColumns=""`: false, `sheet="1" formatCells="on" formatColumns="on"`: false,
		`sheet="on" formatCells="false" formatColumns="0"`: true, `sheet="false"`: true} {
		odd := edited(t, file, sheet1, `</sheetData>`, `</sheetData><sheetProtection `+lock+`/>`)
		for _, name := range []string{"format 1", "widths"} {
			_, err := Apply(t.Context(), odd, on(t, odd, all[name]))
			var no *Refused
			if open && err != nil || !open && (!errors.As(err, &no) || !strings.Contains(no.Why, "is protected")) {
				t.Errorf("%s, %s: %v", lock, name, err)
			}
		}
	}
}
