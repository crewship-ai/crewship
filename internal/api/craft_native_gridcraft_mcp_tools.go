package api

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const gridCraftMCPCapabilityUnavailable = "capability_unavailable"

type gridCraftMCPToolAccess uint8

const (
	gridCraftMCPUnavailable gridCraftMCPToolAccess = iota
	gridCraftMCPRead
	gridCraftMCPWrite
)

// The host's GridCraft allowlist. A tool outside it is never listed or called.
var (
	gridCraftMCPReadTools  = []string{"read_range", "inspect_workbook", "get_cell", "list_commands", "list_functions", "evaluate_formula"}
	gridCraftMCPWriteTools = []string{"write_range", "set_cell", "clear_range", gridCraftMCPReplaceTool}
)

func gridCraftMCPAccess(name string) gridCraftMCPToolAccess {
	switch {
	case slices.Contains(gridCraftMCPReadTools, name):
		return gridCraftMCPRead
	case slices.Contains(gridCraftMCPWriteTools, name):
		return gridCraftMCPWrite
	default:
		return gridCraftMCPUnavailable
	}
}

type gridCraftMCPToolCall struct {
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	readReceipt string
}

// The worker applies its pinned schema independently. The host accepts only
// workbook-local arguments and checks its own range and formula limits.
func parseGridCraftMCPTool(raw json.RawMessage, formulas bool) (gridCraftMCPToolCall, string) {
	params, ok := nativeAgentEngineParams(raw, []string{"name"}, "arguments", "_meta")
	var call gridCraftMCPToolCall
	if !ok || json.Unmarshal(params["name"], &call.Name) != nil || call.Name == "" {
		return call, CraftSheetReasonInvalid
	}
	if gridCraftMCPAccess(call.Name) == gridCraftMCPUnavailable {
		return call, gridCraftMCPCapabilityUnavailable
	}
	call.Arguments = params["arguments"]
	if call.Arguments == nil {
		call.Arguments = json.RawMessage("{}")
	}
	if len(call.Arguments) > nativeAgentCommandBytes {
		return call, CraftSheetReasonTooLarge
	}

	if gridCraftMCPAccess(call.Name) == gridCraftMCPWrite {
		args, ok := nativeAgentEngineParams(call.Arguments, nil, "range", "values", "parse", "cell", "input", "sheet", "find", "replace", "match", "read_receipt")
		if !ok {
			return call, CraftSheetReasonInvalid
		}
		if raw := args["read_receipt"]; raw != nil {
			if json.Unmarshal(raw, &call.readReceipt) != nil || len(call.readReceipt) > 128 || call.readReceipt == "" {
				return call, CraftSheetReasonInvalid
			}
			delete(args, "read_receipt")
			call.Arguments, _ = json.Marshal(args)
		}
	}
	var required, optional []string
	switch call.Name {
	case "read_range":
		optional = []string{"range", "sheet", "formulas", "formatted"}
	case "get_cell":
		required = []string{"cell"}
	case "evaluate_formula":
		required, optional = []string{"formula"}, []string{"cell"}
	case "list_commands":
		optional = []string{"search"}
	case "list_functions":
		optional = []string{"search", "category"}
	case "write_range":
		required, optional = []string{"range", "values"}, []string{"parse"}
	case "set_cell":
		required = []string{"cell", "input"}
	case "clear_range":
		required = []string{"range"}
	case gridCraftMCPReplaceTool:
		required, optional = []string{"range", "find", "replace"}, []string{"sheet", "match"}
	}
	args, ok := nativeAgentEngineParams(call.Arguments, required, optional...)
	if !ok || !nativeAgentEngineOptionalSheet(args) {
		return call, CraftSheetReasonInvalid
	}
	for _, key := range []string{"search", "category"} {
		if raw := args[key]; raw != nil {
			var value string
			if string(raw) == "null" || json.Unmarshal(raw, &value) != nil || len(value) > 4096 {
				return call, CraftSheetReasonInvalid
			}
		}
	}
	for _, key := range []string{"formulas", "formatted", "parse"} {
		if !nativeAgentEngineOptionalBool(args, key) || string(args[key]) == "null" {
			return call, CraftSheetReasonInvalid
		}
	}
	if cell := args["cell"]; cell != nil {
		if area, ok := gridCraftMCPArea(cell); !ok || area.cells() != 1 {
			return call, CraftSheetReasonInvalid
		}
	}
	var area nativeAgentEngineArea
	if rawRange := args["range"]; rawRange != nil {
		area, ok = gridCraftMCPArea(rawRange)
		if !ok {
			return call, CraftSheetReasonInvalid
		}
		if (call.Name == "read_range" || call.Name == "clear_range" || call.Name == gridCraftMCPReplaceTool) && area.cells() > nativeAgentReadCells ||
			call.Name == gridCraftMCPReplaceTool && (area.width() > nativeAgentWriteCols || area.height() > nativeAgentWriteRows) {
			return call, CraftSheetReasonTooLarge
		}
	}
	if call.Name == gridCraftMCPReplaceTool {
		if _, err := gridCraftMCPReplaceRequest(args, ""); err != nil {
			return call, CraftSheetReasonInvalid
		}
		return call, ""
	}

	rules := nativeAgentEngineRules{formulas: formulas}
	var err error
	switch call.Name {
	case "evaluate_formula":
		var formula string
		if json.Unmarshal(args["formula"], &formula) != nil || strings.TrimSpace(formula) == "" || len(formula) > 32<<10 {
			return call, CraftSheetReasonInvalid
		}
		formula = strings.TrimSpace(formula)
		if !strings.HasPrefix(formula, "=") {
			formula = "=" + formula
		}
		err = rules.checkText(formula)
	case "set_cell":
		if string(args["input"]) == "null" {
			return call, CraftSheetReasonInvalid
		}
		err = nativeAgentEngineValue(args["input"], rules)
	case "write_range":
		anchor := gridCraftMCPLocalAddress(args["range"])
		// Upstream treats a range as its top-left anchor. The values
		// and the prepared worker plan determine the full footprint.
		first, _, _ := strings.Cut(anchor, ":")
		err = nativeAgentEngineValues(json.RawMessage(strconv.Quote(first)), args["values"], rules)
	}
	if errors.Is(err, errCraftNativeAgentFormula) {
		return call, CraftSheetReasonFormula
	}
	if err != nil {
		return call, CraftSheetReasonInvalid
	}
	return call, ""
}

func gridCraftMCPArea(raw json.RawMessage) (nativeAgentEngineArea, bool) {
	return nativeAgentEngineRange(json.RawMessage(strconv.Quote(gridCraftMCPLocalAddress(raw))))
}

func gridCraftMCPLocalAddress(raw json.RawMessage) string {
	var address string
	if json.Unmarshal(raw, &address) != nil || strings.ContainsAny(address, "[]") {
		return ""
	}
	if split := strings.LastIndexByte(address, '!'); split >= 0 {
		sheet := address[:split]
		if strings.HasPrefix(sheet, "'") && strings.HasSuffix(sheet, "'") && len(sheet) >= 2 {
			sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
		}
		if !nativeAgentEngineOptionalSheet(map[string]json.RawMessage{"sheet": json.RawMessage(strconv.Quote(sheet))}) {
			return ""
		}
		address = address[split+1:]
	}
	return strings.ToUpper(strings.ReplaceAll(address, "$", ""))
}
