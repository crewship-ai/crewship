package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGridCraftMCPReplaceToolPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, params, reason string
	}{
		{"sheet-qualified prefix", `{"name":"replace_in_range","arguments":{"range":"'L'!B8:B577","find":"L_","replace":"Loan_","read_receipt":"1.x"}}`, ""},
		{"separate sheet and mode", `{"name":"replace_in_range","arguments":{"range":"B8:B577","sheet":"L","find":"L_","replace":"","match":"formula_literal_prefix"}}`, ""},
		{"text only", `{"name":"replace_in_range","arguments":{"range":"A1:C3","find":"x","replace":"y","match":"text_prefix"}}`, ""},
		{"empty find", `{"name":"replace_in_range","arguments":{"range":"B8:B9","find":"","replace":"Loan_"}}`, CraftSheetReasonInvalid},
		{"non-literal find", `{"name":"replace_in_range","arguments":{"range":"B8:B9","find":1,"replace":"Loan_"}}`, CraftSheetReasonInvalid},
		{"non-literal replace", `{"name":"replace_in_range","arguments":{"range":"B8:B9","find":"L_","replace":null}}`, CraftSheetReasonInvalid},
		{"missing replace", `{"name":"replace_in_range","arguments":{"range":"B8:B9","find":"L_"}}`, CraftSheetReasonInvalid},
		{"unknown mode", `{"name":"replace_in_range","arguments":{"range":"B8:B9","find":"L_","replace":"M_","match":"regex"}}`, CraftSheetReasonInvalid},
		{"conflicting sheets", `{"name":"replace_in_range","arguments":{"range":"'L'!B8:B9","sheet":"M","find":"L_","replace":"M_"}}`, CraftSheetReasonInvalid},
		{"apostrophe sheet", `{"name":"replace_in_range","arguments":{"range":"'O''Brien'!B8:B9","find":"L_","replace":"M_"}}`, CraftSheetReasonInvalid},
		{"too many cells", `{"name":"replace_in_range","arguments":{"range":"B8:B10008","find":"L_","replace":"M_"}}`, CraftSheetReasonTooLarge},
		{"too many columns", `{"name":"replace_in_range","arguments":{"range":"A1:GT1","find":"L_","replace":"M_"}}`, CraftSheetReasonTooLarge},
		{"too many rows", `{"name":"replace_in_range","arguments":{"range":"B8:B1008","find":"L_","replace":"M_"}}`, CraftSheetReasonTooLarge},
		{"write values smuggled", `{"name":"replace_in_range","arguments":{"range":"B8","find":"L_","replace":"M_","values":[["=1"]]}}`, CraftSheetReasonInvalid},
		{"external range", `{"name":"replace_in_range","arguments":{"range":"[x.xlsx]L!B8","find":"L_","replace":"M_"}}`, CraftSheetReasonInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, reason := parseGridCraftMCPTool(json.RawMessage(tc.params), true)
			if reason != tc.reason {
				t.Fatalf("got reason %q, want %q", reason, tc.reason)
			}
			if reason == "" && gridCraftMCPAccess(call.Name) != gridCraftMCPWrite {
				t.Fatal("replace_in_range is not gated as a write")
			}
		})
	}
}

