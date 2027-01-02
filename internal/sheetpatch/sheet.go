package sheetpatch

import (
	"bytes"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

type cellAt struct{ row, col int }

func (a cellAt) String() string { return sheetproof.ColumnName(a.col) + strconv.Itoa(a.row) }

// patchSheet is a worksheet with the formats, widths and frozen rows of want.
func patchSheet(body []byte, want sheetproof.Sheet, st *styles) ([]byte, error) {
	root, err := parse(body, 3)
	if err != nil {
		return nil, err
	}
	data := root.child("sheetData")
	if !root.is("worksheet") || data == nil {
		return nil, ErrUnreadable
	}
	if p := root.child("sheetProtection"); p.holds("sheet", false) {
		if len(want.Formats) > 0 && p.holds("formatCells", true) {
			return nil, refuse("sheet %q is protected and its protection locks the format of cells", want.Name)
		}
		if len(want.Widths) > 0 && p.holds("formatColumns", true) {
			return nil, refuse("sheet %q is protected and its protection locks column widths", want.Name)
		}
	}
	var out []splice
	columns, err := readColumns(root.child("cols"))
	if err != nil {
		return nil, err
	}
	if len(want.Formats) > 0 {
		more, err := formats(root, data, columns, want.Formats, st)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	// A sheet with neither views nor columns takes both right before its cells:
	// the views come first.
	if want.Freeze != nil {
		s, err := freeze(root, data, *want.Freeze, want.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if len(want.Widths) > 0 {
		out = append(out, widths(root, data, columns, want.Widths))
	}
	return spliced(body, out), nil
}

func formats(root, data *element, columns []column, asked []sheetproof.Format, st *styles) ([]splice, error) {
	wishes := map[cellAt]*wish{}
	for _, f := range asked {
		for row := f.Row1; row <= f.Row2; row++ {
			for col := f.Col1; col <= f.Col2; col++ {
				at := cellAt{row, col}
				if wishes[at] == nil {
					wishes[at] = &wish{}
				}
				wishes[at].take(f, col, row)
			}
		}
	}
	cells := make([]cellAt, 0, len(wishes))
	for at := range wishes {
		cells = append(cells, at)
	}
	slices.SortFunc(cells, func(a, b cellAt) int {
		if a.row != b.row {
			return a.row - b.row
		}
		return a.col - b.col
	})
	used := sheetproof.Area{}
	var out []splice
	styleOf := func(e *element) (int, error) {
		v, ok := e.attr("s")
		if !ok {
			return 0, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, ErrUnreadable
		}
		return n, nil
	}
	p := data.prefix()
	// blank is a new cell without a value, or nothing when it would look the same.
	blank := func(at cellAt, row *element) ([]byte, error) {
		old := 0
		if i := slices.IndexFunc(columns, func(c column) bool { return at.col >= c.min && at.col <= c.max }); i >= 0 {
			var err error
			if v, ok := columns[i].attr("style"); ok {
				if old, err = strconv.Atoi(v); err != nil {
					return nil, ErrUnreadable
				}
			}
		}
		if v := row.get("customFormat"); v == "1" || v == "true" {
			var err error
			if old, err = styleOf(row); err != nil {
				return nil, err
			}
		}
		n, err := st.format(old, *wishes[at])
		if err != nil {
			return nil, err
		}
		if used == (sheetproof.Area{}) {
			used = sheetproof.Area{Col1: at.col, Row1: at.row, Col2: at.col, Row2: at.row}
		}
		used = sheetproof.Area{Col1: min(used.Col1, at.col), Row1: min(used.Row1, at.row), Col2: max(used.Col2, at.col), Row2: max(used.Row2, at.row)}
		return []byte(`<` + p + `c r="` + at.String() + `" s="` + strconv.Itoa(n) + `"/>`), nil
	}
	i := 0
	var fresh bytes.Buffer // rows the file does not have
	hidden := false
	if f := root.child("sheetFormatPr"); f != nil {
		v := strings.TrimSpace(f.get("zeroHeight"))
		hidden = v != "" && v != "0" && v != "false"
	}
	missing := func(before int) error {
		for i < len(cells) && cells[i].row < before {
			row := cells[i].row
			if hidden {
				return refuse("a sheet hides every row it does not list, and row %d would show", row)
			}
			fresh.WriteString(`<` + p + `row r="` + strconv.Itoa(row) + `">`)
			for ; i < len(cells) && cells[i].row == row; i++ {
				c, err := blank(cells[i], nil)
				if err != nil {
					return err
				}
				fresh.Write(c)
			}
			fresh.WriteString(`</` + p + `row>`)
		}
		return nil
	}
	last := 0
	for _, row := range data.kids {
		n, err := strconv.Atoi(row.get("r"))
		if err != nil || !row.is("row") || n <= last {
			return nil, refuse("its rows are written without their numbers")
		}
		last = n
		if err := missing(n); err != nil {
			return nil, err
		}
		if fresh.Len() > 0 {
			out = append(out, splice{row.start, row.start, bytes.Clone(fresh.Bytes())})
			fresh.Reset()
		}
		if i == len(cells) {
			break
		}
		if cells[i].row != n {
			continue
		}
		var added bytes.Buffer
		wider, lastCol := false, 0
		gap := func(before int, at int64) error {
			added.Reset()
			for ; i < len(cells) && cells[i].row == n && cells[i].col < before; i++ {
				c, err := blank(cells[i], row)
				if err != nil {
					return err
				}
				added.Write(c)
			}
			if added.Len() > 0 {
				wider = true
				if !row.selfClosed() {
					out = append(out, splice{at, at, bytes.Clone(added.Bytes())})
				}
			}
			return nil
		}
		for _, c := range row.kids {
			at, ok := sheetproof.ParseArea(c.get("r"))
			if !ok || !c.is("c") || at.Row1 != n || at.Col1 <= lastCol {
				return nil, refuse("its cells are written without their addresses")
			}
			lastCol = at.Col1
			if err := gap(at.Col1, c.start); err != nil {
				return nil, err
			}
			if i < len(cells) && cells[i] == (cellAt{n, at.Col1}) {
				old, err := styleOf(c)
				if err != nil {
					return nil, err
				}
				now, err := st.format(old, *wishes[cells[i]])
				if err != nil {
					return nil, err
				}
				open := c.with([2]string{"s", strconv.Itoa(now)})
				out = append(out, splice{c.start, c.start + int64(len(c.open())), open})
				i++
			}
		}
		if err := gap(math.MaxInt, row.closing); err != nil {
			return nil, err
		}
		if wider {
			// spans says which columns the row has; it may be left out.
			open := row.with([2]string{"spans", dropped})
			if row.selfClosed() {
				open = slices.Concat(open, []byte(">"), added.Bytes(), []byte("</"+row.tag()+">"))
				out = append(out, splice{row.start, row.end, open})
			} else {
				out = append(out, splice{row.start, row.start + int64(len(row.open())), open})
			}
		}
	}
	if err := missing(math.MaxInt); err != nil {
		return nil, err
	}
	if fresh.Len() > 0 {
		if data.selfClosed() {
			out = append(out, splice{data.start, data.end, slices.Concat(data.open(), []byte(">"), fresh.Bytes(), []byte("</"+data.tag()+">"))})
		} else {
			out = append(out, splice{data.closing, data.closing, bytes.Clone(fresh.Bytes())})
		}
	}
	if d := root.child("dimension"); d != nil && used != (sheetproof.Area{}) {
		if a, ok := sheetproof.ParseArea(d.get("ref")); ok {
			all := sheetproof.Area{Col1: min(a.Col1, used.Col1), Row1: min(a.Row1, used.Row1), Col2: max(a.Col2, used.Col2), Row2: max(a.Row2, used.Row2)}
			if all != a {
				out = append(out, splice{d.start, d.start + int64(len(d.open())), d.with([2]string{"ref", all.String()})})
			}
		}
	}
	return out, nil
}

// column is a run of columns: an element of the file, or a new one.
type column struct {
	*element
	min, max int
	width    string // the new width, "" for the one it has
}

func readColumns(cols *element) ([]column, error) {
	if cols == nil {
		return nil, nil
	}
	var out []column
	last := 0
	for _, k := range cols.kids {
		from, err1 := strconv.Atoi(k.get("min"))
		to, err2 := strconv.Atoi(k.get("max"))
		if err1 != nil || err2 != nil || from <= last || to < from || !k.is("col") {
			return nil, ErrUnreadable
		}
		last = to
		out = append(out, column{k, from, to, ""})
	}
	return out, nil
}

// widths splits the runs of columns where a width begins or ends.
func widths(root, data *element, columns []column, asked []sheetproof.Width) splice {
	for _, w := range asked {
		// Seven pixels to a character and five beside it, as Excel stores it.
		width := strconv.FormatFloat(math.Floor((w.Chars*7+5)/7*256)/256, 'f', -1, 64)
		var next []column
		at := w.First // the first column of w not yet written
		for _, c := range columns {
			if c.max < w.First || c.min > w.Last {
				if c.min > w.Last && at <= w.Last {
					next = append(next, column{nil, at, w.Last, width})
					at = w.Last + 1
				}
				next = append(next, c)
				continue
			}
			if c.min < w.First {
				next = append(next, column{c.element, c.min, w.First - 1, c.width})
			}
			from, to := max(c.min, w.First), min(c.max, w.Last)
			if at < from {
				next = append(next, column{nil, at, from - 1, width})
			}
			next = append(next, column{c.element, from, to, width})
			at = to + 1
			if c.max > w.Last {
				next = append(next, column{c.element, w.Last + 1, c.max, c.width})
			}
		}
		if at <= w.Last {
			next = append(next, column{nil, at, w.Last, width})
		}
		columns = next
	}
	p := data.prefix()
	var out bytes.Buffer
	for _, c := range columns {
		set := [][2]string{{"min", strconv.Itoa(c.min)}, {"max", strconv.Itoa(c.max)}}
		if c.width != "" {
			set = append(set, [2]string{"width", c.width}, [2]string{"customWidth", "1"}, [2]string{"bestFit", dropped})
		}
		if c.element == nil {
			out.WriteString(`<` + p + `col min="` + set[0][1] + `" max="` + set[1][1] + `" width="` + c.width + `" customWidth="1"/>`)
			continue
		}
		out.Write(c.with(set...))
		out.WriteString("/>")
	}
	if cols := root.child("cols"); cols != nil {
		return splice{cols.start, cols.end, slices.Concat(cols.open(), []byte(">"), out.Bytes(), []byte("</"+cols.tag()+">"))}
	}
	return splice{data.start, data.start, slices.Concat([]byte("<"+p+"cols>"), out.Bytes(), []byte("</"+p+"cols>"))}
}

func freeze(root, data *element, f sheetproof.Freeze, sheet string) (splice, error) {
	p := data.prefix()
	pane := ""
	if f != (sheetproof.Freeze{}) {
		first := cellAt{f.Rows + 1, f.Cols + 1}.String()
		split, name := "", "bottomRight"
		if f.Cols > 0 {
			split += ` xSplit="` + strconv.Itoa(f.Cols) + `"`
		} else {
			name = "bottomLeft"
		}
		if f.Rows > 0 {
			split += ` ySplit="` + strconv.Itoa(f.Rows) + `"`
		} else {
			name = "topRight"
		}
		pane = `<` + p + `pane` + split + ` topLeftCell="` + first + `" activePane="` + name + `" state="frozen"/><` + p + `selection pane="` + name + `" activeCell="` + first + `" sqref="` + first + `"/>`
	}
	views := root.child("sheetViews")
	if views == nil {
		at := data
		for _, k := range root.kids { // the views come before these
			if k.is("sheetFormatPr") || k.is("cols") {
				at = k
				break
			}
		}
		if pane == "" {
			return splice{at.start, at.start, nil}, nil
		}
		return splice{at.start, at.start, []byte(`<` + p + `sheetViews><` + p + `sheetView workbookViewId="0">` + pane + `</` + p + `sheetView></` + p + `sheetViews>`)}, nil
	}
	if len(views.kids) != 1 || !views.kids[0].is("sheetView") {
		return splice{}, refuse("sheet %q has several views", sheet)
	}
	view := views.kids[0]
	if pane != "" && view.get("view") == "pageLayout" {
		return splice{}, refuse("sheet %q is shown as pages, where no rows can be kept in view", sheet)
	}
	open := view.open()
	if pane != "" || view.child("pane") != nil && view.get("topLeftCell") == "" {
		// A sheet that was scrolled would keep the rows it showed, not the first ones.
		open = view.with([2]string{"topLeftCell", dropped})
	}
	text := slices.Concat(open, []byte(">"), []byte(pane))
	for _, k := range view.kids {
		if !k.is("pane") && !k.is("selection") {
			text = append(text, k.raw()...)
		}
	}
	return splice{view.start, view.end, append(text, "</"+view.tag()+">"...)}, nil
}
