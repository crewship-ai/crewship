package sheetedit

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// before is the workbook as it was, with the results of the engine.
type before struct {
	file []byte // nil when nothing was compared
	// unchecked counts the formulas that depend on the time or random numbers.
	unchecked int
}

// drift puts the rows and columns in and takes them away, writes nothing else,
// and compares every result with the one before. Empty lines change no result;
// where one changes, a formula reads other cells than it did, for whatever
// reason. This stands behind the refusals that know the reason.
//
// Deleting a value changes results rightly, so then only new errors are refused.
// Lines put in by the same request are compared without the deletions first.
func (r Request) drift(ctx context.Context, engine Engine, base []byte, plan Plan) (before, error) {
	if len(plan.alone) == 0 {
		return before{}, nil
	}
	if report, err := sheetresults.Scan(base); err != nil || report.Formulas == 0 {
		return before{}, err
	}
	was, err := calculated(ctx, engine, base)
	if err != nil {
		return before{}, err
	}
	out := before{file: was}
	puts, deletes := false, false
	for _, list := range plan.moved {
		for _, m := range list {
			puts, deletes = puts || !m.Delete, deletes || m.Delete
		}
	}
	if puts && deletes {
		only := r.puts()
		book, moved, err := only.shifted(ctx, base)
		if err != nil {
			return before{}, err
		}
		first, err := only.Plan(book, moved)
		if err != nil {
			return before{}, err
		}
		if _, err := first.compare(ctx, engine, was, false); err != nil {
			return before{}, err
		}
	}
	out.unchecked, err = plan.compare(ctx, engine, was, deletes)
	return out, err
}

// puts is the request with nothing but the lines it puts in.
func (r Request) puts() Request {
	var out Request
	for _, e := range r.sheets {
		x := sheetEntry{param: e.param, from: e.from, name: e.from, hidden: e.hidden}
		for _, l := range e.lines {
			if !l.Delete {
				x.lines = append(x.lines, l)
			}
		}
		if len(x.lines) > 0 {
			out.sheets = append(out.sheets, x)
		}
	}
	return out
}

// compare refuses the plan's lines for a result they change, or with deletes only
// for an error they make. was is calculated.
func (p Plan) compare(ctx context.Context, engine Engine, was []byte, deletes bool) (unchecked int, err error) {
	param := p.alone[len(p.alone)-1].param
	made, err := engine.Run(ctx, was, p.alone)
	if err != nil {
		var step *StepError
		if errors.As(err, &step) && step.Step >= 1 && step.Step <= len(p.alone) {
			return 0, problem(p.alone[step.Step-1].param, "the engine refused it: %s", step.Why)
		}
		return 0, err
	}
	// Opened again and calculated from its cells: the engine may have left a
	// result as it was.
	now, err := calculated(ctx, engine, made)
	if err != nil {
		return 0, err
	}
	all, unchecked, err := sheetproof.Drift(ctx, was, now, p.moved)
	if err != nil {
		return 0, err
	}
	wrong := slices.DeleteFunc(all, func(d sheetproof.Drifted) bool { return !d.Broken && (deletes || d.Placed) })
	if len(wrong) == 0 {
		return unchecked, nil
	}
	more := ""
	if n := len(wrong) - 3; n > 0 {
		more = fmt.Sprintf(" and %d more", n)
		wrong = wrong[:3]
	}
	said := ""
	for i, d := range wrong {
		if i > 0 {
			said += ", "
		}
		said += d.String()
	}
	return 0, problem(param, "these rows and columns alone would change results: %s%s; the formulas there would read other cells, or it can't be shown that they don't. Change those formulas first, or put the lines in or delete them elsewhere", said, more)
}

// results are the results that differ between the workbook as it was and the one
// saved, by the places and the sheet names of the saved one.
func (p Plan) results(ctx context.Context, was, final []byte) ([]string, error) {
	names, written := map[string]string{}, map[sheetproof.Place]bool{}
	for _, s := range p.Change.Sheets {
		if s.From != "" {
			names[s.From] = s.Name
		}
		for _, c := range s.Cells {
			written[sheetproof.Place{Sheet: s.Name, Col: c.Col, Row: c.Row}] = true
		}
	}
	all, err := sheetproof.Results(ctx, was, final, p.moved, names, func(at sheetproof.Place) bool { return written[at] })
	var out []string
	for _, d := range all {
		out = append(out, d.String())
	}
	return out, err
}

// calculated is the file with every result calculated by the engine; one that
// it can't calculate leaves nothing to compare.
func calculated(ctx context.Context, engine Engine, file []byte) ([]byte, error) {
	asking, err := sheetresults.RequestCalculation(file)
	if err != nil {
		return nil, err
	}
	report, err := sheetresults.Scan(asking)
	if err != nil {
		return nil, err
	}
	out, written, err := engine.Calculate(ctx, asking, report)
	if err != nil {
		return nil, err
	}
	if len(written.Kept) > 0 {
		return nil, problem("sheets", "the engine can't calculate %s, so it can't be checked what rows and columns do to the results", written.Kept[0])
	}
	if left, err := sheetresults.Scan(out); err != nil || left.Needed() {
		return nil, errors.Join(ErrResults, err)
	}
	return out, nil
}
