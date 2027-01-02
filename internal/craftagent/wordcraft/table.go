package wordcraft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

const (
	// maxReadCell / maxReadTable bound the text of one cell and of one table
	// in a read_document answer.
	maxReadCell  = 500
	maxReadTable = 16 << 10
	// maxTableEdits bounds the cells and rows one edit_table call names.
	maxTableEdits = 200
)

type tableRow struct {
	Props struct {
		Header bool `json:"header"`
	} `json:"props"`
	Cells []tableCell `json:"cells"`
}

type tableCell struct {
	Props struct {
		Span   int    `json:"span"`
		VMerge string `json:"vmerge"`
	} `json:"props"`
	Blocks []cellBlock `json:"blocks"`
}

type cellBlock struct {
	block
	Props struct {
		Style string `json:"style"`
		Align string `json:"align"`
	} `json:"props"`
}

func (c tableCell) text() string {
	var out []string
	for _, b := range c.Blocks {
		out = append(out, b.Text)
	}
	return strings.Join(out, "\n")
}

func (c tableCell) mergedDown() bool { return c.Props.VMerge != "" && c.Props.VMerge != "none" }

// fixed says why the text of the cell can't be replaced, or "".
func (c tableCell) fixed() string {
	switch {
	case c.Props.VMerge == "continue":
		return "the cell is the lower part of a merged cell; name the row where the merged cell starts"
	case len(c.Blocks) != 1 || c.Blocks[0].Kind != "para":
		return "the cell holds more than one paragraph; use replace_text"
	case c.Blocks[0].hasObjects() || c.Blocks[0].hasRevisions():
		return "the cell holds a picture, field, comment, note or tracked change; use replace_text"
	case len(c.Blocks[0].Runs) > 1 && (c.Blocks[0].runLens() == nil || c.Blocks[0].runFormats() != nil):
		return "the cell's text has mixed formatting; use replace_text"
	}
	return ""
}

// readTable is a table for read_document: the text of its rows, as many whole
// rows as fit.
type readTable struct {
	Rows          [][]string `json:"rows"`
	RowsTotal     int        `json:"rows_total"`
	HeaderRows    int        `json:"header_rows,omitempty"`
	MergedCells   bool       `json:"merged_cells,omitempty"`
	RowsTruncated bool       `json:"rows_truncated,omitempty"`
}

// The rows past the limit are not looked at: a table can hold most of a
// document.
func (b *block) readTable() *readTable {
	out := &readTable{Rows: [][]string{}, RowsTotal: len(b.Rows)}
	size := 0
	for i, row := range b.Rows {
		cells := make([]string, 0, len(row.Cells))
		for _, c := range row.Cells {
			if c.mergedDown() || c.Props.Span > 1 {
				out.MergedCells = true
			}
			text := cut(c.text(), maxReadCell)
			cells = append(cells, text)
			if size += len(text) + 4; size > maxReadTable {
				out.RowsTruncated = true
				return out
			}
		}
		if row.Props.Header && out.HeaderRows == i {
			out.HeaderRows++
		}
		out.Rows = append(out.Rows, cells)
	}
	return out
}

type tableEdit struct {
	Table *int `json:"table"`
	Cells []struct {
		Row       int     `json:"row"`
		FirstCell *string `json:"first_cell"`
		Column    int     `json:"column"`
		Text      *string `json:"text"`
	} `json:"cells"`
	AddRows []struct {
		After     *int     `json:"after"`
		FirstCell *string  `json:"first_cell"`
		Cells     []string `json:"cells"`
	} `json:"add_rows"`
	DeleteRows []struct {
		Row       int     `json:"row"`
		FirstCell *string `json:"first_cell"`
	} `json:"delete_rows"`
}

// newRow is a row to add: its texts, and the row of the base (from 0) whose
// cells and formatting it takes. above: it goes in above that row.
type newRow struct {
	texts []string
	like  int
	above bool
}

// tableResult is what a call asks of the table, all in the rows of the base.
type tableResult struct {
	at     int
	rows   []tableRow
	texts  map[[2]int]string // row and cell from 0
	added  map[int][]newRow  // after how many base rows
	remove map[int]bool      // rows from 0
}

