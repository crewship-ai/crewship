package api

import (
	"context"
	"testing"
)

func TestWorkbookFidelityProofRequiresExactInputs(t *testing.T) {
	ctx := t.Context()
	base := sitWorkbook(sitCells{"B2": "original", "B3": "outside"}, sitInitialOther())
	candidate := sitWorkbook(sitCells{"B2": "saved", "B3": "outside"}, sitInitialOther())
	changedCandidate := sitWorkbook(sitCells{"B2": "saved", "B3": "changed outside"}, sitInitialOther())
	changedBase := sitWorkbook(sitCells{"B2": "original", "B3": "changed outside"}, sitInitialOther())
	var edits, otherScope craftWorkbookEdits
	edits.add("'L'!B2")
	otherScope.add("'L'!B4")
	var proof craftWorkbookFidelityProof
	if lost := craftWorkbookPartsLost(ctx, base, candidate, edits); lost != nil {
		t.Fatalf("expected a valid package check: %v", lost)
	}
	proof.record(ctx, base, candidate, edits)
	if !proof.matches(ctx, base, candidate, edits) {
		t.Fatal("the identical package check must be reusable")
	}

	for _, tc := range []struct {
		name            string
		proof           craftWorkbookFidelityProof
		base, candidate []byte
		edits           craftWorkbookEdits
	}{
		{"missing", craftWorkbookFidelityProof{}, base, changedCandidate, edits},
		{"different base", proof, changedBase, candidate, edits},
		{"different output", proof, base, changedCandidate, edits},
		{"different scope", proof, base, candidate, otherScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if lost := tc.proof.check(ctx, tc.base, tc.candidate, tc.edits); len(lost) != 1 || lost[0].Code != "worksheet" {
				t.Fatalf("the full check must reject the unauthorized worksheet change: %v", lost)
			}
		})
	}
	mode := context.WithValue(ctx, craftChatFormulaKey{}, craftChatFormulaLiteral)
	if proof.matches(mode, base, candidate, edits) {
		t.Fatal("a different formula mode must get a full check")
	}
	scalars := edits
	scalars.allowScalarValues = true
	if proof.matches(ctx, base, candidate, scalars) {
		t.Fatal("a different edit policy must get a full check")
	}
	structural := edits
	structural.allowSheetInsert = true
	if proof.matches(ctx, base, candidate, structural) {
		t.Fatal("structural edits require a fresh package check")
	}
	prior := proof
	prior.record(ctx, base, candidate, structural)
	if prior.matches(ctx, base, candidate, edits) || prior.matches(ctx, base, candidate, structural) {
		t.Fatal("a structural check cannot authorize a cell replay")
	}
	var observed int
	observer := edits
	observer.observe = func(string, int, int, [32]byte) error { observed++; return nil }
	if lost := proof.check(ctx, base, candidate, observer); lost != nil || observed != 2 {
		t.Fatalf("an observer requires the full projection: lost=%v observed=%d", lost, observed)
	}
	edits.cells["l"][0].col1++
	if proof.matches(ctx, base, candidate, edits) {
		t.Fatal("mutating the caller's scope must not change the recorded scope")
	}
}
