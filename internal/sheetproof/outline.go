package sheetproof

import (
	"context"
	"strconv"
	"strings"
)

// Outline is what a workbook holds, read from its file.
type Outline struct {
	Sheets []SheetOutline
	// Active is the index of the sheet the workbook opens on.
	Active int
	// Fixed says what keeps its sheets from being renamed, moved or deleted, or "".
	Fixed string
	// Locked: a protection keeps the list of sheets as it is.
	Locked bool
}

// SheetOutline is one sheet. Used is the area that holds values, zero for none.
type SheetOutline struct {
	Name    string
	Hidden  bool
	Used    Area
	Merged  []Area
	Tables  bool
	Objects []Object
	// Locks is what the protection of the sheet forbids a person.
	Locks Locks
	Rules Rules
	cells map[ref]*cell
	// plain: a cell that is not written has no format of its own, nor has its
	// row or column; zero is the number of that format.
	plain func(ref) bool
	zero  int
	book  *book
	sheet *sheet
}

// Locks of a protected sheet. The zero value is a sheet without protection.
type Locks struct {
	// On: the sheet is protected. Cells can't be merged then, whatever else is allowed.
	On                        bool
	Formats, Columns, Objects bool
	// open: the cell itself is not locked.
	open func(ref) bool
}

// Cell: the cell may not be written.
func (l Locks) Cell(col, row int) bool { return l.On && (l.open == nil || !l.open(ref{col, row})) }

// Off: an attribute of a protection says no. Any other value it is given is yes
// or unknown, and the unknown never opens a lock.
func Off(v string) bool { return v == "0" || v == "false" }

// Known: an attribute of a protection says yes or no. The engine takes a sheet
// or a workbook whose attribute says something else for one without protection.
func Known(v string) bool { return Off(v) || v == "1" || v == "true" || v == "on" }

// Holds: an attribute of a protection is on, given its value, whether the file
// says it at all, and what leaving it out means. All that write a workbook ask here.
func Holds(v string, said, missing bool) bool { return !said && missing || said && !Off(v) }

func on(n *node, name string) bool {
	v, said := n.attr(name)
	return Holds(v, said, false)
}

// unlocked: a protected sheet lets a person write cells of this format. Only the
// format's own word opens a cell, as in the engine and in Excel. Where the
// format says that its protection doesn't apply, readers differ, so its named
// style has to open the cell too.
func unlocked(xf, style *node) bool {
	own := func(n *node) bool {
		v, said := n.child("protection").attr("locked")
		return said && Off(v)
	}
	if !own(xf) || applied(xf, "applyProtection") {
		return own(xf)
	}
	return style != nil && own(style) && applied(style, "applyProtection")
}

// locks reads the protection of a sheet. An attribute left out locks formats and
// columns, but not objects (ECMA-376 part 1, 18.3.1.85).
func (b *book) locks(s *sheet) Locks {
	for _, n := range s.rest["sheetProtection"] {
		if !on(n, "sheet") {
			continue
		}
		forbids := func(name string, missing bool) bool {
			v, said := n.attr(name)
			return Holds(v, said, missing)
		}
		return Locks{On: true, Formats: forbids("formatCells", true), Columns: forbids("formatColumns", true), Objects: forbids("objects", false), open: func(r ref) bool {
			if c := s.cells[r]; c != nil {
				return b.open[c.format]
			}
			if x := s.rows[r.row]; x != nil && x.styled {
				return b.open[x.format]
			}
			for _, c := range s.cols {
				if r.col >= c.min && r.col <= c.max && c.format >= 0 {
					return b.open[c.format]
				}
			}
			return b.open[b.xfs[0]]
		}}
	}
	return Locks{}
}

// Object is one drawing object of a sheet, in the order Chart.Index counts.
type Object struct {
	Chart bool
	Title string
}

// Read reads the outline of a workbook. It refuses what Compare can't read.
func Read(ctx context.Context, file []byte) (Outline, error) {
	b, err := readBook(ctx, file)
	if err != nil {
		return Outline{}, err
	}
	return b.outline(), nil
}