// tableEditOf reads and checks a call against the base. verifyTable reads the
// same call again, so what is planned and what is checked can't differ.
func tableEditOf(m *model, raw json.RawMessage) (tableResult, error) {
	var p tableEdit
	out := tableResult{texts: map[[2]int]string{}, added: map[int][]newRow{}, remove: map[int]bool{}}
	if err := decodeParams(raw, &p); err != nil {
		return out, err
	}
	if p.Table == nil || len(p.Cells)+len(p.AddRows)+len(p.DeleteRows) == 0 {
		return out, invalid("table and at least one of cells, add_rows and delete_rows are required")
	}
	if len(p.Cells)+len(p.AddRows)+len(p.DeleteRows) > maxTableEdits {
		return out, invalid("one call takes at most " + strconv.Itoa(maxTableEdits) + " cells and rows")
	}
	if *p.Table < 0 || *p.Table >= len(m.body) || m.body[*p.Table].Kind != "table" {
		return out, invalid("block " + strconv.Itoa(*p.Table) + " is not a table; read_document lists each table's index")
	}
	out.at, out.rows = *p.Table, m.body[*p.Table].Rows
	n := len(out.rows)
	row := func(r int, firstCell *string) error {
		if r < 1 || r > n {
			return invalid(fmt.Sprintf("no row %d; the table has %d rows, counted from 1 with the header", r, n))
		}
		if firstCell == nil {
			return invalid(fmt.Sprintf("first_cell is required with row %d: the text of the row's first cell as you read it", r))
		}
		if text := out.rows[r-1].lead(); !readAs(*firstCell, text, maxReadCell) {
			return notAsRead(fmt.Sprintf("the first cell of row %d", r), cut(text, maxReadCell))
		}
		return nil
	}
	named := map[[2]int]bool{} // also those that hold the text already
	for _, c := range p.Cells {
		if err := row(c.Row, c.FirstCell); err != nil {
			return out, err
		}
		cells := out.rows[c.Row-1].Cells
		if c.Column < 1 || c.Column > len(cells) {
			return out, invalid(fmt.Sprintf("row %d has no cell %d; it has %d", c.Row, c.Column, len(cells)))
		}
		if c.Text == nil || !textOK(*c.Text, true) {
			return out, invalid("a cell's text is a single line")
		}
		key := [2]int{c.Row - 1, c.Column - 1}
		if named[key] {
			return out, invalid(fmt.Sprintf("row %d, column %d is named twice", c.Row, c.Column))
		}
		named[key] = true
		if cells[c.Column-1].text() == *c.Text {
			continue
		}
		if why := cells[c.Column-1].fixed(); why != "" {
			return out, craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": fmt.Sprintf("row %d, column %d: %s", c.Row, c.Column, why)})
		}
		out.texts[key] = *c.Text
	}
	if len(p.AddRows)+len(p.DeleteRows) == 0 {
		return out, nil
	}
	for _, r := range out.rows {
		if slices.ContainsFunc(r.Cells, tableCell.mergedDown) {
			return out, craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": "the table has cells merged across rows; an agent can change its texts, not add or delete its rows"})
		}
	}
	for _, d := range p.DeleteRows {
		r := d.Row
		if err := row(r, d.FirstCell); err != nil {
			return out, err
		}
		for _, c := range out.rows[r-1].Cells {
			for _, b := range c.Blocks {
				if b.Kind != "para" || b.hasObjects() || b.hasRevisions() {
					return out, craftagent.Refuse(craftagent.ReasonNotSavable, map[string]string{"problem": fmt.Sprintf("row %d holds a picture, field, comment, note, tracked change or table that deleting it would remove", r)})
				}
			}
		}
		for key := range named {
			if key[0] == r-1 {
				return out, invalid(fmt.Sprintf("row %d is both changed and deleted", r))
			}
		}
		out.remove[r-1] = true
	}
	if len(out.remove) == n {
		return out, invalid("a table keeps at least one of its rows")
	}
	if n-len(out.remove)+len(p.AddRows) > max(n, maxTableRows) {
		return out, invalid("a table takes at most " + strconv.Itoa(maxTableRows) + " rows")
	}
	for _, a := range p.AddRows {
		if a.After == nil || *a.After < 0 || *a.After > n {
			return out, invalid(fmt.Sprintf("after is a row from 1 to %d, or 0 for above the first", n))
		}
		if err := row(max(*a.After, 1), a.FirstCell); err != nil {
			return out, err
		}
		if *a.After < n && out.rows[*a.After].Props.Header {
			return out, invalid(fmt.Sprintf("row %d repeats as the table's header; add rows below it", *a.After+1))
		}
		// A row looks like the one above it; below the header, like the next.
		r := newRow{texts: a.Cells, like: *a.After - 1}
		if *a.After == 0 || *a.After < n && out.rows[*a.After-1].Props.Header {
			r.like, r.above = *a.After, true
		}
		if width := len(out.rows[r.like].Cells); len(a.Cells) == 0 || len(a.Cells) > width {
			return out, invalid(fmt.Sprintf("a row added after row %d takes 1 to %d cells", *a.After, width))
		}
		for _, text := range a.Cells {
			if !textOK(text, true) {
				return out, invalid("a cell's text is a single line")
			}
		}
		out.added[*a.After] = append(out.added[*a.After], r)
	}
	return out, nil
}

