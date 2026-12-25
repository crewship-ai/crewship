package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func TestGridCraftStructuralWhy(t *testing.T) {
	for _, c := range []struct{ tool, params, want string }{
		{"insert_chart", `{"range":"A1:A6,D1:D6","type":"column"}`, "two neighbouring empty columns"},
		{"insert_chart", `{"range":"A1:A6;D1:D6"}`, "one rectangle"},
		{"insert_chart", `{}`, "one rectangle"},
		{"insert_chart", `{"range":"A1:B6","at":"'Souhrn'!F2"}`, "without the sheet's name"},
		{"insert_chart", `{"range":"A1:B6","type":"radarr"}`, "could not be made"},
		{"insert_sheet", `{}`, "name is required"},
	} {
		got := gridCraftStructuralWhy(gridCraftAgentRefusal(CraftSheetReasonInvalid), c.tool, json.RawMessage(c.params), "")
		detail, _ := got.Detail.(map[string]string)
		if got.Reason != craftagent.ReasonInvalid || detail["host_reason"] != CraftSheetReasonInvalid || !strings.Contains(detail["why"], c.want) {
			t.Errorf("%s %s: %+v", c.tool, c.params, got)
		}
	}
	busy := gridCraftAgentRefusal(CraftSheetReasonBusy)
	if gridCraftStructuralWhy(busy, "insert_chart", nil, "") != busy {
		t.Error("another refusal was changed")
	}
	width := gridCraftAgentRefusal(CraftSheetReasonInvalid)
	if gridCraftStructuralWhy(width, "set_column_width", nil, "") != width {
		t.Error("another tool's refusal was changed")
	}
}

// An agent that writes cells learns which formula was refused and what to write.
func TestGridCraftFormulaWhy(t *testing.T) {
	for _, c := range []struct{ tool, params, want string }{
		{"set_cell", `{"cell":"A1","input":"=VALUE(\"5.6.2026\")"}`, "DATE(year,month,day)"},
		{"write_range", `{"range":"A1:B1","values":[[1,"=\"5/6/2026\"+0"]]}`, "month first"},
		{"write_range", `{"range":"A1:B1","values":[["=A2",  "=NOW()"]]}`, "=NOW(): the function NOW is not offered"},
		{"evaluate_formula", `{"formula":"YEAR(\"5.6.2026\")"}`, "month first"},
	} {
		_, r := gridCraftAgentCall(craftagent.Call{Tool: c.tool, Params: json.RawMessage(c.params)})
		if r == nil || r.Reason != craftagent.ReasonInvalid {
			t.Fatalf("%s: %+v", c.params, r)
		}
		if detail, _ := r.Detail.(map[string]string); !strings.Contains(detail["why"], c.want) || detail["host_reason"] != CraftSheetReasonFormula {
			t.Errorf("%s: %v", c.params, r.Detail)
		}
		text := gridCraftStructuralUnavailableText(CraftSheetReasonFormula, json.RawMessage(`{"name":"`+c.tool+`","arguments":`+c.params+`}`))
		var body map[string]string
		if json.Unmarshal(text, &body) != nil || !strings.Contains(body["why"], c.want) {
			t.Errorf("%s: %s", c.params, text)
		}
	}
	if _, r := gridCraftAgentCall(craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"cell":"A1","input":"=VALUE(\"2026-06-05\")"}`)}); r != nil {
		t.Errorf("a clear date is refused: %+v", r)
	}
}
