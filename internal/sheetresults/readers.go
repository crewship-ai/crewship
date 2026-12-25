package sheetresults

import (
	"context"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
)

// Reader is a formula that names a cell.
type Reader struct {
	Cell
	// Formula is its text; for a copy of a shared formula that of the first.
	Formula string
}

// Readers finds for each of the cells the first formula that reads it, itself
// or by a name, and that wanted accepts. What a formula does not say, as with
// INDIRECT or the columns of a table, is not found.
func Readers(ctx context.Context, file []byte, cells []Cell, wanted func(cell Cell, formula string) bool) (map[Cell]Reader, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, err
	}
	sheets := make(map[string]int, len(book.sheets))
	for i, sheet := range book.sheets {
		sheets[strings.ToLower(sheet.name)] = i
	}
	names := make(map[string]string, len(book.names))
	for _, name := range book.names {
		key := strings.ToLower(name.name)
		if _, twice := names[key]; twice {
			name.text = "" // one per sheet: which one is meant is not worked out
		}
		names[key] = name.text
	}
	left := make([][]Cell, len(book.sheets))
	bounds := make([]area, len(book.sheets))
	for _, c := range cells {
		i, known := sheets[strings.ToLower(c.Sheet)]
		if !known {
			continue
		}
		b := area{c.Column, c.Row, c.Column, c.Row}
		if len(left[i]) > 0 {
			b = area{min(b.left, bounds[i].left), min(b.top, bounds[i].top), max(b.right, bounds[i].right), max(b.bottom, bounds[i].bottom)}
		}
		left[i], bounds[i] = append(left[i], c), b
	}
	out := map[Cell]Reader{}
	for i, sheet := range book.sheets {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		type first struct {
			text        string
			column, row int
		}
		shared := map[string]first{}
		err := walk(sheet.part, io.Discard, func(ref string, c cellXML) (Value, bool) {
			column, row, _ := position(ref)
			r := references{sheets: sheets, names: names, sheet: i}
			text := c.text
			if c.formula && attribute(c.formulaTag, "t") == "shared" {
				group := attribute(c.formulaTag, "si")
				if text != "" {
					shared[group] = first{text, column, row}
				} else if f, ok := shared[group]; ok {
					text, r.right, r.down = f.text, column-f.column, row-f.row
				}
			}
			if text == "" {
				return Value{}, false
			}
			r.read(text, 0) // what it names before a part that can't be told counts
			r.resize()
			for _, a := range r.areas {
				if b := bounds[a.sheet]; len(left[a.sheet]) == 0 || a.right < b.left || a.left > b.right || a.bottom < b.top || a.top > b.bottom {
					continue
				}
				rest := left[a.sheet][:0]
				for _, cell := range left[a.sheet] {
					if cell.Column < a.left || cell.Column > a.right || cell.Row < a.top || cell.Row > a.bottom || !wanted(cell, text) {
						rest = append(rest, cell)
						continue
					}
					out[cell] = Reader{Cell{sheet.name, column, row}, text}
				}
				left[a.sheet] = rest
			}
			return Value{}, false
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Stored is what the file holds in a cell without a formula.
type Stored struct {
	Text  bool
	Value string // of a number, as it is written
}

// StoredIn reads the cells; one that is empty or holds a formula is left out.
func StoredIn(file []byte, cells []Cell) (map[Cell]Stored, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, err
	}
	out := map[Cell]Stored{}
	for _, sheet := range book.sheets {
		asked := map[[2]int]Cell{}
		for _, c := range cells {
			if strings.EqualFold(c.Sheet, sheet.name) {
				asked[[2]int{c.Column, c.Row}] = c
			}
		}
		if len(asked) == 0 {
			continue
		}
		in, err := sheet.part.Open()
		if err != nil {
			return nil, ErrUnreadable
		}
		d := xml.NewDecoder(in)
		column, row := 0, 0
		for len(asked) > 0 {
			from := d.InputOffset()
			token, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				in.Close()
				return nil, ErrUnreadable
			}
			start, ok := token.(xml.StartElement)
			if ok && start.Name.Local == "row" {
				row, column = row+1, 0
				if n, err := strconv.Atoi(attribute(start, "r")); err == nil {
					row = n
				}
			}
			if !ok || start.Name.Local != "c" {
				continue
			}
			column++ // a cell without an address follows the one before it
			if c, _, ok := position(attribute(start, "r")); ok {
				column = c
			}
			at := [2]int{column, row}
			cell, wanted := asked[at]
			if !wanted {
				continue
			}
			delete(asked, at)
			c, err := readCell(d, start, from)
			if err != nil {
				in.Close()
				return nil, err
			}
			switch {
			case c.formula:
			case c.kind == "s" || c.kind == "inlineStr" || c.kind == "str":
				out[cell] = Stored{Text: true}
			case c.kind == "" && c.value != "":
				out[cell] = Stored{Value: c.value}
			}
		}
		in.Close()
	}
	return out, nil
}
