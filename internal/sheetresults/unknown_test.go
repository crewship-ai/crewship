package sheetresults

import (
	"reflect"
	"strings"
	"testing"
)

func knownFunction(name string) bool {
	return map[string]bool{"SUM": true, "IFERROR": true, "_XLFN.LAMBDA": true, "LAMBDA": true, "NOW": true}[strings.ToUpper(name)]
}

func TestUnknownFunctions(t *testing.T) {
	const names = `<definedNames><definedName name="Rate">MYFUNC(1)</definedName><definedName name="DOUBLE">_xlfn.LAMBDA(_xlpm.x,_xlpm.x*2)</definedName><definedName name="MACRO" function="1" vbProcedure="1">#NAME?</definedName></definedNames>`
	for formula, want := range map[string]string{
		"MYFUNC(A1)": "MYFUNC", "sum(A1)+IFERROR(MyFunc(1),0)": "MyFunc", "Rate*2": "MYFUNC", "MACRO(1)": "MACRO", "[1]!ADDIN(2)": "ADDIN", "'C:\\x.xla'!ADDIN(2)": "ADDIN",
		"SUM(A1:A3)": "", `"MYFUNC("&A1`: "", "'MYFUNC(1)'!A1": "", "Table1[MYFUNC(1)]": "", "DOUBLE(A1)": "", "_xlfn.LAMBDA(_xlpm.f,_xlpm.f(1))": "", "Rates*2": "", "(A1)*(A2)": "",
	} {
		file := testFile(t, names, `<row r="1"><c r="A1"><f>`+strings.ReplaceAll(formula, "&", "&amp;")+`</f><v>7</v></c></row>`)
		got, err := UnknownFunctions(file, knownFunction)
		var expected []UnknownFunction
		if want != "" {
			expected = []UnknownFunction{{"'Q4 & more'!A1", want}}
		}
		if err != nil || !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: %+v %v, want %+v", formula, got, err, expected)
		}
	}

	file := testFile(t, "", `<row r="1"><c r="A1"><f t="shared" ref="A1:A2" si="0">MYFUNC(B1)</f><v>7</v></c><c r="C1" t="e"><f>MYFUNC(1)</f><v>#NAME?</v></c></row><row r="2"><c r="A2"><f t="shared" si="0"/><v>8</v></c></row>`)
	got, err := UnknownFunctions(file, knownFunction)
	if want := []UnknownFunction{{"'Q4 & more'!A1", "MYFUNC"}, {"'Q4 & more'!A2", "MYFUNC"}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
}

// Only the cells shown names change. The formulas stay, and the file asks the
// next program to calculate, wherever it keeps that.
func TestWriteShown(t *testing.T) {
	const cells = `<row r="1"><c r="A1" s="4"><f>MYFUNC(2)</f><v>1234</v></c><c r="B1"><f>A1+1</f><v>1235</v></c><c r="C1"><f>IFERROR(MYFUNC(2),0)</f><v>1234</v></c><c r="D1"><f>1+1</f><v>9</v></c></row>`
	const want = `<row r="1"><c r="A1" s="4" t="e"><f>MYFUNC(2)</f><v>#NAME?</v></c><c r="B1" t="e"><f>A1+1</f><v>#NAME?</v></c><c r="C1"><f>IFERROR(MYFUNC(2),0)</f><v>0</v></c><c r="D1"><f>1+1</f><v>9</v></c></row>`
	result := from(map[string]Value{"A1": {Kind: Unknown}, "B1": {Kind: Unknown}, "C1": number(0), "D1": number(2)})
	shown := func(_, ref string) bool { return ref != "D1" }
	for calc, asks := range map[string]string{
		"": `<calcPr fullCalcOnLoad="1"/>`,
		`<definedNames><definedName name="x">1</definedName></definedNames>`: `</definedNames><calcPr fullCalcOnLoad="1"/>`,
		`<calcPr calcId="191029"/>`:                       `<calcPr calcId="191029" fullCalcOnLoad="1"/>`,
		`<calcPr fullCalcOnLoad="0" calcId="1"></calcPr>`: `<calcPr calcId="1" fullCalcOnLoad="1"></calcPr>`,
	} {
		out, done, err := WriteShown(testFile(t, calc, cells), result, result, shown)
		if err != nil {
			t.Fatal(err)
		}
		if got := testCells(t, out); got != want {
			t.Errorf("cells: %s", got)
		}
		if body := testParts(t, out)["xl/workbook.xml"]; !strings.Contains(body, asks) || strings.Count(body, "<calcPr") != 1 {
			t.Errorf("%s: %s", calc, body)
		}
		if len(done.Kept) != 3 || done.Changed != 3 || done.Unsaved != nil {
			t.Errorf("%+v", done)
		}
		if report, err := Scan(out); err != nil || !report.Requested {
			t.Errorf("%+v %v", report, err)
		}
		if again, _, err := WriteShown(out, result, result, func(_, ref string) bool { return ref != "D1" }); err != nil || testCells(t, again) != strings.Replace(want, "<v>9</v>", "<v>2</v>", 1) {
			t.Errorf("again: %s %v", testCells(t, again), err)
		}
	}
}

