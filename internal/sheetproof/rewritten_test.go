package sheetproof

import (
	"errors"
	"strings"
	"testing"
)

func TestRewrites(t *testing.T) {
	book := func(cells string) []byte {
		return pack(t, edit(t, listBook(t), s1, `<c r="D3" t="b"><v>1</v></c>`, cells))
	}
	moved := func(file []byte) map[string][]Moved {
		b, err := readBook(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		m, err := b.shift(t.Context(), map[string][]Lines{"Data": {{At: 2, Count: 2}}})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	at := []Place{{"Data", 4, 5}}
	for name, c := range map[string]struct {
		cell  string
		value any
		why   string
	}{
		"a number":     {`<c r="D3"><f>1/4</f><v>0.25</v></c>`, 0.25, ""},
		"true":         {`<c r="D3" t="b"><f>1=1</f><v>1</v></c>`, true, ""},
		"a text":       {`<c r="D3" t="str"><f>"a"&amp;"b"</f><v>ab</v></c>`, "ab", ""},
		"an error":     {`<c r="D3" t="e"><f>1/0</f><v>#DIV/0!</v></c>`, nil, "gives the error #DIV/0!"},
		"no text":      {`<c r="D3" t="str"><f>""</f><v></v></c>`, nil, "can't be held"},
		"like formula": {`<c r="D3" t="str"><f>"="&amp;"1"</f><v>=1</v></c>`, nil, "can't be held"},
		"the time":     {`<c r="D3"><f>NOW()</f><v>1</v></c>`, nil, "depends on the time"},
	} {
		file := book(c.cell)
		all, why, err := Rewrites(t.Context(), file, moved(file), at)
		switch {
		case err != nil:
			t.Errorf("%s: %v", name, err)
		case c.why != "":
			if !strings.Contains(why, c.why) || !strings.Contains(why, "'Data'!D5") {
				t.Errorf("%s: %q", name, why)
			}
		case why != "" || len(all) != 1 || all[0].Value != c.value || all[0].Was != (Place{"Data", 4, 3}) || all[0].Now != at[0] || all[0].Formula == "":
			t.Errorf("%s: %q %+v", name, why, all)
		}
	}
	file := book(`<c r="D3"><v>1</v></c>`)
	if _, _, err := Rewrites(t.Context(), file, moved(file), at); !errors.Is(err, ErrNoFormula) {
		t.Errorf("a value: %v", err)
	}
}
