package sheetedit

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// arrangeEntry is the sort and the filter of one sheet's entry, done after
// everything else in the request, the sort first.
type arrangeEntry struct {
	sort   *sheetproof.Sort
	filter *sheetproof.Filter
}

// Limits of one sort and one filter.
const (
	maxSortKeys   = 5
	maxShowValues = 200
)

const sortSchema = `"sort":{"type":"object","additionalProperties":false,"required":["range","header","by"],"description":"Puts the rows of a list in order. In a call of its own, or with filter only.","properties":{"language":{"type":"string","enum":["cs","sk","en"],"description":"Language of the data for all text keys. Ask if unsure."},"range":{"type":"string","description":"The whole list with every column and without its total, such as A1:D20."},"header":{"type":"boolean","description":"true when the first row of range holds the headings, which stay. Look, do not guess."},"by":{"type":"array","minItems":1,"maxItems":5,"items":{"type":"object","additionalProperties":false,"required":["column"],"properties":{"column":{"type":"string","description":"A letter, such as B."},"order":{"type":"string","enum":["asc","desc"]}}}}}},`

const filterSchema = `"filter":{"type":"object","additionalProperties":false,"description":"The sheet's filter from now on, in place of the one it has.","properties":{"range":{"type":"string","description":"The list with its row of headings."},"show":{"type":"array","description":"Hides every row whose cell in column holds none of values. Leave out to show all rows.","items":{"type":"object","additionalProperties":false,"required":["column","values"],"properties":{"column":{"type":"string"},"values":{"type":"array","description":"Texts exactly as in the cells, or whole numbers. null stands for empty cells."}}}},"delete":{"type":"boolean","description":"Takes the filter off and shows its rows."}}},`