// A cell without any result gets what the engine answered and stays in doubt.
// One with a result keeps it.
func TestWriteShownAnswersWhatHasNoResult(t *testing.T) {
	const cells = `<row r="1"><c r="A1"><f>GETPIVOTDATA("Sales",$H$1)</f></c><c r="B1"><f t="array" ref="B1">SUM(C1:C2*D1:D2)</f></c><c r="E1"><f>GETPIVOTDATA("Sales",$H$1)</f><v>30</v></c><c r="F1"><f>1+1</f></c><c r="G1"><f>HELD()</f></c></row>`
	const want = `<row r="1"><c r="A1" t="e"><f>GETPIVOTDATA("Sales",$H$1)</f><v>#REF!</v></c><c r="B1"><f t="array" ref="B1">SUM(C1:C2*D1:D2)</f><v>7</v></c><c r="E1"><f>GETPIVOTDATA("Sales",$H$1)</f><v>30</v></c><c r="F1"><f>1+1</f><v>2</v></c><c r="G1"><f>HELD()</f></c></row>`
	ref := Value{Kind: Error, Text: "#REF!"}
	result := from(map[string]Value{"A1": {}, "B1": {}, "E1": {}, "F1": number(2)})
	answer := from(map[string]Value{"A1": ref, "B1": number(7), "E1": ref, "F1": number(2)})
	none := func(string, string) bool { return false }
	kept := []string{"'Q4 & more'!A1", "'Q4 & more'!B1", "'Q4 & more'!E1", "'Q4 & more'!G1"}
	file := testFile(t, "", cells)
	for range 2 { // the second time everything is there already
		out, done, err := WriteShown(file, result, answer, none)
		if err != nil || testCells(t, out) != want || !reflect.DeepEqual(done.Kept, kept) {
			t.Fatalf("%+v %v %s", done, err, testCells(t, out))
		}
		if report, err := Scan(out); err != nil || !report.Requested {
			t.Fatalf("%+v %v", report, err)
		}
		file = out
	}
	// The next calculation leaves them alone as well, and they stay in doubt.
	if out, done, err := Write(file, result); err != nil || testCells(t, out) != want || !reflect.DeepEqual(done.Kept, kept) {
		t.Fatalf("%+v %v", done, err)
	}
}

func TestCalling(t *testing.T) {
	file := testFile(t, `<definedNames><definedName name="Report">GETPIVOTDATA("Sales",$H$1)</definedName></definedNames>`,
		`<row r="1"><c r="A1"><f>IFERROR(getpivotdata("Sales",$H$1),0)</f><v>1</v></c><c r="B1" t="e"><f>GETPIVOTDATA("Sales",$H$1)</f><v>#NAME?</v></c><c r="C1"><f>Report*2</f></c><c r="D1"><f>SUM(A1:B1)</f></c><c r="E1"><f>"GETPIVOTDATA(1)"</f></c></row>`)
	calls, err := Calling(file, func(name string) bool { return strings.EqualFold(name, "GETPIVOTDATA") })
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]bool{"A1": true, "B1": true, "C1": true, "D1": false, "E1": false, "Z9": false} {
		if calls("Q4 & more", ref) != want {
			t.Errorf("%s: %t", ref, !want)
		}
	}
}
