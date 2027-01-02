package sheetproof

import (
	"strings"
	"testing"
)

// A chart over rows that grew ends in another cell and keeps its size. The
// same chart a row longer does not.
func TestChartOverRowsThatGrew(t *testing.T) {
	const dr = "xl/drawings/drawing1.xml"
	place := func(row, off string) string {
		return `<xdr:twoCellAnchor><xdr:from><xdr:col>1</xdr:col><xdr:colOff>0</xdr:colOff><xdr:row>0</xdr:row><xdr:rowOff>0</xdr:rowOff></xdr:from><xdr:to><xdr:col>8</xdr:col><xdr:colOff>304800</xdr:colOff><xdr:row>` + row + `</xdr:row><xdr:rowOff>` + off + `</xdr:rowOff></xdr:to><xdr:graphicFrame><xdr:xfrm><a:ext cx="4572000" cy="2743200"/></xdr:xfrm>`
	}
	const plain = `<xdr:twoCellAnchor><xdr:from><xdr:col>1</xdr:col><xdr:row>0</xdr:row></xdr:from><xdr:to><xdr:col>8</xdr:col></xdr:to><xdr:graphicFrame>`
	const s2 = "xl/worksheets/sheet2.xml"
	grown := func(to string) map[string]string {
		m := edit(t, plainBook(t), dr, plain, to)
		if strings.Contains(m[s2], `<row r="1">`) {
			m[s2] = strings.Replace(m[s2], `<row r="1">`, `<row r="1" ht="26.25">`, 1)
		} else {
			t.Fatal("no first row")
		}
		return m
	}
	base := pack(t, edit(t, plainBook(t), dr, plain, place("14", "76200")))
	want := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Formats: []Format{{Area: Area{1, 1, 1, 1}, Wrap: new(bool)}}}}}
	about := func(m map[string]string) string {
		err := Compare(t.Context(), base, pack(t, m), want)
		if err == nil {
			return ""
		}
		return err.Error()
	}
	if got := about(grown(place("13", "123825"))); strings.Contains(got, "drawing") || strings.Contains(got, "chart") {
		t.Errorf("the size it had: %s", got)
	}
	for name, to := range map[string]string{"longer": place("14", "123825"), "shorter": place("12", "0"), "wider": strings.Replace(place("13", "123825"), "<xdr:col>8<", "<xdr:col>9<", 1),
		"stated otherwise": strings.Replace(place("13", "123825"), "2743200", "2700000", 1)} {
		if got := about(grown(to)); !strings.Contains(got, "chart") && !strings.Contains(got, "drawing") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// The engine numbers the charts anew; two objects never share a number.
func TestNumberedObjects(t *testing.T) {
	a := numbered(&node{space: nsDraw, name: "cNvPr", attrs: []attr{{name: "id", value: "2"}, {name: "name", value: "Chart 1"}}})
	b := numbered(&node{space: nsDraw, name: "cNvPr", attrs: []attr{{name: "id", value: "3"}, {name: "name", value: "Chart 2"}}})
	c := numbered(&node{space: nsDraw, name: "cNvPr", attrs: []attr{{name: "id", value: "3"}, {name: "name", value: "Sales"}}})
	if attrsOf(a) != attrsOf(b) || attrsOf(a) == attrsOf(c) {
		t.Error(attrsOf(a), attrsOf(b), attrsOf(c))
	}
}
