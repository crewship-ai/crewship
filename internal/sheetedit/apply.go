package sheetedit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Engine is the Sheet engine. Each call is a process of its own, with a limit
// on its memory, that ends with the call or with ctx.
type Engine interface {
	// Turn waits until no other workbook is being changed. The two calls below
	// and all that is read between them belong to one turn, so that the server
	// never holds the memory of two; release ends it.
	Turn(ctx context.Context) (release func(), err error)
	// Run opens file, runs the commands and returns the file saved after them.
	// A command the engine refuses is a *StepError.
	Run(ctx context.Context, file []byte, commands []Command) ([]byte, error)
	// Calculate opens file anew, calculates it and returns it with the results
	// the report asks for.
	Calculate(ctx context.Context, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error)
}

// StepError: the engine refused one command, counted from 1.
type StepError struct {
	Step int
	Why  string
}

func (e *StepError) Error() string { return fmt.Sprintf("engine step %d: %s", e.Step, e.Why) }

// ErrResults: a second calculation did not give the results the file held.
var ErrResults = errors.New("the workbook's results could not be confirmed")

// MaxFileBytes bounds the workbook file a request changes.
const MaxFileBytes = 8 << 20

// ErrWorkbookTooLarge: no change of this workbook can be made or checked in one
// call, however small it is.
var ErrWorkbookTooLarge = errors.New("this workbook is too large to change in one call")

// Result is a workbook that holds exactly what was asked for.
type Result struct {
	File  []byte
	Plan  Plan
	Saved Saved
}

// Saved tells the caller what the file holds, read from the file itself.
type Saved struct {
	SortLanguages map[string]string `json:"sort_languages,omitempty"`
	Checked       string            `json:"checked"`
	Sheets        []SavedSheet      `json:"sheets"`
	Written       []string          `json:"written,omitempty"`
	Format        string            `json:"format,omitempty"`
	Deleted       []string          `json:"deleted,omitempty"`
	// Inserted, Extended and Short are those of Plan.
	Inserted []string `json:"inserted,omitempty"`
	Extended []string `json:"extended,omitempty"`
	Short    []string `json:"not_counted,omitempty"`
	// Check is that of Plan.
	Check []string `json:"check_formulas,omitempty"`
	// Changed are the results that differ between the workbook before a request
	// with rows or columns and the one saved.
	Changed []string `json:"changed_results,omitempty"`
	// Rewritten are formulas that stood in the way of a deletion and were written
	// again with it, each with its result before and now.
	Rewritten []string `json:"rewritten,omitempty"`
	// Unchecked names those of them that depend on the time or random numbers.
	Unchecked string `json:"not_checked,omitempty"`
	// Unprinted are cells written outside the print area of their sheet.
	Unprinted []string `json:"not_printed,omitempty"`
	// Texts are cells with a text that was probably meant as a value.
	Texts   []string          `json:"stored_as_text,omitempty"`
	Tell    string            `json:"tell,omitempty"`
	Results map[string]string `json:"results,omitempty"`
	More    string            `json:"more,omitempty"`
}

// SavedSheet is one sheet, in the workbook's order.
type SavedSheet struct {
	Name   string   `json:"name"`
	Used   string   `json:"used,omitempty"`
	Hidden bool     `json:"hidden,omitempty"`
	Charts []string `json:"charts,omitempty"`
	// Prints says how it prints, for a sheet where that was changed.
	Prints string `json:"prints,omitempty"`
}

