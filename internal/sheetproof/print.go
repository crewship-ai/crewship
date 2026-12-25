package sheetproof

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Print is how a sheet is printed; nil stays as it is.
type Print struct {
	// Landscape or, when false, portrait.
	Landscape *bool
	// Paper is one of Papers.
	Paper *string
	// Fit is FitWidth, FitPage or FitOff.
	Fit *string
	// Area is what is printed, zero for the whole sheet. An area down to the last
	// row of the sheet stands for whole columns.
	Area *Area
	// Rows are the first and the last row repeated on every page, zero for none.
	// Columns that are repeated stay.
	Rows *[2]int
	// Ref is the caller's name for it, see Difference.Ref.
	Ref string
}

// How a sheet is fitted: as wide as one page and as many pages long as it
// takes, all on one page, or at its own scale.
const (
	FitWidth = "width"
	FitPage  = "page"
	FitOff   = "off"
)

// Papers are the sizes that can be asked for, with their number in the file.
// The engine writes none for Letter, and programs then take the paper of the
// printer or of the country, so Letter can't be promised.
var Papers = map[string]string{"A3": "8", "A4": "9", "A5": "11", "Legal": "5", PaperDefault: ""}

// PaperDefault leaves the paper to the program that prints.
const PaperDefault = "default"

const (
	printArea   = "_xlnm.Print_Area"
	printTitles = "_xlnm.Print_Titles"
)

// Printed is how a sheet of a file prints. Area and Titles are the addresses
// there, without the sheet's name, "" for none.
type Printed struct {
	Landscape    bool
	Paper        string // the number in the file, "" when it says none
	Fit          string // as in Print, "" for other numbers of pages
	Area, Titles string
	// Outside: a cell that holds something is not in Area.
	Outside bool
}

// Printed reads it from the file.
func (s SheetOutline) Printed() Printed {
	if s.book == nil {
		return Printed{Fit: FitOff}
	}
	out := s.book.printed(s.sheet)
	if out.Area == "" {
		return out
	}
	areas := s.printAreas()
	for r, c := range s.cells {
		if (c.value != "" || c.formula != nil) && !slices.ContainsFunc(areas, func(a Area) bool { return a.holds(r) }) {
			out.Outside = true
			break
		}
	}
	return out
}

// Unprinted are those of the cells that hold something, as they were written, and
// lie outside the sheet's print area, in runs along a row. A sheet without an
// area prints them all.
func (s SheetOutline) Unprinted(cells []Cell) []Area {
	areas := s.printAreas()
	if len(areas) == 0 {
		return nil
	}
	var out []Area
	at := map[ref]bool{}
	for _, c := range cells {
		r := ref{c.Col, c.Row}
		if c.Value != nil && c.Value != "" && !slices.ContainsFunc(areas, func(a Area) bool { return a.holds(r) }) {
			at[r] = true
		}
	}
	list := slices.SortedFunc(maps.Keys(at), func(x, y ref) int { return cmp.Or(x.row-y.row, x.col-y.col) })
	for _, r := range list {
		if n := len(out) - 1; n >= 0 && out[n].Row1 == r.row && out[n].Col2 == r.col-1 {
			out[n].Col2 = r.col
			continue
		}
		out = append(out, Area{r.col, r.row, r.col, r.row})
	}
	// Rows under each other with the same columns are one area.
	var tall []Area
	for _, a := range out {
		if i := slices.IndexFunc(tall, func(b Area) bool { return b.Col1 == a.Col1 && b.Col2 == a.Col2 && b.Row2 == a.Row1-1 }); i >= 0 {
			tall[i].Row2 = a.Row2
			continue
		}
		tall = append(tall, a)
	}
	return tall
}

// printAreas are the areas of the sheet's print area, none when it has none.
func (s SheetOutline) printAreas() (areas []Area) {
	if s.book == nil {
		return nil
	}
	for _, text := range strings.Split(s.book.printed(s.sheet).Area, ",") {
		if x, n := readSpan(text); n == len(text) && n > 0 {
			areas = append(areas, x.Area)
		}
	}
	return areas
}

func (b *book) printed(s *sheet) Printed {
	var out Printed
	var setup, fit *node
	for _, n := range s.rest["pageSetup"] {
		setup = n
	}
	for _, n := range s.rest["sheetPr"] {
		fit = n.child("pageSetUpPr")
	}
	out.Landscape, out.Paper = setup.get("orientation") == "landscape", setup.get("paperSize")
	pages := func(name string) string {
		if v, ok := setup.attr(name); ok {
			return v
		}
		return "1"
	}
	switch wide, long := pages("fitToWidth"), pages("fitToHeight"); {
	case !on(fit, "fitToPage"):
		out.Fit = FitOff
	case wide == "1" && long == "0":
		out.Fit = FitWidth
	case wide == "1" && long == "1":
		out.Fit = FitPage
	}
	for _, d := range b.names {
		if !strings.EqualFold(d.sheet, s.name) {
			continue
		}
		switch {
		case strings.EqualFold(d.name, printArea):
			out.Area = printAddresses(d.text, s.name)
		case strings.EqualFold(d.name, printTitles):
			out.Titles = printAddresses(d.text, s.name)
		}
	}
	return out
}

// printAddresses are the areas of a print name on its own sheet, without its name and
// without $. What can't be read is given as it is.
func printAddresses(text, own string) string {
	list, err := printSpans(text, own)
	if err != nil {
		return text
	}
	var out []string
	for _, x := range list {
		x.fixed = [4]bool{}
		out = append(out, x.String())
	}
	return strings.Join(out, ",")
}