func TestGridCraftMCPReplaceRequestResolvesSheet(t *testing.T) {
	args := func(raw string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	r, err := gridCraftMCPReplaceRequest(args(`{"range":"B8:B9","find":"L_","replace":"Loan_"}`), "Default")
	if err != nil || r.sheet != "Default" || r.address != "B8:B9" || !r.textAndFormula || r.formulaLiteral {
		t.Fatalf("default sheet: %+v %v", r, err)
	}
	r, err = gridCraftMCPReplaceRequest(args(`{"range":"'L'!$B$8:$B$9","find":"L_","replace":"Loan_","match":"formula_literal_prefix"}`), "Default")
	if err != nil || r.sheet != "L" || r.address != "B8:B9" || !r.formulaLiteral || r.textAndFormula {
		t.Fatalf("qualified range: %+v %v", r, err)
	}
	r, err = gridCraftMCPReplaceRequest(args(`{"range":"B8","sheet":"l","find":"L_","replace":"Loan_","match":"text_prefix"}`), "Default")
	if err != nil || r.sheet != "l" || r.formulaLiteral || r.textAndFormula {
		t.Fatalf("named sheet: %+v %v", r, err)
	}
}

// The motivating change: 570 formulas ="L_"&E8 on sheet L, B8:B577.
func TestGridCraftMCPReplaceResolvesOneWriteRange(t *testing.T) {
	values := make([]string, 0, 570)
	for row := 8; row <= 577; row++ {
		values = append(values, fmt.Sprintf(`[%q]`, fmt.Sprintf(`="L_"&E%d`, row)))
	}
	read := `{"result":{"sheet":"L","values":[` + strings.Join(values, ",") + `]}}`
	replace := craftWorkbookReplace{sheet: "L", address: "B8:B577", find: "L_", replacement: "Loan_", textAndFormula: true}
	replace.area, _ = nativeAgentEngineRange(json.RawMessage(`"B8:B577"`))
	commands, old, err := replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
	if err != nil || len(old) != 1 || nativeAgentChangeSummary(commands).CellsChanged != 570 {
		t.Fatalf("plan: %s %v", commands, err)
	}
	write, err := gridCraftMCPReplaceWriteCall(commands)
	if err != nil {
		t.Fatal(err)
	}
	var args struct {
		Range  string     `json:"range"`
		Values [][]string `json:"values"`
	}
	if write.Name != "write_range" || json.Unmarshal(write.Arguments, &args) != nil || args.Range != "'L'!B8:B577" || len(args.Values) != 570 ||
		args.Values[0][0] != `="Loan_"&E8` || args.Values[569][0] != `="Loan_"&E577` {
		t.Fatalf("write call: %s %s", write.Name, write.Arguments)
	}
	// The worker plan for this call is checked like an agent's own write_range.
	plan := `{"command":"range.setValues","params":{"sheet":"L","range":"B8:B577","values":` + string(gridCraftMCPTestJSON(t, args.Values)) + `},"footprint":{"sheet":"L","range":"B8:B577"}}`
	prepared, err := verifyGridCraftMCPPlan(*write, "Other", json.RawMessage(plan))
	if err != nil || prepared.address != "'L'!B8:B577" || !nativeAgentFormulaLike(prepared.commands) {
		t.Fatalf("prepared: %+v %v", prepared, err)
	}
}

func TestGridCraftMCPReplaceTextAndFormulaCells(t *testing.T) {
	read := `{"result":{"sheet":"L","values":[["'L_one","=\"L_\"&E9"],["'L_two","=\"L_\"&E10"]]}}`
	replace := craftWorkbookReplace{sheet: "L", address: "B8:C9", find: "L_", replacement: "Loan_", textAndFormula: true}
	replace.area, _ = nativeAgentEngineRange(json.RawMessage(`"B8:C9"`))
	commands, _, err := replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	write, err := gridCraftMCPReplaceWriteCall(commands)
	var got struct {
		Values [][]string `json:"values"`
	}
	if err != nil || json.Unmarshal(write.Arguments, &got) != nil ||
		fmt.Sprint(got.Values) != fmt.Sprint([][]string{{"'Loan_one", `="Loan_"&E9`}, {"'Loan_two", `="Loan_"&E10`}}) {
		t.Fatalf("text and formula: %v %v", write, err)
	}

	// Only text cells, or only formulas, by mode.
	for _, tc := range []struct {
		text, formula bool
		want          int
	}{{true, false, 2}, {false, true, 2}} {
		r := replace
		r.textAndFormula, r.formulaLiteral = false, tc.formula
		commands, _, err := r.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
		if err != nil || nativeAgentChangeSummary(commands).CellsChanged != tc.want {
			t.Fatalf("mode text=%t formula=%t: %s %v", tc.text, tc.formula, commands, err)
		}
	}
}

func TestGridCraftMCPReplaceLeavesOtherCellsAndRefusesGaps(t *testing.T) {
	replace := craftWorkbookReplace{sheet: "L", address: "B8:B11", find: "L_", replacement: "Loan_", textAndFormula: true}
	replace.area, _ = nativeAgentEngineRange(json.RawMessage(`"B8:B11"`))

	// Unmatched cells at the edges stay outside the write.
	read := `{"result":{"sheet":"L","values":[["'Other"],["=\"L_\"&E9"],["=\"L_\"&E10"],[42]]}}`
	commands, _, err := replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	write, err := gridCraftMCPReplaceWriteCall(commands)
	if err != nil || !strings.Contains(string(write.Arguments), `"range":"'L'!B9:B10"`) {
		t.Fatalf("edge cells: %v %v", write, err)
	}

	// A gap between matches is never rewritten; the call is refused instead.
	read = `{"result":{"sheet":"L","values":[["=\"L_\"&E8"],[null],["=\"L_\"&E10"],["'L_x"]]}}`
	commands, _, err = replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var refusal craftNativeChatRefusal
	if _, err := gridCraftMCPReplaceWriteCall(commands); !errors.As(err, &refusal) || refusal.reason != gridCraftMCPReplaceNotContiguous {
		t.Fatalf("gap: %v", err)
	}

	// Zero matches plan no write at all.
	read = `{"result":{"sheet":"L","values":[["'Other"],["=E9"],[null],[1]]}}`
	commands, _, err = replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil)
	if err != nil || commands != nil {
		t.Fatalf("zero matches: %s %v", commands, err)
	}

	// A replacement producing a disallowed formula is refused by the formula rules.
	read = `{"result":{"sheet":"L","values":[["=\"L_\"&WEBSERVICE(\"x\")"],[null],[null],[null]]}}`
	if _, _, err := replace.plan(t.Context(), gridCraftMCPFixedRead(t, read), CraftNativeDocumentProfile{}, nil); !errors.Is(err, errCraftNativeAgentFormula) {
		t.Fatalf("formula rules: %v", err)
	}
}