// Apply makes the change on base and proves it.
func (r Request) Apply(ctx context.Context, engine Engine, base []byte) (Result, error) {
	if len(base) > MaxFileBytes {
		return Result{}, ErrWorkbookTooLarge
	}
	release, err := engine.Turn(ctx)
	if err != nil {
		return Result{}, err
	}
	defer release()
	before, moved, err := r.shifted(ctx, base)
	if errors.Is(err, sheetproof.ErrTooLarge) {
		return Result{}, ErrWorkbookTooLarge
	}
	if err != nil {
		return Result{}, err
	}
	plan, err := r.Plan(before, moved)
	if err != nil {
		return Result{}, err
	}
	was, err := r.drift(ctx, engine, base, plan)
	var again *rewriting
	if err != nil {
		if again, err = r.rewrite(ctx, engine, was, before, plan, err); err != nil {
			return Result{}, err
		}
	}
	made, err := engine.Run(ctx, base, plan.Commands)
	if err != nil {
		var step *StepError
		if errors.As(err, &step) && step.Step >= 1 && step.Step <= len(plan.Commands) {
			return Result{}, problem(plan.Commands[step.Step-1].param, "the engine refused it: %s", step.Why)
		}
		return Result{}, err
	}
	// The engine leaves the points of the charts there were as they are.
	if made, err = sheetproof.RefreshCharts(ctx, made); err != nil {
		return Result{}, err
	}
	asking, err := sheetresults.RequestCalculation(made)
	if err != nil {
		return Result{}, err
	}
	// Which result a sort would change is said before the files are compared. What
	// else goes wrong there, the comparison names better.
	rounded, unsorted := plan.sortedRight(ctx, engine, base, asking)
	var why *Problem
	if errors.As(unsorted, &why) {
		return Result{}, why
	}
	if ctx.Err() != nil {
		return Result{}, context.Cause(ctx)
	}
	plan.Change.Rounded = rounded
	if err := sheetproof.Compare(ctx, base, asking, plan.Change); err != nil {
		return Result{}, avoidable(err)
	}
	if unsorted != nil {
		return Result{}, unsorted
	}
	refusal, texts, err := TextInsteadOfValue(ctx, asking, written(plan.Change))
	if err != nil {
		return Result{}, err
	}
	if refusal != "" {
		return Result{}, problem("cells", "%s", refusal)
	}
	// The results so far are the ones the engine wrote beside the change. The
	// file is opened again and every formula calculated from its cells. It is
	// the same engine: a result left over from before shows, a mistake the
	// engine makes twice does not.
	report, err := sheetresults.Scan(asking)
	if err != nil {
		return Result{}, err
	}
	final := made
	if report.Needed() {
		var written sheetresults.Written
		if final, written, err = engine.Calculate(ctx, asking, report); err != nil {
			return Result{}, err
		}
		if len(written.Kept) > 0 {
			return Result{}, problem("sheets", "the engine can't calculate %s, so its result would be missing", written.Kept[0])
		}
		if final, err = sheetproof.RefreshCharts(ctx, final); err != nil {
			return Result{}, err
		}
		again, err := sheetresults.RequestCalculation(final)
		if err != nil {
			return Result{}, err
		}
		same := sheetproof.Change{}
		for _, s := range plan.Change.Sheets {
			same.Sheets = append(same.Sheets, sheetproof.Sheet{Name: s.Name, From: s.Name})
		}
		if err := sheetproof.Compare(ctx, asking, again, same); err != nil {
			return Result{}, errors.Join(ErrResults, err)
		}
		if left, err := sheetresults.Scan(final); err != nil || left.Needed() {
			return Result{}, errors.Join(ErrResults, err)
		}
	}
	after, err := sheetproof.Read(ctx, final)
	if err != nil {
		return Result{}, err
	}
	var changed, unsure []string
	if was != nil {
		if err := plan.renewed(ctx, engine, was, final); err != nil {
			return Result{}, err
		}
		if changed, unsure, err = plan.results(ctx, was, final); err != nil {
			return Result{}, err
		}
	}
	out := saved(plan, after, changed, unsure, texts)
	if again != nil {
		if out.Rewritten, err = again.settle(ctx, engine, plan, final); err != nil {
			return Result{}, err
		}
		out.Tell = strings.TrimSpace(out.Tell + " Tell the person every line of rewritten: whether the new formula means the same was not checked.")
	}
	return Result{File: final, Plan: plan, Saved: out}, nil
}

// avoidable is the problem of the request, when that is all that differs.
func avoidable(err error) error {
	var all sheetproof.Differences
	if !errors.As(err, &all) || len(all) == 0 {
		return err
	}
	for _, d := range all {
		if d.Ref == "" {
			return err
		}
	}
	return problem(all[0].Ref, "%s: %s", all[0].Where, all[0].What)
}

// How much an answer says. The caller pays for every word of it.
const (
	maxSaidSheets  = 20
	maxSaidAreas   = 20
	maxSaidResults = 20
	maxSaidText    = 60
	maxSaidTaken   = 6
	maxSaidUnsure  = 5
)

func short(s string) string {
	if r := []rune(s); len(r) > maxSaidText {
		return string(r[:maxSaidText]) + "…"
	}
	return s
}

// result is what a formula gave, a number with the digits a workbook shows:
// 11.55, not the 11.549999999999999 it is stored as.
func result(s sheetproof.SheetOutline, col, row int) string {
	shown := s.Shows(col, row)
	if n, err := strconv.ParseFloat(shown, 64); err == nil && s.Number(col, row) {
		return strconv.FormatFloat(n, 'g', keptDigits, 64)
	}
	return shown
}