func (b *book) outline() Outline {
	out := Outline{Fixed: b.odd(), Locked: on(b.main.doc.child("workbookProtection"), "lockStructure")}
	for _, v := range b.main.doc.child("bookViews").list() {
		out.Active, _ = strconv.Atoi(v.get("activeTab"))
		break
	}
	if out.Active < 0 || out.Active >= len(b.sheets) {
		out.Active = 0
	}
	for _, s := range b.sheets {
		zero, rows, cols := b.xfs[0], s.rows, s.cols
		o := SheetOutline{Name: s.name, Hidden: s.state != "", Locks: b.locks(s), cells: s.cells, zero: zero, book: b, sheet: s, plain: func(r ref) bool {
			if x := rows[r.row]; x != nil && x.styled && x.format != zero {
				return false
			}
			for _, c := range cols {
				if r.col >= c.min && r.col <= c.max && c.format >= 0 && c.format != zero {
					return false
				}
			}
			return true
		}}
		for r, c := range s.cells {
			if c.value == "" && c.formula == nil {
				continue
			}
			if o.Used == (Area{}) {
				o.Used = Area{r.col, r.row, r.col, r.row}
			}
			o.Used = Area{min(o.Used.Col1, r.col), min(o.Used.Row1, r.row), max(o.Used.Col2, r.col), max(o.Used.Row2, r.row)}
		}
		for _, n := range s.rest["mergeCells"] {
			for _, k := range n.kids {
				if a, ok := ParseArea(k.get("ref")); ok {
					o.Merged = append(o.Merged, a)
				}
			}
		}
		_, _, o.Tables, _ = b.guarded(s)
		o.Rules = b.rulesOf(s)
		p, objects, _ := b.drawing(s)
		for _, n := range objects {
			x := Object{}
			if chart := b.chartOf(p, n); chart != nil {
				x.Chart = true
				var runs []*node
				if title := chartChild(chart.doc, "title"); title != nil {
					title.find(nsDrawing, "t", &runs)
				}
				for _, t := range runs {
					x.Title += t.text
				}
			}
			o.Objects = append(o.Objects, x)
		}
		out.Sheets = append(out.Sheets, o)
	}
	return out
}

// Shows is the text or the number of a cell, as it is stored.
func (s SheetOutline) Shows(col, row int) string {
	c := s.cells[ref{col, row}]
	if c == nil {
		return ""
	}
	return c.shows()
}

// Holds: the cell holds a value or a formula.
func (s SheetOutline) Holds(col, row int) bool {
	c := s.cells[ref{col, row}]
	return c != nil && (c.value != "" || c.formula != nil)
}

// Formula: the cell holds a formula.
func (s SheetOutline) Formula(col, row int) bool {
	c := s.cells[ref{col, row}]
	return c != nil && c.formula != nil
}

// Plain: the cell is empty and nothing gives it a format.
func (s SheetOutline) Plain(col, row int) bool {
	c := s.cells[ref{col, row}]
	return !s.Holds(col, row) && (c == nil || c.format == s.zero) && (s.plain == nil || s.plain(ref{col, row}))
}

// Format numbers the format of a written cell: the same number, the same format.
func (s SheetOutline) Format(col, row int) int {
	if c := s.cells[ref{col, row}]; c != nil {
		return c.format
	}
	return s.zero
}

// Bare: the cell has the format a new workbook's cells have.
func (s SheetOutline) Bare(col, row int) bool { return s.Format(col, row) == s.zero }

// Number: the cell holds a number, a date or yes or no, not a text.
func (s SheetOutline) Number(col, row int) bool {
	c := s.cells[ref{col, row}]
	return c != nil && (strings.HasPrefix(c.value, "n:") || strings.HasPrefix(c.value, "b:"))
}

func (a Area) String() string {
	from := ColumnName(a.Col1) + strconv.Itoa(a.Row1)
	if a.Col1 == a.Col2 && a.Row1 == a.Row2 {
		return from
	}
	return from + ":" + ColumnName(a.Col2) + strconv.Itoa(a.Row2)
}

// Quoted is an address on a sheet as a formula writes it.
func Quoted(sheet, address string) string {
	return "'" + strings.ReplaceAll(sheet, "'", "''") + "'!" + address
}

// SheetNames are the sheets a formula names; ok is false when it can't be read.
func SheetNames(formula string) (names []string, ok bool) {
	_, ok = sheetRefs(formula, func(name string) string {
		names = append(names, name)
		return name
	})
	return names, ok
}
