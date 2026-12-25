package sheetproof

import (
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// look is a cell format as elements, for the parts a change replaces.
type look struct {
	number                    string // the code, or "built in 14"
	extended                  bool   // the number format carries more than its code
	font, fill, border, align *node
}

// builtIn are the number formats a file may name by number only.
var builtIn = map[string]string{
	"0": "General", "1": "0", "2": "0.00", "3": "#,##0", "4": "#,##0.00", "9": "0%", "10": "0.00%", "11": "0.00E+00",
	"12": "# ?/?", "13": "# ??/??", "14": "m/d/yyyy", "20": "h:mm", "21": "h:mm:ss", "49": "@",
}

func (l look) code() string {
	if id, ok := strings.CutPrefix(l.number, "built in "); ok {
		return builtIn[id]
	}
	return l.number
}

func parts(n *node) map[string]string {
	out := map[string]string{}
	if n == nil {
		return out
	}
	for _, k := range n.kids {
		s, err := plain(k)
		if err != nil || out[k.name] != "" {
			s = "?" // never equal to what was asked for
		}
		out[k.name] += s
	}
	return out
}

func val(name, attribute, value string) string {
	n := &node{space: nsMain, name: name}
	if attribute != "" {
		n.attrs = []attr{{name: attribute, value: value}}
	}
	s, _ := plain(n)
	return s
}

func sameMap(a, b map[string]string) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

func applied(n *node, name string) bool {
	v, ok := n.attr(name)
	return !ok || v == "1" || v == "true"
}

// wrongFormat is wrongLook for a cell that keeps its own format.
func (c *comparer) wrongFormat(old, now int, r ref, formats []Format, breaks bool, formula string) string {
	return c.wrongLook(old, old, now, r, formats, breaks, formula)
}

// wrongLook says which part of a cell's format is neither what it was nor
// what the change made of it. formula is the
// one written into it, or "": one that gives a date brings the date format.
// The number format was the one of number, the rest that of old.
func (c *comparer) wrongLook(old, number, now int, r ref, formats []Format, breaks bool, formula string) string {
	var free [facets]bool
	x, y := c.a.looks[old], c.b.looks[now]
	x.number, x.extended = c.a.looks[number].number, c.a.looks[number].extended
	code, coded := "", false
	font, fill, side, align := parts(x.font), "", parts(x.border), map[string]string{}
	if x.align != nil {
		for _, a := range x.align.attrs {
			align[a.name] = a.value
		}
	}
	family := false
	for i := range formats {
		f := &formats[i]
		if !f.holds(r) {
			continue
		}
		if f.Number != nil {
			code, coded = *f.Number, true
		}
		for name, on := range map[string]*bool{"b": f.Bold, "i": f.Italic, "u": f.Underline} {
			if on != nil {
				free[facetFont] = true
				if delete(font, name); *on {
					font[name] = val(name, "", "")
				}
			}
		}
		if f.Color != nil {
			free[facetFont], font["color"] = true, val("color", "rgb", "FF"+*f.Color)
		}
		if f.Size != nil {
			free[facetFont], font["sz"] = true, val("sz", "val", strconv.FormatFloat(*f.Size, 'f', -1, 64))
		}
		if f.FontName != nil {
			free[facetFont], font["name"], family = true, val("name", "val", *f.FontName), true
		}
		if f.Fill != nil {
			free[facetFill], fill = true, *f.Fill
		}
		if b := f.Border; b != nil {
			for name, edge := range map[string]bool{"left": r.col == f.Col1, "right": r.col == f.Col2, "top": r.row == f.Row1, "bottom": r.row == f.Row2} {
				if b.Edges == "all" || edge && (b.Edges == "outside" || b.Edges == name) {
					line := &node{space: nsMain, name: name, attrs: []attr{{name: "style", value: b.Style}}, kids: []*node{{space: nsMain, name: "color", attrs: []attr{{name: "indexed", value: "64"}}}}}
					if b.Color != "" {
						line.kids[0].attrs = []attr{{name: "rgb", value: "FF" + b.Color}}
					}
					free[facetBorder] = true
					side[name], _ = plain(line)
				}
			}
		}
		for name, v := range map[string]*string{"horizontal": f.Horizontal, "vertical": f.Vertical} {
			if v != nil {
				free[facetAlign], align[name] = true, *v
			}
		}
		if f.Wrap != nil {
			free[facetAlign], align["wrapText"] = true, "0"
			if *f.Wrap {
				align["wrapText"] = "1"
			}
		}
	}
	if coded {
		free[facetNumber] = true
		if y.code() != code || y.extended {
			return "its number format is not the one asked for"
		}
	} else if brought := broughtFormat(formula); formula != "" && x.code() == "General" && y.number != x.number {
		if brought == "" || y.number != "built in "+brought {
			return wrongBrought
		}
		free[facetNumber] = true // =DATE(2026;1;2) shows a date
	}
	if free[facetFont] {
		got := parts(y.font)
		// The theme's font stays the same font, only named directly. A font that
		// is not the one the theme names would change.
		sameFont := font["name"] == val("name", "val", c.a.themeFont(x.font.child("scheme").get("val")))
		for _, name := range []string{"scheme", "family", "charset"} {
			if name == "scheme" && (got[name] == "" && sameFont || got[name] == font[name]) || family {
				delete(font, name)
				delete(got, name)
			}
		}
		if !sameMap(font, got) {
			return "its font is not the one asked for"
		}
	}
	if free[facetFill] {
		pattern := parts(y.fill)
		want := &node{space: nsMain, name: "patternFill", attrs: []attr{{name: "patternType", value: "none"}}}
		if fill != "" {
			want.attrs[0].value = "solid"
			want.kids = []*node{{space: nsMain, name: "fgColor", attrs: []attr{{name: "rgb", value: "FF" + fill}}}, {space: nsMain, name: "bgColor", attrs: []attr{{name: "indexed", value: "64"}}}}
		}
		s, _ := plain(want)
		if len(pattern) != 1 || pattern["patternFill"] != s {
			return "its fill is not the one asked for"
		}
	}
	if free[facetBorder] {
		got := parts(y.border)
		for _, name := range []string{"left", "right", "top", "bottom", "diagonal"} {
			for _, m := range []map[string]string{side, got} {
				if m[name] == val(name, "", "") {
					delete(m, name)
				}
			}
		}
		if !sameMap(side, got) || attrsOf(x.border) != attrsOf(y.border) {
			return "its border is not the one asked for"
		}
	}
	got := map[string]string{}
	if y.align != nil {
		for _, a := range y.align.attrs {
			got[a.name] = a.value
		}
	}
	if breaks && align["wrapText"] == "" && got["wrapText"] == "1" {
		free[facetAlign], align["wrapText"] = true, "1" // a text of several lines shows them
	}
	if free[facetAlign] {
		for _, m := range []map[string]string{align, got} {
			for name, usual := range map[string]string{"wrapText": "0", "vertical": "bottom", "horizontal": "general"} {
				if m[name] == usual {
					delete(m, name)
				}
			}
		}
		if !sameMap(align, got) {
			return "its alignment is not the one asked for"
		}
	}
	f, g := c.a.formats[old], c.b.formats[now]
	f[facetNumber] = c.a.formats[number][facetNumber]
	for i, name := range [facets]string{"number format", "font", "fill", "border", "alignment", "protection", "cell style"} {
		if f[i] != g[i] && !free[i] {
			return "the " + name + " differs"
		}
		if free[i] && c.b.off[now][i] {
			return "its " + name + " is switched off"
		}
	}
	return ""
}

func attrsOf(n *node) string {
	if n == nil {
		return ""
	}
	return attrsWithout(n)
}

// brings are the functions after which the engine gives a cell without a
// format of its own the built-in format of a date or a time.
var brings = map[string]string{"DATE": "14", "TODAY": "14", "EDATE": "14", "EOMONTH": "14", "WORKDAY": "14", "NOW": "22", "TIME": "18"}

const wrongBrought = `the formula would bring a date format of its own; give this cell a format in formats, with "number": "[h]:mm" for hours in all, "h:mm" for a time, "0.00" for a plain number or "d.m.yyyy" for a date`

// broughtFormat is the built-in format a formula brings, or "". The formula is
// one of these functions, with days added or taken; anything else that begins
// with one, such as the days between two dates, is no date.
func broughtFormat(formula string) string {
	name, rest, ok := strings.Cut(strings.TrimSpace(formula), "(")
	format := brings[strings.ToUpper(strings.TrimSpace(name))]
	if !ok || format == "" {
		return ""
	}
	depth, text := 1, false
	for i := 0; i < len(rest); i++ {
		switch b := rest[i]; {
		case b == '"':
			text = !text
		case text:
		case b == '(':
			depth++
		case b == ')':
			if depth--; depth == 0 {
				rest = strings.TrimSpace(rest[i+1:])
				if rest == "" || (rest[0] == '+' || rest[0] == '-') && len(rest) > 1 && strings.Trim(rest[1:], "0123456789") == "" {
					return format
				}
				return ""
			}
		}
	}
	return ""
}

// wrongValue says whether a written cell holds anything else than was written.
func wrongValue(want any, now *cell) string {
	const wrong = "it does not hold what was written"
	if f, ok := want.(Formula); ok {
		if now.formula == nil || len(now.formula.attrs) > 0 || len(now.formula.kids) > 0 {
			return "it does not hold the formula written"
		}
		a, ok1 := canonical(string(f))
		b, ok2 := canonical(now.formula.text)
		if !ok1 || !ok2 || a != b {
			return "it does not hold the formula written"
		}
		return ""
	}
	if now.formula != nil {
		return wrong
	}
	switch v := want.(type) {
	case nil:
		if now.value == "" {
			return ""
		}
	case bool:
		if v && now.value == "b:1" || !v && now.value == "b:0" {
			return ""
		}
	case float64:
		if n, ok := now.number(); ok && n == v {
			return ""
		}
	case string:
		if v != "" && now.value == textItem(v) {
			return ""
		}
	}
	return wrong
}

func (c *cell) number() (float64, bool) {
	s, ok := strings.CutPrefix(c.value, "n:")
	n, err := strconv.ParseFloat(s, 64)
	return n, ok && err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// textItem is how readBook keeps a text without formatting of its own.
func textItem(s string) string {
	n := &node{space: nsMain, name: "t", text: escapeText(s)}
	if s != strings.Join(strings.Fields(s), " ") {
		n.attrs = []attr{{space: nsXML, name: "space", value: "preserve"}}
	}
	text, _ := plain(n)
	return "text" + text
}

// escapeText: a text that looks like an escaped character is escaped itself.
func escapeText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '_' && i+7 <= len(s) && s[i+1] == 'x' && s[i+6] == '_' && strings.Trim(s[i+2:i+6], "0123456789abcdefABCDEF") == "" {
			b.WriteString("_x005F")
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// canonical writes a formula one way: names in capitals, numbers and sheet
// names in one form, no blanks. A blank that can mean an intersection stays.
func canonical(formula string) (string, bool) {
	mapped, ok := sheetRefs(formula, strings.ToLower)
	if !ok {
		return "", false
	}
	var b strings.Builder
	word := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(`_.\$`, r)
	}
	last := rune(0)
	blank := false
	for i := 0; i < len(mapped); {
		r, size := utf8.DecodeRuneInString(mapped[i:])
		if unicode.IsSpace(r) {
			blank = true
			i += size
			continue
		}
		if blank && (word(last) || last == ')' || last == '\'' || last == '"') && (word(r) || r == '(' || r == '\'' || r == '"') {
			b.WriteByte(' ')
		}
		blank = false
		switch {
		case r == '"' || r == '\'':
			j := i + 1
			for j < len(mapped) {
				if mapped[j] == byte(r) {
					if j+1 >= len(mapped) || mapped[j+1] != byte(r) {
						break
					}
					j++
				}
				j++
			}
			if j >= len(mapped) {
				return "", false
			}
			b.WriteString(mapped[i : j+1])
			i, last = j+1, r
		case word(r):
			j := i
			for j < len(mapped) {
				q, n := utf8.DecodeRuneInString(mapped[j:])
				if !word(q) {
					break
				}
				last = q
				j += n
			}
			text := strings.ToUpper(mapped[i:j])
			for _, prefix := range []string{"_XLFN.", "_XLWS."} {
				text = strings.TrimPrefix(text, prefix)
			}
			if n, err := strconv.ParseFloat(text, 64); err == nil && strings.Trim(text, "0123456789.") == "" {
				text = strconv.FormatFloat(n, 'g', -1, 64)
			}
			b.WriteString(text)
			i = j
		default:
			b.WriteRune(r)
			i, last = i+size, r
		}
	}
	return b.String(), true
}
