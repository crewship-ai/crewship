package api

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// gridCraftMCPReplaceTool is a host tool on the hosted GridCraft path. The
// engine catalog does not define it: the host resolves it against the base
// the read_receipt anchors and sends the result as one write_range, so it
// adds no write path of its own.
const gridCraftMCPReplaceTool = "replace_in_range"

// gridCraftMCPReplaceNotContiguous refuses a replacement whose changed cells
// do not form one rectangle. The hosted engine applies one write per call.
const gridCraftMCPReplaceNotContiguous = "replace_not_contiguous"

var gridCraftMCPReplaceDefinition = json.RawMessage(`{"name":"replace_in_range","description":"Replace a leading text prefix in many cells at once, without sending their contents. Inside range, a text cell whose value starts with find gets replace in place of that prefix, and a formula whose first string literal starts with find gets the same change in that literal only (=\"L_\"&E8 becomes =\"Loan_\"&E8); its references and the rest of the expression stay as they are. Matching is exact and case-sensitive. Other cells are not touched. The changed cells must form one rectangle (for example one run of a column without blank or non-matching cells); otherwise the call is refused with replace_not_contiguous and you can call it again for each run. The result counts changed_cells; changed_cells 0 means nothing matched and no version was saved. The saved result is the confirmation: do not read the range back to check it.","inputSchema":{"type":"object","additionalProperties":false,"required":["range","find","replace"],"properties":{"range":{"type":"string","description":"A bounded A1 range of at most 10000 cells, 1000 rows and 200 columns, optionally sheet-qualified ('L'!B8:B577)."},"sheet":{"type":"string","description":"The sheet, when range does not name it."},"find":{"type":"string","description":"The exact prefix to replace. Not empty."},"replace":{"type":"string","description":"The text that takes the place of find."},"match":{"type":"string","enum":["prefix","text_prefix","formula_literal_prefix"],"description":"prefix (default) changes text cells and formula literals; text_prefix only text cells; formula_literal_prefix only formulas."}}}}`)

// gridCraftMCPReplaceRequest checks the tool arguments and, with the worker's
// default sheet, resolves the replacement the legacy range.replace also runs.
// At parse time defaultSheet is empty and an unnamed sheet stays unresolved.
func gridCraftMCPReplaceRequest(args map[string]json.RawMessage, defaultSheet string) (craftWorkbookReplace, error) {
	var out craftWorkbookReplace
	var rangeText, argSheet, mode string
	for name, dst := range map[string]*string{"range": &rangeText, "find": &out.find, "replace": &out.replacement, "sheet": &argSheet, "match": &mode} {
		raw, present := args[name]
		if !present {
			continue
		}
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, dst) != nil || strings.ContainsRune(*dst, 0) || len(*dst) > craftsession.MaxInputBytes {
			return out, ErrCraftNativeAgentEngine
		}
	}
	switch mode {
	case "", "prefix":
		out.textAndFormula = true
	case "text_prefix":
	case "formula_literal_prefix":
		out.formulaLiteral = true
	default:
		return out, ErrCraftNativeAgentEngine
	}
	if out.find == "" || argSheet != "" && !nativeAgentEngineOptionalSheet(map[string]json.RawMessage{"sheet": json.RawMessage(strconv.Quote(argSheet))}) {
		return out, ErrCraftNativeAgentEngine
	}
	var rangeSheet string
	if split := strings.LastIndexByte(rangeText, '!'); split >= 0 {
		rangeSheet = rangeText[:split]
		if strings.HasPrefix(rangeSheet, "'") && strings.HasSuffix(rangeSheet, "'") && len(rangeSheet) >= 2 {
			rangeSheet = strings.ReplaceAll(rangeSheet[1:len(rangeSheet)-1], "''", "'")
		}
	}
	out.address = gridCraftMCPLocalAddress(args["range"])
	var ok bool
	out.area, ok = nativeAgentEngineRange(json.RawMessage(strconv.Quote(out.address)))
	if out.address == "" || !ok || out.area.cells() > nativeAgentReadCells || out.area.width() > nativeAgentWriteCols || out.area.height() > nativeAgentWriteRows {
		return out, ErrCraftNativeAgentEngine
	}
	if rangeSheet != "" && argSheet != "" && !strings.EqualFold(rangeSheet, argSheet) {
		return out, ErrCraftNativeAgentEngine
	}
	out.sheet = defaultSheet
	for _, named := range []string{argSheet, rangeSheet} {
		if named != "" {
			out.sheet = named
		}
	}
	// The legacy write commands cannot quote a sheet name with an apostrophe.
	if strings.ContainsRune(out.sheet, '\'') {
		return out, ErrCraftNativeAgentEngine
	}
	return out, nil
}

// gridCraftMCPReplaceWrite reads the range with formulas from the hosted
// session, which holds the exact base the receipt anchors, and turns the
// matching cells into the write_range call the ordinary write pipeline then
// plans, checks, applies, verifies and saves. A nil call means no cell
// changes.
func gridCraftMCPReplaceWrite(ctx context.Context, session *craftsession.HostedWriter, profile CraftNativeDocumentProfile, call gridCraftMCPToolCall) (*gridCraftMCPToolCall, error) {
	info, err := session.HostedCall(ctx, "crewship.info", struct{}{})
	if err != nil {
		return nil, err
	}
	var worker struct {
		DefaultSheet string `json:"defaultSheet"`
	}
	if json.Unmarshal(info, &worker) != nil || worker.DefaultSheet == "" {
		return nil, craftsession.ErrInvalidOutput
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(call.Arguments, &args) != nil {
		return nil, craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
	}
	replace, err := gridCraftMCPReplaceRequest(args, worker.DefaultSheet)
	if err != nil {
		return nil, craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
	}
	commands, _, err := replace.plan(ctx, gridCraftMCPUndoReader{session}.inspect, profile, nil)
	if err != nil || commands == nil {
		return nil, err
	}
	return gridCraftMCPReplaceWriteCall(commands)
}

// gridCraftMCPReplaceWriteCall turns the planned range.setValues into one
// write_range call and puts it through the same host argument and formula
// checks as a write_range the agent sent itself.
func gridCraftMCPReplaceWriteCall(commands json.RawMessage) (*gridCraftMCPToolCall, error) {
	var planned []struct {
		Command string `json:"command"`
		Params  struct {
			Range  string          `json:"range"`
			Sheet  string          `json:"sheet"`
			Values json.RawMessage `json:"values"`
		} `json:"params"`
	}
	if json.Unmarshal(commands, &planned) != nil || len(planned) == 0 {
		return nil, ErrCraftNativeAgentEngine
	}
	if len(planned) != 1 {
		return nil, craftNativeChatRefusal{reason: gridCraftMCPReplaceNotContiguous}
	}
	p := planned[0].Params
	if planned[0].Command != "range.setValues" || p.Sheet == "" || strings.ContainsRune(p.Sheet, '\'') {
		return nil, ErrCraftNativeAgentEngine
	}
	var request bytes.Buffer
	encoder := json.NewEncoder(&request)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(map[string]any{"name": "write_range", "arguments": map[string]any{
		"range": "'" + p.Sheet + "'!" + p.Range, "values": p.Values,
	}})
	if err != nil {
		return nil, ErrCraftNativeAgentEngine
	}
	write, reason := parseGridCraftMCPTool(bytes.TrimSpace(request.Bytes()), true)
	if reason != "" {
		return nil, craftNativeChatRefusal{reason: reason}
	}
	return &write, nil
}
