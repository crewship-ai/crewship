package sheetedit

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// rulesEntry are the conditional formats and validations of one sheet's entry.
type rulesEntry struct {
	formats []ruleEntry
	valid   []validationEntry
}

type ruleEntry struct {
	param string
	sheetproof.Rule
}

type validationEntry struct {
	param string
	sheetproof.Validation
	source string           // the sheet a list takes its items from
	from   *sheetproof.Area // and the cells there
}

const (
	maxRuleText = 255 // a text in a rule, the items of a list, a message
	maxRank     = 1000
)

const operators = `"greater","less","greater_or_equal","less_or_equal","equal","not_equal","between","not_between"`

const rulesSchema = `"conditional_formats":{"type":"array","description":"Looks that follow the values. The first one listed wins, and new ones win over those the sheet has.","items":{"type":"object","additionalProperties":false,"required":["range"],"properties":{"range":{"type":"string"},` +
	`"when":{"type":"string","enum":[` + operators + `,"contains","duplicate","top","bottom","formula","scale"]},` +
	`"value":{"description":"What to compare with: a number or a text, the text for contains, how many for top and bottom, or for formula a formula written for the first cell of range, such as =$C2>$D2."},"to":{"type":"number","description":"The second number of between."},"percent":{"type":"boolean","description":"top and bottom count percent."},` +
	`"colors":{"type":"array","items":{"type":"string"},"description":"For scale: #RRGGBB of the lowest and the highest value, or lowest, middle and highest."},` +
	`"bold":{"type":"boolean"},"italic":{"type":"boolean"},"color":{"type":"string","description":"#RRGGBB"},"fill":{"type":"string","description":"#RRGGBB"},"clear":{"type":"boolean","description":"Take the conditional formats off range. This is done before any is added."}}}},` +
	`"validations":{"type":"array","description":"What a person can type into cells. It replaces the validation they had, and does not check what is in them already.","items":{"type":"object","additionalProperties":false,"required":["range"],"properties":{"range":{"type":"string"},` +
	`"allow":{"type":"string","enum":["list","whole","decimal","date","text_length"]},"items":{"type":"array","items":{"type":"string"},"description":"The items of a list."},"from":{"type":"string","description":"Or the cells that hold them, on any sheet: 'Lists'!A2:A9."},` +
	`"is":{"type":"string","enum":[` + operators + `]},"value":{"description":"The limit: a number, a date as 2026-01-31, or a formula such as =TODAY()."},"to":{"description":"The second limit of between."},` +
	`"message":{"type":"string","description":"Shown when the cell is selected."},"error":{"type":"string","description":"Shown when something else is typed."},"clear":{"type":"boolean","description":"Take the validation off range."}}}},`

// operatorNames: the word of the request, of the engine and of the file.
var operatorNames = map[string][2]string{
	"greater": {"greater", "greaterThan"}, "less": {"less", "lessThan"},
	"greater_or_equal": {"greaterOrEqual", "greaterThanOrEqual"}, "less_or_equal": {"lessOrEqual", "lessThanOrEqual"},
	"equal": {"equal", "equal"}, "not_equal": {"notEqual", "notEqual"},
	"between": {"between", "between"}, "not_between": {"notBetween", "notBetween"},
}

func engineOperator(file string) string {
	for _, names := range operatorNames {
		if names[1] == file {
			return names[0]
		}
	}
	return ""
}

func (p *parser) rules(at string, in rawSheet) (rulesEntry, error) {
	var out rulesEntry
	for i, raw := range in.ConditionalFormats {
		r, err := p.rule(fmt.Sprintf("%s.conditional_formats[%d]", at, i), raw)
		if err != nil {
			return out, err
		}
		out.formats = append(out.formats, r)
	}
	for i, raw := range in.Validations {
		v, err := p.validation(fmt.Sprintf("%s.validations[%d]", at, i), raw)
		if err != nil {
			return out, err
		}
		for _, other := range out.valid {
			if a, b := v.Area, other.Area; (v.Type == "") == (other.Type == "") && a.Col1 <= b.Col2 && b.Col1 <= a.Col2 && a.Row1 <= b.Row2 && b.Row1 <= a.Row2 {
				return out, problem(v.param+".range", "it shares cells with %s; a cell takes one validation", other.param)
			}
		}
		out.valid = append(out.valid, v)
	}
	return out, p.count(at, len(out.formats)+len(out.valid))
}

