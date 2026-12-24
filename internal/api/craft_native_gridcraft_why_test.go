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
