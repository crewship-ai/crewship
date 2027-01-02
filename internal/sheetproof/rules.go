package sheetproof

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rule is a conditional format to add. Without a Kind it takes the conditional
// formats off its area instead, which happens before any is added. The first
// rule added wins over the next, and all of them over those the sheet had.
type Rule struct {
	Area
	// Kind and Operator are the words of the file: cellIs, containsText,
	// duplicateValues, top10, expression or colorScale; greaterThan, between…
	Kind, Operator string
	// Values are what is compared: a float64, a text or a Formula. A formula is
	// the one of the area's first cell.
	Values          []any
	Rank            int
	Percent, Bottom bool
	Colors          []string // of a scale, from the lowest to the highest, as RRGGBB
	Bold, Italic    bool
	Color, Fill     string // RRGGBB, "" for none
}

// Validation limits what a person can type into an area. It replaces the one
// the cells had. Without a Type it only takes that one off, before any is added.
type Validation struct {
	Area
	Type, Operator string // the words of the file
	// Values are the limits, or the one source of a list: a text with its items
	// between commas, or a Formula that names cells.
	Values         []any
	Message, Error string
}

// RuleSpot is where a sheet has a rule.
type RuleSpot struct {
	Areas []Area
	// Relative: its formula counts from its first cell, so no part of the area
	// can be taken away.
	Relative bool
}

// Rules are the conditional formats and validations a sheet has. Newer says
// that some are kept in the form of later versions, which is not read here.
type Rules struct {
	Formats, Validations           []RuleSpot
	NewerFormats, NewerValidations bool
	// Unread: something in them is not understood.
	Unread bool
}

// ruleAt is a rule of a file.
type ruleAt struct {
	node     *node
	attrs    map[string]string // without sqref, priority and dxfId
	around   string            // what the element around it says
	inside   string            // its children other than formulas
	dxf      *node
	formulas []string
	priority int
	areas    []Area
}

var (
	fixedRef   = regexp.MustCompile(`\$[A-Za-z]{1,3}\$[0-9]+|\$[A-Za-z]{1,3}:\$[A-Za-z]{1,3}|\$[0-9]+:\$[0-9]+`)
	perhapsRef = regexp.MustCompile(`[A-Za-z]{1,3}\$?[0-9]|[A-Za-z]{1,3}:\$?[A-Za-z]|[0-9]:\$?[0-9]`)
	literal    = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'`)
)

// relative: the formula may name a cell by its distance. A doubt counts as yes.
func relative(formula string) bool {
	return perhapsRef.MatchString(fixedRef.ReplaceAllString(literal.ReplaceAllString(formula, `""`), "#"))
}

func (p ruleAt) relative() bool { return slices.ContainsFunc(p.formulas, relative) }

// corners are the cells a relative formula may count from.
func corners(areas []Area) [2]ref {
	first := ref{areas[0].Col1, areas[0].Row1}
	least := first
	for _, a := range areas {
		least = ref{min(least.col, a.Col1), min(least.row, a.Row1)}
	}
	return [2]ref{first, least}
}

