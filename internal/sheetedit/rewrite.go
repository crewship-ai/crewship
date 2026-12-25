package sheetedit

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// A formula can stand in the way of a deletion because its result would be
// another one, such as a count of different values. A request that deletes and
// writes this very formula again is let through when every other formula is
// proven as it is for a deletion alone. The formula written again is not: it is
// the agent's, and the answer names what it was and what it gives.

// maxRewritten formulas are written again in one such call.
const maxRewritten = 20

// rewriting is such a request on its way.
type rewriting struct {
	param string // the first cells written
	at    []sheetproof.Place
	old   []sheetproof.Rewritten
	was   []byte // calculated
}

const (
	rewriteAlone  = " A formula in the way of a deletion can be written again in the same call, but only with nothing else in that call: send the other changes on their own."
	rewriteUnsure = "%s, so it can't be shown what this deletion does to the other formulas while it is written again; change that formula in a call of its own first, or tell the person"
)

// rewrite is asked after the deletion was refused. It gives the refusal back
// when nothing in the request writes a formula again.
func (r Request) rewrite(ctx context.Context, engine Engine, was []byte, book sheetproof.Outline, plan Plan, refused error) (*rewriting, error) {
	var no *Problem
	if was == nil || !errors.As(refused, &no) || ctx.Err() != nil {
		return nil, refused
	}
	out := &rewriting{was: was}
	other := false
	for _, s := range plan.Change.Sheets {
		// By its name: sheets may come, go and move in the same request.
		at := slices.IndexFunc(book.Sheets, func(o sheetproof.SheetOutline) bool { return o.Name == s.From })
		for _, c := range s.Cells {
			_, formula := c.Value.(sheetproof.Formula)
			if !formula || at < 0 || !book.Sheets[at].Formula(c.Col, c.Row) {
				other = true
				continue
			}
			out.at = append(out.at, sheetproof.Place{Sheet: s.Name, Col: c.Col, Row: c.Row})
		}
	}
	if len(out.at) == 0 {
		return nil, refused
	}
	for _, e := range r.sheets {
		only := sheetEntry{param: e.param, from: e.from, name: e.from, cells: e.cells, lines: e.lines}
		other = other || !reflect.DeepEqual(e, only) || slices.ContainsFunc(e.lines, func(l linesEntry) bool { return !l.Delete })
		if out.param == "" && len(e.cells) > 0 {
			out.param = e.cells[0].param
		}
	}
	if other {
		return nil, problem(no.Param, "%s", no.Why+rewriteAlone)
	}
	if len(out.at) > maxRewritten {
		return nil, problem(out.param, "at most %d formulas can be written again in one call that deletes", maxRewritten)
	}
	old, why, err := sheetproof.Rewrites(ctx, was, plan.moved, out.at)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, problem(out.param, rewriteUnsure, why)
	}
	out.old = old
	// The others as if these cells never changed.
	held, err := out.held(ctx, engine, old)
	if err != nil {
		return nil, err
	}
	var before []sheetproof.Place
	for _, x := range old {
		before = append(before, x.Was)
	}
	if differ, err := sheetproof.Differ(ctx, was, held, before); err != nil {
		return nil, err
	} else if len(differ) > 0 {
		return nil, problem(out.param, rewriteUnsure, differ[0].At.String()+" gives another result when its formula is held still")
	}
	return out, plan.compare(ctx, engine, held)
}

// held is the workbook before with the results in place of the formulas, all at
// once, calculated.
func (w *rewriting) held(ctx context.Context, engine Engine, results []sheetproof.Rewritten) ([]byte, error) {
	var commands []Command
	for i, x := range w.old {
		commands = append(commands, Command{ID: "range.setValues", Params: map[string]any{"range": x.Was.String(), "parse": false, "values": [][]any{{results[i].Value}}}})
	}
	made, err := engine.Run(ctx, w.was, commands)
	var step *StepError
	if errors.As(err, &step) {
		return nil, problem(w.param, "it can't be checked what this deletion does to the other formulas while these are written again: %s", step.Why)
	}
	if err != nil {
		return nil, err
	}
	return calculated(ctx, engine, made)
}

// settle looks at the workbook to be saved. The other formulas are proven once
// more, with the new results in the cells: one may choose what it reads by them.
// Then each must give in the workbook what it gives in that proof.
func (w *rewriting) settle(ctx context.Context, engine Engine, plan Plan, final []byte) ([]string, error) {
	now, why, err := sheetproof.Rewrites(ctx, final, nil, w.at)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, problem(w.param, "%s; give one with a result that holds still, or change it in a call of its own", why)
	}
	held, err := w.held(ctx, engine, now)
	if err != nil {
		return nil, err
	}
	alone, err := plan.compared(ctx, engine, held)
	if err != nil {
		return nil, err
	}
	differ, err := sheetproof.Differ(ctx, alone, final, w.at)
	if err != nil {
		return nil, err
	}
	if len(differ) > 0 {
		return nil, problem(w.param, "with this formula written again the deletion would change %s in a way that can't be checked; send the two in calls of their own, or tell the person", differ[0])
	}
	var said []string
	for i, x := range w.old {
		said = append(said, fmt.Sprintf("%s was =%s and gave %s, now it is =%s and gives %s", x.Now, clip(x.Formula), x.Shown, clip(now[i].Formula), now[i].Shown))
	}
	return said, nil
}

// clip keeps a long formula from filling the answer.
func clip(s string) string {
	const most = 200
	if r := []rune(s); len(r) > most {
		return strings.TrimSpace(string(r[:most])) + "…"
	}
	return s
}
