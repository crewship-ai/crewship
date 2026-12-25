package sheetresults

import (
	"context"
	"io"
	"strconv"
	"strings"
)

// Depending finds the cells shown to depend on a call of a function named picks:
// their formula calls it, itself or in a defined name, or it names a cell that
// does, over any number of steps. It is the opposite of Reached, which counts a
// formula it can't follow: here such a formula depends on nothing but what it
// calls itself, and where the work is too much the rest is left out. So a cell
// that is not one of them may still depend on the function; one that is, does by
// its text.
func Depending(ctx context.Context, file []byte, named func(name string) bool) (func(sheet, ref string) bool, error) {
	return depending(ctx, file, named, nil, nil, false)
}

// Column is one column of a table, without its heading and its total.
type Column struct {
	Table, Name              string
	Sheet                    string
	Left, Top, Right, Bottom int
}

// readsAll are functions that read every cell of the areas they are given.
var readsAll = nameSet(`SUM SUMIF SUMIFS SUMPRODUCT SUMSQ PRODUCT AVERAGE AVERAGEA AVERAGEIF AVERAGEIFS COUNT COUNTA
	COUNTIF COUNTIFS COUNTBLANK MIN MINA MINIFS MAX MAXA MAXIFS MEDIAN STDEV STDEV.S STDEV.P VAR VAR.S VAR.P`)

// readsEach are functions that read all of their arguments and choose none.
var readsEach = nameSet(`ABS INT ROUND ROUNDUP ROUNDDOWN TRUNC SIGN SQRT POWER MOD ISEVEN ISODD ISBLANK ISNUMBER ISTEXT N VALUE
	LEN TRIM UPPER LOWER EXACT DATE YEAR MONTH DAY WEEKDAY`)

func nameSet(names string) map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Fields(names) {
		set[name] = true
	}
	return set
}

// Naming finds the cells shown to read one of these cells: their formula names it
// as a single cell, or in an area given to a function that reads all of it, or it
// names a cell that does so, over any number of steps. Defined names and columns
// of tables count too. It says no to a formula with any function that may choose
// what it reads, such as INDEX, VLOOKUP or IF, to one that can't be followed, and
// where the work is too much.
func Naming(ctx context.Context, file []byte, cells []Cell, columns []Column) (func(sheet, ref string) bool, error) {
	return depending(ctx, file, func(string) bool { return false }, cells, columns, true)
}

