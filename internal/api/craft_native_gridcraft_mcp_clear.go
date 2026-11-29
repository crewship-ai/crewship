package api

import (
	"encoding/json"
	"strings"
)

// The full range authorizes the execution, but only inputs absent in the
// faithful snapshot belong to the receipt and inverse. A filtered-out row,
// blank cell or recalculated cache must not be counted as a cleared input.
func gridCraftMCPClearEffects(base, candidate []byte, address string, fullInverse json.RawMessage) (json.RawMessage, json.RawMessage, craftNativeChangeSummary, error) {
	summary := craftNativeChangeSummary{Sheets: []string{}, Ranges: []string{}}
	var edits craftWorkbookEdits
	sheet, target, ok := craftSheetAddress(address)
	var inverse craftTypedInverse
	if !ok || !edits.add(address) || json.Unmarshal(fullInverse, &inverse) != nil ||
		len(inverse.Inputs) != 1 || inverse.Inputs[0].Range != address {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	before, err := craftRealtimeInputs(base, edits, nativeAgentReadCells)
	if err != nil {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	after, err := craftRealtimeInputs(candidate, edits, nativeAgentReadCells)
	if err != nil {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	for cell, input := range after {
		if before[cell] != input {
			// A replayable clear cannot replace an input with a different
			// nonblank value, as it can with certain checkbox selections.
			return nil, nil, summary, errCraftNativeAgentUndoUnavailable
		}
	}
	changed := make([]craftRealtimeCell, 0, len(before)-len(after))
	for cell := range before {
		if _, kept := after[cell]; !kept {
			changed = append(changed, cell)
		}
	}
	if len(changed) == 0 {
		return nil, nil, summary, nil
	}
	ranges, err := craftCompactSheetRanges(craftRealtimeRowRanges(changed))
	if err != nil {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	oldValues := inverse.Inputs[0].Values
	if len(oldValues) != target.height() {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	for _, row := range oldValues {
		if len(row) != target.width() {
			return nil, nil, summary, errCraftNativeAgentUndoUnavailable
		}
	}
	ops := make([]craftUndoOp, 0, len(ranges))
	narrowed := craftTypedInverse{Inputs: make([]craftInverseEntry, 0, len(ranges))}
	summary.Sheets = []string{sheet}
	summary.CellsChanged = len(changed)
	for _, r := range ranges {
		span, ok := craftWireSheetRange(r)
		if !ok {
			return nil, nil, summary, errCraftNativeAgentUndoUnavailable
		}
		qualified := "'" + strings.ReplaceAll(r.Sheet, "'", "''") + "'!" + r.A1
		wire, _ := json.Marshal(qualified)
		ops = append(ops, craftUndoOp{Command: "edit.clearContents", Params: map[string]json.RawMessage{"range": wire}})
		values := make([][]any, 0, span.height())
		for row := span.row1; row <= span.row2; row++ {
			values = append(values, oldValues[row-target.row1][span.col1-target.col1:span.col2-target.col1+1])
		}
		narrowed.Inputs = append(narrowed.Inputs, craftInverseEntry{Range: qualified, Values: values})
		if len(summary.Ranges) < craftNativeSummaryRanges {
			summary.Ranges = append(summary.Ranges, qualified)
		} else {
			summary.Truncated = true
		}
	}
	rawOps, _ := json.Marshal(ops)
	rawInverse, err := json.Marshal(narrowed)
	if err != nil || !craftVersionOpsFit(rawOps, rawInverse) {
		return nil, nil, summary, errCraftNativeAgentUndoUnavailable
	}
	return rawOps, rawInverse, summary, nil
}
