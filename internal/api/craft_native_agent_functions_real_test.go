//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// agentFunctionCells are what the formula cases read, in a sheet of their own.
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

// agentFunctionResults calculates each formula in a cell of its own on the engine,
// beside the cells the formulas read, and returns the results in order.
func agentFunctionResults(t *testing.T, formulas []string) ([]sheetresults.Value, time.Duration, error) {
	t.Helper()
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("real GridCraft module at GRIDCRAFT_ENGINE_WASM: %v", err)
	}
	sum := sha256.Sum256(module)
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	rows := map[int][]string{}
	for at, v := range agentFunctionCells {
		row := 0
		_, _ = fmt.Sscan(at[1:], &row)
		cell := fmt.Sprintf(`<c r="%s"><v>%v</v></c>`, at, v)
		switch v := v.(type) {
		case string:
			cell = fmt.Sprintf(`<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, at, v)
		case bool:
			cell = fmt.Sprintf(`<c r="%s" t="b"><v>1</v></c>`, at)
		}
		rows[row] = append(rows[row], cell)
	}
	var sheet strings.Builder
	sheet.WriteString(`<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData>`)
	for row := 1; row <= max(8, len(formulas)); row++ {
		fmt.Fprintf(&sheet, `<row r="%d">`, row)
		for column := 'A'; column <= 'G'; column++ {
			for _, cell := range rows[row] {
				if strings.HasPrefix(cell, fmt.Sprintf(`<c r="%c`, column)) {
					sheet.WriteString(cell)
				}
			}
		}
		if row <= len(formulas) {
			fmt.Fprintf(&sheet, `<c r="J%d"><f>%s</f></c>`, row, escape.Replace(formulas[row-1]))
		}
		sheet.WriteString(`</row>`)
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	file := workbookEdited(t, realSheetTestNamedWorkbook(t, "Data", sitCells{"A1": "1"}), "", map[string]string{"xl/worksheets/sheet1.xml": sheet.String()})
	report, err := sheetresults.Scan(file)
	if err != nil {
		t.Fatal(err)
	}
	m := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(sum[:]), 2048), MaxSessions: 1})
	defer m.Close()
	started := time.Now()
	out, written, err := m.Recalculate(t.Context(), file, report, CraftFormulaComputed, CraftFormulaKnown, CraftFunctionUnsure)
	took := time.Since(started)
	if err != nil {
		return nil, took, err
	}
	if len(written.Kept) > 0 {
		t.Errorf("without a result: %v", written.Kept)
	}
	return agentFunctionStored(t, out, len(formulas)), took, nil
}

func agentFunctionStored(t *testing.T, file []byte, n int) []sheetresults.Value {
	t.Helper()
	part := string(sitParts(t, file)["xl/worksheets/sheet1.xml"])
	out := make([]sheetresults.Value, n)
	for i := range out {
		_, cell, ok := strings.Cut(part, fmt.Sprintf(`<c r="J%d"`, i+1))
		if !ok {
			continue
		}
		cell, _, _ = strings.Cut(cell, "</c>")
		tag, _, _ := strings.Cut(cell, ">")
		_, value, _ := strings.Cut(cell, "<v>")
		value, _, _ = strings.Cut(value, "</v>")
		switch {
		case strings.Contains(tag, `t="e"`):
			out[i] = sheetresults.Value{Kind: sheetresults.Error, Text: value}
		case strings.Contains(tag, `t="b"`):
			out[i] = sheetresults.Value{Kind: sheetresults.Bool, Bool: value == "1"}
		case strings.Contains(tag, `t="str"`):
			out[i] = sheetresults.Value{Kind: sheetresults.Text, Text: value}
		default:
			out[i].Kind = sheetresults.Number
			if _, err := fmt.Sscan(value, &out[i].Number); err != nil {
				out[i] = sheetresults.Value{Kind: sheetresults.Unknown, Text: cell}
			}
		}
	}
	return out
}

// What the engine gives for every function an agent is offered since the list was
// extended is the known result, errors and signs included.
func TestAgentFunctionsOnTheEngine(t *testing.T) {
	formulas := make([]string, len(agentFunctionCases))
	for i, c := range agentFunctionCases {
		formulas[i] = c.formula
	}
	got, took, err := agentFunctionResults(t, formulas)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d formulas in %v", len(got), took.Round(time.Millisecond))
	for i, c := range agentFunctionCases {
		v, same := got[i], false
		switch want := c.want.(type) {
		case bool:
			same = v.Kind == sheetresults.Bool && v.Bool == want
		case string:
			if strings.HasPrefix(want, "#") {
				same = v.Kind == sheetresults.Error && v.Text == want
			} else {
				same = v.Kind == sheetresults.Text && v.Text == want
			}
		default:
			var n float64
			_, _ = fmt.Sscan(fmt.Sprintf("%v", want), &n)
			same = v.Kind == sheetresults.Number && math.Abs(v.Number-n) <= 1e-9*max(1, math.Abs(n))
		}
		if !same {
			t.Errorf("%s: =%s is %+v, want %v", c.function, c.formula, v, c.want)
		}
	}
}

// The functions that repeat a text, count days or look for a rate step by step
// answer soon, also a thousand times in one workbook and for the largest input.
func TestAgentFunctionLimitsOnTheEngine(t *testing.T) {
	const many = 1000
	usual := make([]string, many)
	for i := range usual {
		usual[i] = fmt.Sprintf("1+%d", i)
	}
	_, plain, err := agentFunctionResults(t, usual)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%-60s %v", "plain sums", plain.Round(time.Millisecond))
	for _, formula := range []string{
		`LEN(REPT("x",32767))`, `REPT("x",32767)`, `REPT(REPT("x",32767),32767)`, `LEN(REPT("x",32767)&REPT("x",32767))`,
		`NETWORKDAYS(1,2958465)`, `NETWORKDAYS(1,2958465,E1:E2)`, `WORKDAY(1,2000000)`, `WORKDAY(1,2000000,E1:E2)`, `WORKDAY(1,10^300)`,
		`DATEDIF(1,2958465,"D")`, `RATE(10^9,-1,1000)`, `RATE(360,-1,10^300)`, `IRR(C1:C6,0.9)`, `IRR(D1:D2)`, `NPER(10^(-12),-1,1000)`,
		`IPMT(0.01,1,10^9,1000)`, `FV(0.01,10^9,-1)`, `NPV(0.1,Z1:Z100000)`, `IRR(Z1:Z100000)`, `PERCENTILE(Z1:Z100000,0.5)`, `MODE(Z1:Z100000)`,
		`TIME(10^300,0,0)`, `CEILING(10^300,10^(-300))`, `MROUND(10^300,10^(-300))`, `TRUNC(1.5,10^300)`,
	} {
		formulas := make([]string, many)
		for i := range formulas {
			formulas[i] = fmt.Sprintf("IF(%d>0,%s)", i+1, formula) // no two alike
		}
		got, took, err := agentFunctionResults(t, formulas)
		answer := ""
		if err == nil {
			answer = fmt.Sprintf("%.60v", got[0])
			for i := range got {
				if got[i] != got[0] {
					t.Errorf("%s: %.60v in row %d, %.60v in the first", formula, got[i], i+1, got[0])
					break
				}
			}
		}
		t.Logf("%-60s %v %s %v", formula, took.Round(time.Millisecond), answer, err)
		if took > plain+10*time.Second {
			t.Errorf("%s: %d of them take %v", formula, many, took)
		}
	}
}
