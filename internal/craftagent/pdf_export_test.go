package craftagent

import (
	"strings"
	"testing"
)

func TestFindPDFText(t *testing.T) {
	long := "Druhá strana navazuje na první a drží stejné záhlaví"
	for name, c := range map[string]struct {
		pieces, pages []string
		found         int
	}{
		"line breaks and case": {[]string{"Faktura č. 12", "Kůň"}, []string{"FAKTURA\nč. 12\nkůň"}, 2},
		"ligature":             {[]string{"konﬁgurace"}, []string{"konfigurace"}, 1},
		"digits turned round":  {[]string{"−12"}, []string{"21"}, 0},
		"sign lost":            {[]string{"−12"}, []string{"12"}, 0},
		"sign added":           {[]string{"12"}, []string{"−12"}, 0},
		"part of a number":     {[]string{"12"}, []string{"2012 1,12 12,5 112"}, 0},
		"words turned round":   {[]string{"Praha Brno"}, []string{"Brno Praha"}, 0},
		"one place each":       {[]string{"12", "12", "12 hodin"}, []string{"12 hodin 12"}, 2},
		"a cell many times":    {[]string{"0", "0", "0"}, []string{"0 0", "0"}, 3},
		"over two pages":       {[]string{long}, []string{"Zpráva\nDruhá strana navazuje na\n1", "Zpráva\nprvní a drží stejné\nzáhlaví\n2"}, 1},
		"over three pages":     {[]string{long}, []string{"Druhá strana", "navazuje na první", "a drží stejné záhlaví"}, 1},
		"a page left out":      {[]string{long}, []string{"Druhá strana navazuje na", "nic", "první a drží stejné záhlaví"}, 0},
		"one word over":        {[]string{"cena 21"}, []string{"cena", "21"}, 0},
		"a taken middle":       {[]string{"a b dlouhé pokračování", "x a b y"}, []string{"x a b y", "dlouhé pokračování"}, 1},
		"nothing":              {nil, []string{"x"}, 0},
	} {
		if got := FindPDFText(c.pieces, c.pages); got.Found != c.found || got.Total != len(c.pieces) || got.Checked != got.Total {
			t.Errorf("%s: %+v, want %d", name, got, c.found)
		}
	}
}

// A search that ran out of its budget proves nothing, so it is not counted.
func TestFindPDFTextStopsUnfinished(t *testing.T) {
	pages := []string{strings.Repeat("a ab ", 2000), strings.Repeat("b ba ", 2000)}
	pieces := []string{"tohle v textu není vůbec", "a"}
	if got := findPDFText(pieces, pages, 1000); got.Total != 2 || got.Checked != 0 || got.Found != 0 {
		t.Errorf("%+v", got)
	}
	// Many places that all fail are paid for as well.
	if got := findPDFText([]string{"b"}, []string{strings.Repeat("ab", 1<<16)}, 1<<16); got.Checked != 0 {
		t.Errorf("%+v", got)
	}
	if got := findPDFText(pieces, pages, 1<<20); got.Checked != 2 || got.Found != 1 {
		t.Errorf("%+v", got)
	}
}

func TestFindPDFTextOfALongDocument(t *testing.T) {
	var pieces, pages []string
	for range 200 {
		var page strings.Builder
		for range 50 {
			pieces = append(pieces, "0", "Stejný odstavec o ničem")
			page.WriteString("0\nStejný odstavec\no ničem\n")
		}
		pages = append(pages, page.String())
	}
	if got := FindPDFText(pieces, pages); got.Found != len(pieces) {
		t.Errorf("%+v", got)
	}
}