func planTableEdit(m *model, raw json.RawMessage) (plan, error) {
	t, err := tableEditOf(m, raw)
	if err != nil {
		return plan{}, err
	}
	at := func(row, cell, off int) map[string]any {
		return map[string]any{"story": "body", "path": []int{t.at, row, cell, 0}, "off": off}
	}
	var p plan
	add := func(name string, params map[string]any) { p.commands = append(p.commands, cmd(name, params)) }
	for _, key := range slices.SortedFunc(maps.Keys(t.texts), func(a, b [2]int) int { return slices.Compare(a[:], b[:]) }) {
		row, cell := key[0], key[1]
		if old := t.rows[row].Cells[cell].text(); old == "" {
			add("caret.set", map[string]any{"pos": at(row, cell, 0)})
		} else {
			add("select.range", map[string]any{"anchor": at(row, cell, 0), "focus": at(row, cell, len(old))})
		}
		if t.texts[key] == "" {
			add("text.delete", map[string]any{})
		} else {
			add("text.insert", map[string]any{"text": t.texts[key]})
		}
	}
	// From the last row up, so the numbers of the rows above stay as read.
	for n := len(t.rows); n >= 0; n-- {
		for _, r := range slices.Backward(t.added[n]) {
			if r.above {
				add("caret.set", map[string]any{"pos": at(n, 0, 0)})
				add("table.insertRowAbove", map[string]any{})
			} else {
				add("caret.set", map[string]any{"pos": at(n-1, 0, 0)})
				add("table.insertRowBelow", map[string]any{})
			}
			for i, c := range t.rows[r.like].Cells {
				look := cellLook(c)
				text := ""
				if i < len(r.texts) {
					text = r.texts[i]
				}
				if look.Style == "" && look.Align == "" && text == "" {
					continue
				}
				add("caret.set", map[string]any{"pos": at(n, i, 0)})
				if look.Style != "" {
					add("para.style", map[string]any{"style": look.Style})
				}
				if look.Align != "" {
					add("para.align", map[string]any{"value": look.Align})
				}
				if text != "" {
					add("text.insert", map[string]any{"text": text})
				}
			}
		}
		if n > 0 && t.remove[n-1] {
			add("caret.set", map[string]any{"pos": at(n-1, 0, 0)})
			add("table.deleteRow", map[string]any{})
		}
	}
	if len(p.commands) == 0 {
		return plan{}, nil
	}
	added := 0
	for _, rows := range t.added {
		added += len(rows)
	}
	for _, c := range []craftagent.Change{{Kind: "table_cells", Count: len(t.texts)}, {Kind: "table_rows_added", Count: added}, {Kind: "table_rows_deleted", Count: len(t.remove)}} {
		if c.Count > 0 {
			c.Target = target(t.at)
			p.changes = append(p.changes, c)
		}
	}
	return p, nil
}