// ruleText says why a text can't stand in a rule, or "".
func ruleText(s string) string {
	switch {
	case s == "":
		return "a text is needed"
	case !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f || r >= 0xfffe && r <= 0xffff }):
		return "one line of text without control characters is needed"
	case len(utf16.Encode([]rune(s))) > maxRuleText:
		return fmt.Sprintf("Excel takes at most %d characters here", maxRuleText)
	}
	return ""
}

// ruleFormula checks a formula of a rule like one of a cell, and that it stays
// on its sheet: Excel keeps a rule that reads another sheet in a form of its
// own, which is not checked here.
func (p *parser) ruleFormula(param, s string) (sheetproof.Formula, error) {
	v, why := p.value(s)
	f, ok := v.(sheetproof.Formula)
	if why == "" && (!ok || f == "") {
		why = "a formula starting with = is needed"
	}
	if why != "" {
		return "", problem(param, "%s", why)
	}
	if names, _ := sheetproof.SheetNames(string(f)); len(names) > 0 {
		return "", problem(param, "a rule can read only cells of its own sheet; bring the value there with a formula in a cell and name that cell")
	}
	if strings.Contains(quotedText.ReplaceAllString(string(f), ""), "[") {
		return "", problem(param, "a rule can't name the columns of a table; name the cells")
	}
	return f, nil
}

