package sheetproof

import (
	"cmp"
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// anyOrder are functions that give the same for the rows of an area in any order.
var anyOrder = wordSet(`SUM SUMIF SUMIFS SUMPRODUCT SUMSQ PRODUCT AVERAGE AVERAGEA AVERAGEIF AVERAGEIFS COUNT COUNTA COUNTIF
	COUNTIFS COUNTBLANK MIN MINA MINIFS MAX MAXA MAXIFS MEDIAN LARGE SMALL RANK RANK.EQ STDEV STDEV.S STDEV.P VAR VAR.S VAR.P`)

// oneValue are functions of single values, which may stand around the others.
var oneValue = wordSet(`ABS INT ROUND ROUNDUP ROUNDDOWN TRUNC SIGN SQRT POWER MOD IF IFERROR IFNA AND OR NOT ISBLANK ISNUMBER
	ISTEXT ISERROR N VALUE TEXT LEN TRIM UPPER LOWER DATE YEAR MONTH DAY`)

func wordSet(words string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(words) {
		set[w] = true
	}
	return set
}

var (
	orderText  = regexp.MustCompile(`"(?:[^"]|"")*"`)
	orderSheet = regexp.MustCompile(`'(?:[^']|'')*'!`)
	bareSheet  = regexp.MustCompile(`[\pL\pN_.]+!`)
	orderToken = regexp.MustCompile(`(?i)([\pL_][\pL\pN_.]*)\(|(\$?[A-Z]{1,3}\$?[0-9]+:\$?[A-Z]{1,3}\$?[0-9]+|\$?[A-Z]{1,3}:\$?[A-Z]{1,3}|\$?[0-9]+:\$?[0-9]+)|(\$?[A-Z]{1,3}\$?[0-9]+)|([\pL_\\][\pL\pN_.\\?]*)|[(),{}\[\]]`)
	oneCell    = regexp.MustCompile(`(?i)^(?:'(?:[^']|'')*'!|[\pL\pN_.]+!)?\$?[A-Z]{1,3}\$?[0-9]+$`)
	// orderSigns are the signs and numbers that may stand between the words.
	orderSigns = regexp.MustCompile(`^[-+*/^&=<>%0-9.\s]*$`)
)

var errOrder = errors.New("reads the range in a way that may depend on the order of its rows")

// anyOrderOf says whether a formula outside the rows a, which reads them, means the
// same in whatever order they stand: each area it names holds all of the rows, goes
// to a function that takes them in any order or looks a value up exactly, and lies
// beside the others, so that its rows stay together. nil is yes.
func (b *book) anyOrderOf(text, own string, s *sheet, a Area) error {
	first := 0
	areas := 0
	_, err := eachRef(text, own, func(sheet string, x *span) error {
		at := x.tidy()
		in := strings.EqualFold(sheet, s.name)
		if at.size() == 1 && !(in && at.meets(a)) {
			return nil
		}
		areas++
		if !in || at.Row1 > a.Row1 || at.Row2 < a.Row2 || at.Col1 < a.Col1 || at.Col2 > a.Col2 || areas > 1 && at.Row1 != first {
			return errOrder
		}
		first = at.Row1
		return nil
	})
	if err != nil {
		return err
	}
	bare := orderSheet.ReplaceAllString(orderText.ReplaceAllString(text, "0"), "")
	bare = bareSheet.ReplaceAllString(bare, "")
	// call is one open bracket: its function, the arguments begun and what each
	// begins with.
	type call struct {
		name string
		args int
		says []string
	}
	var open []call
	note := func(what string) {
		if n := len(open); n > 0 && open[n-1].says[open[n-1].args-1] == "" {
			open[n-1].says[open[n-1].args-1] = what
		}
	}
	end := 0
	for _, m := range orderToken.FindAllStringSubmatchIndex(bare, -1) {
		if between := strings.TrimSpace(bare[end:m[0]]); !orderSigns.MatchString(between) {
			return errOrder
		} else if between != "" {
			note(between)
		}
		end = m[1]
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return strings.ToUpper(bare[m[2*i]:m[2*i+1]])
		}
		word := strings.ToUpper(bare[m[0]:m[1]])
		switch {
		case group(1) != "":
			name := strings.TrimPrefix(group(1), "_XLFN.")
			if !anyOrder[name] && !oneValue[name] && name != "MATCH" && name != "INDEX" && name != "VLOOKUP" && name != "XLOOKUP" {
				return errOrder
			}
			note(name)
			open = append(open, call{name: name, args: 1, says: []string{""}})
		case group(2) != "":
			note(word)
			if !slices.ContainsFunc(open, func(c call) bool { return anyOrder[c.name] || c.name != "" && !oneValue[c.name] }) {
				return errOrder
			}
		case group(3) != "":
			note(word)
		case group(4) != "":
			note(word)
			if word != "TRUE" && word != "FALSE" && !slices.ContainsFunc(b.names, func(d definedName) bool { return strings.EqualFold(d.name, word) && oneCell.MatchString(d.text) }) {
				return errOrder
			}
		case word == "(":
			note("(")
			open = append(open, call{args: 1, says: []string{""}})
		case word == ",":
			if n := len(open); n > 0 {
				open[n-1].args++
				open[n-1].says = append(open[n-1].says, "")
			}
		case word == ")":
			if len(open) == 0 {
				return errOrder
			}
			c := open[len(open)-1]
			open = open[:len(open)-1]
			exact := func(n int) bool { return c.args == n && (c.says[n-1] == "0" || c.says[n-1] == "FALSE") }
			switch {
			case c.name == "MATCH" && !exact(3), c.name == "VLOOKUP" && !exact(4), c.name == "XLOOKUP" && c.args > 4,
				c.name == "INDEX" && (c.args < 2 || c.says[1] != "MATCH"):
				return errOrder
			}
		default: // an array or a column of a table
			return errOrder
		}
	}
	if !orderSigns.MatchString(bare[end:]) {
		return errOrder
	}
	return nil
}