// cellLook is the paragraph style and alignment a new cell takes from c.
func cellLook(c tableCell) (look struct{ Style, Align string }) {
	if len(c.Blocks) > 0 && c.Blocks[0].Kind == "para" {
		look.Style, look.Align = c.Blocks[0].Props.Style, c.Blocks[0].Props.Align
	}
	return look
}

// verifyTable is the further rule of edit_table: the table is the base's with
// exactly the texts, new rows and deleted rows the call asks for. Every other
// row and cell is as it was, and so is the look of the cells changed.
func verifyTable(params json.RawMessage, base, candidate []byte) error {
	a, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	b, err := parseModel(candidate)
	if err != nil {
		return lostFidelity("result unreadable")
	}
	want, err := tableEditOf(a, params)
	if err != nil {
		return err
	}
	var ab, bb []map[string]any
	for _, x := range []struct {
		raw json.RawMessage
		to  *[]map[string]any
	}{{a.top["body"], &ab}, {b.top["body"], &bb}} {
		d := json.NewDecoder(bytes.NewReader(x.raw))
		d.UseNumber()
		if d.Decode(x.to) != nil {
			return lostFidelity("body unreadable")
		}
	}
	if len(ab) != len(bb) || b.body[want.at].Kind != "table" {
		return lostFidelity("the number of blocks changed")
	}
	before, _ := ab[want.at]["rows"].([]any)
	after, _ := bb[want.at]["rows"].([]any)
	ab[want.at]["rows"], bb[want.at]["rows"] = nil, nil
	if !reflect.DeepEqual(ab, bb) {
		return lostFidelity("more than the rows of the named table changed")
	}
	rows := b.body[want.at].Rows
	next := 0
	take := func() (map[string]any, tableRow, error) {
		if next >= len(after) || next >= len(rows) {
			return nil, tableRow{}, lostFidelity("the table has fewer rows than asked for")
		}
		next++
		row, _ := after[next-1].(map[string]any)
		return row, rows[next-1], nil
	}
	for n := 0; n <= len(before); n++ {
		if n > 0 && !want.remove[n-1] {
			got, row, err := take()
			if err != nil {
				return err
			}
			old, _ := before[n-1].(map[string]any)
			if err := sameRow(old, got, want.rows[n-1], row, n-1, want.texts); err != nil {
				return err
			}
		}
		for _, r := range want.added[n] {
			got, row, err := take()
			if err != nil {
				return err
			}
			like, _ := before[r.like].(map[string]any)
			if err := addedRow(like, got, want.rows[r.like], row, r.texts); err != nil {
				return err
			}
		}
	}
	if next != len(after) {
		return lostFidelity("the table has more rows than asked for")
	}
	return nil
}

func rawCell(row map[string]any, i int) map[string]any {
	cells, _ := row["cells"].([]any)
	if i >= len(cells) {
		return nil
	}
	cell, _ := cells[i].(map[string]any)
	return cell
}