func saved(plan Plan, book sheetproof.Outline, changed, unsure, texts []string) Saved {
	out := Saved{Checked: "Compared with the saved file: what was asked for is in it and nothing else changed, so do not read it again. Results come from the Sheet engine; whether a formula is the right one is not checked.", Written: plan.Areas}
	if n := len(plan.Taken); n > maxSaidTaken {
		out.Format = strings.Join(plan.Taken[:maxSaidTaken], "; ") + fmt.Sprintf("; %d more", n-maxSaidTaken)
	} else {
		out.Format = strings.Join(plan.Taken, "; ")
	}
	// All of it, however long: the person must hear what is gone.
	if out.Deleted = plan.Deleted; len(out.Deleted) > 0 {
		out.Tell = "Tell the person what was deleted, by name, and that undo brings it back."
	}
	for _, sheet := range plan.Change.Sheets {
		if q := sheet.Sort; q != nil && q.Language != "" {
			if out.SortLanguages == nil {
				out.SortLanguages = map[string]string{}
			}
			out.SortLanguages[sheet.Name] = q.Language
		}
	}
	if len(out.SortLanguages) > 0 {
		out.Tell = "Tell the person which language was used on each sheet in sort_languages. Sorting again in the editor may use a different order."
	}
	out.Inserted, out.Extended, out.Short = plan.Inserted, plan.Extended, plan.Short
	if len(out.Extended) > 0 {
		out.Tell = strings.TrimSpace(out.Tell + " Tell the person which ranges now take the new rows in, by name.")
	}
	if len(out.Short) > 0 {
		out.Tell = strings.TrimSpace(out.Tell + " What not_counted names does not include the new rows or columns. Write those formulas, charts or names again if they should; then tell the person, by cell, which you changed and which still leave the new ones out.")
	}
	if out.Changed = changed; len(changed) > 0 {
		out.Tell = strings.TrimSpace(out.Tell + " changed_results compares the workbook before this call with the saved one, all of the call together: tell the person which results changed.")
	}
	if n := len(unsure); n > 0 {
		more := ""
		if n > maxSaidUnsure {
			unsure, more = unsure[:maxSaidUnsure], fmt.Sprintf(" and %d more", n-maxSaidUnsure)
		}
		out.Unchecked = "These results depend on the current time or random numbers and are other ones now; whether this call changed them can't be told: " + strings.Join(unsure, ", ") + more
		out.Tell = strings.TrimSpace(out.Tell + " Tell the person what not_checked says.")
	}
	if out.Check = plan.Check; len(out.Check) > 0 {
		out.Tell = strings.TrimSpace(out.Tell + " Read the formulas in check_formulas and write them again where they now mean other cells; tell the person.")
	}
	for i, s := range book.Sheets {
		for _, a := range s.Unprinted(plan.Change.Sheets[i].Cells) {
			out.Unprinted = append(out.Unprinted, sheetproof.Quoted(s.Name, a.String()))
		}
	}
	if len(out.Unprinted) > 0 {
		out.Tell = strings.TrimSpace(out.Tell + " What not_printed names lies outside the print area of its sheet and will not be on paper: make the area larger with print if it should be, or tell the person.")
	}
	var more []string
	out.Texts = texts
	for _, x := range []struct {
		list *[]string
		name string
	}{{&out.Extended, "extended"}, {&out.Short, "not_counted"}, {&out.Check, "check_formulas"}, {&out.Changed, "changed_results"}, {&out.Texts, "stored_as_text"}, {&out.Unprinted, "not_printed"}} {
		if n := len(*x.list) - maxSaidAreas; n > 0 {
			*x.list = (*x.list)[:maxSaidAreas]
			more = append(more, fmt.Sprintf("%d more in %s", n, x.name))
		}
	}
	if n := len(book.Sheets) - maxSaidSheets; n > 0 {
		more = append(more, fmt.Sprintf("%d more sheets", n))
	}
	if n := len(out.Written) - maxSaidAreas; n > 0 {
		out.Written = out.Written[:maxSaidAreas]
		more = append(more, fmt.Sprintf("%d more ranges", n))
	}
	results := 0
	for i, s := range book.Sheets {
		if i < maxSaidSheets {
			x := SavedSheet{Name: s.Name, Hidden: s.Hidden}
			if s.Used != (sheetproof.Area{}) {
				x.Used = s.Used.String()
			}
			for _, o := range s.Objects {
				if o.Chart && len(x.Charts) < 10 {
					x.Charts = append(x.Charts, short(o.Title))
				}
			}
			if plan.Change.Sheets[i].Print != nil {
				x.Prints = prints(s.Printed())
			}
			out.Sheets = append(out.Sheets, x)
		}
		for _, c := range plan.Change.Sheets[i].Cells {
			if _, formula := c.Value.(sheetproof.Formula); !formula {
				continue
			}
			if results++; results > maxSaidResults {
				continue
			}
			if out.Results == nil {
				out.Results = map[string]string{}
			}
			area := sheetproof.Area{Col1: c.Col, Row1: c.Row, Col2: c.Col, Row2: c.Row}
			out.Results[sheetproof.Quoted(s.Name, area.String())] = short(result(s, c.Col, c.Row))
		}
	}
	if n := results - maxSaidResults; n > 0 {
		more = append(more, fmt.Sprintf("%d more results", n))
	}
	out.More = strings.Join(more, ", ")
	return out
}
