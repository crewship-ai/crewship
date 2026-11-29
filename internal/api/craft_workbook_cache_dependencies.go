package api

import (
	"regexp"
	"strings"
)

// The formula policy already rejects unresolved names and unsupported functions.
// Parse tokens as whole units here so a quoted string or a numeric exponent
// cannot masquerade as a standalone cell address.
var craftCacheFormulaToken = regexp.MustCompile(`"(?:[^"]|"")*"|[a-zA-Z0-9_.$]+|.`)

func craftLocalCacheReferences(formula string) []craftFormulaCell {
	if !nativeAgentEngineFormula("=" + formula) {
		return nil
	}
	var refs []craftFormulaCell
	for _, token := range craftCacheFormulaToken.FindAllString(formula, -1) {
		if strings.HasPrefix(token, `"`) {
			continue
		}
		// Intersections, ranges and qualified references need a richer proof.
		if strings.ContainsAny(token, " :!'") {
			return nil
		}
		if col, row, ok := nativeAgentEngineAddress(strings.ToUpper(strings.ReplaceAll(token, "$", ""))); ok {
			refs = append(refs, craftFormulaCell{col: col, row: row})
		}
	}
	return refs
}

// The original error formulas give us a bounded, local dependency graph.
// If a recovery needs an unsupported reference or an unproved intermediate,
// keep the fidelity refusal. The proposed workbook contributes only the
// addresses of input edits, independently checked by their typed digests.
func craftProvesCacheRecovery(before, after map[craftFormulaCell]craftWorksheetCacheError, sheet string, changedInputs func() ([]craftRealtimeCell, error)) bool {
	var recoveries []craftFormulaCell
	for at := range before {
		if _, remains := after[at]; !remains {
			recoveries = append(recoveries, at)
		}
	}
	if len(recoveries) == 0 {
		return true
	}
	if len(before) > craftRealtimeCellLimit {
		return false
	}
	changed, err := changedInputs()
	if err != nil {
		return false
	}
	dependents := make(map[craftFormulaCell][]craftFormulaCell)
	for at, cache := range before {
		for _, ref := range craftLocalCacheReferences(cache.formula) {
			dependents[ref] = append(dependents[ref], at)
		}
	}
	reached := make(map[craftFormulaCell]bool)
	var queue []craftFormulaCell
	for _, input := range changed {
		if input.sheet == sheet {
			queue = append(queue, craftFormulaCell{col: input.col, row: input.row})
		}
	}
	for len(queue) != 0 {
		at := queue[0]
		queue = queue[1:]
		for _, dependent := range dependents[at] {
			if !reached[dependent] {
				reached[dependent] = true
				queue = append(queue, dependent)
			}
		}
	}
	for _, at := range recoveries {
		if !reached[at] {
			return false
		}
	}
	return true
}