func (p *parser) rule(at string, raw json.RawMessage) (ruleEntry, error) {
	var in struct {
		Range   string   `json:"range"`
		When    *string  `json:"when"`
		Value   any      `json:"value"`
		To      any      `json:"to"`
		Percent *bool    `json:"percent"`
		Colors  []string `json:"colors"`
		Bold    bool     `json:"bold"`
		Italic  bool     `json:"italic"`
		Color   *string  `json:"color"`
		Fill    *string  `json:"fill"`
		Clear   bool     `json:"clear"`
	}
	out := ruleEntry{param: at}
	err := strict(at, raw, &in)
	if err != nil {
		return out, err
	}
	if out.Area, err = p.area(at+".range", in.Range); err != nil {
		return out, err
	}
	look := in.Bold || in.Italic || in.Color != nil || in.Fill != nil
	if in.Clear {
		if look || in.When != nil || in.Value != nil || in.To != nil || in.Percent != nil || in.Colors != nil {
			return out, problem(at+".clear", "it takes the conditional formats off range and goes with nothing else; add new ones in an entry of their own")
		}
		return out, nil
	}
	if in.When == nil {
		return out, problem(at+".when", "say when the cells change their look: greater, less, between, contains, duplicate, top, formula, scale and others")
	}
	when := *in.When
	names, compares := operatorNames[when]
	switch {
	case in.To != nil && when != "between" && when != "not_between":
		return out, problem(at+".to", "it goes only with between and not_between")
	case in.Percent != nil && when != "top" && when != "bottom":
		return out, problem(at+".percent", "it goes only with top and bottom")
	case in.Colors != nil && when != "scale":
		return out, problem(at+".colors", "it goes only with scale; other rules take color and fill")
	case in.Value != nil && (when == "duplicate" || when == "scale"):
		return out, problem(at+".value", "%s compares the cells with each other and takes no value", when)
	case look && when == "scale":
		return out, problem(at+".colors", "a scale takes only colors, not bold, italic, color or fill")
	case !look && when != "scale":
		return out, problem(at, "say how the cells look then: at least one of fill, color, bold and italic")
	}
	switch {
	case compares:
		out.Kind, out.Operator = "cellIs", names[1]
		if in.To != nil || when == "between" || when == "not_between" {
			var limits [2]float64
			for i, v := range []any{in.Value, in.To} {
				if limits[i], err = number(at+[]string{".value", ".to"}[i], v); err != nil {
					return out, err
				}
			}
			if limits[0] > limits[1] {
				return out, problem(at+".to", "it must not be less than value")
			}
			out.Values = []any{limits[0], limits[1]}
			break
		}
		if s, ok := in.Value.(string); ok {
			if when != "equal" && when != "not_equal" {
				return out, problem(at+".value", "a number is needed; a text goes with equal, not_equal and contains")
			}
			if strings.HasPrefix(s, "=") {
				return out, problem(at+".value", "to compare with another cell use when formula, such as =B2=$F$1")
			}
			if why := ruleText(s); why != "" {
				return out, problem(at+".value", "%s", why)
			}
			out.Values = []any{s}
			break
		}
		n, err := number(at+".value", in.Value)
		if err != nil {
			return out, err
		}
		out.Values = []any{n}
	case when == "contains":
		s, _ := in.Value.(string)
		if why := ruleText(s); why != "" {
			return out, problem(at+".value", "%s", why)
		}
		if strings.ContainsAny(s, "?*~") {
			return out, problem(at+".value", "?, * and ~ stand for other characters in this rule, so they can't be looked for")
		}
		if strings.HasPrefix(s, "=") {
			return out, problem(at+".value", "a text to look for can't begin with =")
		}
		out.Kind, out.Values = "containsText", []any{s}
	case when == "duplicate":
		out.Kind = "duplicateValues"
	case when == "top" || when == "bottom":
		n, err := number(at+".value", in.Value)
		out.Kind, out.Bottom, out.Percent = "top10", when == "bottom", in.Percent != nil && *in.Percent
		most := maxRank
		if out.Percent {
			most = 100
		}
		if err != nil || n != math.Trunc(n) || n < 1 || n > float64(most) {
			return out, problem(at+".value", "say how many: a whole number from 1 to %d", most)
		}
		out.Rank = int(n)
	case when == "formula":
		s, ok := in.Value.(string)
		if !ok || !strings.HasPrefix(s, "=") {
			return out, problem(at+".value", "a formula starting with = is needed, written for the first cell of range, such as =$C2>$D2")
		}
		f, err := p.ruleFormula(at+".value", s)
		if err != nil {
			return out, err
		}
		out.Kind, out.Values = "expression", []any{f}
	case when == "scale":
		if len(in.Colors) != 2 && len(in.Colors) != 3 {
			return out, problem(at+".colors", "two colours are needed, of the lowest and the highest value, or three with the middle one")
		}
		out.Kind = "colorScale"
		for i, s := range in.Colors {
			c, err := color(fmt.Sprintf("%s.colors[%d]", at, i), s)
			if err != nil {
				return out, err
			}
			out.Colors = append(out.Colors, *c)
		}
	default:
		return out, problem(at+".when", "it is one of %s, contains, duplicate, top, bottom, formula, scale; icons and data bars are not made here", strings.ReplaceAll(strings.ReplaceAll(operators, `"`, ""), ",", ", "))
	}
	out.Bold, out.Italic = in.Bold, in.Italic
	for _, c := range []struct {
		name string
		in   *string
		out  *string
	}{{"color", in.Color, &out.Color}, {"fill", in.Fill, &out.Fill}} {
		if c.in != nil {
			hex, err := color(at+"."+c.name, *c.in)
			if err != nil {
				return out, err
			}
			*c.out = *hex
		}
	}
	return out, nil
}

func number(param string, v any) (float64, error) {
	text, ok := v.(json.Number)
	if !ok {
		return 0, problem(param, "a number is needed")
	}
	n, why := exactNumber(string(text))
	if why != "" {
		return 0, problem(param, "%s", why)
	}
	return n, nil
}

