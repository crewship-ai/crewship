package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestCraftFormulaLiteralPrefix(t *testing.T) {
	for _, tc := range []struct {
		input, find, replacement, want string
		refused                        bool
	}{
		{`="L_"&E8`, "L_", "Loan_", `="Loan_"&E8`, false},
		{`= "L_""code"&E8`, "L_", `Loan_"`, `= "Loan_""""code"&E8`, false},
		{`="Keep_"&"L_"`, "L_", "Loan_", "", false},
		{`="l_"&E8`, "L_", "Loan_", "", false},
		{"'L_8", "L_", "Loan_", "", false},
		{`=SUM(E8)&"L_"`, "L_", "Loan_", "", false},
		{`="L_"&WEBSERVICE("x")`, "L_", "Loan_", "", true},
		{`="L_"&[1]Other!E8`, "L_", "Loan_", "", true},
		{`="L_"&E8`, "L_", "L_", "", false},
	} {
		r := craftWorkbookReplace{find: tc.find, replacement: tc.replacement, formulaLiteral: true}
		got, err := r.replaceInput(tc.input)
		if got != tc.want || errors.Is(err, errCraftNativeAgentFormula) != tc.refused {
			t.Errorf("replace %q: got %q, %v; want %q, refused %t", tc.input, got, err, tc.want, tc.refused)
		}
	}
}

func TestCraftFormulaLiteralPlanAndTypedInverse(t *testing.T) {
	request := json.RawMessage(`[{"command":"range.replace","params":{"sheet":"L","range":"B8:B11","find":"L_","replace":"Loan_","match":"formula_literal_prefix"}}]`)
	replace, err := parseCraftWorkbookReplace(request)
	if err != nil || replace == nil || !replace.formulaLiteral {
		t.Fatalf("parse replacement: %v", err)
	}
	inspect := func(ctx context.Context, _ CraftNativeDocumentProfile, _ []byte, _ json.RawMessage) (json.RawMessage, error) {
		if !craftNativeUndo(ctx) {
			t.Fatal("formula plan did not request typed inputs")
		}
		return json.RawMessage(`{"result":{"sheet":"L","values":[["=\"L_\"&E8"],["'L_literal"],["=\"L_\"&E10"],["=\"L_\"&E11"]]}}`), nil
	}
	writes, old, err := replace.plan(t.Context(), inspect, CraftNativeDocumentProfile{}, nil)
	if err != nil || len(old) != 2 || nativeAgentChangeSummary(writes).CellsChanged != 3 {
		t.Fatalf("wrong formula footprint: %s (%v)", writes, err)
	}
	ops, err := resolveCraftWorkbookOps(writes)
	if err != nil {
		t.Fatal(err)
	}
	inverse, ok := craftInverseFrom(ops, old)
	var typed craftTypedInverse
	if !ok || json.Unmarshal(inverse, &typed) != nil || typed.Inputs[1].Values[1][0] != `="L_"&E11` {
		t.Fatalf("incorrect formula inverse: %s", inverse)
	}
}

func TestCraftFormulaWriterMustReturnThePlannedInput(t *testing.T) {
	writes := json.RawMessage(`[{"command":"range.setValues","params":{"sheet":"L","range":"B8:B9","values":[["=\"Loan_\"&E8"],["=\"Loan_\"&E9"]]}}]`)
	want, ok := craftAppliedFormulaInputs(writes)
	if !ok {
		t.Fatal("formula plan not understood")
	}
	valid := realSheetTestWorkbookForFormulaGuard(t, `<c r="B8" t="str"><f>"Loan_"&amp;E8</f><v>Loan_8</v></c>`, `<c r="B9" t="str"><f>"Loan_"&amp;E9</f><v>Loan_9</v></c>`)
	if err := craftVerifyFormulaInputs(valid, want); err != nil {
		t.Fatal(err)
	}
	for _, cell := range []string{
		`<c r="B9" t="str"><f>"Wrong_"&amp;E9</f><v>Loan_9</v></c>`,
		`<c r="B9" t="str"><f t="shared" si="0">"Loan_"&amp;E9</f><v>Loan_9</v></c>`,
		`<c r="B9" t="inlineStr"><is><t>Loan_9</t></is></c>`, "",
	} {
		file := realSheetTestWorkbookForFormulaGuard(t, `<c r="B8" t="str"><f>"Loan_"&amp;E8</f><v>Loan_8</v></c>`, cell)
		if err := craftVerifyFormulaInputs(file, want); !errors.Is(err, craftsession.ErrFidelityLoss) {
			t.Fatalf("invalid planned cell accepted: %v", err)
		}
	}
}

func realSheetTestWorkbookForFormulaGuard(t *testing.T, first, second string) []byte {
	t.Helper()
	sheet := `<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData><row r="8">` + first + `</row><row r="9">` + second + `</row></sheetData></worksheet>`
	base := sitWorkbook(sitCells{"B8": "base"}, nil)
	return workbookEdited(t, base, "", map[string]string{"xl/worksheets/sheet1.xml": sheet})
}

func TestCraftFormulaVerificationRejectsFormulasInPlannedLiteralCells(t *testing.T) {
	ops := []any{
		map[string]any{"command": "cell.set", "params": map[string]any{"sheet": "L", "cell": "B8", "input": `="Loan_"&E8`}},
		map[string]any{"command": "cell.set", "params": map[string]any{"sheet": "L", "cell": "B9", "input": 8}},
	}
	data, _ := json.Marshal(ops)
	if !nativeAgentFormulaLike(data) {
		t.Fatal("mixed formula and scalar batch was not recognized")
	}
	want, ok := craftAppliedFormulaInputs(data)
	if !ok {
		t.Fatal("mixed formula plan not understood")
	}
	const expected = `<c r="B8" t="str"><f>"Loan_"&amp;E8</f><v>Loan_8</v></c>`
	literal := realSheetTestWorkbookForFormulaGuard(t, expected, `<c r="B9"><v>8</v></c>`)
	if err := craftVerifyFormulaInputs(literal, want); err != nil {
		t.Fatal(err)
	}
	unexpected := realSheetTestWorkbookForFormulaGuard(t, expected, `<c r="B9"><f>4+4</f><v>8</v></c>`)
	if err := craftVerifyFormulaInputs(unexpected, want); !errors.Is(err, craftsession.ErrFidelityLoss) {
		t.Fatalf("formula in a literal cell accepted: %v", err)
	}
}
