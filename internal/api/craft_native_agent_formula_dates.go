package api

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The engine reads a text such as "5.6.2026" with the month first wherever a
// formula needs a number: as 6 May, where most of Europe writes 5 June. Nothing
// in the workbook shows it afterwards, so an agent may not write one there.

var (
	formulaDateText  = regexp.MustCompile(`^\s*([0-9]{1,2})\s*[./-]\s*([0-9]{1,2})\s*[./-]\s*(?:[0-9]{4}|[0-9]{2})\.?(?:\s+[0-9]{1,2}:.*)?\s*$`)
	formulaDayText   = regexp.MustCompile(`^\s*([0-9]{1,2})\s*[/-]\s*([0-9]{1,2})\s*$`) // without a year; "5.6" is a number
	formulaCriterion = regexp.MustCompile(`^\s*(?:<=|>=|<>|<|>|=)`)
)

// ambiguousDate: the text is a date that is another day with the month first.
func ambiguousDate(text string) bool {
	m := formulaDateText.FindStringSubmatch(text)
	if m == nil {
		m = formulaDayText.FindStringSubmatch(text)
	}
	if m == nil {
		return false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return a != b && a >= 1 && a <= 12 && b >= 1 && b <= 12
}

func formulaNameSet(names string) map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Fields(names) {
		set[name] = true
	}
	return set
}

var (
	// formulaKeepsText are the functions that use a text argument as the text it
	// is. Every other function may read it as a number.
	formulaKeepsText = formulaNameSet(`CHOOSE CONCAT CONCATENATE COUNTA EXACT FIND HLOOKUP IF IFERROR IFNA IFS
		ISBLANK ISERR ISERROR ISNA ISNUMBER ISTEXT LEFT LEN LOWER MATCH MID PROPER REPLACE REPT RIGHT SEARCH
		SUBSTITUTE SWITCH TEXTJOIN TRIM UPPER VLOOKUP XLOOKUP XMATCH`)
	// formulaCriteria compare cells with a text that may begin with < or >.
	formulaCriteria = formulaNameSet(`AVERAGEIF AVERAGEIFS COUNTIF COUNTIFS MAXIFS MINIFS SUMIF SUMIFS`)
)

type formulaToken struct {
	kind byte   // 't' a text, 'f' a function with its bracket, else the character, 'x' for the rest
	text string // of a text, or the function's name
}

func formulaTokens(formula string) []formulaToken {
	var out []formulaToken
	runes := []rune(strings.TrimPrefix(strings.TrimSpace(formula), "="))
	quoted := func(i int) (string, int) {
		var text strings.Builder
		quote := runes[i]
		for i++; i < len(runes); i++ {
			if runes[i] == quote {
				if i+1 >= len(runes) || runes[i+1] != quote {
					break
				}
				i++
			}
			text.WriteRune(runes[i])
		}
		return text.String(), i
	}
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; {
		case r == ' ':
		case r == '"':
			text, end := quoted(i)
			out, i = append(out, formulaToken{'t', text}), end
		case r == '\'':
			_, end := quoted(i)
			out, i = append(out, formulaToken{kind: 'x'}), end
		case isFormulaNamePart(r):
			j := i
			for j < len(runes) && isFormulaNamePart(runes[j]) {
				j++
			}
			k := j
			for k < len(runes) && runes[k] == ' ' {
				k++
			}
			if k < len(runes) && runes[k] == '(' && isFormulaNameStart(r) {
				out, i = append(out, formulaToken{'f', strings.ToUpper(string(runes[i:j]))}), k
			} else {
				out, i = append(out, formulaToken{kind: 'x'}), j-1
			}
		case r < 0x80:
			out = append(out, formulaToken{kind: byte(r)})
		default:
			out = append(out, formulaToken{kind: 'x'})
		}
	}
	return out
}

// formulaAmbiguousDate is the first text of a formula that the engine would read
// as a date with the month first, or "": one that stands beside an arithmetic
// operator, one a function takes as a number, and one a condition compares with.
// It does not see a date put together from pieces, taken from a cell, or handed
// on by a function such as IF.
func formulaAmbiguousDate(formula string) string {
	tokens := formulaTokens(formula)
	at := func(i int) byte {
		if i < 0 || i >= len(tokens) {
			return 0
		}
		return tokens[i].kind
	}
	var open []string // the functions around, "" for a plain bracket
	for i, t := range tokens {
		switch t.kind {
		case 'f', '(':
			open = append(open, t.text)
		case ')':
			if len(open) > 0 {
				open = open[:len(open)-1]
			}
		case 't':
			around := ""
			if n := slices.IndexFunc(reversed(open), func(name string) bool { return name != "" }); n >= 0 {
				around = open[len(open)-1-n]
			}
			if formulaCriteria[around] {
				// "1/2" alone may be a label the cells hold.
				if ambiguousDate(formulaCriterion.ReplaceAllString(t.text, "")) && !formulaDayText.MatchString(t.text) {
					return t.text
				}
				continue
			}
			if !ambiguousDate(t.text) {
				continue
			}
			from, to := i-1, i+1
			for at(from) == '(' && at(to) == ')' {
				from, to = from-1, to+1
			}
			alone := (at(from) == 'f' || at(from) == ',') && (at(to) == ')' || at(to) == ',')
			if strings.IndexByte("+-*/^", at(from)) >= 0 || strings.IndexByte("+-*/^%", at(to)) >= 0 || alone && !formulaKeepsText[around] {
				return t.text
			}
		}
	}
	return ""
}

func reversed(list []string) []string {
	out := slices.Clone(list)
	slices.Reverse(out)
	return out
}
