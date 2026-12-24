package sheetedit

import (
	"context"
	"errors"

	"github.com/crewship-ai/crewship/internal/sheetpatch"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// OtherProgram says what an agent can change in a workbook another program made.
const OtherProgram = "This workbook was made in another program. An agent can change its values and formulas, its formats, column widths, row heights and frozen rows, and add a chart or an empty sheet. Other changes are not possible yet. Nothing was changed."

const inPlaceInstead = " This call takes only formats, widths and freeze: write values and formulas with write_range or set_cell, and use insert_chart, insert_sheet and set_row_height for those."

// ApplyInPlace makes the change on a workbook another program made. Only how it
// looks can change; the rest of the file keeps its bytes. The engine writes
// nothing of it, it only shows that it can open the result.
func (r Request) ApplyInPlace(ctx context.Context, engine Engine, base []byte) (Result, error) {
	for _, e := range r.sheets {
		other := ""
		switch {
		case e.from == "":
			other = ".sheet"
		case e.name != e.from:
			other = ".name"
		case e.deleted:
			other = ".delete"
		case e.place > 0:
			other = ".position"
		case e.hidden != nil:
			other = ".hidden"
		case e.tab != nil:
			other = ".tab_color"
		case len(e.cells) > 0:
			other = ".cells"
		case len(e.merge) > 0:
			other = ".merge"
		case len(e.unmerge) > 0:
			other = ".unmerge"
		case len(e.charts) > 0:
			other = ".charts"
		}
		if len(e.lines) > 0 {
			return Result{}, problem(e.lines[0].param, "this workbook was not made in Crewship, so this call takes only formats, widths and freeze on its sheets; use the other tools for values and charts")
		}
		if other != "" {
			return Result{}, problem(e.param+other, "%s", OtherProgram+inPlaceInstead)
		}
	}
	if len(base) > maxFile {
		return Result{}, problem("sheets", "this workbook is too large to change in one call")
	}
	release, err := engine.Turn(ctx)
	if err != nil {
		return Result{}, err
	}
	defer release()
	before, err := sheetproof.Read(ctx, base)
	if err != nil {
		return Result{}, err
	}
	plan, err := r.Plan(before, nil)
	if err != nil {
		return Result{}, err
	}
	file, err := sheetpatch.Apply(ctx, base, plan.Change)
	if err != nil {
		var no *sheetpatch.Refused
		if errors.As(err, &no) {
			return Result{}, problem("sheets", "%s", no.Why)
		}
		return Result{}, avoidable(err)
	}
	if _, err := engine.Run(ctx, file, nil); err != nil {
		return Result{}, err
	}
	after, err := sheetproof.Read(ctx, file)
	if err != nil {
		return Result{}, err
	}
	plan.Commands = nil
	out := saved(plan, after, nil, nil, nil)
	out.Checked = "Compared with the saved file: what was asked for is in it and nothing else changed, so do not read it again. Values and formulas are as they were."
	return Result{File: file, Plan: plan, Saved: out}, nil
}
