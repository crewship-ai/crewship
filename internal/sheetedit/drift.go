package sheetedit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// drift puts the rows and columns in and takes them away, writes nothing else,
// and compares every result with the one before. Empty lines change no result;
// where one changes, a formula reads other cells than it did, for whatever
// reason. This stands behind the refusals that know the reason.
//
// Deleting a value changes results rightly. They must be what they are with the
// value emptied. Lines put in by the same request are compared without the
// deletions first.
//
// was is the workbook as it was with the results of the engine, nil when nothing
// was compared.
func (r Request) drift(ctx context.Context, engine Engine, base []byte, plan Plan) (was []byte, err error) {
	if len(plan.alone) == 0 {
		return nil, nil
	}
	if report, err := sheetresults.Scan(base); err != nil || report.Formulas == 0 {
		return nil, err
	}
	was, err = calculated(ctx, engine, base)
	if err != nil {
		return nil, err
	}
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
			return nil, err
		}
		first, err := only.Plan(book, moved)
		if err != nil {
			return nil, err
		}
		if err := first.compare(ctx, engine, was); err != nil {
			return nil, err
		}
	}
	return was, plan.compare(ctx, engine, was)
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

var (
	pairs     = regexp.MustCompile(`(?i)\b(COUNTIFS?|SUMIFS?|AVERAGEIFS?|MINIFS|MAXIFS|SUMPRODUCT)\s*\(`)
	different = regexp.MustCompile(`(?i)/\s*COUNTIFS?\s*\(`)
	joins     = regexp.MustCompile(`(?i)\bTEXTJOIN\s*\(`)
)

// compare refuses the plan's lines for a result they must not change. was is
// calculated.
func (p Plan) compare(ctx context.Context, engine Engine, was []byte) error {
	_, err := p.compared(ctx, engine, was)
	return err
}

