package api

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
)

type craftFormulaProjectionKey struct{}

// A write can verify its planned inputs while checking the candidate worksheet
// for fidelity. Only a complete projection of the same exported bytes can
// replace the standalone formula check.
type craftFormulaProjection struct {
	expected  craftFormulaInputs
	candidate [sha256.Size]byte
	verified  bool
}

func (p *craftFormulaProjection) observer(edits craftWorkbookEdits, sheet string, droppedChain bool) (func(string, int, int, craftCellXML) error, func() bool) {
	if p == nil || droppedChain || edits.allowScalarValues || edits.observe != nil || edits.observeFormula != nil ||
		len(edits.cells) != 1 || len(p.expected.coverage.cells) != 1 {
		return nil, nil
	}
	sheet = strings.ToLower(sheet)
	areas := p.expected.coverage.cells[sheet]
	if len(areas) == 0 || !slices.Equal(areas, edits.cells[sheet]) {
		return nil, nil
	}
	observe, complete := p.expected.verifier()
	valid := true
	// Preserve the package check and the standalone check's error ordering.
	// An observation mismatch makes the proof unusable.
	return func(sheet string, col, row int, formula craftCellXML) error {
		if observe(sheet, col, row, formula) != nil {
			valid = false
		}
		return nil
	}, func() bool { return valid && complete() }
}

func (p *craftFormulaProjection) matches(candidate []byte) bool {
	return p != nil && p.verified && p.candidate == sha256.Sum256(candidate)
}

func craftFormulaProjectionFor(ctx context.Context) *craftFormulaProjection {
	proof, _ := ctx.Value(craftFormulaProjectionKey{}).(*craftFormulaProjection)
	return proof
}
