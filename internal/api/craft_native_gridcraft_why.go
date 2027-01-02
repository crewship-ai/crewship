package api

import (
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// What an agent should do after a structural call the Sheet engine refused as
// invalid. The engine gives no reason of its own.
const (
	gridCraftChartOneArea = "range must be one rectangle such as Sales!A1:B6, with the names in its first column, the values beside them and headings in its first row. A list of areas is not taken."
	gridCraftChartApart   = " When the names and the values are not beside each other, write them into two neighbouring empty columns with formulas such as =A2 and =D2, and chart those."
	gridCraftChartAt      = "at must be one cell of the sheet the data is on, without the sheet's name, such as F2. Leave it out to place the chart beside the data."
	gridCraftChartOther   = "The chart could not be made from these parameters. "
	gridCraftSheetName    = "name is required: a new name that no sheet has yet, at most 31 characters, without : \\ / ? * [ ]."
)

// gridCraftStructuralWhy adds to an invalid_params refusal what to send
// instead. Any other refusal stays as it is.
// lock is set when a protection of the workbook forbids the change.
func gridCraftStructuralWhy(r *craftagent.Refusal, tool string, params json.RawMessage, lock string) *craftagent.Refusal {
	if why := craftWorkbookLockWhy[lock]; why != "" && r != nil {
		out := *r
		out.Message = why + " Nothing was changed."
		out.Hint = "Tell the person. Only they can lift the protection, in the program that set it. Do not work around it with a copy, another sheet or another tool."
		return &out
	}
	if r == nil || r.Reason != craftagent.ReasonInvalid {
		return r
	}
	var in map[string]json.RawMessage
	_ = json.Unmarshal(params, &in)
	text := func(name string) string {
		var s string
		_ = json.Unmarshal(in[name], &s)
		return s
	}
	why := ""
	switch tool {
	case "insert_chart":
		switch area := text("range"); {
		case strings.ContainsAny(area, ",;"):
			why = gridCraftChartOneArea + gridCraftChartApart
		case !strings.Contains(area, ":"):
			why = gridCraftChartOneArea
		case strings.ContainsAny(text("at"), "!:,"):
			why = gridCraftChartAt
		default:
			why = gridCraftChartOther + gridCraftChartOneArea
		}
	case "insert_sheet":
		why = gridCraftSheetName
	default:
		return r
	}
	out := *r
	detail := map[string]string{"why": why}
	if old, ok := r.Detail.(map[string]string); ok {
		for k, v := range old {
			detail[k] = v
		}
	}
	out.Detail = detail
	return &out
}

// gridCraftFormulaWhy says what is wrong with the first formula of a call that was
// refused because of one, with the formula itself, or "".
func gridCraftFormulaWhy(reason string, params json.RawMessage) string {
	var call struct {
		Arguments struct {
			Formula, Input any
			Values         [][]any
		}
	}
	if reason != CraftSheetReasonFormula || json.Unmarshal(params, &call) != nil {
		return ""
	}
	texts := []any{call.Arguments.Input}
	if formula, ok := call.Arguments.Formula.(string); ok {
		texts = append(texts, "="+strings.TrimPrefix(strings.TrimSpace(formula), "="))
	}
	for _, row := range call.Arguments.Values {
		texts = append(texts, row...)
	}
	for _, v := range texts {
		text, _ := v.(string)
		if text = strings.TrimSpace(text); !strings.HasPrefix(text, "=") {
			continue
		}
		if why := CraftAgentFormulaRefusal(text); why != "" {
			if r := []rune(text); len(r) > 100 {
				text = string(r[:100]) + "..."
			}
			return text + ": " + why
		}
	}
	return ""
}
