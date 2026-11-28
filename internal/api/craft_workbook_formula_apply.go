package api

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

type craftChatFormulaKey struct{}
type craftChatFormulaMode uint8

const (
	craftChatFormulaNone craftChatFormulaMode = iota
	craftChatFormulaSet
	craftChatFormulaLiteral
)

func craftChatFormula(ctx context.Context) craftChatFormulaMode {
	mode, _ := ctx.Value(craftChatFormulaKey{}).(craftChatFormulaMode)
	return mode
}

type craftFormulaCell struct{ col, row int }

type craftFormulaInputs struct {
	formulas map[string]map[craftFormulaCell]string
	coverage craftWorkbookEdits
}

func (inputs *craftFormulaInputs) record(address string, values [][]any) bool {
	sheet, area, ok := craftSheetAddress(address)
	if !ok || !inputs.coverage.add(address) {
		return false
	}
	sheet = strings.ToLower(sheet)
	if inputs.formulas == nil {
		inputs.formulas = map[string]map[craftFormulaCell]string{}
	}
	if inputs.formulas[sheet] == nil {
		inputs.formulas[sheet] = map[craftFormulaCell]string{}
	}
	cells := inputs.formulas[sheet]
	for cell := range cells {
		if cell.col >= area.col1 && cell.col <= area.col2 && cell.row >= area.row1 && cell.row <= area.row2 {
			delete(cells, cell)
		}
	}
	for y, row := range values {
		for x, value := range row {
			if text, ok := value.(string); ok && strings.HasPrefix(strings.TrimSpace(text), "=") {
				cells[craftFormulaCell{area.col1 + x, area.row1 + y}] = strings.TrimPrefix(strings.TrimSpace(text), "=")
			}
		}
	}
	if len(cells) == 0 {
		delete(inputs.formulas, sheet)
	}
	return true
}

func craftAppliedFormulaInputs(commands json.RawMessage) (craftFormulaInputs, bool) {
	resolved, err := resolveCraftWorkbookOps(commands)
	if err != nil {
		return craftFormulaInputs{}, false
	}
	var ops []craftUndoOp
	if json.Unmarshal(resolved, &ops) != nil {
		return craftFormulaInputs{}, false
	}
	out := craftFormulaInputs{}
	for _, op := range ops {
		var address string
		var rows [][]any
		switch op.Command {
		case "cell.set":
			var input any
			if json.Unmarshal(op.Params["cell"], &address) != nil || json.Unmarshal(op.Params["input"], &input) != nil {
				return craftFormulaInputs{}, false
			}
			rows = [][]any{{input}}
		case "range.setValues":
			if json.Unmarshal(op.Params["range"], &address) != nil || json.Unmarshal(op.Params["values"], &rows) != nil {
				return craftFormulaInputs{}, false
			}
		case "range.clear":
			if json.Unmarshal(op.Params["range"], &address) != nil {
				return craftFormulaInputs{}, false
			}
		default:
			return craftFormulaInputs{}, false
		}
		if !out.record(address, rows) {
			return craftFormulaInputs{}, false
		}
	}
	return out, true
}

func craftVerifyFormulaInputs(workbook []byte, expected craftFormulaInputs) error {
	if len(expected.coverage.cells) == 0 {
		return nil
	}
	loss := &craftsession.FidelityLossError{Parts: []craftsession.FidelityPart{{Code: "formula_plan_mismatch", Count: 1, Part: "worksheet", Element: "formula", Check: "plan_mismatch", Source: "server_guard"}}}
	z, parts, ok := craftWorkbookPartFiles(workbook)
	if !ok {
		return loss
	}
	sheets, err := craftsession.WorkbookWorksheetParts(z)
	if err != nil {
		return loss
	}
	edits := expected.coverage
	var checked int
	edits.observeFormula = func(sheet string, col, row int, formula craftCellXML) error {
		want, planned := expected.formulas[strings.ToLower(sheet)][craftFormulaCell{col, row}]
		if !planned {
			if formula.present {
				return loss
			}
			return nil
		}
		if !formula.plain || !formula.present || formula.text != want {
			return loss
		}
		checked++
		return nil
	}
	visited := 0
	for path, sheet := range sheets {
		if expected.coverage.cells[strings.ToLower(sheet)] == nil {
			continue
		}
		if parts[path] == nil {
			return loss
		}
		if _, err := craftWorksheetProjection(parts[path], sheet, edits, false); err != nil {
			return loss
		}
		visited++
	}
	if visited != len(expected.coverage.cells) {
		return loss
	}
	for _, cells := range expected.formulas {
		checked -= len(cells)
	}
	if checked != 0 {
		return loss
	}
	return nil
}
