package sheetproof

import "testing"

// With zeroHeight an empty <row/> is what keeps a row visible.
func TestAnEmptyRowCountsWhereMissingRowsAreHidden(t *testing.T) {
	zero := []string{s1, `<sheetFormatPr defaultRowHeight="15"/>`, `<sheetFormatPr defaultRowHeight="15" zeroHeight="1"/>`}
	shown := append([]string{s1, `</row></sheetData>`, `</row><row r="8"/></sheetData>`}, zero...)
	a, b := pack(t, edit(t, full(), shown...)), pack(t, edit(t, full(), zero...))
	if err := Compare(t.Context(), a, b, Change{}); err == nil {
		t.Error("row 8 was visible, is hidden now, and nobody noticed")
	}
	if err := Compare(t.Context(), b, a, Change{}); err == nil {
		t.Error("row 8 was hidden, is visible now, and nobody noticed")
	}
}

// Where a change is asked for, its element is taken out before the comparison
// and its place and the rest of it are not looked at.
func TestWhatWasAskedForStandsWhereExcelNeedsIt(t *testing.T) {
	green, line := "00FF00", &Border{Edges: "all", Style: "thin"}
	const (
		pane = `<pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A2" sqref="A2"/>`
		tab  = `<sheetPr><tabColor rgb="FFFF0000"/></sheetPr>`
		thin = ` style="thin"><color indexed="64"/></`
	)
	for name, c := range map[string]struct {
		before, after []string
		want          Sheet
	}{
		"tab colour behind the page setup": {
			[]string{s1, tab, `<sheetPr><tabColor rgb="FFFF0000"/><pageSetUpPr fitToPage="1"/></sheetPr>`},
			[]string{s1, tab, `<sheetPr><pageSetUpPr fitToPage="1"/><tabColor rgb="FF00FF00"/></sheetPr>`}, Sheet{TabColor: &green}},
		"border lines out of order": {nil,
			[]string{s1, `<c r="A2" t="s">`, `<c r="A2" s="5" t="s">`, st, `</border></borders>`, `</border><border><bottom` + thin + `bottom><top` + thin + `top><right` + thin + `right><left` + thin + `left></border></borders>`,
				st, `</cellXfs>`, `<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1"/></cellXfs>`}, Sheet{Formats: []Format{{Area: Area{1, 2, 1, 2}, Border: line}}}},
		"a pane that is not there": {nil,
			[]string{s1, pane, `<pane ySplit="2" topLeftCell="A3" activePane="topRight" state="frozen"/><selection pane="topRight" activeCell="A3" sqref="A3"/>`}, Sheet{Freeze: &Freeze{Rows: 2}}},
		"rows that begin far below": {nil,
			[]string{s1, pane, `<pane ySplit="2" topLeftCell="A900" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A3" sqref="A3"/>`}, Sheet{Freeze: &Freeze{Rows: 2}}},
	} {
		c.want.Name, c.want.From = "Data", "Data"
		change := Change{Sheets: []Sheet{c.want, {Name: "Přehled", From: "Přehled"}}}
		if err := Compare(t.Context(), pack(t, edit(t, plainBook(t), c.before...)), pack(t, edit(t, plainBook(t), c.after...)), change); err == nil {
			t.Errorf("%s: it passes", name)
		}
	}
}

// The same changes written as Excel needs them pass.
func TestWhatWasAskedForPassesInOrder(t *testing.T) {
	const pane = `<pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A2" sqref="A2"/>`
	for _, now := range []string{
		`<pane ySplit="2" topLeftCell="A3" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A3" sqref="A3"/>`,
		`<pane ySplit="2" state="frozen"/>`,
	} {
		change := Change{Sheets: []Sheet{{Name: "Data", From: "Data", Freeze: &Freeze{Rows: 2}}, {Name: "Přehled", From: "Přehled"}}}
		if err := Compare(t.Context(), pack(t, plainBook(t)), pack(t, edit(t, plainBook(t), s1, pane, now)), change); err != nil {
			t.Errorf("%s: %v", now, err)
		}
	}
}
