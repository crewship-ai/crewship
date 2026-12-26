package sheetpatch

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// sortOrders are the rows each sort of the change puts one under another, by the
// place of its sheet.
func sortOrders(ctx context.Context, file []byte, change sheetproof.Change) (map[int][]int, error) {
	out := map[int][]int{}
	var book sheetproof.Outline
	for i, s := range change.Sheets {
		if s.Sort == nil {
			continue
		}
		var err error
		if book.Sheets == nil {
			if book, err = sheetproof.Read(ctx, file); err != nil {
				return nil, err
			}
		}
		if i >= len(book.Sheets) {
			return nil, ErrUnreadable
		}
		if out[i], err = book.Sheets[i].SortOrder(*s.Sort); err != nil {
			return nil, refuse("%s", err)
		}
		if chart, _ := book.Sheets[i].SortTouches(*s.Sort); chart {
			return nil, refuse("a chart shows the rows of %s and keeps a copy of them in their old order; in a workbook from another program such a list can't be sorted yet", s.Sort.Area)
		}
	}
	return out, nil
}

// patchOrder is a worksheet with the rows of the sort in this order. The cells of
// the list move as they are written, with their values and formats; only their
// addresses are new. What stands beside the list stays.
func patchOrder(body []byte, q sheetproof.Sort, order []int) ([]byte, error) {
	root, err := parse(body, 4)
	if err != nil {
		return nil, err
	}
	data := root.child("sheetData")
	if !root.is("worksheet") || data == nil {
		return nil, ErrUnreadable
	}
	a := q.Area
	if q.Header {
		a.Row1++
	}
	for _, k := range root.kids {
		if !k.is("conditionalFormatting") {
			continue
		}
		for _, text := range strings.Fields(k.get("sqref")) {
			if at, ok := sheetproof.ParseArea(text); !ok || at.Row1 <= a.Row2 && a.Row1 <= at.Row2 && at.Col1 <= a.Col2 && a.Col1 <= at.Col2 {
				return nil, refuse("%s has a conditional format; in a workbook from another program only a list without one can be sorted", text)
			}
		}
	}
	rows := map[int]*element{}
	inside := map[int][]*element{} // the cells of the list, by their row
	last := 0
	for _, row := range data.kids {
		n, err := strconv.Atoi(row.get("r"))
		if err != nil || !row.is("row") || n <= last {
			return nil, refuse("its rows are written without their numbers")
		}
		last = n
		if n < a.Row1 || n > a.Row2 {
			continue
		}
		rows[n] = row
		col := 0
		for _, c := range row.kids {
			at, ok := sheetproof.ParseArea(c.get("r"))
			if !ok || !c.is("c") || at.Row1 != n || at.Col1 <= col {
				return nil, refuse("its cells are written without their addresses")
			}
			col = at.Col1
			if col < a.Col1 || col > a.Col2 {
				continue
			}
			if c.child("f") != nil {
				return nil, refuse("%s holds a formula; in a workbook from another program only a list without formulas can be sorted", c.get("r"))
			}
			inside[n] = append(inside[n], c)
		}
	}
	p := data.prefix()
	var out []splice
	var fresh bytes.Buffer // rows the file does not have, before the next one it has
	flush := func(at int64) {
		if fresh.Len() > 0 {
			out = append(out, splice{at, at, bytes.Clone(fresh.Bytes())})
			fresh.Reset()
		}
	}
	for i, from := range order {
		to := a.Row1 + i
		row := rows[to]
		if row != nil {
			flush(row.start)
		}
		if from == to {
			continue
		}
		var cells []byte
		for _, c := range inside[from] {
			at, _ := sheetproof.ParseArea(c.get("r"))
			cells = append(cells, c.with([2]string{"r", cellAt{to, at.Col1}.String()})...)
			if c.selfClosed() {
				cells = append(cells, "/>"...)
			} else {
				cells = append(append(cells, '>'), c.body[c.inner:c.end]...)
			}
		}
		if row == nil {
			if len(cells) == 0 {
				continue
			}
			if v := strings.TrimSpace(root.child("sheetFormatPr").get("zeroHeight")); v != "" && v != "0" && v != "false" {
				return nil, refuse("a sheet hides every row it does not list, and row %d would show", to)
			}
			fresh.WriteString(`<` + p + `row r="` + strconv.Itoa(to) + `">`)
			fresh.Write(cells)
			fresh.WriteString(`</` + p + `row>`)
			continue
		}
		// spans says which columns the row has; it may be left out.
		open := row.with([2]string{"spans", dropped})
		if row.selfClosed() {
			if len(cells) > 0 {
				out = append(out, splice{row.start, row.end, slices.Concat(open, []byte(">"), cells, []byte("</"+row.tag()+">"))})
			}
			continue
		}
		out = append(out, splice{row.start, row.start + int64(len(row.open())), open})
		at := row.closing // where the cells of the list go when the row has none
		for _, c := range row.kids {
			if x, _ := sheetproof.ParseArea(c.get("r")); x.Col1 > a.Col2 {
				at = c.start
				break
			}
		}
		if old := inside[to]; len(old) > 0 {
			out = append(out, splice{old[0].start, old[len(old)-1].end, cells})
		} else {
			out = append(out, splice{at, at, cells})
		}
	}
	at := data.closing
	for _, row := range data.kids {
		if n, _ := strconv.Atoi(row.get("r")); n > a.Row2 {
			at = row.start
			break
		}
	}
	flush(at)
	return spliced(body, out), nil
}
