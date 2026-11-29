package api

import (
	"encoding/json"
	"testing"
)

func TestGridCraftMCPHostToolPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, params, reason string
	}{
		{"read owner formulas", `{"name":"read_range","arguments":{"range":"'L'!B8:B577","formulas":true}}`, ""},
		{"upstream write anchor", `{"name":"write_range","arguments":{"range":"L!B8:B577","values":[["=\"Item_\"&E8"]]}}`, ""},
		{"clear contents", `{"name":"clear_range","arguments":{"range":"'L'!B8:B9"}}`, ""},
		{"clear budget", `{"name":"clear_range","arguments":{"range":"B8:B10008"}}`, CraftSheetReasonTooLarge},
		{"clear range hides unrelated inputs", `{"name":"clear_range","arguments":{"range":"A1","input":"x"}}`, CraftSheetReasonInvalid},
		{"bounded formatting", `{"name":"format_range","arguments":{"range":"L!B8:B9","bold":false,"italic":true,"numberFormat":"0.00","fillColor":"#336699"}}`, ""},
		{"formatting budget", `{"name":"format_range","arguments":{"range":"A1:A1001","bold":true}}`, CraftSheetReasonTooLarge},
		{"other formatting", `{"name":"format_range","arguments":{"range":"A1","fontSize":24}}`, CraftSheetReasonInvalid},
		{"custom number format", `{"name":"format_range","arguments":{"range":"A1","numberFormat":"0.000"}}`, CraftSheetReasonInvalid},
		{"null fill", `{"name":"format_range","arguments":{"range":"A1","fillColor":null,"bold":true}}`, CraftSheetReasonInvalid},
		{"desktop command", `{"name":"execute_command","arguments":{"command":"file.save"}}`, gridCraftMCPCapabilityUnavailable},
		{"foreign document", `{"name":"read_range","arguments":{"doc":"other","range":"B8"}}`, CraftSheetReasonInvalid},
		{"foreign window", `{"name":"set_cell","arguments":{"window":"other","cell":"B8","input":1}}`, CraftSheetReasonInvalid},
		{"external range", `{"name":"get_cell","arguments":{"cell":"[other.xlsx]Sheet1!B8"}}`, CraftSheetReasonInvalid},
		{"read budget", `{"name":"read_range","arguments":{"range":"B8:B10008"}}`, CraftSheetReasonTooLarge},
		{"outside workbook", `{"name":"write_range","arguments":{"range":"XFD1","values":[[1,2]]}}`, CraftSheetReasonInvalid},
		{"indirect formula", `{"name":"evaluate_formula","arguments":{"formula":"INDIRECT(\"E8\")"}}`, CraftSheetReasonFormula},
		{"evaluate cross-sheet COUNTIFS", `{"name":"evaluate_formula","arguments":{"formula":"=COUNTIFS('Source Data'!A2:A4,\"yes\")"}}`, ""},
		{"evaluate cross-sheet SUMIFS", `{"name":"evaluate_formula","arguments":{"formula":"=SUMIFS('Source Data'!B2:B4,'Source Data'!A2:A4,\"yes\")"}}`, ""},
		{"evaluate nested UNIQUE", `{"name":"evaluate_formula","arguments":{"formula":"=TEXTJOIN(\"|\",TRUE,UNIQUE(S1!AM19:AM371))"}}`, CraftSheetReasonFormula},
		{"evaluate ordinary formula", `{"name":"evaluate_formula","arguments":{"formula":"SUM(A1:A2)"}}`, ""},
		{"explicit null boolean", `{"name":"read_range","arguments":{"formulas":null}}`, CraftSheetReasonInvalid},
		{"null set_cell", `{"name":"set_cell","arguments":{"cell":"A1","input":null}}`, CraftSheetReasonInvalid},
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
