package sheetedit

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetpatch"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// OtherProgram says what an agent can change in a workbook another program made.
const OtherProgram = "This workbook was made in another program. An agent can change its values and formulas, its formats, column widths, row heights, frozen rows and filters, sort a list, and add a chart or an empty sheet. Other changes are not possible yet. Nothing was changed."

const inPlaceInstead = " This call takes only formats, widths, freeze, sort and filter: write values and formulas with write_range or set_cell, and use insert_chart, insert_sheet and set_row_height for those."

// inPlaceTell goes with what stands in the way of a sort or a filter: some of it an agent
// can put right only in a workbook made in Crewship.
const inPlaceTell = ". This call can't show hidden rows, split merged cells, or change tables, notes, links and rules in a workbook from another program: if that is what is needed, tell the person what stands in the way."

// ApplyInPlace makes the change on a workbook another program made. Only how it
// looks, which rows show and the order of a list can change; values and formulas
// stay as they are. The engine writes
// nothing of it, it only shows that it can open the result.
func (r Request) ApplyInPlace(ctx context.Context, engine Engine, base []byte) (Result, error) {
	r.inPlace = true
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
		if other != "" {
			return Result{}, problem(e.param+other, "%s", OtherProgram+inPlaceInstead)
		}
		// Whatever else a request can hold, now or later, is refused too.
		if looks := (sheetEntry{param: e.param, from: e.from, name: e.name, freeze: e.freeze, formats: e.formats, widths: e.widths, arrange: e.arrange}); !reflect.DeepEqual(e, looks) {
			return Result{}, problem(e.param, "%s", OtherProgram+inPlaceInstead)
		}
	}
	if len(base) > MaxFileBytes {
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
		var why *Problem
		if errors.As(err, &why) && !why.Locked && (strings.Contains(why.Param, ".filter") || strings.Contains(why.Param, ".sort")) {
			return Result{}, problem(why.Param, "%s", why.Why+inPlaceTell)
		}
		return Result{}, err
	}
	file, err := sheetpatch.Apply(ctx, base, plan.Change)
	if err != nil {
		var no *sheetpatch.Refused
		if errors.As(err, &no) {
			for _, s := range plan.Change.Sheets {
				if s.Sort != nil {
					return Result{}, problem(s.Sort.Ref, "%s", no.Why+inPlaceTell)
				}
			}
			return Result{}, problem("sheets", "%s", no.Why)
		}
		return Result{}, avoidable(err)
	}
	if err := plan.sortedInPlace(ctx, engine, before, base, file); err != nil {
		return Result{}, err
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
	out.Checked = "Compared with the saved file: what was asked for is in it, so do not read it again. Values and formulas are as they were."
	for _, s := range plan.Change.Sheets {
		if s.Sort != nil {
			out.Checked = "Compared with the saved file: the rows are in the order asked for, so do not read it again. Every row kept its values and its formats."
		}
	}
	return Result{File: file, Plan: plan, Saved: out}, nil
}

// sortedInPlace refuses a sort that gives a formula elsewhere another result, such
// as a lookup that finds the first of several equal rows. The file keeps the
// results it has, so both are calculated for it. Without a formula that reads the
// list there is nothing to calculate.
func (p Plan) sortedInPlace(ctx context.Context, engine Engine, before sheetproof.Outline, base, sorted []byte) error {
	read := false
	for i, s := range p.Change.Sheets {
		if s.Sort != nil {
			_, formula := before.Sheets[i].SortTouches(*s.Sort)
			read = read || formula
		}
	}
	if !read {
		return nil
	}
	now, err := calculated(ctx, engine, sorted)
	if err != nil {
		return err
	}
	_, err = p.sortedRight(ctx, engine, base, now)
	return err
}