// without is m less keys.
func without(m map[string]any, keys ...string) map[string]any {
	out := maps.Clone(m)
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// onlyPara is the paragraph of a cell that holds one paragraph and nothing
// else: no second block, no table and no object in it.
func onlyPara(cell map[string]any) (map[string]any, bool) {
	blocks, _ := cell["blocks"].([]any)
	if len(blocks) != 1 {
		return nil, false
	}
	p, _ := blocks[0].(map[string]any)
	if objects, _ := p["objects"].([]any); p["kind"] != "para" || len(objects) != 0 {
		return nil, false
	}
	return p, true
}

// markOf is the formatting of the paragraph's mark, which is that of the text
// typed into an empty one.
func markOf(p map[string]any) map[string]any {
	mark, _ := p["mark"].(map[string]any)
	if mark == nil {
		mark = map[string]any{}
	}
	return mark
}

// looks are the formats of the text of a paragraph, or its mark's when it is
// empty. ok is false when its runs do not add up to its text.
func (b *block) looks(p map[string]any) (looks []map[string]any, ok bool) {
	if b.Text == "" {
		return []map[string]any{markOf(p)}, len(b.Runs) == 0
	}
	looks, ok = b.formatSequence()
	if len(looks) == 0 {
		looks = []map[string]any{{}}
	}
	return looks, ok
}

func oneOf(look map[string]any, of []map[string]any) bool {
	return slices.ContainsFunc(of, func(x map[string]any) bool { return reflect.DeepEqual(x, look) })
}

func sameRow(old, got map[string]any, a, b tableRow, r int, texts map[[2]int]string) error {
	if !reflect.DeepEqual(without(old, "cells"), without(got, "cells")) || len(a.Cells) != len(b.Cells) {
		return lostFidelity(fmt.Sprintf("row %d changed", r+1))
	}
	for i := range a.Cells {
		was, is := rawCell(old, i), rawCell(got, i)
		text, changed := texts[[2]int{r, i}]
		if !changed {
			if !reflect.DeepEqual(was, is) {
				return lostFidelity(fmt.Sprintf("row %d, column %d changed", r+1, i+1))
			}
			continue
		}
		where := fmt.Sprintf("row %d, column %d ", r+1, i+1)
		wasPara, ok := onlyPara(was)
		isPara, still := onlyPara(is)
		if !ok || !still || b.Cells[i].text() != text {
			return lostFidelity(where + "does not hold the text asked for alone")
		}
		if !reflect.DeepEqual(without(was, "blocks"), without(is, "blocks")) || !reflect.DeepEqual(without(wasPara, "text", "runs", "mark"), without(isPara, "text", "runs", "mark")) {
			return lostFidelity(where + "lost its formatting")
		}
		x, okX := a.Cells[i].Blocks[0].looks(wasPara)
		y, okY := b.Cells[i].Blocks[0].looks(isPara)
		if !okX || !okY || len(y) != 1 || !oneOf(y[0], x) {
			return lostFidelity(where + "lost its text formatting")
		}
		// Replacing all of a text leaves its format in the paragraph's mark too.
		if mark := markOf(isPara); !reflect.DeepEqual(mark, markOf(wasPara)) && !oneOf(mark, x) {
			return lostFidelity(where + "has another paragraph mark")
		}
	}
	return nil
}

// addedRow: a new row has the cells of the row it is like, each with one
// paragraph that holds the text asked for and no formatting the other's
// does not have.
func addedRow(like, got map[string]any, a, b tableRow, texts []string) error {
	if b.Props.Header || len(a.Cells) != len(b.Cells) {
		return lostFidelity("an added row does not have the cells asked for")
	}
	for i := range b.Cells {
		text := ""
		if i < len(texts) {
			text = texts[i]
		}
		wrong := lostFidelity(fmt.Sprintf("column %d of an added row is not as asked for", i+1))
		is := rawCell(got, i)
		p, ok := onlyPara(is)
		if !ok || b.Cells[i].text() != text || !reflect.DeepEqual(without(rawCell(like, i), "blocks"), without(is, "blocks")) || cellLook(a.Cells[i]) != cellLook(b.Cells[i]) ||
			len(without(p, "kind", "text", "runs", "mark", "props", "objects")) != 0 {
			return wrong
		}
		props := map[string]any{}
		looks := []map[string]any{{}}
		blocks, _ := rawCell(like, i)["blocks"].([]any)
		for j, x := range blocks {
			from, _ := x.(map[string]any)
			if j == 0 && from["kind"] == "para" {
				props, _ = from["props"].(map[string]any)
			}
			looks = append(looks, markOf(from))
			if formats, ok := a.Cells[i].Blocks[j].formatSequence(); ok {
				looks = append(looks, formats...)
			}
		}
		own, _ := p["props"].(map[string]any)
		for k, v := range own {
			if !reflect.DeepEqual(v, props[k]) {
				return wrong
			}
		}
		now, ok := b.Cells[i].Blocks[0].looks(p)
		if !ok || len(now) != 1 || !oneOf(now[0], looks) || !oneOf(markOf(p), looks) {
			return wrong
		}
	}
	return nil
}