// compared is compare and gives the workbook with nothing but the lines done,
// calculated.
func (p Plan) compared(ctx context.Context, engine Engine, was []byte) ([]byte, error) {
	param := p.alone[len(p.alone)-1].param
	made, err := engine.Run(ctx, was, p.alone)
	if err != nil {
		var step *StepError
		if errors.As(err, &step) && step.Step >= 1 && step.Step <= len(p.alone) {
			return nil, problem(p.alone[step.Step-1].param, "the engine refused it: %s", step.Why)
		}
		return nil, err
	}
	// Opened again and calculated from its cells: the engine may have left a
	// result as it was.
	now, err := calculated(ctx, engine, made)
	if err != nil {
		return nil, err
	}
	// A result that tells of places, such as a number from ROW, has to change with
	// them, and one that reads a deleted cell with it. What it must be is worked
	// out whether it changed or not.
	right, err := p.placed(ctx, engine, was)
	if err != nil {
		return nil, err
	}
	wrong, err := sheetproof.Drift(ctx, was, now, right, p.moved)
	if err != nil {
		return nil, err
	}
	if len(wrong) == 0 {
		return now, nil
	}
	missing := ""
	if slices.ContainsFunc(wrong, func(d sheetproof.Drifted) bool { return d.Now == "#N/A" }) {
		missing = " Where the result would be #N/A, a formula looks up what would be gone: change or delete that formula first, or ask the person what it should give."
	}
	if slices.ContainsFunc(wrong, func(d sheetproof.Drifted) bool { return pairs.MatchString(d.Formula) }) {
		missing += " Ranges that one formula goes through side by side must lose the same rows or columns: let them start and end in the same ones. A condition that an empty cell meets, such as \"<>Done\", counts what goes: add a second one, as in COUNTIFS(A2:A9,\"<>Done\",A2:A9,\"<>\")."
	}
	if slices.ContainsFunc(wrong, func(d sheetproof.Drifted) bool { return different.MatchString(d.Formula) }) {
		missing += " Under a count of different values, SUMPRODUCT(1/COUNTIF(…)), send the deletion again with that formula for the cells that stay, in cells of the same call and with nothing else in it, and tell the person its old and new result."
	}
	if slices.ContainsFunc(wrong, func(d sheetproof.Drifted) bool { return joins.MatchString(d.Formula) }) {
		missing += " TEXTJOIN leaves empty cells out with TRUE as its second argument."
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
	return nil, problem(param, "these rows and columns alone would change results: %s%s; the formulas there would read other cells, or it can't be shown that they don't, as with INDEX, MATCH, OFFSET, CELL or INDIRECT. Change those formulas first so that they name their cells, as in SUM(B2:B9), or find them by what they hold, as in INDEX(C2:C9,MATCH(\"x\",A2:A9,0)) in one cell, or put the lines in or delete them elsewhere.%s", said, more, missing)
}

// How many formulas placed writes. With more the lines are refused.
const (
	maxPlaced         = 20_000
	maxPlacedRows     = 1_000 // in one command
	maxPlacedCommands = 1_000
)

const placeAdvice = "ROW(), ROW(A5), ROWS(A2:A9), COLUMN, COLUMNS and COUNTBLANK can be checked. Change those formulas first, put the lines in or delete them elsewhere, or tell the person"

// placed is the workbook was as sheetproof.Places says, calculated: what every
// formula must give after the lines. It is nil when that is what was gives.
func (p Plan) placed(ctx context.Context, engine Engine, was []byte) ([]byte, error) {
	param := p.alone[len(p.alone)-1].param
	expected, err := sheetproof.Places(ctx, was, p.moved)
	if err != nil {
		return nil, err
	}
	if unsure := expected.Unsure; len(unsure) > 0 {
		more := ""
		if n := len(unsure) - 1; n > 0 {
			more = fmt.Sprintf(" and %d more", n)
		}
		return nil, problem(param, "the formula in %s%s tells of a place in the sheet in a way that can't be checked after these rows and columns; %s", unsure[0], more, placeAdvice)
	}
	var commands []Command
	for name, list := range sorted(expected.Empty) {
		for _, a := range list {
			commands = append(commands, Command{ID: "edit.clearContents", Params: map[string]any{"range": sheetproof.Quoted(name, a.String())}})
		}
	}
	count := 0
	for name, list := range sorted(expected.Cells) {
		count += len(list)
		commands = append(commands, filled(name, list)...)
	}
	if len(commands) == 0 {
		return nil, nil
	}
	if count > maxPlaced || len(commands) > maxPlacedCommands {
		return nil, problem(param, "there is too much to check after these rows and columns: %d formulas tell of their place in the sheet, as with ROW, and %d areas would go; tell the person", count, len(expected.Empty))
	}
	made, err := engine.Run(ctx, was, commands)
	var step *StepError
	if errors.As(err, &step) {
		return nil, problem(param, "the engine can't work out what the formulas must give after these rows and columns; tell the person")
	}
	if err != nil {
		return nil, err
	}
	return calculated(ctx, engine, made)
}

// filled writes the cells of one sheet, in runs down each column.
func filled(sheet string, list []sheetproof.Cell) (commands []Command) {
	slices.SortFunc(list, func(a, b sheetproof.Cell) int { return cmp.Or(a.Col-b.Col, a.Row-b.Row) })
	for i := 0; i < len(list); {
		from, values := list[i], [][]any{}
		for ; i < len(list) && list[i].Col == from.Col && list[i].Row == from.Row+len(values) && len(values) < maxPlacedRows; i++ {
			value := list[i].Value
			if formula, is := value.(sheetproof.Formula); is {
				value = "=" + string(formula)
			}
			values = append(values, []any{value})
		}
		at := sheetproof.Area{Col1: from.Col, Row1: from.Row, Col2: from.Col, Row2: from.Row + len(values) - 1}
		commands = append(commands, Command{ID: "range.setValues", Params: map[string]any{"range": sheetproof.Quoted(sheet, at.String()), "parse": false, "values": values}})
	}
	return commands
}

const renewedAdvice = "Send what is written in a call of its own first, and the rows and columns after it"

// renewed looks at the lines once more, with what the request writes in place of
// what was there: a formula may choose the cells it reads by a value, and drift saw
// only the values before. final is the workbook to be saved, calculated.
func (p Plan) renewed(ctx context.Context, engine Engine, was, final []byte) error {
	if len(p.alone) == 0 {
		return nil
	}
	param := p.alone[len(p.alone)-1].param
	cells, why, err := sheetproof.Renewed(ctx, was, final, p.moved, p.Change)
	if err != nil || len(cells) == 0 {
		return err
	}
	if why != "" {
		return problem(param, "%s, so it can't be checked what these rows and columns do to the formulas that read it. %s", why, renewedAdvice)
	}
	var commands []Command
	for name, list := range sorted(cells) {
		commands = append(commands, filled(name, list)...)
	}
	if len(commands) > maxPlacedCommands {
		return problem(param, "too many cells that formulas read are written together with these rows and columns to check it. %s", renewedAdvice)
	}
	made, err := engine.Run(ctx, was, commands)
	var step *StepError
	if errors.As(err, &step) {
		return problem(param, "it can't be checked what these rows and columns do with the values this call writes: %s. %s", step.Why, renewedAdvice)
	}
	if err != nil {
		return err
	}
	if made, err = calculated(ctx, engine, made); err != nil {
		return err
	}
	err = p.compare(ctx, engine, made)
	var no *Problem
	if errors.As(err, &no) {
		return problem(no.Param, "with the values this call writes, %s %s.", no.Why, renewedAdvice)
	}
	return err
}

// results are the results that differ between the workbook as it was and the one
// saved, by the places and the sheet names of the saved one. unsure are those that
// depend on the time or a random number, which may be all there is to it.
func (p Plan) results(ctx context.Context, was, final []byte) (changed, unsure []string, err error) {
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
	for _, d := range all {
		if d.Timed {
			unsure = append(unsure, d.String())
		} else {
			changed = append(changed, d.String())
		}
	}
	return changed, unsure, err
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
