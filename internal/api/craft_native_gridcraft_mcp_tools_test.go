package api

import (
	"encoding/json"
	"slices"
	"testing"
)

// The allowlist now comes from craftagent/policy/gridcraft.json. Moving a tool
// in or out of it is a reviewed change of this test too.
func TestGridCraftMCPAllowlistFromPolicy(t *testing.T) {
	if want := []string{"read_range", "inspect_workbook", "get_cell", "list_commands", "list_functions", "evaluate_formula"}; !slices.Equal(gridCraftMCPReadTools, want) {
		t.Fatalf("read tools %v, want %v", gridCraftMCPReadTools, want)
	}
	if want := []string{"write_range", "set_cell", "clear_range", gridCraftMCPReplaceTool}; !slices.Equal(gridCraftMCPWriteTools, want) {
		t.Fatalf("write tools %v, want %v", gridCraftMCPWriteTools, want)
	}
}

func TestGridCraftMCPHostToolPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, params, reason string
	}{
		{"read owner formulas", `{"name":"read_range","arguments":{"range":"'L'!B8:B577","formulas":true}}`, ""},
		{"upstream write anchor", `{"name":"write_range","arguments":{"range":"L!B8:B577","values":[["=\"Item_\"&E8"]]}}`, ""},
		{"clear contents", `{"name":"clear_range","arguments":{"range":"'L'!B8:B9"}}`, ""},
		{"clear budget", `{"name":"clear_range","arguments":{"range":"B8:B10008"}}`, CraftSheetReasonTooLarge},
		{"clear range hides unrelated inputs", `{"name":"clear_range","arguments":{"range":"A1","input":"x"}}`, CraftSheetReasonInvalid},
		{"desktop command", `{"name":"execute_command","arguments":{"command":"file.save"}}`, gridCraftMCPCapabilityUnavailable},
		{"foreign document", `{"name":"read_range","arguments":{"doc":"other","range":"B8"}}`, CraftSheetReasonInvalid},
		{"foreign window", `{"name":"set_cell","arguments":{"window":"other","cell":"B8","input":1}}`, CraftSheetReasonInvalid},
		{"external range", `{"name":"get_cell","arguments":{"cell":"[other.xlsx]Sheet1!B8"}}`, CraftSheetReasonInvalid},
		{"read budget", `{"name":"read_range","arguments":{"range":"B8:B10008"}}`, CraftSheetReasonTooLarge},
		{"outside workbook", `{"name":"write_range","arguments":{"range":"XFD1","values":[[1,2]]}}`, CraftSheetReasonInvalid},
		{"indirect formula", `{"name":"evaluate_formula","arguments":{"formula":"INDIRECT(\"E8\")"}}`, CraftSheetReasonFormula},
		{"evaluate ordinary formula", `{"name":"evaluate_formula","arguments":{"formula":"SUM(A1:A2)"}}`, ""},
		{"explicit null boolean", `{"name":"read_range","arguments":{"formulas":null}}`, CraftSheetReasonInvalid},
		{"null set_cell", `{"name":"set_cell","arguments":{"cell":"A1","input":null}}`, CraftSheetReasonInvalid},
		{"sheet that is no name", `{"name":"write_range","arguments":{"range":"A1","sheet":"a/b","values":[[1]]}}`, CraftSheetReasonInvalid},
		{"sheet is null", `{"name":"write_range","arguments":{"range":"A1","sheet":null,"values":[[1]]}}`, CraftSheetReasonInvalid},
		{"two different sheets", `{"name":"write_range","arguments":{"range":"Data!A1","sheet":"Notes","values":[[1]]}}`, CraftSheetReasonInvalid},
		{"sheet without a range", `{"name":"write_range","arguments":{"sheet":"Notes","values":[[1]]}}`, CraftSheetReasonInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reason := parseGridCraftMCPTool(json.RawMessage(tc.params), true)
			if reason != tc.reason {
				t.Fatalf("got reason %q, want %q", reason, tc.reason)
			}
		})
	}
	_, reason := parseGridCraftMCPTool(json.RawMessage(`{"name":"set_cell","arguments":{"cell":"A1","input":"=SUM(A2:A4)"}}`), false)
	if reason != CraftSheetReasonFormula {
		t.Fatalf("formulas disabled returned %q", reason)
	}
}

// The agent names the sheet beside the address as often as in it; the engine
// always gets one address.
func TestGridCraftMCPSheetArgument(t *testing.T) {
	for _, tc := range []struct{ params, key, want string }{
		{`{"name":"write_range","arguments":{"range":"A1","sheet":"Poznámky","values":[["x"]]}}`, "range", "'Poznámky'!A1"},
		{`{"name":"write_range","arguments":{"range":"Poznámky!A1","sheet":"Poznámky","values":[["x"]]}}`, "range", "Poznámky!A1"},
		{`{"name":"clear_range","arguments":{"range":"'It''s'!A1:B2","sheet":"It's"}}`, "range", "'It''s'!A1:B2"},
		{`{"name":"set_cell","arguments":{"cell":"B2","sheet":"It's","input":1}}`, "cell", "'It''s'!B2"},
		{`{"name":"get_cell","arguments":{"cell":"B2","sheet":"Q1 plan"}}`, "cell", "'Q1 plan'!B2"},
		{`{"name":"get_cell","arguments":{"cell":"B2"}}`, "cell", "B2"},
	} {
		call, reason := parseGridCraftMCPTool(json.RawMessage(tc.params), true)
		var args map[string]any
		if err := json.Unmarshal(call.Arguments, &args); reason != "" || err != nil {
			t.Fatalf("%s: reason %q, %v", tc.params, reason, err)
		}
		if _, left := args["sheet"]; left || args[tc.key] != tc.want {
			t.Errorf("%s: engine arguments %v, want %s", tc.params, args, tc.want)
		}
	}
	call, reason := parseGridCraftMCPTool(json.RawMessage(`{"name":"read_range","arguments":{"range":"A1","sheet":"Notes"}}`), true)
	if reason != "" || string(call.Arguments) != `{"range":"A1","sheet":"Notes"}` {
		t.Errorf("read_range keeps its own sheet: %s, %q", call.Arguments, reason)
	}
}