func (p *parser) validation(at string, raw json.RawMessage) (validationEntry, error) {
	var in struct {
		Range   string   `json:"range"`
		Allow   *string  `json:"allow"`
		Items   []string `json:"items"`
		From    *string  `json:"from"`
		Is      *string  `json:"is"`
		Value   any      `json:"value"`
		To      any      `json:"to"`
		Message *string  `json:"message"`
		Error   *string  `json:"error"`
		Clear   bool     `json:"clear"`
	}
	out := validationEntry{param: at}
	err := strict(at, raw, &in)
	if err != nil {
		return out, err
	}
	if out.Area, err = p.area(at+".range", in.Range); err != nil {
		return out, err
	}
	if in.Clear {
		if in.Allow != nil || in.Items != nil || in.From != nil || in.Is != nil || in.Value != nil || in.To != nil || in.Message != nil || in.Error != nil {
			return out, problem(at+".clear", "it takes the validation off range and goes with nothing else; a new validation replaces the old one by itself")
		}
		return out, nil
	}
	if in.Allow == nil {
		return out, problem(at+".allow", "say what the cells take: list, whole, decimal, date or text_length")
	}
	for _, m := range []struct {
		name string
		in   *string
		out  *string
	}{{"message", in.Message, &out.Message}, {"error", in.Error, &out.Error}} {
		if m.in == nil {
			continue
		}
		if why := ruleText(*m.in); why != "" {
			return out, problem(at+"."+m.name, "%s", why)
		}
		*m.out = *m.in
	}
	if *in.Allow == "list" {
		if in.Is != nil || in.Value != nil || in.To != nil {
			return out, problem(at+".allow", "a list takes items or from, not is, value and to")
		}
		out.Type = "list"
		err = p.list(at, in.Items, in.From, &out)
		return out, err
	}
	kinds := map[string]string{"whole": "whole", "decimal": "decimal", "date": "date", "text_length": "textLength"}
	if out.Type = kinds[*in.Allow]; out.Type == "" {
		return out, problem(at+".allow", "it is one of list, whole, decimal, date, text_length")
	}
	if in.Items != nil || in.From != nil {
		return out, problem(at+".items", "items and from go only with allow list")
	}
	if in.Is == nil {
		return out, problem(at+".is", "say how it is compared: greater, less, greater_or_equal, less_or_equal, equal, not_equal, between or not_between")
	}
	names, ok := operatorNames[*in.Is]
	if !ok {
		return out, problem(at+".is", "it is one of %s", strings.ReplaceAll(strings.ReplaceAll(operators, `"`, ""), ",", ", "))
	}
	out.Operator = names[1]
	limits := []any{in.Value}
	if two := *in.Is == "between" || *in.Is == "not_between"; two {
		limits = append(limits, in.To)
	} else if in.To != nil {
		return out, problem(at+".to", "it goes only with between and not_between")
	}
	var order [2]float64
	known := 0
	for i, v := range limits {
		param := at + []string{".value", ".to"}[i]
		got, n, err := p.limit(param, out.Type, v)
		if err != nil {
			return out, err
		}
		if _, formula := v.(string); !formula || !strings.HasPrefix(v.(string), "=") {
			known++
		}
		order[i], out.Values = n, append(out.Values, got)
	}
	if known == 2 && order[0] > order[1] {
		return out, problem(at+".to", "it must not be less than value")
	}
	return out, nil
}

// limit is one limit of a validation, and its size to compare it with another.
func (p *parser) limit(param, kind string, v any) (any, float64, error) {
	s, text := v.(string)
	if strings.HasPrefix(s, "=") {
		f, err := p.ruleFormula(param, s)
		return f, 0, err
	}
	if kind == "date" {
		d, err := time.Parse("2006-01-02", s)
		if !text || err != nil || d.Year() < 1901 {
			return nil, 0, problem(param, "a date is written 2026-01-31, or as a formula such as =TODAY()")
		}
		// As a formula it is the same day whichever year the workbook counts from.
		return sheetproof.Formula(fmt.Sprintf("DATE(%d,%d,%d)", d.Year(), d.Month(), d.Day())), float64(d.Unix()), nil
	}
	n, err := number(param, v)
	if err != nil {
		return nil, 0, err
	}
	if kind != "decimal" && n != math.Trunc(n) {
		return nil, 0, problem(param, "a whole number is needed")
	}
	if kind == "textLength" && (n < 0 || n > maxText) {
		return nil, 0, problem(param, "a cell holds 0 to %d characters", maxText)
	}
	return n, n, nil
}

const listInCells = "; write the items into cells and name those in from"