func readAreas(s string) ([]Area, error) {
	var out []Area
	for _, text := range strings.Fields(s) {
		a, ok := ParseArea(text)
		if !ok {
			return nil, errors.New("a rule for no cells")
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, errors.New("a rule for no cells")
	}
	return out, nil
}

var errRule = errors.New("a rule that can't be read")

func (p *ruleAt) read(n *node, drop ...string) error {
	p.node, p.attrs = n, map[string]string{}
	for _, a := range n.attrs {
		if a.space != "" {
			return errRule
		}
		if !slices.Contains(drop, a.name) {
			p.attrs[a.name] = a.value
		}
	}
	for _, k := range n.kids {
		if k.is("formula") || k.is("formula1") || k.is("formula2") {
			if len(k.attrs)+len(k.kids) > 0 {
				return errRule
			}
			p.formulas = append(p.formulas, k.text)
			continue
		}
		s, err := plain(k)
		if err != nil {
			return errRule
		}
		p.inside += s
	}
	return nil
}

// conditional are the conditional formats of a sheet, the strongest first.
func (b *book) conditional(s *sheet) ([]ruleAt, error) {
	var dxfs []*node
	if b.styles != nil {
		dxfs = b.styles.doc.child("dxfs").list()
	}
	var out []ruleAt
	for _, n := range s.rest["conditionalFormatting"] {
		areas, err := readAreas(n.get("sqref"))
		if err != nil {
			return nil, err
		}
		for _, k := range n.kids {
			p := ruleAt{around: attrsWithout(n, "sqref"), areas: areas}
			if !k.is("cfRule") || p.read(k, "priority", "dxfId") != nil {
				return nil, errRule
			}
			if p.priority, err = strconv.Atoi(k.get("priority")); err != nil || p.priority < 1 {
				return nil, errRule
			}
			if id, ok := k.attr("dxfId"); ok {
				i, err := strconv.Atoi(id)
				if err != nil || i < 0 || i >= len(dxfs) || !dxfs[i].is("dxf") {
					return nil, errors.New("a rule with a format that does not exist")
				}
				p.dxf = dxfs[i]
			}
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(x, y ruleAt) int { return cmp.Compare(x.priority, y.priority) })
	return out, nil
}

// validations are those of a sheet, and what the element around them says.
func validations(s *sheet) (out []ruleAt, around string, err error) {
	for _, n := range s.rest["dataValidations"] {
		around += attrsWithout(n, "count")
		if count, ok := n.attr("count"); ok && count != strconv.Itoa(len(n.kids)) {
			return nil, "", errors.New("a wrong count of validations")
		}
		for _, k := range n.kids {
			var p ruleAt
			if !k.is("dataValidation") || p.read(k, "sqref") != nil || p.inside != "" {
				return nil, "", errRule
			}
			if p.areas, err = readAreas(k.get("sqref")); err != nil {
				return nil, "", err
			}
			out = append(out, p)
		}
	}
	return out, around, nil
}

// newer finds rules kept in the extension of a later version.
func newer(list []*node, name string) bool {
	for _, n := range list {
		if n.name == name || newer(n.kids, name) {
			return true
		}
	}
	return false
}

func (b *book) rulesOf(s *sheet) Rules {
	out := Rules{NewerFormats: newer(s.rest["extLst"], "conditionalFormattings"), NewerValidations: newer(s.rest["extLst"], "dataValidations")}
	formats, err1 := b.conditional(s)
	valid, _, err2 := validations(s)
	out.Unread = err1 != nil || err2 != nil
	for _, p := range formats {
		out.Formats = append(out.Formats, RuleSpot{p.areas, p.relative()})
	}
	for _, p := range valid {
		out.Validations = append(out.Validations, RuleSpot{p.areas, p.relative()})
	}
	return out
}

// Meets: the rule holds in some cell of a, and in none outside when all is set.
func (r RuleSpot) Meets(a Area) (some, all bool) {
	all = true
	for _, x := range r.Areas {
		some = some || x.meets(a)
		all = all && a.covers(x)
	}
	return some, all
}

// without is what is left of areas when gone is cut out of them.
func without(areas []Area, gone Area) []Area {
	var out []Area
	for _, a := range areas {
		if !a.meets(gone) {
			out = append(out, a)
			continue
		}
		if a.Row1 < gone.Row1 {
			out = append(out, Area{a.Col1, a.Row1, a.Col2, gone.Row1 - 1})
		}
		if a.Row2 > gone.Row2 {
			out = append(out, Area{a.Col1, gone.Row2 + 1, a.Col2, a.Row2})
		}
		top, bottom := max(a.Row1, gone.Row1), min(a.Row2, gone.Row2)
		if a.Col1 < gone.Col1 {
			out = append(out, Area{a.Col1, top, gone.Col1 - 1, bottom})
		}
		if a.Col2 > gone.Col2 {
			out = append(out, Area{gone.Col2 + 1, top, a.Col2, bottom})
		}
	}
	return out
}

// leaves says whether some cell of areas is in none of the others.
func (c *comparer) leaves(areas, others []Area) bool {
	left := areas
	for _, o := range others {
		if !c.spend(1 + len(left)) {
			return true
		}
		if left = without(left, o); len(left) == 0 {
			return false
		}
	}
	return len(left) > 0
}

func (c *comparer) sameCells(x, y []Area) bool {
	return slices.Equal(x, y) || !c.leaves(x, y) && !c.leaves(y, x)
}

// asksRules: some sheet gets or loses a conditional format. Their styles are
// numbered over the whole workbook, so the rules of every sheet are then
// compared by what the numbers stand for.
func (c *comparer) asksRules() bool {
	return slices.ContainsFunc(c.change.Sheets, func(s Sheet) bool { return len(s.Rules) > 0 })
}

// rules compares conditional formats and validations when some are asked for.
func (c *comparer) rules(where string, x, y *sheet, want Sheet) {
	for _, r := range want.Rules {
		if !r.valid() {
			c.stopped = ErrTooLarge
			return
		}
	}
	for _, v := range want.Validations {
		if !v.valid() {
			c.stopped = ErrTooLarge
			return
		}
	}
	if len(want.Rules) > 0 && newer(x.rest["extLst"], "conditionalFormattings") || len(want.Validations) > 0 && newer(x.rest["extLst"], "dataValidations") {
		c.add(where, "it has rules of a later version, which are not compared")
		return
	}
	if c.asksRules() {
		c.conditional(where, x, y, want.Rules)
	}
	if len(want.Validations) > 0 {
		c.validations(where, x, y, want.Validations)
	}
}

// cut takes gone off the rules there were. Part of a rule whose formula counts
// from its first cell is not taken: what is left could mean other cells.
func (c *comparer) cut(rules []ruleAt, gone Area) ([]ruleAt, bool) {
	var out []ruleAt
	for _, p := range rules {
		if !c.spend(1 + len(p.areas)) {
			return nil, false
		}
		if slices.ContainsFunc(p.areas, gone.meets) {
			left := without(p.areas, gone)
			if len(left) > 0 && p.relative() {
				return nil, false
			}
			p.areas = left
		}
		if len(p.areas) > 0 {
			out = append(out, p)
		}
	}
	return out, true
}

const cutRelative = "part of a rule that counts from its first cell can't be taken off"

func (c *comparer) conditional(where string, x, y *sheet, want []Rule) {
	old, err1 := c.a.conditional(x)
	now, err2 := c.b.conditional(y)
	if err := errors.Join(err1, err2); err != nil {
		c.add(where, "its conditional formats can't be read")
		return
	}
	var added []Rule
	for _, r := range want {
		if r.Kind != "" {
			added = append(added, r)
			continue
		}
		var ok bool
		if old, ok = c.cut(old, r.Area); !ok {
			c.add(where, cutRelative)
			return
		}
	}
	for i := 1; i < len(now); i++ {
		if now[i].priority == now[i-1].priority {
			c.add(where, "two conditional formats have the same priority")
			return
		}
	}
	if len(now) != len(added)+len(old) {
		c.add(where, "it has "+strconv.Itoa(len(now))+" conditional formats, not "+strconv.Itoa(len(added)+len(old)))
		return
	}
	for i, r := range added {
		if why := c.wrongRule(r, now[i]); why != "" {
			c.add(where, "the conditional format of "+r.Area.String()+": "+why)
		}
	}
	for i, p := range old {
		q := now[len(added)+i]
		if !c.samePlaced(p, q) || !c.sameDxf(p.dxf, q.dxf) || !c.sameCells(p.areas, q.areas) {
			c.add(where, "a conditional format it had, of "+p.areas[0].String()+", differs or has another place among the others")
		}
	}
}

// samePlaced: two rules say the same, wherever they hold.
func (c *comparer) samePlaced(p, q ruleAt) bool {
	if p.around != q.around || p.inside != q.inside || !sameMap(p.attrs, q.attrs) || len(p.attrs) != len(q.attrs) || len(p.formulas) != len(q.formulas) {
		return false
	}
	for i := range p.formulas {
		if !c.sameFormula(p.formulas[i], q.formulas[i]) || p.node.kids[i].name != q.node.kids[i].name {
			return false
		}
	}
	return !p.relative() || corners(p.areas) == corners(q.areas)
}

func (c *comparer) sameDxf(x, y *node) bool {
	a, err1 := plain(x)
	b, err2 := plain(y)
	return err1 == nil && err2 == nil && a == b
}

// usualRule are attributes of a rule that say what leaving them out says.
var usualRule = map[string]string{
	"percent": "0", "bottom": "0", "stopIfTrue": "0", "aboveAverage": "1", "equalAverage": "0",
	"errorStyle": "stop", "imeMode": "noControl", "allowBlank": "0", "showDropDown": "0", "showInputMessage": "0", "showErrorMessage": "0",
	"promptTitle": "", "prompt": "", "errorTitle": "", "error": "",
}

func said(attrs map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range attrs {
		switch v {
		case "true":
			v = "1"
		case "false":
			v = "0"
		}
		if usual, ok := usualRule[k]; !ok || v != usual {
			out[k] = v
		}
	}
	return out
}

func equalMaps(a, b map[string]string) bool { return len(a) == len(b) && sameMap(a, b) }

// textLiteral is a text as a formula writes it.
func textLiteral(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func holdsValue(want any, text string) bool {
	switch v := want.(type) {
	case float64:
		n, err := strconv.ParseFloat(text, 64)
		return err == nil && n == v
	case string:
		return text == textLiteral(v)
	case Formula:
		a, ok1 := canonical(string(v))
		b, ok2 := canonical(text)
		return ok1 && ok2 && a == b
	}
	return false
}

func holdsValues(want []any, formulas []string) bool {
	return slices.EqualFunc(want, formulas, holdsValue)
}

// wrongRule says what of an added rule is not as asked for.
func (c *comparer) wrongRule(r Rule, p ruleAt) string {
	if !c.sameCells([]Area{r.Area}, p.areas) || corners(p.areas) != corners([]Area{r.Area}) {
		return "it is missing, in another order or for other cells"
	}
	attrs, values := map[string]string{"type": r.Kind}, r.Values
	switch r.Kind {
	case "cellIs":
		attrs["operator"] = r.Operator
		if n := len(values); n != 1 && n != 2 || (n == 2) != strings.HasSuffix(strings.ToLower(r.Operator), "between") {
			return "it was not asked for exactly"
		}
	case "containsText":
		text, ok := "", len(values) == 1
		if ok {
			text, ok = values[0].(string)
		}
		if !ok {
			return "it was not asked for exactly"
		}
		attrs["operator"], attrs["text"] = "containsText", text
		values = []any{Formula("NOT(ISERROR(SEARCH(" + textLiteral(text) + "," + ref{r.Col1, r.Row1}.String() + ")))")}
	case "expression":
		if len(values) != 1 {
			return "it was not asked for exactly"
		}
	case "top10":
		attrs["rank"] = strconv.Itoa(r.Rank)
		if r.Percent {
			attrs["percent"] = "1"
		}
		if r.Bottom {
			attrs["bottom"] = "1"
		}
	case "duplicateValues", "colorScale":
	default:
		return "it was not asked for exactly"
	}
	if p.around != "" || !equalMaps(said(p.attrs), attrs) {
		return "its type, comparison or another setting differs"
	}
	if !holdsValues(values, p.formulas) {
		return "it compares with something else"
	}
	if r.Kind == "colorScale" {
		if p.dxf != nil || !scaleIs(p.node, r.Colors) {
			return "its colours differ"
		}
		return ""
	}
	if p.inside != "" {
		return "it holds something nobody asked for"
	}
	if !dxfIs(p.dxf, r) {
		return "its look is not the one asked for"
	}
	return ""
}

// scaleIs: the lowest value, the middle one of three and the highest.
func scaleIs(rule *node, colors []string) bool {
	if len(colors) != 2 && len(colors) != 3 || len(rule.kids) != 1 || !rule.kids[0].is("colorScale") {
		return false
	}
	scale := rule.kids[0]
	points := []map[string]string{{"type": "min"}, {"type": "percentile", "val": "50"}, {"type": "max"}}
	if len(colors) == 2 {
		points = []map[string]string{points[0], points[2]}
	}
	if len(scale.attrs) > 0 || len(scale.kids) != 2*len(colors) {
		return false
	}
	for i, want := range points {
		at, color := scale.kids[i], scale.kids[len(colors)+i]
		if !at.is("cfvo") || len(at.kids) > 0 || !color.is("color") || len(color.kids) > 0 || attrsOf(color) != ` :rgb="FF`+colors[i]+`"` {
			return false
		}
		got := map[string]string{}
		for _, a := range at.attrs {
			if a.space != "" {
				return false
			}
			// The lowest and the highest value take no number.
			if a.name == "val" && a.value == "0" && want["val"] == "" || a.name == "gte" && a.value == "1" {
				continue
			}
			got[a.name] = a.value
		}
		if !equalMaps(got, want) {
			return false
		}
	}
	return true
}

// dxfIs: the format holds the look asked for and nothing else. The colour a
// solid fill shows here is the background, the other way round than in a cell.
func dxfIs(dxf *node, r Rule) bool {
	if dxf == nil || len(dxf.attrs) > 0 {
		return false
	}
	font, fill := map[string]string{}, false
	for _, k := range dxf.kids {
		switch {
		case k.is("font") && len(k.attrs) == 0 && len(font) == 0:
			for _, f := range k.kids {
				v := attrsOf(f)
				if v == ` :val="1"` || v == ` :val="true"` {
					v = ""
				}
				if _, twice := font[f.name]; twice || f.space != nsMain || len(f.kids) > 0 {
					return false
				}
				font[f.name] = v
			}
		case k.is("fill") && !fill && r.Fill != "" && len(k.attrs) == 0 && len(k.kids) == 1:
			p, color := k.kids[0], ` :rgb="FF`+r.Fill+`"`
			if !p.is("patternFill") || attrsOf(p) != "" && attrsOf(p) != ` :patternType="solid"` || attrsOf(p.child("bgColor")) != color {
				return false
			}
			for _, f := range p.kids {
				if !f.is("bgColor") && !f.is("fgColor") || attrsOf(f) != color || len(f.kids) > 0 {
					return false
				}
			}
			fill = true
		default:
			return false
		}
	}
	want := map[string]string{}
	if r.Bold {
		want["b"] = ""
	}
	if r.Italic {
		want["i"] = ""
	}
	if r.Color != "" {
		want["color"] = ` :rgb="FF` + r.Color + `"`
	}
	for k := range want {
		if _, ok := font[k]; !ok {
			return false
		}
	}
	return equalMaps(font, want) && fill == (r.Fill != "") && len(want)+len(r.Fill) > 0
}

func (c *comparer) validations(where string, x, y *sheet, want []Validation) {
	old, before, err1 := validations(x)
	now, after, err2 := validations(y)
	if err := errors.Join(err1, err2); err != nil {
		c.add(where, "its data validations can't be read")
		return
	}
	if before != after && len(now) > 0 {
		c.add(where, "the settings of its data validations differ")
	}
	if !c.apart(old) {
		c.add(where, "it has two data validations for one cell")
		return
	}
	for _, takes := range []bool{true, false} {
		for _, v := range want {
			if (v.Type == "") != takes {
				continue
			}
			var ok bool
			if old, ok = c.cut(old, v.Area); !ok {
				c.add(where, cutRelative)
				return
			}
		}
	}
	if !c.apart(now) {
		c.add(where, "two data validations hold for one cell")
		return
	}
	// Every cell has the validation it should have, none has two, and there are
	// as many as there should be: so no other cell has one.
	cells := 0
	for _, p := range now {
		for _, a := range p.areas {
			cells -= a.size()
		}
	}
	check := func(areas []Area, what string, is func(ruleAt) bool) {
		var found []Area
		if !c.spend(len(now)) {
			return
		}
		for _, q := range now {
			if is(q) {
				found = append(found, q.areas...)
			}
		}
		if c.leaves(areas, found) {
			c.add(where, what+" of "+areas[0].String()+" is missing or differs")
		}
		for _, a := range areas {
			cells += a.size()
		}
	}
	var added []Area
	for _, v := range want {
		if v.Type == "" {
			continue
		}
		if slices.ContainsFunc(added, v.meets) {
			c.add(where, "two data validations are asked for one cell")
			return
		}
		added = append(added, v.Area)
		check([]Area{v.Area}, "the data validation", func(q ruleAt) bool { return isValidation(v, q) })
	}
	for _, p := range old {
		check(p.areas, "a data validation it had,", func(q ruleAt) bool { return c.samePlaced(p, q) })
	}
	if cells != 0 {
		c.add(where, "a data validation holds for cells nobody asked for")
	}
}

// apart: no cell has two of them.
func (c *comparer) apart(list []ruleAt) bool {
	var all []Area
	for _, p := range list {
		for _, a := range p.areas {
			if !c.spend(1+len(all)) || slices.ContainsFunc(all, a.meets) {
				return false
			}
			all = append(all, a)
		}
	}
	return true
}

func isValidation(v Validation, p ruleAt) bool {
	attrs, got := map[string]string{"type": v.Type, "allowBlank": "1", "showErrorMessage": "1"}, said(p.attrs)
	values := 1
	switch {
	case v.Type == "list":
		if v.Operator != "" {
			return false
		}
	case v.Operator == "between" || v.Operator == "notBetween":
		values = 2
	case v.Operator == "":
		return false
	}
	if v.Operator != "" && v.Operator != "between" {
		attrs["operator"] = v.Operator
	}
	if got["operator"] == "between" {
		delete(got, "operator")
	}
	if v.Error != "" {
		attrs["error"] = v.Error
	}
	if v.Message != "" {
		attrs["prompt"], attrs["showInputMessage"] = v.Message, "1"
	} else {
		delete(got, "showInputMessage") // there is nothing to show
	}
	if len(v.Values) != values || !equalMaps(got, attrs) || !holdsValues(v.Values, p.formulas) || corners(p.areas) != corners([]Area{v.Area}) && slices.ContainsFunc(p.formulas, relative) {
		return false
	}
	for i, k := range p.node.kids {
		if !k.is("formula" + strconv.Itoa(i+1)) {
			return false
		}
	}
	return true
}

// ruleStyles compares the formats rules point to by number. The rules themselves
// are compared with what the number stands for, so the numbers may change, but
// only when nothing else uses them.
func (c *comparer) ruleStyles() {
	if !c.asksRules() {
		return
	}
	list := func(b *book) ([]string, bool) {
		var out []string
		n := b.styles.doc.child("dxfs")
		for _, k := range n.list() {
			s, err := plain(k)
			if err != nil {
				return nil, false
			}
			out = append(out, s)
		}
		return out, n == nil || attrsWithout(n, "count") == ""
	}
	before, ok1 := list(c.a)
	after, ok2 := list(c.b)
	if !ok1 || !ok2 {
		c.add("styles", "the formats of rules can't be read")
		return
	}
	if (c.a.numbersDxf() || c.b.numbersDxf()) && (len(after) < len(before) || !slices.Equal(before, after[:len(before)])) {
		c.add("styles", "the formats a table or a filter points to by number moved")
	}
	known := map[string]bool{}
	for _, s := range before {
		known[s] = true
	}
	for _, s := range c.b.sheets {
		for _, n := range s.rest["conditionalFormatting"] {
			for _, k := range n.kids {
				if i, err := strconv.Atoi(k.get("dxfId")); err == nil && i >= 0 && i < len(after) {
					known[after[i]] = true
				}
			}
		}
	}
	for _, s := range after {
		if !known[s] {
			c.add("styles", "a new format of a rule that no rule uses")
			return
		}
	}
}

// numbersDxf: something other than a rule points to such a format.
func (b *book) numbersDxf() bool {
	var find func(n *node) bool
	find = func(n *node) bool {
		if !n.is("cfRule") {
			for _, a := range n.attrs {
				if strings.HasSuffix(strings.ToLower(a.name), "dxfid") {
					return true
				}
			}
		}
		return slices.ContainsFunc(n.kids, find)
	}
	for _, p := range b.parts {
		if p.doc != nil && find(p.doc) {
			return true
		}
	}
	return false
}