func TestGridCraftMCPReplaceListedOnlyForWriters(t *testing.T) {
	engine := []json.RawMessage{
		json.RawMessage(`{"name":"read_range","inputSchema":{"type":"object","properties":{"range":{"type":"string"}}}}`),
		// An engine tool of the same name never replaces the host's definition.
		json.RawMessage(`{"name":"replace_in_range","inputSchema":{"type":"object","properties":{}}}`),
	}
	for _, write := range []bool{false, true} {
		var found []json.RawMessage
		for _, raw := range gridCraftMCPListedTools(engine, write, false) {
			if strings.Contains(string(raw), `"name":"replace_in_range"`) {
				found = append(found, raw)
			}
		}
		if len(found) != map[bool]int{false: 0, true: 1}[write] {
			t.Fatalf("write=%t: %d replace_in_range tools", write, len(found))
		}
		if write {
			var tool struct {
				InputSchema struct {
					Required   []string                   `json:"required"`
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"inputSchema"`
			}
			if json.Unmarshal(found[0], &tool) != nil || strings.Join(tool.InputSchema.Required, ",") != "range,find,replace,read_receipt" ||
				tool.InputSchema.Properties["match"] == nil {
				t.Fatalf("schema: %s", found[0])
			}
		}
	}
}

func gridCraftMCPFixedRead(t *testing.T, answer string) CraftNativeAgentInspect {
	return func(_ context.Context, _ CraftNativeDocumentProfile, _ []byte, query json.RawMessage) (json.RawMessage, error) {
		if !strings.Contains(string(query), `"formulas":true`) {
			t.Fatalf("replacement read without formulas: %s", query)
		}
		return json.RawMessage(answer), nil
	}
}

func gridCraftMCPTestJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