// arrange reads the sort and the filter of a sheet's entry.
func (p *parser) arrange(at string, in rawSheet) (arrangeEntry, error) {
	var out arrangeEntry
	given := func(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }
	if given(in.Sort) {
		at := at + ".sort"
		if in.Delete {
			return out, problem(at, "a deleted sheet takes no other change")
		}
		if in.Sheet == nil {
			return out, problem(at, "a new sheet has nothing to sort; write its rows in the order you want")
		}
		var raw struct {
			Language json.RawMessage   `json:"language"`
			Range    string            `json:"range"`
			Header   *bool             `json:"header"`
			By       []json.RawMessage `json:"by"`
		}
		if err := strict(at, in.Sort, &raw); err != nil {
			return out, err
		}
		a, err := p.area(at+".range", raw.Range)
		if err != nil {
			return out, err
		}
		if raw.Header == nil {
			return out, problem(at+".header", "say whether the first row of range holds headings, which stay where they are: true or false")
		}
		if len(raw.By) == 0 || len(raw.By) > maxSortKeys {
			return out, problem(at+".by", "1 to %d columns to sort by are needed", maxSortKeys)
		}
		out.sort = &sheetproof.Sort{Area: a, Header: *raw.Header, Ref: at}
		if raw.Language != nil {
			var lang string
			if json.Unmarshal(raw.Language, &lang) != nil || (lang != "cs" && lang != "sk" && lang != "en") {
				return out, problem(at+".language", "use cs, sk or en")
			}
			out.sort.Language = lang
		}
		for i, one := range raw.By {
			at := fmt.Sprintf("%s.by[%d]", at, i)
			var key struct {
				Column string  `json:"column"`
				Order  *string `json:"order"`
			}
			if err := strict(at, one, &key); err != nil {
				return out, err
			}
			col, err := columnOf(at+".column", key.Column, a)
			if err != nil {
				return out, err
			}
			for _, k := range out.sort.Keys {
				if k.Col == col {
					return out, problem(at+".column", "this column is named already")
				}
			}
			order := "asc"
			if key.Order != nil {
				v, err := oneOf(at+".order", *key.Order, "asc", "desc")
				if err != nil {
					return out, err
				}
				order = *v
			}
			out.sort.Keys = append(out.sort.Keys, sheetproof.SortKey{Col: col, Desc: order == "desc"})
		}
	}
	if !given(in.Filter) {
		return out, nil
	}
	at += ".filter"
	if in.Delete {
		return out, problem(at, "a deleted sheet takes no other change")
	}
	var raw struct {
		Range  *string           `json:"range"`
		Show   []json.RawMessage `json:"show"`
		Delete bool              `json:"delete"`
	}
	if err := strict(at, in.Filter, &raw); err != nil {
		return out, err
	}
	if raw.Delete {
		if raw.Range != nil || len(raw.Show) > 0 {
			return out, problem(at+".delete", "a deleted filter takes no range and shows all rows")
		}
		if in.Sheet == nil {
			return out, problem(at+".delete", "a new sheet has no filter")
		}
		out.filter = &sheetproof.Filter{Off: true, Ref: at}
		return out, nil
	}
	if raw.Range == nil {
		return out, problem(at+".range", "the list to filter is needed with its row of headings, such as A1:D20")
	}
	a, err := p.area(at+".range", *raw.Range)
	if err != nil {
		return out, err
	}
	out.filter = &sheetproof.Filter{Area: a, Ref: at}
	for i, one := range raw.Show {
		at := fmt.Sprintf("%s.show[%d]", at, i)
		var show struct {
			Column string `json:"column"`
			Values []any  `json:"values"`
		}
		if err := strict(at, one, &show); err != nil {
			return out, err
		}
		col, err := columnOf(at+".column", show.Column, a)
		if err != nil {
			return out, err
		}
		for _, x := range out.filter.Show {
			if x.Col == col {
				return out, problem(at+".column", "this column is named already; put all its values into one entry")
			}
		}
		if len(show.Values) == 0 || len(show.Values) > maxShowValues {
			return out, problem(at+".values", "1 to %d values to show are needed; leave the column out to show all", maxShowValues)
		}
		x := sheetproof.Shown{Col: col}
		for j, v := range show.Values {
			switch v := v.(type) {
			case nil:
				x.Blanks = true
			case string:
				x.Values = append(x.Values, v)
			case json.Number:
				n, err := v.Float64()
				if err != nil {
					return out, problem(fmt.Sprintf("%s.values[%d]", at, j), "a text or a whole number is needed")
				}
				x.Values = append(x.Values, n)
			default:
				return out, problem(fmt.Sprintf("%s.values[%d]", at, j), "a text, a whole number or null for empty cells is needed")
			}
		}
		out.filter.Show = append(out.filter.Show, x)
	}
	return out, nil
}

// columnOf reads the letter of a column of the area.
func columnOf(param, s string, a sheetproof.Area) (int, error) {
	l, ok := run(s, true)
	if !ok || l.Count != 1 || l.At < a.Col1 || l.At > a.Col2 {
		return 0, problem(param, "one column of %s is needed, by its letter, such as %s", a, sheetproof.ColumnName(a.Col1))
	}
	return l.At, nil
}