// printSpans reads a print area or titles: areas of the sheet own and nothing else.
func printSpans(text, own string) ([]span, error) {
	var out []span
	for _, one := range splitAreas(text) {
		n := 0
		left, err := eachRef(one, "", func(sheet string, x *span) error {
			if !strings.EqualFold(sheet, own) {
				return errors.New("an area of another sheet")
			}
			n++
			out = append(out, *x)
			return nil
		})
		if err != nil {
			return nil, err
		}
		// Nothing but the sheet's name and the area: no function, no name.
		at := strings.LastIndex(left, "!")
		if n != 1 || at < 0 || left[at+1:] != out[len(out)-1].String() {
			return nil, errors.New("more than an area")
		}
	}
	return out, nil
}

// splitAreas parts a list at its commas, not at one in a sheet's name.
func splitAreas(text string) []string {
	var out []string
	from, quoted := 0, false
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\'':
			quoted = !quoted
		case text[i] == ',' && !quoted:
			out, from = append(out, text[from:i]), i+1
		}
	}
	return append(out, text[from:])
}

// prints checks what was asked for of one sheet. Everything else that has to do
// with printing is compared with the rest of the sheet and of the names.
func (c *comparer) prints(where string, y *sheet, want *Print) {
	got := c.b.printed(y)
	if want.Landscape != nil && got.Landscape != *want.Landscape {
		c.ask(want.Ref, where, "it does not print in the orientation asked for")
	}
	if want.Paper != nil && got.Paper != Papers[*want.Paper] {
		c.ask(want.Ref, where, "it does not print on the paper asked for")
	}
	if want.Fit != nil && got.Fit != *want.Fit {
		c.ask(want.Ref, where, "it does not fit the pages as asked for")
	}
}

// WholeColumns are the columns from one to the other, whole.
func WholeColumns(from, to int) Area { return Area{from, 1, to, lastRow} }

// Columns: the area is whole columns.
func (a Area) Columns() bool { return a.Row1 == 1 && a.Row2 == lastRow }

// absolute: every part of it is written with $.
func (s span) absolute() bool {
	col, row := s.rows || s.fixed[0], s.cols || s.fixed[1]
	return col && row && (!s.two || (s.rows || s.fixed[2]) && (s.cols || s.fixed[3]))
}

// printRest leaves out of pageSetup and sheetPr what was asked for.
func printRest(list []*node, want *Print) []*node {
	var out []*node
	for _, n := range list {
		copied := *n
		var drop []string
		if n.is("pageSetup") {
			if want.Landscape != nil || n.get("orientation") == "portrait" {
				drop = append(drop, "orientation")
			}
			if want.Paper != nil {
				drop = append(drop, "paperSize")
			}
			if want.Fit != nil {
				drop = append(drop, "fitToWidth", "fitToHeight")
			}
		}
		if n.is("pageSetUpPr") && want.Fit != nil {
			drop = append(drop, "fitToPage")
		}
		copied.attrs = slices.DeleteFunc(slices.Clone(n.attrs), func(a attr) bool { return a.space == "" && slices.Contains(drop, a.name) })
		if n.is("sheetPr") {
			copied.kids = printRest(n.kids, want)
		}
		if len(copied.attrs)+len(copied.kids) > 0 || !n.is("pageSetup") && !n.is("pageSetUpPr") && !n.is("sheetPr") {
			out = append(out, &copied)
		}
	}
	return out
}

// printNames takes the names that a sheet's print area and titles were asked to
// become out of both lists and checks them. The other names are compared after it.
func (c *comparer) printNames(want, got []definedName) ([]definedName, []definedName) {
	for _, s := range c.change.Sheets {
		if s.Print == nil {
			continue
		}
		where := "sheet " + strconv.Quote(s.Name)
		take := func(list []definedName, name string) ([]definedName, *definedName) {
			i := slices.IndexFunc(list, func(d definedName) bool {
				return strings.EqualFold(d.name, name) && strings.EqualFold(d.sheet, s.Name)
			})
			if i < 0 {
				return list, nil
			}
			d := list[i]
			return slices.Delete(slices.Clone(list), i, i+1), &d
		}
		check := func(name, wrong string, now func(was []span) []span) {
			var a, b *definedName
			want, a = take(want, name)
			got, b = take(got, name)
			var was, is []span
			var err error
			attrs := ""
			if a != nil {
				attrs = a.attrs
				if was, err = printSpans(a.text, s.From); err != nil {
					c.ask(s.Print.Ref, where, "what it prints now can't be read, so it can't be changed safely")
					return
				}
			}
			if b != nil {
				if is, err = printSpans(b.text, s.Name); err != nil || b.attrs != attrs {
					c.ask(s.Print.Ref, where, wrong)
					return
				}
			}
			if !slices.EqualFunc(is, now(was), func(x, y span) bool {
				return x.Area == y.Area && x.rows == y.rows && x.cols == y.cols && x.absolute() && y.absolute()
			}) || (b != nil) != (len(is) > 0) {
				c.ask(s.Print.Ref, where, wrong)
			}
		}
		if s.Print.Area != nil {
			check(printArea, "it does not print the area asked for", func([]span) []span {
				if *s.Print.Area == (Area{}) {
					return nil
				}
				a := *s.Print.Area
				return []span{{Area: a, fixed: [4]bool{true, true, true, true}, two: true, cols: a.Columns()}}
			})
		}
		if s.Print.Rows != nil {
			check(printTitles, "it does not repeat the rows asked for", func(was []span) []span {
				out := slices.DeleteFunc(slices.Clone(was), func(x span) bool { return x.rows })
				if rows := *s.Print.Rows; rows != [2]int{} {
					out = append(out, span{Area: Area{1, rows[0], lastCol, rows[1]}, fixed: [4]bool{false, true, false, true}, two: true, rows: true})
				}
				return out
			})
		}
	}
	return want, got
}
