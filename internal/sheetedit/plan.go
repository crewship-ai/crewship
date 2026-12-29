package sheetedit

import (
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// Command is one engine command. Only the ones this file names are ever sent.
type Command struct {
	ID     string
	Params map[string]any
	param  string // the part of the request it comes from
}

// Plan is a request against one workbook: what the engine does, and exactly
// what the file must hold afterwards.
type Plan struct {
	Commands []Command
	Change   sheetproof.Change
	// Cells is how many cells are written, Areas where, Sheets which changed.
	Cells  int
	Areas  []string
	Sizes  []int // how many cells each of Areas has
	Sheets []string
	// Deleted names every sheet and chart the request takes away.
	Deleted []string
	// Taken are the areas that took the format of the cells beside them.
	Taken []string
	// Inserted are the rows and columns put in, Extended what grew to take them
	// in, Short the formulas that leave out rows or columns at the edge of
	// what they read.
	Inserted, Extended, Short []string
	// Check are formulas that may mean other cells now.
	Check []string
	// alone are the commands that only put lines in and take them away, moved
	// what they do to each sheet.
	alone []Command
	moved map[string][]sheetproof.Moved
	// notes are what Extended, Short and Check are made of.
	notes []note
	// Moved: a cell may no longer be where, or what, it was under its address.
	Moved bool
	// Gone names the sheets deleted.
	Gone []string
}

// target is one sheet on its way from before to after.
type target struct {
	before  string // "" for a new sheet
	hidden  bool   // before
	entry   *sheetEntry
	outline *sheetproof.SheetOutline
	objects []sheetproof.Chart // the drawing objects, in the order they will have
	numbers []int              // the engine's number of each, 0 for a picture or a new chart
	changes sheetproof.Sheet
}

func (t *target) name() string {
	if t.entry != nil {
		return t.entry.name
	}
	return t.before
}

type planner struct {
	Plan
	all, kept []*target
	inPlace   bool
}

func (p *planner) do(param, id string, params map[string]any) {
	p.Commands = append(p.Commands, Command{id, params, param})
}

// existing finds a sheet by the name it has now.
func (p *planner) existing(param, name string) (*target, error) {
	var names []string
	for _, t := range p.all {
		if t.before != "" {
			if strings.EqualFold(t.before, name) {
				return t, nil
			}
			names = append(names, t.before)
		}
	}
	return nil, problem(param, "there is no sheet %q; the workbook has %s", name, quote(names))
}

// after finds a sheet by the name it will have.
func (p *planner) after(param, name string) (*target, error) {
	var names []string
	for _, t := range p.kept {
		if strings.EqualFold(t.name(), name) {
			return t, nil
		}
		names = append(names, t.name())
	}
	return nil, problem(param, "there is no sheet %q after this change; there will be %s", name, quote(names))
}

// Plan checks the request against the workbook.
// The book is as it is after the request's rows and columns came and went;
// moved says for each sheet what that did.
func (r Request) Plan(book sheetproof.Outline, moved map[string][]sheetproof.Moved) (Plan, error) {
	p := &planner{inPlace: r.inPlace}
	number := 0
	for i := range book.Sheets {
		o := &book.Sheets[i]
		t := &target{before: o.Name, hidden: o.Hidden, outline: o}
		for j, x := range o.Objects {
			n := 0
			if x.Chart {
				number++
				n = number
			}
			t.objects, t.numbers = append(t.objects, sheetproof.Chart{Sheet: o.Name, Index: j}), append(t.numbers, n)
		}
		p.all = append(p.all, t)
	}
	if err := p.sheets(r, book); err != nil {
		return Plan{}, err
	}
	if err := p.locks(); err != nil {
		return Plan{}, err
	}
	// The order of the commands: what names charts and merged areas as they are
	// now, then the sheets, then what is written into them, then charts, which
	// show it, then what takes sheets away or hides them.
	for _, t := range p.kept {
		if t.entry == nil {
			continue
		}
		from := len(p.Commands)
		if t.before != "" && t.hidden && t.entry.hidden != nil && !*t.entry.hidden {
			p.do(t.entry.param+".hidden", "sheet.unhide", map[string]any{"sheet": t.before})
			t.hidden = false
		}
		if err := p.lines(t, moved[t.before]); err != nil {
			return Plan{}, err
		}
		if len(t.entry.lines) > 0 {
			p.alone, p.moved = append(p.alone, p.Commands[from:]...), moved
		}
		if err := p.oldCharts(t); err != nil {
			return Plan{}, err
		}
		for i, a := range t.entry.unmerge {
			param := t.entry.param + ".unmerge[" + strconv.Itoa(i) + "]"
			if t.before == "" || !slices.Contains(t.outline.Merged, a) {
				return Plan{}, problem(param, "%s is not one merged area of this sheet", a)
			}
			p.do(param, "home.unmergeCells", map[string]any{"range": sheetproof.Quoted(t.before, a.String())})
		}
		t.changes.Unmerge = t.entry.unmerge
	}
	for _, t := range p.kept {
		if t.before != "" && t.name() != t.before {
			p.do(t.entry.param+".name", "sheet.rename", map[string]any{"sheet": t.before, "name": t.name()})
		}
	}
	count := len(book.Sheets)
	for _, t := range p.kept {
		if t.before == "" {
			p.do(t.entry.param+".name", "home.insertSheet", map[string]any{"name": t.name(), "before": count})
			count++
		}
	}
	for _, t := range p.kept {
		if t.entry != nil {
			if err := p.content(t); err != nil {
				return Plan{}, err
			}
		}
	}
	if err := p.newCharts(); err != nil {
		return Plan{}, err
	}
	if err := p.arrange(); err != nil {
		return Plan{}, err
	}
	for _, t := range p.all {
		if t.entry != nil && t.entry.deleted {
			p.do(t.entry.param+".delete", "home.deleteSheet", map[string]any{"sheet": t.before})
			p.Deleted, p.Gone = append(p.Deleted, "sheet "+strconv.Quote(t.before)), append(p.Gone, t.before)
			for _, x := range t.outline.Objects {
				what := "picture"
				if x.Chart {
					what = "chart " + strconv.Quote(x.Title)
				}
				p.Deleted = append(p.Deleted, what+" on sheet "+strconv.Quote(t.before))
			}
		}
	}
	p.order()
	if err := p.end(book); err != nil {
		return Plan{}, err
	}
	for _, t := range p.kept {
		s := t.changes
		s.Name, s.From = t.name(), t.before
		if t.entry != nil {
			s.Ref = t.entry.param + ".formats"
		}
		if s.ChangesCharts {
			s.Charts = t.objects
		}
		p.Change.Sheets = append(p.Change.Sheets, s)
		if t.entry != nil || s.ChangesCharts {
			p.Sheets = append(p.Sheets, s.Name)
		}
	}
	p.say()
	return p.Plan, nil
}

// sheets ties each entry to its sheet and settles which sheets there will be,
// under which names.
func (p *planner) sheets(r Request, book sheetproof.Outline) error {
	structure := ""
	for i := range r.sheets {
		e := &r.sheets[i]
		if e.from == "" {
			p.all = append(p.all, &target{entry: e})
			continue
		}
		t, err := p.existing(e.param+".sheet", e.from)
		if err != nil {
			return err
		}
		if t.entry != nil {
			return problem(e.param+".sheet", "this sheet has two entries; put all its changes into one")
		}
		if e.name == e.from {
			e.name = t.before // the name as the workbook writes it
		}
		t.entry = e
		switch {
		case e.deleted:
			structure = e.param + ".delete"
		case e.name != t.before:
			structure = e.param + ".name"
		case e.place > 0:
			structure = e.param + ".position"
		}
	}
	taken := map[string]string{}
	for _, t := range p.all {
		if t.before != "" {
			taken[strings.ToLower(t.before)] = t.before
		}
	}
	seen := map[string]bool{}
	for _, t := range p.all {
		if t.entry != nil && t.entry.deleted {
			if t.outline.Tables {
				return problem(t.entry.param+".delete", "this sheet holds a table, which formulas elsewhere can name; it can't be deleted here")
			}
			continue
		}
		p.kept = append(p.kept, t)
		key := strings.ToLower(t.name())
		if t.entry != nil && !strings.EqualFold(t.entry.name, t.before) && taken[key] != "" || seen[key] {
			return problem(t.entry.param+".name", "there is a sheet %q already; to change it give its name in sheet", t.name())
		}
		seen[key] = true
	}
	if len(p.kept) == 0 {
		return problem("sheets", "a workbook needs at least one sheet")
	}
	// Places are settled in the order asked for, so the last word wins.
	for _, e := range r.sheets {
		if e.place == 0 {
			continue
		}
		i := slices.IndexFunc(p.kept, func(t *target) bool { return t.entry != nil && t.entry.param == e.param })
		if e.place > len(p.kept) {
			return problem(e.param+".position", "there will be %d sheets", len(p.kept))
		}
		if e.from == "" && e.place-1 < i {
			structure = e.param + ".position"
		}
		t := p.kept[i]
		p.kept = slices.Insert(slices.Delete(p.kept, i, i+1), e.place-1, t)
	}
	if book.Locked {
		if err := p.lockedStructure(); err != nil {
			return err
		}
	}
	if structure != "" && book.Fixed != "" {
		return problem(structure, "sheets of this workbook can't be renamed, moved or deleted safely, because it holds %s", book.Fixed)
	}
	return nil
}

// index finds the n-th chart among a sheet's objects.
func (t *target) index(n int) int {
	for i, x := range t.outline.Objects {
		if x.Chart {
			if n--; n == 0 {
				return i
			}
		}
	}
	return -1
}

// find is where the object that was i-th before the change is now.
func (t *target) find(i int) int {
	return slices.IndexFunc(t.objects, func(c sheetproof.Chart) bool { return c.Sheet == t.before && c.Index == i })
}

// oldCharts titles and deletes the charts a sheet has. The engine numbers the
// charts of the workbook when it opens it, sheet after sheet, and finds one
// only on the active sheet.
func (p *planner) oldCharts(t *target) error {
	used := map[int]bool{}
	for _, c := range t.entry.charts {
		if c.number == 0 {
			continue
		}
		i := -1
		if t.before != "" {
			i = t.index(c.number)
		}
		if i < 0 {
			var titles []string
			if t.outline != nil {
				for _, x := range t.outline.Objects {
					if x.Chart {
						titles = append(titles, x.Title)
					}
				}
			}
			if len(titles) == 0 {
				return problem(c.param+".chart", "sheet %q has no chart", t.name())
			}
			return problem(c.param+".chart", "sheet %q has %d charts, in this order: %s", t.name(), len(titles), quote(titles))
		}
		if used[c.number] {
			return problem(c.param+".chart", "this chart has two entries; put all its changes into one")
		}
		used[c.number] = true
		if t.hidden {
			return problem(c.param+".chart", "its sheet is hidden; show it first with hidden false")
		}
		t.changes.ChangesCharts = true
		at := t.find(i)
		if c.number > 0 && c.sheet != "" {
			t.objects[at].Ref = c.param + ".data"
		}
		if err := p.chartKind(t, c, i, at); err != nil {
			return err
		}
		if !c.delete && c.title == nil {
			continue
		}
		p.do(c.param, "sheet.activate", map[string]any{"sheet": t.before})
		if c.delete {
			p.do(c.param+".delete", "chart.delete", map[string]any{"chart": t.numbers[at]})
			p.Deleted = append(p.Deleted, "chart "+strconv.Quote(t.outline.Objects[i].Title)+" on sheet "+strconv.Quote(t.before))
			t.objects, t.numbers = slices.Delete(t.objects, at, at+1), slices.Delete(t.numbers, at, at+1)
			continue
		}
		p.do(c.param+".title", "chart.set", map[string]any{"chart": t.numbers[at], "title": *c.title})
		t.objects[at].Title = c.title
	}
	return nil
}

// content writes cells and looks. Every address names its sheet.
func (p *planner) content(t *target) error {
	e, name := t.entry, t.name()
	at := func(address string) string { return sheetproof.Quoted(name, address) }
	merged := append([]sheetproof.Area(nil), e.merge...)
	if t.outline != nil {
		for _, a := range t.outline.Merged {
			if !slices.Contains(e.unmerge, a) {
				merged = append(merged, a)
			}
		}
	}
	// Before the text: a row is as tall as its text needs in columns this wide.
	for i, w := range e.widths {
		p.do(e.param+".widths["+strconv.Itoa(i)+"]", "home.columnWidth", map[string]any{
			"cols": at(sheetproof.ColumnName(w.First) + ":" + sheetproof.ColumnName(w.Last)), "chars": w.Chars})
	}
	t.changes.Widths = e.widths
	p.neighbours(t, merged)
	written := map[[2]int]int{} // a cell written twice holds what came last
	for _, b := range e.cells {
		// The engine writes rectangles, and a short row says nothing about the
		// cells beside it.
		for i := 0; i < len(b.values); {
			n := i + 1
			for n < len(b.values) && len(b.values[n]) == len(b.values[i]) {
				n++
			}
			if width := len(b.values[i]); width > 0 {
				rows := make([][]any, 0, n-i)
				for k := i; k < n; k++ {
					row := make([]any, width)
					for j, v := range b.values[k] {
						col, line := b.col+j, b.row+k
						row[j] = v
						if f, ok := v.(sheetproof.Formula); ok {
							row[j] = "=" + string(f)
							names, _ := sheetproof.SheetNames(string(f))
							for _, s := range names {
								if _, err := p.after(b.param+".values["+strconv.Itoa(k)+"]["+strconv.Itoa(j)+"]", s); err != nil {
									return err
								}
							}
						}
						if v != nil {
							for _, a := range merged {
								if col >= a.Col1 && col <= a.Col2 && line >= a.Row1 && line <= a.Row2 && (col != a.Col1 || line != a.Row1) {
									return problem(b.param+".values["+strconv.Itoa(k)+"]["+strconv.Itoa(j)+"]", "this cell is hidden in the merged area %s; only its first cell shows", a)
								}
							}
						}
						cell := sheetproof.Cell{Col: col, Row: line, Value: v}
						if old, twice := written[[2]int{col, line}]; twice {
							t.changes.Cells[old] = cell
						} else {
							written[[2]int{col, line}] = len(t.changes.Cells)
							t.changes.Cells = append(t.changes.Cells, cell)
						}
					}
					rows = append(rows, row)
				}
				area := sheetproof.Area{Col1: b.col, Row1: b.row + i, Col2: b.col + width - 1, Row2: b.row + n - 1}
				p.do(b.param, "range.setValues", map[string]any{"range": at(area.String()), "parse": false, "values": rows})
				p.Areas, p.Sizes = append(p.Areas, at(area.String())), append(p.Sizes, width*(n-i))
			}
			i = n
		}
	}
	p.Cells += len(t.changes.Cells)
	p.Moved = p.Moved || len(e.merge)+len(e.unmerge) > 0
	for i, a := range e.merge {
		p.do(e.param+".merge["+strconv.Itoa(i)+"]", "home.mergeCells", map[string]any{"range": at(a.String())})
	}
	t.changes.Merge = e.merge
	for _, f := range e.formats {
		p.format(f, at(f.Area.String()))
		t.changes.Formats = append(t.changes.Formats, f.Format)
	}
	if err := p.rules(t, merged); err != nil {
		return err
	}
	if e.freeze != nil {
		params := map[string]any{"sheet": name}
		if *e.freeze != (sheetproof.Freeze{}) {
			params["cell"] = sheetproof.ColumnName(e.freeze.Cols+1) + strconv.Itoa(e.freeze.Rows+1)
		}
		p.do(e.param+".freeze", "view.freezePanes", params)
		t.changes.Freeze = e.freeze
	}
	if e.tab != nil {
		p.do(e.param+".tab_color", "sheet.tabColor", map[string]any{"sheet": name, "color": "#" + *e.tab})
		t.changes.TabColor = e.tab
	}
	if err := p.print(t); err != nil {
		return err
	}
	return nil
}

func (p *planner) format(f formatEntry, area string) {
	on := func(field, id string, v *bool) {
		if v != nil {
			p.do(f.param+"."+field, id, map[string]any{"range": area, "on": *v})
		}
	}
	if f.Number != nil {
		p.do(f.param+".number", "home.numberFormat", map[string]any{"range": area, "code": *f.Number})
	}
	on("bold", "home.bold", f.Bold)
	on("italic", "home.italic", f.Italic)
	on("underline", "home.underline", f.Underline)
	if f.Color != nil {
		p.do(f.param+".color", "home.fontColor", map[string]any{"range": area, "color": "#" + *f.Color})
	}
	if f.Fill != nil {
		fill := "none"
		if *f.Fill != "" {
			fill = "#" + *f.Fill
		}
		p.do(f.param+".fill", "home.fillColor", map[string]any{"range": area, "color": fill})
	}
	if f.FontName != nil {
		p.do(f.param+".font", "home.fontName", map[string]any{"range": area, "name": *f.FontName})
	}
	if f.Size != nil {
		p.do(f.param+".size", "home.fontSize", map[string]any{"range": area, "size": *f.Size})
	}
	if f.Horizontal != nil {
		p.do(f.param+".align", map[string]string{"left": "home.alignLeft", "center": "home.alignCenter", "right": "home.alignRight"}[*f.Horizontal], map[string]any{"range": area})
	}
	if f.Vertical != nil {
		p.do(f.param+".valign", map[string]string{"top": "home.alignTop", "center": "home.alignMiddle", "bottom": "home.alignBottom"}[*f.Vertical], map[string]any{"range": area})
	}
	on("wrap", "home.wrapText", f.Wrap)
	if f.Border != nil {
		p.do(f.param+".border", "home.borders", map[string]any{"range": area, "preset": f.Border.Edges, "style": f.Border.Style, "color": "#" + f.Border.Color})
	}
}

// number says whether a cell will hold a number, and whether that is not known
// because a formula gives it.
func (t *target) number(col, row int) (is, maybe bool) {
	for i := len(t.changes.Cells) - 1; i >= 0; i-- {
		if c := t.changes.Cells[i]; c.Col == col && c.Row == row {
			switch c.Value.(type) {
			case float64, bool:
				return true, true
			case sheetproof.Formula:
				return false, true
			}
			return false, false
		}
	}
	if t.outline != nil {
		is = t.outline.Number(col, row)
	}
	return is, is
}

// labelled: the engine takes labels for labels only when they are text, and
// draws years as values. Such a chart gets its values and its labels apart:
// the cells to show, and the rest of chart.selectData, nil when not needed.
func labelled(t *target, c chartData) (sheetproof.Area, map[string]any) {
	d := c.data
	left, mayLeft, top := false, false, false
	for row := d.Row1 + 1; row <= d.Row2; row++ {
		is, maybe := t.number(d.Col1, row)
		left, mayLeft = left || is, mayLeft || maybe
	}
	for col := d.Col1 + 1; col <= d.Col2; col++ {
		is, _ := t.number(col, d.Row1)
		top = top || is
	}
	show, labels := d, d
	apart := len(c.skip) > 0
	switch {
	case apart && !c.across || !apart && mayLeft && !top:
		show.Col1++
		labels.Col2, labels.Row1 = d.Col1, d.Row1+1
	case apart || top && !left && d.Col2-d.Col1 > 1:
		show.Row1++
		labels.Row2, labels.Col1 = d.Row1, d.Col1+1
	default:
		return d, nil
	}
	across := show.Row1 != d.Row1
	more := map[string]any{"byRows": across, "categories": sheetproof.Quoted(t.name(), labels.String())}
	if apart {
		first, last := &show.Col1, show.Col2
		if across {
			first, last = &show.Row1, show.Row2
		}
		for slices.Contains(c.skip, *first) {
			*first++
		}
		var gone []int
		for n := *first; n <= last; n++ {
			if slices.Contains(c.skip, n) {
				gone = append(gone, n-*first)
			}
		}
		if gone != nil {
			more["removeSeries"] = gone
		}
	}
	return show, more
}

// newCharts adds and moves charts. The engine puts a new chart on the active
// sheet, which must be the one its data is on.
func (p *planner) newCharts() error {
	for _, t := range p.kept {
		if t.entry == nil {
			continue
		}
		for _, c := range t.entry.charts {
			if c.delete || c.number > 0 && c.at == nil && c.sheet == "" {
				continue
			}
			cell := ""
			if c.at != nil {
				cell = sheetproof.ColumnName(c.at.Col1) + strconv.Itoa(c.at.Row1)
			}
			if c.number > 0 {
				i := t.find(t.index(c.number))
				to := t
				if c.sheet != "" {
					data, err := p.after(c.param+".data", c.sheet)
					if err != nil {
						return err
					}
					if data.hidden || t.hidden {
						return problem(c.param+".data", "a chart can't be changed on or from a hidden sheet; show it first with hidden false")
					}
					p.do(c.param, "sheet.activate", map[string]any{"sheet": t.name()})
					show, more := labelled(data, c.chartData)
					if more == nil {
						more = map[string]any{}
					}
					more["chart"], more["range"] = t.numbers[i], sheetproof.Quoted(data.name(), show.String())
					p.do(c.param+".data", "chart.selectData", more)
					x := &t.objects[i]
					x.DataSheet, x.Data, x.Skip, x.Across = data.name(), c.data, c.skip, c.across
					if c.at == nil {
						continue
					}
				}
				if c.moveTo != "" {
					var err error
					if to, err = p.after(c.param+".move_to", c.moveTo); err != nil {
						return err
					}
				}
				p.do(c.param, "sheet.activate", map[string]any{"sheet": t.name()})
				params := map[string]any{"chart": t.numbers[i], "at": cell}
				t.objects[i].At = c.at
				if to != t {
					if t.hidden {
						return problem(c.param+".move_to", "its sheet is hidden; show it first with hidden false")
					}
					if to.hidden {
						return problem(c.param+".move_to", "this sheet is hidden; show it first with hidden false")
					}
					params["sheet"] = to.name()
					to.changes.ChangesCharts = true
				}
				// The engine puts a chart it moves behind the others.
				object, number := t.objects[i], t.numbers[i]
				t.objects, t.numbers = slices.Delete(t.objects, i, i+1), slices.Delete(t.numbers, i, i+1)
				to.objects, to.numbers = append(to.objects, object), append(to.numbers, number)
				p.do(c.param+".at", "chart.move", params)
				continue
			}
			data, err := p.after(c.param+".data", c.sheet)
			if err != nil {
				return err
			}
			if data.hidden || t.hidden {
				return problem(c.param+".data", "a chart can't be made on or from a hidden sheet; show it first with hidden false")
			}
			p.do(c.param, "sheet.activate", map[string]any{"sheet": data.name()})
			show, more := labelled(data, c.chartData)
			p.do(c.param, "insert.chart", map[string]any{"range": sheetproof.Quoted(data.name(), show.String()), "type": c.kind, "title": *c.title, "at": cell})
			// The engine's own style of a new chart is the grey one; this is the
			// usual one, in the colours of the workbook's theme.
			p.do(c.param, "chart.set", map[string]any{"style": 2})
			if more != nil {
				more["range"] = sheetproof.Quoted(data.name(), show.String())
				p.do(c.param+".data", "chart.selectData", more) // the new chart is the selected one
			}
			if data != t {
				p.do(c.param+".at", "chart.move", map[string]any{"sheet": t.name(), "at": cell})
			}
			t.objects = append(t.objects, sheetproof.Chart{At: c.at, Title: c.title, Type: c.kind, DataSheet: data.name(), Data: c.data, Skip: c.skip, Across: c.across, Ref: c.param + ".data"})
			t.numbers = append(t.numbers, 0)
			t.changes.ChangesCharts = true
		}
	}
	return nil
}

// order moves the sheets that are not where they belong.
func (p *planner) order() {
	var now []*target
	for _, t := range p.all {
		if t.entry == nil || !t.entry.deleted {
			now = append(now, t)
		}
	}
	for i, t := range p.kept {
		at := slices.Index(now, t)
		if at == i {
			continue
		}
		param := ""
		if t.entry != nil {
			param = t.entry.param + ".position"
		}
		p.do(param, "sheet.move", map[string]any{"sheet": t.name(), "to": i})
		now = slices.Insert(slices.Delete(now, at, at+1), i, t)
	}
}

// end hides sheets and leaves the workbook open where it was.
func (p *planner) end(book sheetproof.Outline) error {
	open, visible := "", ""
	changed := false // the list of sheets: only then may the open sheet change
	for i, t := range p.kept {
		changed = changed || i >= len(book.Sheets) || t.before != book.Sheets[i].Name
		hidden := t.hidden
		if t.entry != nil && t.entry.hidden != nil {
			hidden = *t.entry.hidden
			t.changes.Hidden = t.entry.hidden
		}
		if hidden {
			continue
		}
		if visible == "" {
			visible = t.name()
		}
		if t.before != "" && t.before == book.Sheets[book.Active].Name {
			open = t.name()
		}
	}
	changed = changed || len(p.kept) != len(book.Sheets)
	if visible == "" {
		return problem("sheets", "a workbook needs at least one sheet that is not hidden")
	}
	if open == "" {
		if !changed {
			return problem("sheets", "%q is the sheet the workbook opens on, so it can't be hidden without another change to the list of sheets", book.Sheets[book.Active].Name)
		}
		open = visible
	}
	p.do("sheets", "sheet.activate", map[string]any{"sheet": open})
	for _, t := range p.kept {
		if t.entry != nil && t.entry.hidden != nil && *t.entry.hidden && !t.hidden {
			p.do(t.entry.param+".hidden", "sheet.hide", map[string]any{"sheet": t.name()})
		}
	}
	return nil
}