// arrange sorts and filters, when everything is written and before sheets go.
func (p *planner) arrange() error {
	sorts, busy := "", false
	for _, t := range p.kept {
		if t.entry != nil && t.entry.arrange.sort != nil && sorts == "" {
			sorts = t.entry.arrange.sort.Ref
		}
		busy = busy || len(t.changes.Cells)+len(t.changes.Lines) > 0
	}
	if sorts != "" && (len(p.Commands) > 0 || p.otherwise()) {
		return problem(sorts, "sorting moves cells, so nothing but filters can change in the same call; sort in a call of its own")
	}
	for _, t := range p.kept {
		if t.entry == nil || t.entry.arrange == (arrangeEntry{}) {
			continue
		}
		s, f := t.entry.arrange.sort, t.entry.arrange.filter
		o := t.outline
		if o == nil {
			o = &sheetproof.SheetOutline{Name: t.name()}
		}
		ref := ""
		if f != nil {
			ref = f.Ref
		}
		if s != nil {
			ref = s.Ref
		}
		if t.hidden {
			return problem(ref, "its sheet is hidden; show it first with hidden false")
		}
		if o.Locks.On {
			return locked(ref, "sheet %q is protected, so it can't be sorted or filtered", t.name())
		}
		p.do(ref, "sheet.activate", map[string]any{"sheet": t.name()})
		if s != nil {
			if at := o.FormulaIn(s.Area); p.inPlace && at != "" {
				return problem(s.Ref, "%s holds a formula, and in a workbook from another program only a list without formulas can be sorted. If it is a total under the list, leave its row out of the range", at)
			}
			order, err := o.SortOrder(*s)
			if err != nil {
				return refused(s.Ref, err)
			}
			if s.Language != "" && !p.inPlace {
				if err := p.languageSort(*o, *s, order); err != nil {
					return err
				}
			} else {
				var keys []any
				for _, k := range s.Keys {
					order := "asc"
					if k.Desc {
						order = "desc"
					}
					keys = append(keys, map[string]any{"column": sheetproof.ColumnName(k.Col), "order": order})
				}
				p.do(s.Ref, "data.sort", map[string]any{"range": s.Area.String(), "header": s.Header, "keys": keys})
			}
			t.changes.Sort, p.Moved = s, true
		}
		if f != nil {
			if err := p.filter(t, o, *f, busy); err != nil {
				return err
			}
		}
	}
	return nil
}

// GridCraft's custom list only folds ASCII case. Sort the whole range
// once on unique numeric ranks instead. All three commands run in the
// same private engine call. Only the checked final workbook can be saved.
func (p *planner) languageSort(o sheetproof.SheetOutline, s sheetproof.Sort, order []int) error {
	helper, err := o.SortHelper(s)
	if err != nil {
		return refused(s.Ref, err)
	}
	ranks, empty := make([][]any, len(order)), make([][]any, len(order))
	for i, from := range order {
		ranks[from-helper.Row1] = []any{i + 1}
		empty[i] = []any{nil}
	}
	set := func(values [][]any) {
		p.do(s.Ref, "range.setValues", map[string]any{"range": sheetproof.Quoted(o.Name, helper.String()), "parse": false, "values": values})
	}
	body := helper
	body.Col1 = min(s.Col1, helper.Col1)
	body.Col2 = max(s.Col2, helper.Col2)
	set(ranks)
	p.do(s.Ref, "data.sort", map[string]any{"range": body.String(), "header": false, "keys": []any{map[string]any{"column": sheetproof.ColumnName(helper.Col1), "order": "asc"}}})
	set(empty)
	return nil
}

// otherwise: an entry asks for something no command has been written for yet.
func (p *planner) otherwise() bool {
	for _, t := range p.all {
		if e := t.entry; e != nil && (e.deleted || e.place > 0 || e.hidden != nil) {
			return true
		}
	}
	return false
}

func refused(param string, err error) error { return problem(param, "%s", err.Error()) }

// filter puts the filter on, or takes it off. The engine's command for both is
// the same, so what the sheet has now decides what it does.
func (p *planner) filter(t *target, o *sheetproof.SheetOutline, f sheetproof.Filter, busy bool) error {
	if t.entry.arrange.sort != nil && len(f.Show) > 0 {
		// Which rows to hide follows from the sorted rows, not from those read here.
		return problem(f.Ref+".show", "sort first, then pick rows in a call of its own; a filter that shows all rows can go with the sort")
	}
	if err := o.Filterable(f, t.changes.Cells, t.changes.Formats, busy); err != nil {
		return refused(f.Ref, err)
	}
	old, picks, had := o.Filter()
	toggle := func(a sheetproof.Area) { p.do(f.Ref, "data.filter", map[string]any{"range": a.String()}) }
	switch {
	case f.Off:
		toggle(old)
	case had && old == f.Area:
		if picks {
			p.do(f.Ref, "data.clearFilter", map[string]any{})
		}
	default:
		if had {
			toggle(old)
		}
		toggle(f.Area)
	}
	for _, show := range f.Show {
		values := []any{}
		for _, v := range show.Values {
			values = append(values, sheetproof.FilterValue(v))
		}
		params := map[string]any{"column": sheetproof.ColumnName(show.Col), "values": values}
		if show.Blanks {
			params["blanks"] = true
		}
		p.do(f.Ref, "data.filterBy", params)
	}
	t.changes.Filter = &f
	return nil
}