func (p *parser) list(at string, items []string, from *string, out *validationEntry) error {
	if (from == nil) == (len(items) == 0) {
		return problem(at+".items", "a list needs either its items or from, the cells that hold them")
	}
	if from != nil {
		sheet, area, ok := address(*from, "")
		a, err := p.area(at+".from", area)
		if !ok || err != nil || a.Col1 != a.Col2 && a.Row1 != a.Row2 {
			return problem(at+".from", "cells of one column or one row are needed, such as 'Lists'!A2:A9")
		}
		out.source, out.from = sheet, &a
		return nil
	}
	for i, s := range items {
		param := fmt.Sprintf("%s.items[%d]", at, i)
		switch why := ruleText(s); {
		case why != "":
			return problem(param, "%s", why)
		case strings.Contains(s, ","):
			return problem(param, "a comma would make two items of it%s", listInCells)
		case strings.TrimSpace(s) != s:
			return problem(param, "an item can't begin or end with a blank")
		case strings.HasPrefix(s, "="):
			return problem(param, "an item can't begin with =%s", listInCells)
		}
	}
	all := strings.Join(items, ",")
	// A quotation mark is written twice in the file.
	if n := len(utf16.Encode([]rune(all))) + strings.Count(all, `"`); n > maxRuleText {
		return problem(at+".items", "Excel takes at most %d characters for all items with the commas between them, these have %d%s", maxRuleText, n, listInCells)
	}
	out.Values = []any{all}
	return nil
}

// engineValue is a value of a rule as the engine takes it.
func engineValue(v any) any {
	switch v := v.(type) {
	case sheetproof.Formula:
		return "=" + string(v)
	case string:
		return engineText(v)
	}
	return v
}

