package sheetproof

import (
	"reflect"
	"strings"
	"testing"
)

const (
	oldRules = `<conditionalFormatting sqref="B2:B4"><cfRule type="cellIs" dxfId="0" priority="1" operator="greaterThan"><formula>100</formula></cfRule></conditionalFormatting>` +
		`<conditionalFormatting sqref="C2:C4"><cfRule type="expression" dxfId="0" priority="2"><formula>Data!C2&gt;1</formula></cfRule></conditionalFormatting>`
	oldValid = `<dataValidations count="1"><dataValidation type="list" sqref="D2:D4"><formula1>"Ano,Ne"</formula1></dataValidation></dataValidations>`
	oldDxfs  = `<dxfs count="1"><dxf><font><b/></font></dxf></dxfs>`
	pink     = `<dxf><fill><patternFill patternType="solid"><fgColor rgb="FFFFC7CE"/><bgColor rgb="FFFFC7CE"/></patternFill></fill></dxf>`
)

func cf(sqref, rule string) string {
	return `<conditionalFormatting sqref="` + sqref + `">` + rule + `</conditionalFormatting>`
}

func area(s string) Area { a, _ := ParseArea(s); return a }

func ruled(s Sheet) Change {
	s.Name, s.From = "Data", "Data"
	return Change{Sheets: []Sheet{s, {Name: "Přehled", From: "Přehled"}}}
}