func depending(ctx context.Context, file []byte, named func(name string) bool, seeds []Cell, columns []Column, whole bool) (func(sheet, ref string) bool, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, err
	}
	sheets := make(map[string]int, len(book.sheets))
	for i, sheet := range book.sheets {
		sheets[strings.ToLower(sheet.name)] = i
	}
	var nodes []formulaNode
	var names []map[string]string
	// picked also says no to a name the sheet can use that is called like a
	// function, which is then not the function.
	picked := func(sheet int, calls []string) bool {
		for _, name := range calls {
			if _, known := names[sheet][strings.ToLower(name)]; named(name) && !known {
				return true
			}
		}
		return false
	}
	var pending []cellKey
	found := map[cellKey]bool{}
	add := func(sheet int, a area) {
		if (a.right-a.left+1)*(a.bottom-a.top+1) > maxArrayCells {
			return
		}
		for row := a.top; row <= a.bottom; row++ {
			for column := a.left; column <= a.right; column++ {
				if key := (cellKey{sheet, column, row}); !found[key] {
					found[key] = true
					pending = append(pending, key)
				}
			}
		}
	}
	for i, sheet := range book.sheets {
		names = append(names, book.namesOn(sheet.index))
		shared := map[string]formulaNode{}
		err := walk(sheet.part, io.Discard, func(ref string, c cellXML) (Value, bool) {
			if !c.formula {
				return Value{}, false
			}
			column, row, _ := position(ref)
			n := formulaNode{sheet: i, column: column, row: row, result: area{column, row, column, row}, text: c.text}
			switch attribute(c.formulaTag, "t") {
			case "", "normal":
			case "array":
				if a, ok := parseArea(c.array); ok {
					n.result = a
				}
			case "shared":
				group := attribute(c.formulaTag, "si")
				if n.text != "" {
					if _, known := shared[group]; !known || attribute(c.formulaTag, "ref") != "" {
						shared[group] = n
					}
				} else if first, ok := shared[group]; ok {
					n.text, n.right, n.down = first.text, column-first.column, row-first.row
				}
			default:
				return Value{}, false
			}
			if n.text != "" {
				nodes = append(nodes, n)
			}
			return Value{}, false
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	for _, c := range seeds {
		if i, known := sheets[strings.ToLower(c.Sheet)]; known {
			add(i, area{c.Column, c.Row, c.Column, c.Row})
		}
	}
	tables := map[string]sheetArea{}
	for _, c := range columns {
		if i, known := sheets[strings.ToLower(c.Sheet)]; known {
			tables[strings.ToLower(c.Table+"["+c.Name+"]")] = sheetArea{i, area{c.Left, c.Top, c.Right, c.Bottom}}
		}
	}
	cells := map[cellKey][]int{} // who names a cell
	wide := make([][]sheetArea, len(book.sheets))
	readers := map[sheetArea][]int{}
	for i, n := range nodes {
		called := Calls(n.text)
		if binds(called) {
			continue
		}
		r := references{sheets: sheets, names: names[n.sheet], sheet: n.sheet, right: n.right, down: n.down, exact: true, columns: tables, whole: whole}
		read := r.read(n.text, 0)
		if binds(r.called) {
			continue
		}
		if picked(n.sheet, called) || read && picked(n.sheet, r.called) {
			add(n.sheet, n.result)
			continue
		}
		if !read {
			continue
		}
		for _, a := range r.areas {
			if (a.right-a.left+1)*(a.bottom-a.top+1) > smallReference {
				if readers[a] == nil {
					wide[a.sheet] = append(wide[a.sheet], a)
				}
				readers[a] = append(readers[a], i)
				continue
			}
			for row := a.top; row <= a.bottom; row++ {
				for column := a.left; column <= a.right; column++ {
					key := cellKey{a.sheet, column, row}
					cells[key] = append(cells[key], i)
				}
			}
		}
	}
	for compared := 0; len(pending) > 0 && compared <= maxComparisons; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, i := range cells[key] {
			add(nodes[i].sheet, nodes[i].result)
		}
		delete(cells, key)
		list := wide[key.sheet]
		compared += len(list)
		left := list[:0]
		for _, a := range list {
			if key.column < a.left || key.column > a.right || key.row < a.top || key.row > a.bottom {
				left = append(left, a)
				continue
			}
			for _, i := range readers[a] {
				add(nodes[i].sheet, nodes[i].result)
			}
		}
		wide[key.sheet] = left
	}
	return func(sheet, ref string) bool {
		i, known := sheets[strings.ToLower(sheet)]
		column, row, ok := position(ref)
		return known && ok && found[cellKey{i, column, row}]
	}, nil
}

// binds: the formula gives names of its own to values, so a word in it need not
// be the function or the name of the workbook it looks like.
func binds(calls []string) bool {
	for _, name := range calls {
		switch strings.TrimPrefix(strings.ToUpper(name), "_XLFN.") {
		case "LET", "LAMBDA":
			return true
		}
	}
	return false
}

// namesOn are the defined names a formula on that sheet can use, by their lower
// case: those of the workbook, and before them those of the sheet. A name that is
// there twice has no text.
func (b *book) namesOn(sheet int) map[string]string {
	out := map[string]string{}
	for _, local := range []bool{false, true} {
		seen := map[string]bool{}
		for _, name := range b.names {
			if local != (name.sheet != "") || local && name.sheet != strconv.Itoa(sheet) {
				continue
			}
			key := strings.ToLower(name.name)
			if out[key] = name.text; seen[key] {
				out[key] = ""
			}
			seen[key] = true
		}
	}
	return out
}
