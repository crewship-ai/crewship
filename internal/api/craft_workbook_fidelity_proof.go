package api

import (
	"context"
	"crypto/sha256"
	stdmaps "maps"
	"slices"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

type craftWorkbookFidelityProofKey struct{}

// A single-batch realtime replay can reuse the package check the adapter
// performed on its export. The proof never leaves the replay's call stack.
// Keeping a digest of both files also catches changes made after the check.
type craftWorkbookFidelityProof struct {
	base, candidate [32]byte
	cells           map[string][]nativeAgentEngineArea
	formulaMode     craftChatFormulaMode
	verified        bool
}

// Only the ordinary cell replay has the same scope as the adapter. A
// structural edit, relaxed scalar policy or projection needs its own check.
func (e craftWorkbookEdits) reusableCellScope() bool {
	return len(e.cells) != 0 && !e.allowSheetInsert && !e.allowScalarValues &&
		!e.namesComputed && e.observe == nil && e.observeFormula == nil && e.sharedString == nil
}

func (p *craftWorkbookFidelityProof) record(ctx context.Context, base, candidate []byte, edits craftWorkbookEdits) {
	if !edits.reusableCellScope() {
		*p = craftWorkbookFidelityProof{}
		return
	}
	cells := make(map[string][]nativeAgentEngineArea, len(edits.cells))
	for sheet, areas := range edits.cells {
		cells[sheet] = slices.Clone(areas)
	}
	*p = craftWorkbookFidelityProof{
		base: sha256.Sum256(base), candidate: sha256.Sum256(candidate),
		cells: cells, formulaMode: craftChatFormula(ctx),
		verified: true,
	}
}

func (p *craftWorkbookFidelityProof) matches(ctx context.Context, base, candidate []byte, edits craftWorkbookEdits) bool {
	return p.verified &&
		p.formulaMode == craftChatFormula(ctx) &&
		edits.reusableCellScope() &&
		stdmaps.EqualFunc(p.cells, edits.cells, slices.Equal[[]nativeAgentEngineArea]) &&
		p.base == sha256.Sum256(base) && p.candidate == sha256.Sum256(candidate)
}

func (p *craftWorkbookFidelityProof) check(ctx context.Context, base, candidate []byte, edits craftWorkbookEdits) []craftsession.FidelityPart {
	if p.matches(ctx, base, candidate, edits) {
		return nil
	}
	return craftWorkbookPartsLost(ctx, base, candidate, edits)
}