// maxSortRounds is how many totals may read one another.
const maxSortRounds = 3

// sortedRight refuses a sort that gives a formula another result, and gives the
// formulas that differ only by how a total rounds: the total itself, and what the
// engine makes of the workbook before with the new total in its place. Everything
// else, a lookup too, has to be what it was to the last digit.
func (p Plan) sortedRight(ctx context.Context, engine Engine, base, sorted []byte) (map[sheetproof.Place]bool, error) {
	sorts, param := map[string]sheetproof.Sort{}, ""
	for _, s := range p.Change.Sheets {
		if s.Sort != nil {
			sorts[s.Name], param = *s.Sort, cmp.Or(param, s.Sort.Ref)
		}
	}
	if len(sorts) == 0 {
		return nil, nil
	}
	if report, err := sheetresults.Scan(base); err != nil || report.Formulas == 0 {
		return nil, err
	}
	was, err := calculated(ctx, engine, base)
	if err != nil {
		return nil, err
	}
	wrong, totals, err := sheetproof.SortDrift(ctx, was, sorted, sorts)
	if err != nil {
		return nil, err
	}
	rounded, set := map[sheetproof.Place]bool{}, map[sheetproof.Place]float64{}
	// A total that reads another total shows only once the first is in place.
	for round := 0; len(wrong) > 0 && len(totals) > 0 && round < maxSortRounds; round++ {
		for _, t := range totals {
			set[t.At] = t.Now
		}
		if len(set) > maxPlacedCommands {
			return nil, problem(param, "there are too many totals to check after the sort; tell the person")
		}
		var commands []Command
		for at, value := range set {
			area := sheetproof.Area{Col1: at.Col, Row1: at.Row, Col2: at.Col, Row2: at.Row}
			commands = append(commands, Command{ID: "range.setValues", Params: map[string]any{"range": sheetproof.Quoted(at.Sheet, area.String()), "parse": false, "values": [][]any{{value}}}})
		}
		expected, err := engine.Run(ctx, was, commands)
		if err != nil {
			return nil, err
		}
		if expected, err = calculated(ctx, engine, expected); err != nil {
			return nil, err
		}
		still, more, err := sheetproof.SortDrift(ctx, expected, sorted, sorts)
		if err != nil {
			return nil, err
		}
		left := map[sheetproof.Place]bool{}
		for _, d := range still {
			left[d.At] = true
		}
		var stay []sheetproof.Drifted
		for _, d := range wrong {
			if left[d.At] || !d.Slight() {
				stay = append(stay, d)
			} else {
				rounded[d.At] = true
			}
		}
		wrong, totals = stay, more
	}
	for at := range set {
		rounded[at] = true
	}
	for _, t := range totals {
		rounded[t.At] = true
	}
	if len(wrong) == 0 {
		return rounded, nil
	}
	said := ""
	for i, d := range wrong[:min(3, len(wrong))] {
		if i > 0 {
			said += ", "
		}
		said += d.String()
	}
	if n := len(wrong) - 3; n > 0 {
		said += fmt.Sprintf(" and %d more", n)
	}
	return nil, problem(param, "sorting would change results elsewhere: %s; such a formula takes the first of several equal rows or counts places. Tell the person, and offer another column to sort by", said)
}