// anyOrderChart says whether a chart that shows rows of a shows all of them, with
// labels and values side by side, so that it follows a sort.
func anyOrderChart(list []*node, s *sheet, a Area) error {
	why := errors.New("shows some of the rows, or labels and values that would not stay together")
	first := 0
	for _, f := range list {
		sheet, at, ok := readArea(f.text)
		if !ok {
			return why
		}
		in := strings.EqualFold(sheet, s.name)
		if at.size() == 1 && !(in && at.meets(a)) {
			continue // a name of a series
		}
		if !in || at.Col1 != at.Col2 || at.Row1 > a.Row1 || at.Row2 < a.Row2 || at.Col1 < a.Col1 || at.Col1 > a.Col2 || first != 0 && at.Row1 != first {
			return why
		}
		first = at.Row1
	}
	return nil
}

// SortDrift finds the formulas outside the sorted rows whose result is another one
// after the sort: two rows are equal to a lookup, for example. Both files are
// calculated. Left out are those shown to depend on the time or a random number.
func SortDrift(ctx context.Context, before, after []byte, sorts map[string]Sort) ([]Drifted, error) {
	x, err := readBook(ctx, before)
	if err != nil {
		return nil, err
	}
	y, err := readBook(ctx, after)
	if err != nil {
		return nil, err
	}
	time, err := ofTime(ctx, after)
	if err != nil {
		return nil, err
	}
	var out []Drifted
	for i, s := range x.sheets {
		if i >= len(y.sheets) || y.sheets[i].name != s.name {
			return nil, errors.New("the sheets are not the same")
		}
		sort, sorted := sorts[s.name]
		for r, old := range s.cells {
			if old.formula == nil && !s.arrayPart(r) || sorted && sort.rows().holds(r) || time(s.name, r.String()) {
				continue
			}
			now := y.sheets[i].cells[r]
			if now == nil {
				now = &cell{}
			}
			if !sameResult(old, now) && !nearResult(old, now) {
				d := Drifted{At: Place{s.name, r.col, r.row}}
				d.Was, d.Now = apart(old, now, (*cell).result)
				out = append(out, d)
			}
		}
	}
	slices.SortFunc(out, func(p, q Drifted) int {
		return cmp.Or(strings.Compare(p.At.Sheet, q.At.Sheet), p.At.Row-q.At.Row, p.At.Col-q.At.Col)
	})
	return out, nil
}

func (c Change) sorts() bool {
	return slices.ContainsFunc(c.Sheets, func(s Sheet) bool { return s.Sort != nil })
}

// nearResult: numbers added up in another order may differ in the last digits.
func nearResult(x, y *cell) bool {
	if x.kind() != "n" || y.kind() != "n" {
		return false
	}
	p, errP := strconv.ParseFloat(strings.TrimPrefix(x.value, "n:"), 64)
	q, errQ := strconv.ParseFloat(strings.TrimPrefix(y.value, "n:"), 64)
	return errP == nil && errQ == nil && math.Abs(p-q) <= 1e-12*max(math.Abs(p), math.Abs(q))
}
