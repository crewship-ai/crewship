package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

var gridCraftFormatTool = json.RawMessage(`{
  "name": "format_range",
  "description": "Change the formatting of existing cells on the attached Sheet. Supports built-in number formats, bold, italic and solid #RRGGBB fill. Undo can restore the exact original styles while this version is still current.",
  "inputSchema": {
    "type": "object",
    "additionalProperties": false,
    "required": ["range"],
    "properties": {
      "range": {"type": "string", "description": "A bounded A1 cell or rectangle of existing cells, optionally qualified with a sheet name. At most 1000 cells."},
      "bold": {"type": "boolean"},
      "italic": {"type": "boolean"},
      "fillColor": {"type": "string", "pattern": "^#[0-9a-fA-F]{6}$"},
      "numberFormat": {"enum": ["General", "Number", "Percentage", "Short Date", "Text", "0.00", "0.00%"]}
    }
  }
}`)

const gridCraftExactFormatInverse = "exact_format_base_v1"

type gridCraftFormatUndo struct {
	Kind  string `json:"kind"`
	Cells int    `json:"cells"`
}

type gridCraftFormatArgs struct {
	Range string `json:"range"`
	gridCraftRangeFormat
}

type gridCraftFormatOperation struct {
	Command string              `json:"command"`
	Params  gridCraftFormatArgs `json:"params"`
}

type gridCraftFormatPlan struct {
	sheet, address string
	area           nativeAgentEngineArea
	format         gridCraftRangeFormat
	changed        int
}

func newGridCraftFormatPlan(call gridCraftMCPToolCall, defaultSheet string) (gridCraftMCPPreparedWrite, error) {
	var args gridCraftFormatArgs
	if json.Unmarshal(call.Arguments, &args) != nil || !args.valid() {
		return gridCraftMCPPreparedWrite{}, craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
	}
	address, _ := json.Marshal(args.Range)
	area, ok := gridCraftMCPArea(address)
	if !ok || area.cells() > gridCraftFormatCellLimit {
		return gridCraftMCPPreparedWrite{}, craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
	}
	if i := strings.LastIndexByte(args.Range, '!'); i >= 0 {
		defaultSheet = args.Range[:i]
		if len(defaultSheet) >= 2 && defaultSheet[0] == '\'' && defaultSheet[len(defaultSheet)-1] == '\'' {
			defaultSheet = strings.ReplaceAll(defaultSheet[1:len(defaultSheet)-1], "''", "'")
		}
	}
	rangeOnly := gridCraftMCPLocalAddress(address)
	params := map[string]json.RawMessage{}
	params["sheet"], _ = json.Marshal(defaultSheet)
	params["range"], _ = json.Marshal(rangeOnly)
	qualified, err := nativeAgentSheetAddress("", params, "range")
	if err != nil {
		return gridCraftMCPPreparedWrite{}, err
	}
	// The journal carries a validated format request so a concurrent save
	// can prove the exact style-only transition from the immutable versions.
	commands, _ := json.Marshal([]gridCraftFormatOperation{{
		Command: "range.format",
		Params:  gridCraftFormatArgs{Range: qualified, gridCraftRangeFormat: args.gridCraftRangeFormat},
	}})
	return gridCraftMCPPreparedWrite{
		commands: commands, address: qualified,
		format: &gridCraftFormatPlan{sheet: defaultSheet, address: qualified, area: area, format: args.gridCraftRangeFormat},
	}, nil
}

func (p *gridCraftFormatPlan) apply(ctx context.Context, raw []byte) ([]byte, error) {
	out, count, err := writeGridCraftFormatPackage(ctx, raw, p.sheet, p.area, p.format)
	if err != nil {
		if errors.Is(err, errGridCraftFormatUnsupported) {
			return nil, craftNativeChatRefusal{reason: CraftSheetReasonNotUndoable}
		}
		return nil, sheetApplyPhase(ctx, sheetApplyWrite, err)
	}
	p.changed = count
	return out, nil
}

func gridCraftVersionFormat(ops string) *gridCraftFormatPlan {
	var batch []gridCraftFormatOperation
	if json.Unmarshal([]byte(ops), &batch) != nil || len(batch) != 1 || batch[0].Command != "range.format" {
		return nil
	}
	args := batch[0].Params
	sheet, area, ok := craftSheetAddress(args.Range)
	if !ok || !args.valid() || area.cells() > gridCraftFormatCellLimit {
		return nil
	}
	return &gridCraftFormatPlan{sheet: sheet, address: args.Range, area: area, format: args.gridCraftRangeFormat}
}
