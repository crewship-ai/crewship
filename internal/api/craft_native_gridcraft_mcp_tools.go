package api

import (
	"encoding/json"

	"errors"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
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
// It is derived from the one declaration of what GridCraft may offer an agent
// (internal/craftagent/policy/gridcraft.json, blocked tools left out); this
// layer still checks every call itself.
var (
	gridCraftMCPReadTools  = craftagent.MustPolicy(craftapps.Sheet).Allowed(craftagent.AccessRead)
	gridCraftMCPWriteTools = gridCraftMCPContentTools()
)

// gridCraftMCPContentTools are the policy's write tools of the content class: the cell writes
// this route plans and proves. Structural tools go through craft_call only.
func gridCraftMCPContentTools() []string {
	var out []string
	for _, t := range craftagent.MustPolicy(craftapps.Sheet).Tools {
		if t.Access == craftagent.AccessWrite && t.Class == craftagent.ClassContent && t.Blocked == "" {
			out = append(out, t.Name)
		}
	}
	return out
}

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
	if args, ok := gridCraftMCPSheetInAddress(call); ok {
		call.Arguments = args
	} else {
		return call, CraftSheetReasonInvalid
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

// gridCraftMCPSheetInAddress moves a separate sheet argument into the address of
// the tools whose schema names the sheet only there ("Notes!A1"). read_range and
// replace_in_range take a sheet of their own. A sheet that is no sheet name, or
// differs from the one in the address, is refused.
func gridCraftMCPSheetInAddress(call gridCraftMCPToolCall) (json.RawMessage, bool) {
	key := map[string]string{"write_range": "range", "clear_range": "range", "set_cell": "cell", "get_cell": "cell"}[call.Name]
	var args map[string]json.RawMessage
	if key == "" || json.Unmarshal(call.Arguments, &args) != nil || args["sheet"] == nil {
		return call.Arguments, true
	}
	var sheet, address string
	if json.Unmarshal(args["sheet"], &sheet) != nil || !nativeAgentEngineOptionalSheet(args) || json.Unmarshal(args[key], &address) != nil {
		return nil, false
	}
	quoted := "'" + strings.ReplaceAll(sheet, "'", "''") + "'"
	if split := strings.LastIndexByte(address, '!'); split < 0 {
		args[key], _ = json.Marshal(quoted + "!" + address)
	} else if named := address[:split]; !strings.EqualFold(named, sheet) && !strings.EqualFold(named, quoted) {
		return nil, false
	}
	delete(args, "sheet")
	out, err := json.Marshal(args)
	return out, err == nil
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