func TestConditionalFormatsAreTheOnesAskedFor(t *testing.T) {
	// The engine numbers the formats anew; the old rules move down.
	const added = `<cfRule type="cellIs" dxfId="0" priority="1" operator="lessThan"><formula>5</formula></cfRule>`
	below := strings.NewReplacer(`priority="1"`, `priority="2"`, `priority="2"`, `priority="3"`, `dxfId="0"`, `dxfId="1"`).Replace(oldRules)
	dxfs := `<dxfs count="2">` + pink + `<dxf><font><b/></font></dxf></dxfs>`
	less := Rule{Area: area("B2:B9"), Kind: "cellIs", Operator: "lessThan", Values: []any{5.0}, Fill: "FFC7CE"}
	good := cf("B2:B9", added) + below
	for _, c := range []struct {
		name, rules, dxfs string
		want              []Rule
		ok                bool
	}{
		{"added", good, dxfs, []Rule{less}, true},
		{"missing", oldRules, oldDxfs, []Rule{less}, false},
		{"twice", good + cf("B2:B9", strings.Replace(added, `priority="1"`, `priority="4"`, 1)), dxfs, []Rule{less}, false},
		{"for other cells", strings.Replace(good, "B2:B9", "B2:B8", 1), dxfs, []Rule{less}, false},
		{"another comparison", strings.Replace(good, "lessThan", "lessThanOrEqual", 1), dxfs, []Rule{less}, false},
		{"another value", strings.Replace(good, "<formula>5<", "<formula>6<", 1), dxfs, []Rule{less}, false},
		{"another look", strings.Replace(good, `dxfId="0"`, `dxfId="1"`, 1), dxfs, []Rule{less}, false},
		{"a colour nobody asked for", good, strings.Replace(dxfs, `<bgColor rgb="FFFFC7CE"/>`, `<bgColor rgb="FF00FF00"/>`, 1), []Rule{less}, false},
		{"stops the others", strings.Replace(good, `priority="1"`, `priority="1" stopIfTrue="1"`, 1), dxfs, []Rule{less}, false},
		{"below the others", strings.NewReplacer(`priority="1"`, `priority="3"`, `priority="2"`, `priority="1"`, `priority="3"`, `priority="2"`).Replace(good), dxfs, []Rule{less}, false},
		{"one priority for two", strings.Replace(good, `priority="3"`, `priority="2"`, 1), dxfs, []Rule{less}, false},
		{"an old rule lost its look", strings.Replace(good, `dxfId="1"`, `dxfId="0"`, 1), dxfs, []Rule{less}, false},
		{"an old rule changed", strings.Replace(good, "<formula>100<", "<formula>10<", 1), dxfs, []Rule{less}, false},
		{"an old rule for other cells", strings.Replace(good, `sqref="C2:C4"`, `sqref="C2:C5"`, 1), dxfs, []Rule{less}, false},
		{"old rules changed places", strings.NewReplacer(`priority="2"`, `priority="3"`, `priority="3"`, `priority="2"`).Replace(good), dxfs, []Rule{less}, false},
		{"a format nobody uses", good, strings.Replace(dxfs, `</dxfs>`, `<dxf><font><i/></font></dxf></dxfs>`, 1), []Rule{less}, false},
		{"not asked for", good, dxfs, nil, false},
		{"taken off", strings.Replace(oldRules, cf("B2:B4", `<cfRule type="cellIs" dxfId="0" priority="1" operator="greaterThan"><formula>100</formula></cfRule>`), "", 1), oldDxfs, []Rule{{Area: area("B1:B9")}}, true},
		{"part taken off", strings.Replace(oldRules, `sqref="B2:B4"`, `sqref="B2 B4"`, 1), oldDxfs, []Rule{{Area: area("B3")}}, true},
		{"too much taken off", strings.Replace(oldRules, `sqref="B2:B4"`, `sqref="B2"`, 1), oldDxfs, []Rule{{Area: area("B3")}}, false},
		{"part of one that counts from its first cell", strings.Replace(oldRules, `sqref="C2:C4"`, `sqref="C3:C4"`, 1), oldDxfs, []Rule{{Area: area("C2")}}, false},
		{"all taken off", "", `<dxfs count="0"/>`, []Rule{{Area: area("A1:D9")}}, true},
		{"not taken off", oldRules, oldDxfs, []Rule{{Area: area("A1:D9")}}, false},
	} {
		after := edit(t, simpleBook(t), s1, oldRules, c.rules, st, oldDxfs, c.dxfs)
		if err := Compare(t.Context(), pack(t, simpleBook(t)), pack(t, after), ruled(Sheet{Rules: c.want})); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A table points to a format by its number, which then may not move.
	table := []string{"xl/tables/table1.xml", `name="a"/>`, `name="a" dataDxfId="0"/>`}
	after := edit(t, edit(t, simpleBook(t), s1, oldRules, good, st, oldDxfs, dxfs), table...)
	if err := Compare(t.Context(), pack(t, edit(t, simpleBook(t), table...)), pack(t, after), ruled(Sheet{Rules: []Rule{less}})); err == nil {
		t.Error("the format of a table moved")
	}
}

func TestEveryKindOfRule(t *testing.T) {
	b7 := area("B7:B9")
	const contains = `<cfRule type="containsText" dxfId="1" priority="1" operator="containsText" text="La&quot;te"><formula>NOT(ISERROR(SEARCH("La""te",B7)))</formula></cfRule>`
	const scale = `<cfRule type="colorScale" priority="1"><colorScale><cfvo type="min"/><cfvo type="percentile" val="50"/><cfvo type="max"/><color rgb="FF111111"/><color rgb="FF222222"/><color rgb="FF333333"/></colorScale></cfRule>`
	for _, c := range []struct {
		name, rule string
		want       Rule
		wrong      []string // old, new, …: each alone must not pass
	}{
		{"between", `<cfRule type="cellIs" dxfId="1" priority="1" operator="between"><formula>-1.5</formula><formula>5</formula></cfRule>`,
			Rule{Kind: "cellIs", Operator: "between", Values: []any{-1.5, 5.0}}, []string{"-1.5", "1.5", "<formula>5</formula>", ""}},
		{"a text", `<cfRule type="cellIs" dxfId="1" priority="1" operator="equal"><formula>"a ""b"""</formula></cfRule>`,
			Rule{Kind: "cellIs", Operator: "equal", Values: []any{`a "b"`}}, []string{`"a ""b"""`, `"a b"`}},
		{"contains", contains, Rule{Kind: "containsText", Values: []any{`La"te`}}, []string{"B7", "B8", `text="La&quot;te"`, `text="Late"`, `SEARCH`, `FIND`}},
		{"duplicate", `<cfRule type="duplicateValues" dxfId="1" priority="1"/>`, Rule{Kind: "duplicateValues"}, []string{"duplicateValues", "uniqueValues"}},
		{"bottom", `<cfRule type="top10" dxfId="1" priority="1" percent="1" bottom="1" rank="10"/>`, Rule{Kind: "top10", Rank: 10, Percent: true, Bottom: true}, []string{`percent="1"`, ``, `bottom="1"`, `bottom="0"`, `rank="10"`, `rank="1"`}},
		{"formula", `<cfRule type="expression" dxfId="1" priority="1"><formula>$B7&gt;AVERAGE($B$7:$B$9)</formula></cfRule>`, Rule{Kind: "expression", Values: []any{Formula("$B7>average($B$7:$B$9)")}}, []string{"$B7&gt;", "$B8&gt;"}},
		{"scale", scale, Rule{Kind: "colorScale", Colors: []string{"111111", "222222", "333333"}}, []string{`val="50"`, `val="40"`, "FF222222", "FF333333", `type="min"`, `type="num"`, `priority="1"`, `priority="1" dxfId="1"`}},
	} {
		c.want.Area = b7
		if c.want.Kind != "colorScale" {
			c.want.Fill = "FFC7CE"
		}
		try := func(rule string) error {
			dxfs := `<dxfs count="2"><dxf><font><b/></font></dxf>` + pink + `</dxfs>`
			if c.want.Kind == "colorScale" {
				dxfs = oldDxfs
			}
			below := strings.NewReplacer(`priority="1"`, `priority="2"`, `priority="2"`, `priority="3"`).Replace(oldRules)
			after := edit(t, simpleBook(t), s1, oldRules, cf("B7:B9", rule)+below, st, oldDxfs, dxfs)
			return Compare(t.Context(), pack(t, simpleBook(t)), pack(t, after), ruled(Sheet{Rules: []Rule{c.want}}))
		}
		if err := try(c.rule); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		for i := 0; i < len(c.wrong); i += 2 {
			changed := strings.Replace(c.rule, c.wrong[i], c.wrong[i+1], 1)
			if changed == c.rule || try(changed) == nil {
				t.Errorf("%s: passes with %q for %q", c.name, c.wrong[i+1], c.wrong[i])
			}
		}
	}
}

func TestValidationsAreTheOnesAskedFor(t *testing.T) {
	const old = `<dataValidation type="list" sqref="D2:D4"><formula1>"Ano,Ne"</formula1></dataValidation>`
	all := func(count string, list ...string) string {
		return `<dataValidations count="` + count + `">` + strings.Join(list, "") + `</dataValidations>`
	}
	const whole = `<dataValidation type="whole" allowBlank="1" showInputMessage="1" showErrorMessage="1" error="No" prompt="1 to 9" sqref="B2:B4"><formula1>1</formula1><formula2>9</formula2></dataValidation>`
	const list = `<dataValidation type="list" allowBlank="1" showErrorMessage="1" sqref="B2:B4"><formula1>'Přehled'!$A$1:$A$3</formula1></dataValidation>`
	number := Validation{Area: area("B2:B4"), Type: "whole", Operator: "between", Values: []any{1.0, 9.0}, Message: "1 to 9", Error: "No"}
	from := Validation{Area: area("B2:B4"), Type: "list", Values: []any{Formula("Přehled!$A$1:$A$3")}}
	over := number
	over.Area = area("D3")
	for _, c := range []struct {
		name, xml string
		want      []Validation
		ok        bool
	}{
		{"added", all("2", old, whole), []Validation{number}, true},
		{"in another order", all("2", whole, old), []Validation{number}, true},
		{"from cells", all("2", old, list), []Validation{from}, true},
		{"missing", oldValid, []Validation{number}, false},
		{"no error shown", all("2", old, strings.Replace(whole, `showErrorMessage="1"`, "", 1)), []Validation{number}, false},
		{"only a warning", all("2", old, strings.Replace(whole, `type="whole"`, `type="whole" errorStyle="warning"`, 1)), []Validation{number}, false},
		{"no arrow", all("2", old, strings.Replace(list, `type="list"`, `type="list" showDropDown="1"`, 1)), []Validation{from}, false},
		{"another limit", all("2", old, strings.Replace(whole, ">9<", ">8<", 1)), []Validation{number}, false},
		{"another comparison", all("2", old, strings.Replace(whole, `type="whole"`, `type="whole" operator="notBetween"`, 1)), []Validation{number}, false},
		{"another message", all("2", old, strings.Replace(whole, "1 to 9", "1 to 8", 1)), []Validation{number}, false},
		{"a cell more", all("2", old, strings.Replace(whole, "B2:B4", "B2:B5", 1)), []Validation{number}, false},
		{"a cell less", all("2", old, strings.Replace(whole, "B2:B4", "B2:B3", 1)), []Validation{number}, false},
		{"twice", all("3", old, whole, whole), []Validation{number}, false},
		{"the old one lost", all("1", whole), []Validation{number}, false},
		{"the old one changed", all("2", strings.Replace(old, "Ano", "Jo", 1), whole), []Validation{number}, false},
		{"over a part", all("2", strings.Replace(old, "D2:D4", "D2 D4", 1), strings.Replace(whole, "B2:B4", "D3", 1)), []Validation{over}, true},
		{"over a part, both", all("2", old, strings.Replace(whole, "B2:B4", "D3", 1)), []Validation{over}, false},
		{"taken off", "", []Validation{{Area: area("D1:D9")}}, true},
		{"not taken off", oldValid, []Validation{{Area: area("D1:D9")}}, false},
		{"not asked for", all("2", old, whole), nil, false},
		{"a wrong count", all("3", old, whole), []Validation{number}, false},
	} {
		after := edit(t, simpleBook(t), s1, oldValid, c.xml)
		if err := Compare(t.Context(), pack(t, simpleBook(t)), pack(t, after), ruled(Sheet{Validations: c.want})); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// Rules of a later version are not read, so nothing is added beside them.
	later := []string{s1, `<legacyDrawing r:id="rId1"/>`, `<legacyDrawing r:id="rId1"/><extLst><ext uri="{X}"><x14:dataValidations xmlns:x14="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main"/></ext></extLst>`}
	after := edit(t, edit(t, simpleBook(t), s1, oldValid, all("2", old, whole)), later...)
	if err := Compare(t.Context(), pack(t, edit(t, simpleBook(t), later...)), pack(t, after), ruled(Sheet{Validations: []Validation{number}})); err == nil {
		t.Error("beside rules of a later version")
	}
}

func TestWithout(t *testing.T) {
	left := without([]Area{area("A1:D9")}, area("B3:C4"))
	cells := 0
	for i, a := range left {
		cells += a.size()
		for _, b := range left[i+1:] {
			if a.meets(b) {
				t.Errorf("%s meets %s", a, b)
			}
		}
	}
	if cells != 36-4 {
		t.Errorf("%d cells left in %v", cells, left)
	}
	if got := without([]Area{area("A1:A3")}, area("A1:C9")); got != nil {
		t.Errorf("%v left", got)
	}
	for formula, want := range map[string]bool{"$C$5/2": false, "C5": true, "$C5>1": true, `"B2"`: false, "SUM($A:$A)": false, "SUM(A:A)": true, "'Q1 A2'!$B$2": false, "TODAY()": false, "$1:$3": false, "1:3": true} {
		if relative(formula) != want {
			t.Errorf("relative %s is %v", formula, !want)
		}
	}
}

func TestRulesOfASheet(t *testing.T) {
	o, err := Read(t.Context(), pack(t, simpleBook(t)))
	if err != nil {
		t.Fatal(err)
	}
	want := Rules{Formats: []RuleSpot{{[]Area{area("B2:B4")}, false}, {[]Area{area("C2:C4")}, true}}, Validations: []RuleSpot{{[]Area{area("D2:D4")}, false}}}
	if got := o.Sheets[0].Rules; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
}
