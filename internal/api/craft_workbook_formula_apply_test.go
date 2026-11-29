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
		{`="A_"&E8`, "A_", "Item_", `="Item_"&E8`, false},
		{`= "A_""code"&E8`, "A_", `Item_"`, `= "Item_""""code"&E8`, false},
		{`="Keep_"&"A_"`, "A_", "Item_", "", false},
		{`="a_"&E8`, "A_", "Item_", "", false},
		{"'A_8", "A_", "Item_", "", false},
		{`=SUM(E8)&"A_"`, "A_", "Item_", "", false},
		{`="A_"&WEBSERVICE("x")`, "A_", "Item_", "", true},
		{`="A_"&[1]Other!E8`, "A_", "Item_", "", true},
		{`="A_"&E8`, "A_", "A_", "", false},
	} {
		r := craftWorkbookReplace{find: tc.find, replacement: tc.replacement, formulaLiteral: true}
		got, err := r.replaceInput(tc.input)
		if got != tc.want || errors.Is(err, errCraftNativeAgentFormula) != tc.refused {
			t.Errorf("replace %q: got %q, %v; want %q, refused %t", tc.input, got, err, tc.want, tc.refused)
		}
	}
}

func TestCraftFormulaLiteralPlanAndTypedInverse(t *testing.T) {
	request := json.RawMessage(`[{"command":"range.replace","params":{"sheet":"L","range":"B8:B11","find":"A_","replace":"Item_","match":"formula_literal_prefix"}}]`)
	replace, err := parseCraftWorkbookReplace(request)
	if err != nil || replace == nil || !replace.formulaLiteral {
		t.Fatalf("parse replacement: %v", err)
	}
	inspect := func(ctx context.Context, _ CraftNativeDocumentProfile, _ []byte, _ json.RawMessage) (json.RawMessage, error) {
		if !craftNativeUndo(ctx) {
			t.Fatal("formula plan did not request typed inputs")
		}
		return json.RawMessage(`{"result":{"sheet":"L","values":[["=\"A_\"&E8"],["'A_literal"],["=\"A_\"&E10"],["=\"A_\"&E11"]]}}`), nil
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
	if !ok || json.Unmarshal(inverse, &typed) != nil || typed.Inputs[1].Values[1][0] != `="A_"&E11` {
		t.Fatalf("incorrect formula inverse: %s", inverse)
	}
}

func TestCraftFormulaWriterMustReturnThePlannedInput(t *testing.T) {
	writes := json.RawMessage(`[{"command":"range.setValues","params":{"sheet":"L","range":"B8:B9","values":[["=\"Item_\"&E8"],["=\"Item_\"&E9"]]}}]`)
	want, ok := craftAppliedFormulaInputs(writes)
	if !ok {
		t.Fatal("formula plan not understood")
	}
	valid := realSheetTestWorkbookForFormulaGuard(t, `<c r="B8" t="str"><f>"Item_"&amp;E8</f><v>Item_8</v></c>`, `<c r="B9" t="str"><f>"Item_"&amp;E9</f><v>Item_9</v></c>`)
	if err := craftVerifyFormulaInputs(valid, want); err != nil {
		t.Fatal(err)
	}
	for _, cell := range []string{
		`<c r="B9" t="str"><f>"Wrong_"&amp;E9</f><v>Item_9</v></c>`,
		`<c r="B9" t="str"><f t="shared" si="0">"Item_"&amp;E9</f><v>Item_9</v></c>`,
		`<c r="B9" t="inlineStr"><is><t>Item_9</t></is></c>`, "",
	} {
		file := realSheetTestWorkbookForFormulaGuard(t, `<c r="B8" t="str"><f>"Item_"&amp;E8</f><v>Item_8</v></c>`, cell)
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
		map[string]any{"command": "cell.set", "params": map[string]any{"sheet": "L", "cell": "B8", "input": `="Item_"&E8`}},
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
	const expected = `<c r="B8" t="str"><f>"Item_"&amp;E8</f><v>Item_8</v></c>`
	literal := realSheetTestWorkbookForFormulaGuard(t, expected, `<c r="B9"><v>8</v></c>`)
	if err := craftVerifyFormulaInputs(literal, want); err != nil {
		t.Fatal(err)
	}
	unexpected := realSheetTestWorkbookForFormulaGuard(t, expected, `<c r="B9"><f>4+4</f><v>8</v></c>`)
	if err := craftVerifyFormulaInputs(unexpected, want); !errors.Is(err, craftsession.ErrFidelityLoss) {
		t.Fatalf("formula in a literal cell accepted: %v", err)
	}
}

func TestCraftFormulaProjectionRequiresCompleteMatchingCandidate(t *testing.T) {
	const before = `<c r="B8"><f>E8+1</f><v>9</v></c>`
	const after = `<c r="B8"><f>E8+2</f><v>10</v></c>`
	base := realSheetTestWorkbookForFormulaGuard(t, before, "")
	candidate := realSheetTestWorkbookForFormulaGuard(t, after, "")
	var plan craftFormulaInputs
	if !plan.record("'L'!B8", [][]any{{"=E8+2"}}) {
		t.Fatal("could not build formula plan")
	}
	proof := &craftFormulaProjection{expected: plan}
	ctx := context.WithValue(t.Context(), craftFormulaProjectionKey{}, proof)
	if lost := craftWorkbookPartsLost(ctx, base, candidate, plan.coverage); lost != nil {
		t.Fatalf("valid write failed the package check: %v", lost)
	}
	if !proof.matches(candidate) || proof.matches(base) {
		t.Fatal("proof must cover only the exact validated candidate")
	}
	unrelatedEdit := realSheetTestWorkbookForFormulaGuard(t, after, `<c r="B9"><v>10</v></c>`)
	refused := &craftFormulaProjection{expected: plan}
	refusedCtx := context.WithValue(t.Context(), craftFormulaProjectionKey{}, refused)
	if lost := craftWorkbookPartsLost(refusedCtx, base, unrelatedEdit, plan.coverage); len(lost) == 0 || refused.matches(unrelatedEdit) {
		t.Fatal("a correct formula must not excuse an unrelated workbook change")
	}
	for _, tc := range []struct {
		name string
		file []byte
	}{
		{"unchanged", base},
		{"wrong formula", realSheetTestWorkbookForFormulaGuard(t, `<c r="B8"><f>E8+3</f><v>10</v></c>`, "")},
		{"missing formula", realSheetTestWorkbookForFormulaGuard(t, `<c r="B8"><v>10</v></c>`, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := &craftFormulaProjection{expected: plan}
			ctx := context.WithValue(t.Context(), craftFormulaProjectionKey{}, proof)
			if lost := craftWorkbookPartsLost(ctx, base, tc.file, plan.coverage); lost != nil {
				t.Fatalf("package check treats the planned cell as editable: %v", lost)
			}
			if proof.matches(tc.file) || !errors.Is(craftVerifyFormulaInputs(tc.file, plan), craftsession.ErrFidelityLoss) {
				t.Fatal("unproved candidate must fail the separate formula check")
			}
		})
	}
}