func engineText(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// rules adds and takes off conditional formats and validations. merged are the
// merged areas the sheet will have.
func (p *planner) rules(t *target, merged []sheetproof.Area) error {
	r, name := t.entry.rules, t.name()
	if len(r.formats)+len(r.valid) == 0 {
		return nil
	}
	var had sheetproof.Rules
	if t.outline != nil {
		had = t.outline.Rules
		if t.outline.Locks.On {
			field := ".conditional_formats"
			if len(r.formats) == 0 {
				field = ".validations"
			}
			return locked(t.entry.param+field, "sheet %q is protected, so its conditional formats and validations can't be changed", t.before)
		}
	}
	for field, stop := range map[string]bool{".conditional_formats": len(r.formats) > 0 && (had.NewerFormats || had.Unread), ".validations": len(r.valid) > 0 && (had.NewerValidations || had.Unread)} {
		if stop {
			return problem(t.entry.param+field, "sheet %q has rules of a kind that can't be checked here, so nothing is added to them or taken off", t.before)
		}
	}
	at := func(a sheetproof.Area) string { return sheetproof.Quoted(name, a.String()) }
	// off settles what becomes of the rules there are when a is taken off them.
	off := func(param, what string, a sheetproof.Area, rules []sheetproof.RuleSpot) (bool, error) {
		found := false
		for _, s := range rules {
			some, all := s.Meets(a)
			// The engine takes a conditional format away from all its cells.
			if some && !all && (s.Relative || what == "conditional format") {
				return false, problem(param, "a %s that covers these cells also covers others (%s) and can only be taken off all of them at once", what, spots(s))
			}
			found = found || some
		}
		return found, nil
	}
	shown := func(param string, a sheetproof.Area) error {
		for _, m := range merged {
			if a.Col1 <= m.Col2 && m.Col1 <= a.Col2 && a.Row1 <= m.Row2 && m.Row1 <= a.Row2 && (m.Col1 < a.Col1 || m.Row1 < a.Row1 || m.Col2 > a.Col2 || m.Row2 > a.Row2) {
				return problem(param, "it takes only a part of the merged area %s; name all of it", m)
			}
		}
		return nil
	}
	for _, f := range r.formats {
		if f.Kind != "" {
			continue
		}
		found, err := off(f.param+".range", "conditional format", f.Area, had.Formats)
		if err != nil {
			return err
		}
		if !found {
			return problem(f.param+".range", "no conditional format covers these cells")
		}
		p.do(f.param, "home.clearRules", map[string]any{"range": at(f.Area)})
		p.Deleted = append(p.Deleted, "the conditional formats of "+at(f.Area))
		t.changes.Rules = append(t.changes.Rules, f.Rule)
	}
	// The engine puts a new rule above the others, so the first one goes last.
	for _, f := range slices.Backward(r.formats) {
		if f.Kind == "" {
			continue
		}
		if err := shown(f.param+".range", f.Area); err != nil {
			return err
		}
		p.do(f.param, "home.conditionalFormat", map[string]any{"range": at(f.Area), "rule": engineRule(f.Rule)})
	}
	for _, f := range r.formats {
		if f.Kind != "" {
			t.changes.Rules = append(t.changes.Rules, f.Rule)
		}
	}
	for _, takes := range []bool{true, false} {
		for _, v := range r.valid {
			if (v.Type == "") != takes {
				continue
			}
			found, err := off(v.param+".range", "validation", v.Area, had.Validations)
			if err != nil {
				return err
			}
			if takes {
				if !found {
					return problem(v.param+".range", "no validation covers these cells")
				}
				p.do(v.param, "data.validation", map[string]any{"range": at(v.Area), "type": "any", "clear": true})
			} else {
				if err := shown(v.param+".range", v.Area); err != nil {
					return err
				}
				if v.from != nil {
					source := ""
					if v.source != "" {
						s, err := p.after(v.param+".from", v.source)
						if err != nil {
							return err
						}
						if s != t {
							source = sheetproof.Quoted(s.name(), "")
						}
					}
					fixed := func(col, row int) string { return "$" + sheetproof.ColumnName(col) + "$" + strconv.Itoa(row) }
					cells := fixed(v.from.Col1, v.from.Row1)
					if v.from.Col1 != v.from.Col2 || v.from.Row1 != v.from.Row2 {
						cells += ":" + fixed(v.from.Col2, v.from.Row2)
					}
					v.Values = []any{sheetproof.Formula(source + cells)}
				}
				p.do(v.param, "data.validation", engineValidation(v.Validation, at(v.Area)))
			}
			if found {
				p.Deleted = append(p.Deleted, "the validation that was on "+at(v.Area))
			}
			t.changes.Validations = append(t.changes.Validations, v.Validation)
		}
	}
	return nil
}

func spots(s sheetproof.RuleSpot) string {
	var out []string
	for i, a := range s.Areas {
		if i == 5 {
			out = append(out, "…")
			break
		}
		out = append(out, a.String())
	}
	return strings.Join(out, " ")
}

func engineRule(r sheetproof.Rule) map[string]any {
	rule := map[string]any{}
	switch r.Kind {
	case "cellIs":
		rule["type"], rule["operator"], rule["value"] = "cellIs", engineOperator(r.Operator), engineValue(r.Values[0])
		if len(r.Values) == 2 {
			rule["value2"] = engineValue(r.Values[1])
		}
	case "containsText":
		rule["type"], rule["text"] = "containsText", r.Values[0]
	case "duplicateValues":
		rule["type"] = "duplicate"
	case "top10":
		rule["type"], rule["rank"], rule["bottom"], rule["percent"] = "top10", r.Rank, r.Bottom, r.Percent
	case "expression":
		rule["type"], rule["formula"] = "expression", engineValue(r.Values[0])
	case "colorScale":
		stops := []map[string]any{{"type": "min"}, {"type": "percentile", "value": 50}, {"type": "max"}}
		if len(r.Colors) == 2 {
			stops = slices.Delete(stops, 1, 2)
		}
		for i, c := range r.Colors {
			stops[i]["color"] = "#" + c
		}
		return map[string]any{"type": "colorScale", "stops": stops}
	}
	style, font := map[string]any{}, map[string]any{}
	if r.Bold {
		font["bold"] = true
	}
	if r.Italic {
		font["italic"] = true
	}
	if r.Color != "" {
		font["color"] = "#" + r.Color
	}
	if len(font) > 0 {
		style["font"] = font
	}
	if r.Fill != "" {
		style["fill"] = "#" + r.Fill
	}
	rule["style"] = style
	return rule
}

func engineValidation(v sheetproof.Validation, area string) map[string]any {
	out := map[string]any{"range": area, "type": v.Type, "ignoreBlank": true, "errorStyle": "stop"}
	if v.Type == "list" {
		out["dropdown"] = true
	} else {
		out["operator"] = engineOperator(v.Operator)
	}
	for i, x := range v.Values {
		text := ""
		switch x := x.(type) {
		case sheetproof.Formula:
			text = "=" + string(x)
		case float64:
			text = strconv.FormatFloat(x, 'f', -1, 64)
		case string:
			// Without quotation marks the engine takes a single item for a name.
			text = engineText(x)
		}
		out["formula"+strconv.Itoa(i+1)] = text
	}
	if v.Message != "" {
		out["inputMessage"] = v.Message
	}
	if v.Error != "" {
		out["errorMessage"] = v.Error
	}
	return out
}
