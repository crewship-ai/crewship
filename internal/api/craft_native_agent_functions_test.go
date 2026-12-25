package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// agentFunctionCells are what the formulas below read, in a sheet of their own.
var agentFunctionCells = map[string]any{
	// Numbers with a known deviation, and the same with a text and TRUE in it.
	"A1": 2, "A2": 4, "A3": 4, "A4": 4, "A5": 5, "A6": 5, "A7": 7, "A8": 9,
	"B1": 1, "B2": "x", "B3": true,
	// Payments of Excel's example of IRR, and ones that never turn positive.
	"C1": -70000, "C2": 12000, "C3": 15000, "C4": 18000, "C5": 21000, "C6": 26000,
	"D1": 100, "D2": 200,
	// Holidays: 24 and 25 December 2026.
	"E1": 46380, "E2": 46381,
	"F1": -10000, "F2": 3000, "F3": 4200, "F4": 6800,
	"G1": 1, "G2": 2, "G3": 3, "G4": 4,
}

// agentFunctionCases are results known without the engine: worked out by hand or
// by another program, for usual input, zero, negative numbers and what is wrong.
// An error is written as a text that starts with #.
var agentFunctionCases = []struct {
	function, formula string
	want              any
}{
	{"TIME", "TIME(8,30,0)", 8.5 / 24}, {"TIME", "TIME(0,0,0)", 0}, {"TIME", "TIME(27,0,0)", 0.125}, {"TIME", "TIME(8,-30,0)", 7.5 / 24}, {"TIME", "TIME(-1,0,0)", "#NUM!"}, {"TIME", `TIME("x",0,0)`, "#VALUE!"},
	{"TIME", "(TIME(17,0,0)-TIME(8,15,0)-TIME(0,30,0))*24", 8.25},
	{"HOUR", "HOUR(0.75)", 18}, {"HOUR", "HOUR(0)", 0}, {"HOUR", "HOUR(46381.5)", 12}, {"HOUR", "HOUR(-1)", "#NUM!"}, {"HOUR", "HOUR(TIME(8,30,0))", 8},
	{"MINUTE", "MINUTE(TIME(8,45,30))", 45}, {"MINUTE", "MINUTE(0)", 0}, {"MINUTE", "MINUTE(-1)", "#NUM!"},
	{"SECOND", "SECOND(TIME(8,45,30))", 30}, {"SECOND", "SECOND(0)", 0}, {"SECOND", "SECOND(-1)", "#NUM!"},
	{"WEEKDAY", "WEEKDAY(DATE(2026,12,25))", 6}, {"WEEKDAY", "WEEKDAY(DATE(2026,12,25),2)", 5}, {"WEEKDAY", "WEEKDAY(DATE(2026,12,25),3)", 4}, {"WEEKDAY", "WEEKDAY(-1)", "#NUM!"}, {"WEEKDAY", "WEEKDAY(46381,9)", "#NUM!"},
	{"WEEKNUM", "WEEKNUM(DATE(2026,12,25))", 52}, {"WEEKNUM", "WEEKNUM(DATE(2026,1,4))", 2}, {"WEEKNUM", "WEEKNUM(DATE(2026,1,4),2)", 1}, {"WEEKNUM", "WEEKNUM(DATE(2027,1,1),21)", 53}, {"WEEKNUM", "WEEKNUM(-1)", "#NUM!"}, {"WEEKNUM", "WEEKNUM(46381,3)", "#NUM!"},
	{"ISOWEEKNUM", "ISOWEEKNUM(DATE(2026,12,25))", 52}, {"ISOWEEKNUM", "ISOWEEKNUM(DATE(2027,1,1))", 53}, {"ISOWEEKNUM", "ISOWEEKNUM(DATE(2024,12,30))", 1}, {"ISOWEEKNUM", "ISOWEEKNUM(-1)", "#NUM!"},
	{"NETWORKDAYS", "NETWORKDAYS(DATE(2026,12,1),DATE(2026,12,31))", 23}, {"NETWORKDAYS", "NETWORKDAYS(DATE(2026,12,1),DATE(2026,12,31),E1:E2)", 21}, {"NETWORKDAYS", "NETWORKDAYS(DATE(2026,12,31),DATE(2026,12,1))", -23}, {"NETWORKDAYS", "NETWORKDAYS(DATE(2026,12,26),DATE(2026,12,27))", 0}, {"NETWORKDAYS", `NETWORKDAYS("x",1)`, "#VALUE!"},
	{"WORKDAY", "WORKDAY(DATE(2026,12,23),1)", 46380}, {"WORKDAY", "WORKDAY(DATE(2026,12,23),1,E1:E2)", 46384}, {"WORKDAY", "WORKDAY(DATE(2026,12,28),-1,E1:E2)", 46379}, {"WORKDAY", "WORKDAY(DATE(2026,12,26),0)", 46382}, {"WORKDAY", "WORKDAY(1,-10)", "#NUM!"},
	{"DATEDIF", `DATEDIF(DATE(2024,2,29),DATE(2026,12,25),"Y")`, 2}, {"DATEDIF", `DATEDIF(DATE(2024,2,29),DATE(2026,12,25),"M")`, 33}, {"DATEDIF", `DATEDIF(DATE(2026,1,1),DATE(2026,12,25),"D")`, 358}, {"DATEDIF", `DATEDIF(DATE(2026,1,1),DATE(2026,1,1),"D")`, 0}, {"DATEDIF", `DATEDIF(DATE(2026,12,25),DATE(2026,1,1),"D")`, "#NUM!"}, {"DATEDIF", `DATEDIF(1,2,"Q")`, "#NUM!"},
	{"DAYS", "DAYS(DATE(2026,12,25),DATE(2026,1,1))", 358}, {"DAYS", "DAYS(DATE(2026,1,1),DATE(2026,12,25))", -358}, {"DAYS", "DAYS(5,5)", 0}, {"DAYS", `DAYS("x",1)`, "#VALUE!"},
	{"TIMEVALUE", `TIMEVALUE("8:30")`, 8.5 / 24}, {"TIMEVALUE", `TIMEVALUE("0:00")`, 0}, {"TIMEVALUE", `TIMEVALUE("18:45:30")`, 67530.0 / 86400}, {"TIMEVALUE", `TIMEVALUE("x")`, "#VALUE!"},
	// What is paid is negative, what is received positive.
	{"PMT", "PMT(0.06/12,24,240000)", -10636.94646066187}, {"PMT", "PMT(0.06/12,24,-240000)", 10636.94646066187}, {"PMT", "PMT(0.06/12,24,240000,0,1)", -10584.026329016786}, {"PMT", "PMT(0.06/12,24,0,100000)", -3932.0610252757792}, {"PMT", "PMT(0,24,240000)", -10000}, {"PMT", "PMT(0.01,0,1000)", "#NUM!"}, {"PMT", `PMT("x",1,1)`, "#VALUE!"},
	{"IPMT", "IPMT(0.06/12,1,24,240000)", -1200}, {"IPMT", "IPMT(0.06/12,2,24,240000)", -1152.8152676966915}, {"IPMT", "IPMT(0.06/12,24,24,240000)", -52.920131645082876}, {"IPMT", "IPMT(0,1,24,240000)", 0}, {"IPMT", "IPMT(0.06/12,0,24,240000)", "#NUM!"}, {"IPMT", "IPMT(0.06/12,25,24,240000)", "#NUM!"},
	{"PPMT", "PPMT(0.06/12,1,24,240000)", -9436.94646066187}, {"PPMT", "PPMT(0.06/12,24,24,240000)", -10584.026329016786}, {"PPMT", "PPMT(0,1,24,240000)", -10000}, {"PPMT", "PPMT(0.06/12,25,24,240000)", "#NUM!"},
	{"PV", "PV(0.06/12,24,-10000)", 225628.66221765894}, {"PV", "PV(0.06/12,24,-10000,0,1)", 226756.80552874724}, {"PV", "PV(0,24,-10000)", 240000}, {"PV", "PV(0.06/12,24,10000)", -225628.66221765894}, {"PV", `PV("x",1,1)`, "#VALUE!"},
	{"FV", "FV(0.06/12,12,-100)", 1233.5562372899656}, {"FV", "FV(0.06/12,12,-100,-1000,1)", 2301.401830340914}, {"FV", "FV(0,12,-100)", 1200}, {"FV", "FV(0.06/12,12,100)", -1233.5562372899656}, {"FV", `FV("x",1,1)`, "#VALUE!"},
	{"NPER", "NPER(0.06/12,-12000,240000)", 21.124739598583982}, {"NPER", "NPER(0,-10000,240000)", 24}, {"NPER", "NPER(0.06/12,-1000,240000)", "#NUM!"}, {"NPER", "NPER(0,0,240000)", "#NUM!"},
	{"RATE", "RATE(24,-10636.94646066187,240000)*12", 0.06}, {"RATE", "RATE(24,-10000,240000)", 0}, {"RATE", "RATE(24,-9000,240000)<0", true}, {"RATE", "RATE(24,10000,240000)", "#NUM!"}, {"RATE", "RATE(0,-10000,240000)", "#NUM!"},
	{"NPV", "NPV(0.1,F1:F4)", 1188.4434123352212}, {"NPV", "NPV(0,F1:F4)", 4000}, {"NPV", "NPV(-0.5,1,1)", 6}, {"NPV", "NPV(-1,1)", "#DIV/0!"},
	{"IRR", "IRR(C1:C6)", 0.0866309480365316}, {"IRR", "IRR(C1:C5)", -0.021244848273410947}, {"IRR", "IRR(D1:D2)", "#NUM!"},
	{"CEILING", "CEILING(2.5,1)", 3}, {"CEILING", "CEILING(-2.5,-2)", -4}, {"CEILING", "CEILING(-2.5,2)", -2}, {"CEILING", "CEILING(2.5,-2)", "#NUM!"}, {"CEILING", "CEILING(2.5,0)", 0}, {"CEILING", "CEILING(123.4,5)", 125},
	{"FLOOR", "FLOOR(3.7,2)", 2}, {"FLOOR", "FLOOR(-2.5,-2)", -2}, {"FLOOR", "FLOOR(-2.5,2)", -4}, {"FLOOR", "FLOOR(2.5,-2)", "#NUM!"}, {"FLOOR", "FLOOR(2.5,0)", "#DIV/0!"}, {"FLOOR", "FLOOR(0,5)", 0},
	{"MROUND", "MROUND(10,3)", 9}, {"MROUND", "MROUND(-10,-3)", -9}, {"MROUND", "MROUND(5,-2)", "#NUM!"}, {"MROUND", "MROUND(0,5)", 0}, {"MROUND", "MROUND(7,0)", 0},
	{"TRUNC", "TRUNC(-2.7)", -2}, {"TRUNC", "TRUNC(12.345,2)", 12.34}, {"TRUNC", "TRUNC(1234,-2)", 1200}, {"TRUNC", "TRUNC(0)", 0}, {"TRUNC", `TRUNC("x")`, "#VALUE!"},
	{"SIGN", "SIGN(-2.5)", -1}, {"SIGN", "SIGN(0)", 0}, {"SIGN", "SIGN(7)", 1}, {"SIGN", `SIGN("x")`, "#VALUE!"},
	{"STDEV", "STDEV(A1:A8)", 2.138089935299395}, {"STDEV", "STDEV(A2:A4)", 0}, {"STDEV", "STDEV(A1)", "#DIV/0!"}, {"STDEV", "STDEV(-1,1)", 1.4142135623730951},
	{"VAR", "VAR(A1:A8)", 4.571428571428571}, {"VAR", "VAR(A2:A4)", 0}, {"VAR", "VAR(A1)", "#DIV/0!"}, {"VAR", "VAR(-1,1)", 2},
	{"PERCENTILE", "PERCENTILE(G1:G4,0.3)", 1.9}, {"PERCENTILE", "PERCENTILE(G1:G4,0)", 1}, {"PERCENTILE", "PERCENTILE(C1:C2,0.5)", -29000}, {"PERCENTILE", "PERCENTILE(G1:G4,1.1)", "#NUM!"}, {"PERCENTILE", "PERCENTILE(G1:G4,-0.1)", "#NUM!"},
	{"QUARTILE", "QUARTILE(G1:G4,1)", 1.75}, {"QUARTILE", "QUARTILE(G1:G4,0)", 1}, {"QUARTILE", "QUARTILE(G1:G4,4)", 4}, {"QUARTILE", "QUARTILE(G1:G4,5)", "#NUM!"}, {"QUARTILE", "QUARTILE(G1:G4,-1)", "#NUM!"},
	{"MODE", "MODE(A1:A8)", 4}, {"MODE", "MODE(A5:A8,A1:A3)", 5}, {"MODE", "MODE(G1:G4)", "#N/A"}, {"MODE", "MODE(-1,-1,0)", -1},
	{"AVERAGEA", "AVERAGEA(B1:B3)", 2.0 / 3}, {"AVERAGEA", "AVERAGEA(G1:G4)", 2.5}, {"AVERAGEA", "AVERAGEA(C1:C2)", -29000}, {"AVERAGEA", "AVERAGEA(Z1:Z3)", "#DIV/0!"},
	{"ISERR", "ISERR(1/0)", true}, {"ISERR", "ISERR(MATCH(99,G1:G4,0))", false}, {"ISERR", "ISERR(0)", false}, {"ISERR", "ISERR(-1)", false},
	{"ISNA", "ISNA(MATCH(99,G1:G4,0))", true}, {"ISNA", "ISNA(1/0)", false}, {"ISNA", "ISNA(0)", false}, {"ISNA", "ISNA(-1)", false},
	{"ISEVEN", "ISEVEN(-2.5)", true}, {"ISEVEN", "ISEVEN(0)", true}, {"ISEVEN", "ISEVEN(3)", false}, {"ISEVEN", `ISEVEN("x")`, "#VALUE!"},
	{"ISODD", "ISODD(-1)", true}, {"ISODD", "ISODD(0)", false}, {"ISODD", "ISODD(3.9)", true}, {"ISODD", `ISODD("x")`, "#VALUE!"},
	{"REPT", `REPT("ab",3)`, "ababab"}, {"REPT", `REPT("ab",0)`, ""}, {"REPT", `REPT("ab",-1)`, "#VALUE!"}, {"REPT", `LEN(REPT("x",32767))`, 32767}, {"REPT", `REPT("x",32768)`, "#VALUE!"}, {"REPT", `REPT("ab",10^300)`, "#VALUE!"},
	{"REPLACE", `REPLACE("abcdef",2,3,"X")`, "aXef"}, {"REPLACE", `REPLACE("Příliš",2,2,"-")`, "P-liš"}, {"REPLACE", `REPLACE("abc",2,0,"X")`, "aXbc"}, {"REPLACE", `REPLACE("abc",0,1,"X")`, "#VALUE!"}, {"REPLACE", `REPLACE("abc",1,-1,"X")`, "#VALUE!"},
	{"CHAR", "CHAR(65)", "A"}, {"CHAR", "CHAR(200)", "È"}, {"CHAR", "CHAR(128)", "€"}, {"CHAR", "LEN(CHAR(10))", 1}, {"CHAR", "CHAR(0)", "#VALUE!"}, {"CHAR", "CHAR(256)", "#VALUE!"}, {"CHAR", "CHAR(-1)", "#VALUE!"},
}

// Every case is a formula an agent may write, and the engine is known to
// calculate its functions. What it gives is compared on the engine itself.
func TestAgentFunctionCasesAreOffered(t *testing.T) {
	for _, c := range agentFunctionCases {
		if !nativeAgentEngineFormula("=" + c.formula) {
			t.Errorf("%s: =%s is refused", c.function, c.formula)
		}
		for _, name := range sheetresults.Calls(c.formula) {
			if !craftComputedFunction(name) {
				t.Errorf("%s is not calculated by the engine", name)
			}
		}
	}
}
