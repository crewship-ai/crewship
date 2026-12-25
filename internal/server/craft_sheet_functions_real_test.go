//go:build (linux || darwin) && real_gridcraft_engine

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func sheetNumber(t *testing.T, file []byte, sheet, column, row int) float64 {
	t.Helper()
	book, err := sheetproof.Read(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseFloat(book.Sheets[sheet].Shows(column, row), 64)
	if err != nil {
		t.Fatalf("column %d, row %d: %v", column, row, err)
	}
	return n
}

// Each function for times, working days, loans and the like is written into a cell
// without a format of its own, saved and accepted by the comparison.
func TestRealEngineWritesEveryNewFunction(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for _, f := range []string{
		"TIME(8,30,0)", "HOUR(0.5)", "MINUTE(0.5)", "SECOND(0.5)", "WEEKDAY(46381)", "WEEKNUM(46381)", "ISOWEEKNUM(46381)", "NETWORKDAYS(46357,46387)", "WORKDAY(46357,5)",
		`DATEDIF(46357,46387,"D")`, "DAYS(46387,46357)", `TIMEVALUE("8:30")`, "PMT(0.01,12,1000)", "IPMT(0.01,1,12,1000)", "PPMT(0.01,1,12,1000)", "PV(0.01,12,-100)",
		"FV(0.01,12,-100)", "NPER(0.01,-100,1000)", "RATE(12,-100,1000)", "NPV(0.1,100,200)", "IRR(A1:A3)", "CEILING(2.5,1)", "FLOOR(2.5,1)", "MROUND(10,3)", "TRUNC(2.7)", "SIGN(-2)",
		"STDEV(1,2,3)", "VAR(1,2,3)", "PERCENTILE(A1:A3,0.5)", "QUARTILE(A1:A3,1)", "MODE(1,1,2)", "AVERAGEA(1,2)", "ISERR(1/0)", "ISNA(1/0)", "ISEVEN(2)", "ISODD(2)", `REPT("ab",2)`, `REPLACE("abc",1,1,"x")`, "CHAR(65)",
		"TIME(8,0,0)+1", "WORKDAY(46357,5)-1", "-PMT(0.01,12,1000)",
	} {
		formula, _ := json.Marshal("=" + f)
		if _, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[-100],[60],[70]]},{"at":"C1","values":[[`+string(formula)+`]]}]}]}`); err != nil {
			t.Errorf("=%s: %v", f, err)
		}
	}
}

// The engine gives the time between two times the look of a time of day. The
// refusal names the formats to send, and each of them is taken.
func TestRealEngineTimeBetweenTimes(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const call = `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"C1","values":[["=TIME(17,0,0)-TIME(8,0,0)"]]}]`
	_, err := editWorkbook(t, e, blank, call+`}]}`)
	if err == nil {
		t.Fatal("taken without a format")
	}
	for _, format := range []string{"[h]:mm", "h:mm", "0.00", "d.m.yyyy"} {
		if !strings.Contains(err.Error(), `"`+format+`"`) {
			t.Errorf("the refusal does not name %s: %v", format, err)
		}
		if _, err := editWorkbook(t, e, blank, call+`,"formats":[{"range":"C1","number":"`+format+`"}]}]}`); err != nil {
			t.Errorf("%s: %v", format, err)
		}
	}
}

// A timesheet with times and holidays, and the plan of a loan, with the formulas a
// person would use. Then rows go in and out, and one input changes.
func TestRealEngineTimesheetAndLoan(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("%s is %v, want %v", what, got, want)
		}
	}

	sheet, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Docházka","cells":[{"at":"A1","values":[["Den","Od","Do","Oběd","Hodiny"],
		["Po","=TIME(8,0,0)","=TIME(16,30,0)","=TIME(0,30,0)","=(C2-B2-D2)*24"],["Út","=TIME(8,15,0)","=TIME(17,0,0)","=TIME(0,30,0)","=(C3-B3-D3)*24"],
		["St","=TIME(7,45,0)","=TIME(15,45,0)","=TIME(0,30,0)","=(C4-B4-D4)*24"],["Čt","=TIME(9,0,0)","=TIME(18,0,0)","=TIME(0,30,0)","=(C5-B5-D5)*24"],
		["Pá","=TIME(8,0,0)","=TIME(14,0,0)","=TIME(0,30,0)","=(C6-B6-D6)*24"],["Celkem",null,null,null,"=SUM(E2:E6)"],["Mzda",null,null,250,"=E7*D8"]]},
		{"at":"G1","values":[["Svátky","Pracovní dny","Další pracovní den","Týden"],[46380,"=NETWORKDAYS(46357,46387,G2:G3)","=WORKDAY(46379,1,G2:G3)","=WEEKNUM(46381,2)"],[46381]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	near("hours", sheetNumber(t, sheet.File, 0, 5, 7), 37.75)
	near("wage", sheetNumber(t, sheet.File, 0, 5, 8), 9437.5)
	near("working days", sheetNumber(t, sheet.File, 0, 8, 2), 21)
	near("next working day", sheetNumber(t, sheet.File, 0, 9, 2), 46384)
	near("week", sheetNumber(t, sheet.File, 0, 10, 2), 52)
	later, err := editWorkbook(t, e, sheet.File, `{"sheets":[{"sheet":"Docházka","cells":[{"at":"C6","values":[["=TIME(16,0,0)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	near("hours with a longer Friday", sheetNumber(t, later.File, 0, 5, 7), 39.75)
	near("wage with a longer Friday", sheetNumber(t, later.File, 0, 5, 8), 9937.5)
	// An empty row between the holidays changes nothing; a holiday in it counts.
	wider, err := editWorkbook(t, e, sheet.File, `{"sheets":[{"sheet":"Docházka","insert_rows":[{"before":3}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(wider.Saved.Changed) > 0 {
		t.Errorf("an empty row changed %q", wider.Saved.Changed)
	}
	holiday, err := editWorkbook(t, e, sheet.File, `{"sheets":[{"sheet":"Docházka","insert_rows":[{"before":3}],"cells":[{"at":"G3","values":[[46386]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := "'Docházka'!H2 from 21 to 20"; !slices.Contains(holiday.Saved.Changed, want) {
		t.Errorf("a new holiday: %q, want %q", holiday.Saved.Changed, want)
	}

	const months = 24
	rows := []string{`["Měsíc","Splátka","Úrok","Jistina","Zůstatek"]`}
	for i := 1; i <= months; i++ {
		before := "$B$1"
		if i > 1 {
			before = fmt.Sprintf("E%d", i+6)
		}
		rows = append(rows, fmt.Sprintf(`[%d,"=$B$4","=-IPMT($B$2/12,A%[2]d,$B$3,$B$1)","=-PPMT($B$2/12,A%[2]d,$B$3,$B$1)","=%[3]s-D%[2]d"]`, i, i+7, before))
	}
	loan, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Splátky","cells":[{"at":"A1","values":[["Půjčka",240000],["Úrok",0.06],["Měsíců",24],["Splátka","=-PMT(B2/12,B3,B1)"],["Přeplatek","=SUM(C8:C31)"]]},
		{"at":"A7","values":[`+strings.Join(rows, ",")+`]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	near("payment", sheetNumber(t, loan.File, 0, 2, 4), 10636.94646066187)
	near("interest in all", sheetNumber(t, loan.File, 0, 2, 5), 24*10636.94646066187-240000)
	near("first interest", sheetNumber(t, loan.File, 0, 3, 8), 1200)
	near("last balance", sheetNumber(t, loan.File, 0, 5, 7+months), 0)
}

// Long texts are bounded by what the server unpacks to compare. The call is
// refused before anything is saved, and the engine keeps within its memory.
func TestRealEngineTooMuchLongText(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	rows := strings.TrimSuffix(strings.Repeat(`["=REPT(\"x\",32767)"],`, 1000), ",")
	made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[`+rows+`]}]}]}`)
	if !errors.Is(err, sheetproof.ErrTooLarge) || len(made.File) > 0 {
		t.Errorf("%v, %d bytes", err, len(made.File))
	}
}
