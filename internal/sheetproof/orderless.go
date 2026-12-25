package sheetproof

import (
	"cmp"
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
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

// Regrouped is a total whose numbers were added up in another order, with the
// result it has now.
type Regrouped struct {
	At  Place
	Now float64
}

// SortDrift finds the formulas whose result is another one after the sort, the ones
// in the sorted rows too, each compared with its own row. Both files are calculated.
// Every result must be the same to the last digit. Totals that differ by no more
// than adding the same numbers in another order can do are not in wrong but in
// totals; what reads them may then differ as well, and is in wrong. Left out are
// formulas shown to depend on the time or a random number.
func SortDrift(ctx context.Context, before, after []byte, sorts map[string]Sort) (wrong []Drifted, totals []Regrouped, err error) {
	x, err := readBook(ctx, before)
	if err != nil {
		return nil, nil, err
	}
	y, err := readBook(ctx, after)
	if err != nil {
		return nil, nil, err
	}
	time, err := ofTime(ctx, after)
	if err != nil {
		return nil, nil, err
	}
	if len(x.sheets) != len(y.sheets) {
		return nil, nil, errOtherSheets
	}
	for i, s := range x.sheets {
		if y.sheets[i].name != s.name {
			return nil, nil, errOtherSheets
		}
		if q, sorted := sorts[s.name]; sorted {
			order, err := x.sorted(s, q)
			if err != nil {
				return nil, nil, err
			}
			if err := x.reorder(s, q, order); err != nil {
				return nil, nil, err
			}
		}
	}
	for i, s := range x.sheets {
		for r, old := range s.cells {
			if old.formula == nil && !s.arrayPart(r) || time(s.name, r.String()) {
				continue
			}
			now := y.sheets[i].cells[r]
			if now == nil {
				now = &cell{}
			}
			if sameResult(old, now) {
				continue
			}
			at := Place{s.name, r.col, r.row}
			if y.regrouped(at, old, now, sorts) {
				value, _ := now.number()
				totals = append(totals, Regrouped{at, value})
				continue
			}
			d := Drifted{At: at}
			d.Was, d.Now = apart(old, now, (*cell).result)
			if p, ok := old.number(); ok {
				if q, ok := now.number(); ok {
					d.slight = math.Abs(p-q) <= min(maxRounding, 1e-9*max(math.Abs(p), math.Abs(q)))
				}
			}
			wrong = append(wrong, d)
		}
	}
	order := func(p, q Place) int {
		return cmp.Or(strings.Compare(p.Sheet, q.Sheet), p.Row-q.Row, p.Col-q.Col)
	}
	slices.SortFunc(wrong, func(p, q Drifted) int { return order(p.At, q.At) })
	slices.SortFunc(totals, func(p, q Regrouped) int { return order(p.At, q.At) })
	return wrong, totals, nil
}

var errOtherSheets = errors.New("the sheets are not the same")

// total is a formula that is one of these functions and nothing else.
var total = regexp.MustCompile(`(?i)^\s*(SUM|AVERAGE|SUMIFS?)\s*\((.*)\)\s*$`)

// maxRounding is the most a total may differ for any reason: a hundredth is always
// a change of the amount.
const maxRounding = 0.001

// regrouped: the formula, itself not in a sorted row, is a total over all of the
// sorted rows, and its two results are no further apart than rounding makes them
// when the same numbers are added in another order. Each of n-1 additions is off by
// at most half a unit in the last place of what is added up so far, which is never
// more than the sum of the sizes; twice that for two results.
func (b *book) regrouped(at Place, old, now *cell, sorts map[string]Sort) bool {
	if old.formula == nil || now.formula == nil {
		return false
	}
	if q, sorted := sorts[at.Sheet]; sorted && q.rows().holds(ref{at.Col, at.Row}) {
		return false
	}
	p, okP := old.number()
	q, okQ := now.number()
	m := total.FindStringSubmatch(now.formula.text)
	if !okP || !okQ || m == nil || strings.ContainsAny(inQuotes.ReplaceAllString(m[2], ""), "(){}[]") {
		return false
	}
	name, arguments := strings.ToUpper(m[1]), splitArguments(m[2])
	adds, lists, conditions := arguments[0], []string(nil), []string(nil)
	switch name {
	case "SUMIF":
		if len(arguments) != 2 && len(arguments) != 3 {
			return false
		}
		adds, lists, conditions = arguments[len(arguments)-1], arguments[:1], arguments[1:2]
		if len(arguments) == 2 {
			adds = arguments[0]
		}
	case "SUMIFS":
		if len(arguments) < 3 || len(arguments)%2 == 0 {
			return false
		}
		for i := 1; i < len(arguments); i += 2 {
			lists, conditions = append(lists, arguments[i]), append(conditions, arguments[i+1])
		}
	default:
		if len(arguments) != 1 {
			return false
		}
	}
	on, area, ok := plainSpan(strings.Trim(adds, blanks), at.Sheet)
	if !ok || !area.two || area.rows {
		return false
	}
	for _, s := range b.sheets {
		if !strings.EqualFold(s.name, on) {
			continue
		}
		sort, sorted := sorts[s.name]
		rows := sort.rows()
		if !sorted || area.Row1 > rows.Row1 || area.Row2 < rows.Row2 || area.Col2 < rows.Col1 || area.Col1 > rows.Col2 {
			return false
		}
		// A list of another height, or a condition that is itself sorted, picks others.
		for _, text := range lists {
			sheet, list, ok := plainSpan(strings.Trim(text, blanks), at.Sheet)
			if !ok || !strings.EqualFold(sheet, on) || list.Row1 != area.Row1 || list.Row2 != area.Row2 {
				return false
			}
		}
		for _, text := range conditions {
			text = strings.Trim(text, blanks)
			if constant.MatchString(text) {
				continue
			}
			sheet, one, ok := plainSpan(text, at.Sheet)
			if !ok || one.two || strings.EqualFold(sheet, on) && rows.holds(ref{one.Col1, one.Row1}) {
				return false
			}
		}
		count, size := 0.0, 0.0
		for r, c := range s.cells {
			if v, number := c.number(); number && area.holds(r) {
				count, size = count+1, size+math.Abs(v)
			}
		}
		most := 2 * (count - 1) * size * 0x1p-53
		if name == "AVERAGE" {
			most = most/count + math.Abs(p)*0x1p-52 // the division rounds as well
		}
		return math.Abs(p-q) <= min(maxRounding, most)
	}
	return false
}

// constant is one text or one number.
var constant = regexp.MustCompile(`^(?:"(?:[^"]|"")*"|-?[0-9.]+)$`)

// splitArguments cuts at the commas that are not in quotes.
func splitArguments(text string) []string {
	var out []string
	from := 0
	for i := 0; i < len(text); {
		n := 1
		switch text[i] {
		case '"', '\'':
			n = max(1, quotedLen(text[i:]))
		case ',':
			out, from = append(out, text[from:i]), i+1
		}
		i += n
	}
	return append(out, text[from:])
}
