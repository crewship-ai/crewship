package cadcraft

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Dimension 222F of dimension.dxf is linked to nothing: from 0,500 to 700,900,
// its line through 300,900, 806 long. A new drawing of it that showed 999
// passed for a stretch that came nowhere near it.
func TestADimensionTheStretchDoesNotNameShowsItsSize(t *testing.T) {
	base := fixture(t, "dimension.dxf")
	const (
		ends = "14\n700.0\n 24\n900.0\n"
		size = "42\n806.225774829855\n"
		text = "\n  1\n806\n"
		at   = `"window":[[650,850],[750,950]],"delta":[100,0]`
		near = `"window":[[950,1450],[960,1460]],"delta":[100,0]`
		far  = `"window":[[80000,80000],[80010,80010]],"delta":[100,0]`
	)
	drawn := []byte(strings.ReplaceAll(string(base), "*D2", "*D4"))
	// The end at 700,900 moved by 100,0: the size is 894.427.
	moved := edited(t, edited(t, drawn, ends, "14\n800.0\n 24\n900.0\n"), size, "42\n894.427190999916\n")
	whole := edited(t, drawn, ends, "14\n800.0\n 24\n900.0\n")
	whole = edited(t, whole, "13\n0.0\n 23\n500.0\n", "13\n100.0\n 23\n500.0\n")
	whole = edited(t, whole, "10\n300.0\n 20\n900.0\n", "10\n400.0\n 20\n900.0\n")
	typed := func(raw []byte, text string) []byte {
		stored := size
		if !strings.Contains(string(raw), size) {
			stored = "42\n894.427190999916\n"
		}
		return edited(t, raw, " "+stored, "  1\n"+text+"\n "+stored)
	}
	shows := func(raw []byte, s string) []byte { return edited(t, raw, text, "\n  1\n"+s+"\n") }
	for name, c := range map[string]struct {
		base, result []byte
		params       string
		ok           bool
	}{
		"drawn the same":                       {base, drawn, near, true},
		"drawn the same, far from it":          {base, drawn, far, false},
		"another stored size, far from it":     {base, edited(t, drawn, size, "42\n999.0\n"), far, false},
		"another stored size, near it":         {base, edited(t, drawn, size, "42\n999.0\n"), near, false},
		"a text typed, far from it":            {base, typed(drawn, "999"), far, false},
		"a text typed, near it":                {base, typed(drawn, "999"), near, false},
		"another style, near it":               {base, edited(t, drawn, size+"  3\nStandard\n", size+"  3\nISO-25\n"), near, false},
		"another style, an end moved":          {base, edited(t, shows(moved, "894"), "42\n894.427190999916\n  3\nStandard\n", "42\n894.427190999916\n  3\nISO-25\n"), at, false},
		"moved whole by a fence far away":      {base, whole, `"fence":[[80000,80000],[80010,80010]],"delta":[100,0]`, false},
		"another text, away from it":           {base, shows(drawn, "999"), near, false},
		"another text, its points in the area": {base, shows(drawn, "999"), at, false},
		"another line, away from it":           {base, edited(t, drawn, "-39.69111506854673", "-139.69111506854673"), near, false},
		"another colour of its text":           {base, edited(t, drawn, "8\n0\n 62\n2\n100\nAcDbMText\n 10\n151", "8\n0\n 62\n1\n100\nAcDbMText\n 10\n151"), near, false},
		"an end moved":                         {base, shows(moved, "894"), at, true},
		"an end moved, with formatting":        {base, shows(moved, `\A1;{\H1x;894}`), at, true},
		"an end moved, the old size":           {base, moved, at, false},
		"an end moved, a wrong size":           {base, shows(moved, "895"), at, false},
		"an end moved, a word added":           {base, shows(moved, "894 mm"), at, false},
		"an end moved, the old stored size":    {base, shows(edited(t, moved, "42\n894.427190999916\n", size), "894"), at, false},
		"an end moved, away from the area":     {base, shows(moved, "894"), near, false},
		"an end moved, another distance":       {base, shows(moved, "894"), `"window":[[650,850],[750,950]],"delta":[20,0]`, false},
		"an end moved, the other way":          {base, shows(moved, "894"), `"window":[[650,850],[750,950]],"from":[100,0],"to":[0,0]`, false},
		"an end moved, from and to":            {base, shows(moved, "894"), `"window":[[650,850],[750,950]],"from":[5,5],"to":[105,5]`, true},
		"an end moved, in a polygon":           {base, shows(moved, "894"), `"polygon":[[650,850],[750,850],[750,950],[650,950]],"delta":[100,0]`, true},
		"an end on the edge moved":             {base, shows(moved, "894"), `"window":[[700,850],[750,950]],"delta":[100,0]`, true},
		"an end in the area stayed":            {base, shows(moved, "894"), `"window":[[-10,450],[750,950]],"delta":[100,0]`, false},
		"moved whole, an end out of the area":  {base, whole, at, false},
		"moved whole by a window":              {base, whole, `"window":[[-10,450],[750,950]],"delta":[100,0]`, true},
		"moved whole by a fence":               {base, whole, `"fence":[[0,0],[700,950]],"delta":[100,0]`, true},
		"the same, from and to":                {base, whole, `"fence":[[0,0],[700,950]],"from":[0,0],"to":[100,0]`, true},
		"moved by a fence, another distance":   {base, whole, `"fence":[[0,0],[700,950]],"delta":[50,0]`, false},
		"one end moved by a fence":             {base, shows(moved, "894"), `"fence":[[0,0],[700,950]],"delta":[100,0]`, false},
		"text typed by hand stays":             {shows(typed(base, "about"), "about"), shows(typed(moved, "about"), "about"), at, true},
		"text typed by hand replaced":          {shows(typed(base, "about"), "about"), shows(typed(moved, "about"), "894"), at, false},
		"typed text around the size":           {shows(typed(base, "<> mm"), "806 mm"), shows(typed(moved, "<> mm"), "894 mm"), at, true},
		"the typed text lost":                  {shows(typed(base, "<> mm"), "806 mm"), shows(moved, "894 mm"), at, false},
	} {
		err := verify("stretch", json.RawMessage("{"+c.params+"}"), c.base, c.result)
		if (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
}

// A dimension is made of its style and its own settings; the size it has to
// show follows them.
func TestTheSizeOfEachKindOfDimension(t *testing.T) {
	style := []group{{271, "2"}, {144, "2"}}
	for name, c := range map[string]struct {
		groups []group
		size   float64
		ok     bool
	}{
		"rotated":           {[]group{{70, "32"}, {13, "0"}, {23, "0"}, {14, "3"}, {24, "4"}, {50, "90"}}, 8, true},
		"aligned":           {[]group{{70, "33"}, {13, "0"}, {23, "0"}, {14, "3"}, {24, "4"}}, 10, true},
		"its own factor":    {[]group{{70, "33"}, {13, "0"}, {23, "0"}, {14, "3"}, {24, "4"}, {1001, "ACAD"}, {1000, "DSTYLE"}, {1002, "{"}, {1070, "144"}, {1040, "10"}, {1002, "}"}}, 50, true},
		"for paper only":    {[]group{{70, "33"}, {13, "0"}, {23, "0"}, {14, "3"}, {24, "4"}, {1001, "ACAD"}, {1000, "DSTYLE"}, {1002, "{"}, {1070, "144"}, {1040, "-10"}, {1002, "}"}}, 5, true},
		"radius":            {[]group{{70, "36"}, {10, "1"}, {20, "1"}, {15, "4"}, {25, "5"}}, 10, true},
		"diameter":          {[]group{{70, "35"}, {10, "0"}, {20, "0"}, {15, "6"}, {25, "8"}}, 20, true},
		"ordinate x":        {[]group{{70, "102"}, {10, "1"}, {20, "1"}, {13, "4"}, {23, "9"}}, 6, true},
		"ordinate y":        {[]group{{70, "38"}, {10, "1"}, {20, "1"}, {13, "4"}, {23, "9"}}, 16, true},
		"angle of 3 points": {[]group{{70, "37"}, {13, "1"}, {23, "0"}, {14, "0"}, {24, "1"}, {15, "0"}, {25, "0"}, {42, "1.5707963"}}, 90, true},
		"the other side":    {[]group{{70, "37"}, {13, "1"}, {23, "0"}, {14, "0"}, {24, "1"}, {15, "0"}, {25, "0"}, {42, "4.7123889"}}, 270, true},
		"angle of 2 lines":  {[]group{{70, "34"}, {13, "0"}, {23, "0"}, {14, "1"}, {24, "0"}, {15, "0"}, {25, "0"}, {10, "1"}, {20, "1"}, {42, "2.3561945"}}, 135, true},
		"arc length":        {[]group{{70, "33"}, {13, "0"}, {23, "0"}, {14, "3"}, {24, "4"}, {1001, "CADCRAFT"}, {1000, "ARCLEN"}}, 0, false},
	} {
		e := &entity{Type: "DIMENSION", Groups: append([]group{{3, "Mine"}}, c.groups...)}
		size, ok := dimensionSize(&drawing{Tables: map[string][]group{"DIMSTYLE/MINE": style}}, e)
		if ok != c.ok || math.Abs(size-c.size) > 1e-6 {
			t.Errorf("%s: %v %v", name, size, ok)
		}
	}
}

func TestNumbersOfADimensionAreRead(t *testing.T) {
	for text, want := range map[string]float64{
		`1'-2 1/2"`: 14.5, `2'`: 24, `0'-3"`: 3, `1/2"`: .5, `2 3/4`: 2.75, `1'-0 1/4"`: 12.25, `3'-6.50"`: 42.5,
	} {
		if words, numbers := (numberFormat{pattern: feetInchesNumber}).split(text); len(numbers) != 1 || numbers[0].value != want {
			t.Errorf("%s: %v %v", text, words, numbers)
		}
	}
	for text, want := range map[string]float64{"806": 806, "R8,5": 8.5, ".25 mm": .25, "1.5E+03": 1500} {
		if words, numbers := (numberFormat{pattern: decimalNumber}).split(text); len(numbers) != 1 || numbers[0].value != want {
			t.Errorf("%s: %v %v", text, words, numbers)
		}
	}
}
