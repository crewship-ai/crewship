package sheetedit

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Entry is what a text was probably meant as.
type Entry struct {
	Kind string // "a number", "an amount", "a percentage" or "a date"
	// Send is how to send it as a value, "" when that is not clear.
	Send string
	// Sure: hardly anything but a value is written like this. 1.5 can be the
	// number of a chapter, 1 234 a code, and a date the label of a chart.
	Sure bool
}

const (
	groups   = `[1-9]\d{0,2}(?:[ \x{a0}\x{202f}]\d{3})+|[1-9]\d{0,2}(?:\.\d{3})+`
	european = `[+-]?(?:0|[1-9]\d*|` + groups + `),\d+`
	american = `[+-]?(?:[1-9]\d{0,2}(?:,\d{3})+(?:\.\d+)?|(?:0|[1-9]\d*)\.\d+)`
	whole    = `-?(?:0|[1-9]\d*|` + groups + `)(?:,-{1,2})?`
	anyValue = `(` + european + `|` + american + `|` + whole + `)`
	currency = `(?:Kč|CZK|€|EUR|zł|PLN|\$|USD|£|GBP)`
)

var (
	entryAmount  = regexp.MustCompile(`^(?:` + anyValue + `[ \x{a0}\x{202f}]?` + currency + `|` + currency + `[ \x{a0}\x{202f}]?` + anyValue + `)$`)
	entryPercent = regexp.MustCompile(`^` + anyValue + `[ \x{a0}\x{202f}]?%$`)
	entryComma   = regexp.MustCompile(`^(?:` + european + `|` + american + `|` + whole + `)$`)
	entryDate    = regexp.MustCompile(`^(?:(\d{1,2})\. ?(\d{1,2})\. ?(\d{4})|(\d{4})-(\d{2})-(\d{2}))$`)
	// One sort of sign before three digits: thousands in one country, decimals in another.
	entryUnclear = regexp.MustCompile(`^[+-]?[1-9]\d{0,2}(?:,\d{3}|\.\d{3})$`)
	entrySpaces  = strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "")
)

// EntryOf says what a text was probably meant as; ok is false for any other text.
func EntryOf(text string) (e Entry, ok bool) {
	if len(text) > 60 {
		return e, false
	}
	text = strings.TrimSpace(text)
	if m := entryDate.FindStringSubmatch(text); m != nil {
		var y, mo, d int
		if m[1] != "" {
			_, _ = fmt.Sscan(m[1]+" "+m[2]+" "+m[3], &d, &mo, &y)
		} else {
			_, _ = fmt.Sscan(strings.TrimLeft(m[4], "0")+" "+strings.TrimPrefix(m[5], "0")+" "+strings.TrimPrefix(m[6], "0"), &y, &mo, &d)
		}
		if y < 1900 || y > 2199 || mo < 1 || mo > 12 || d < 1 || d > 31 {
			return e, false
		}
		return Entry{Kind: "a date", Send: fmt.Sprintf("=DATE(%d,%d,%d)", y, mo, d)}, true
	}
	if m := entryAmount.FindStringSubmatch(text); m != nil {
		return Entry{"an amount", entryNumber(m[1] + m[2]), true}, true
	}
	if m := entryPercent.FindStringSubmatch(text); m != nil {
		send := entryNumber(m[1])
		if send != "" {
			send += "/100"
		}
		return Entry{"a percentage", send, true}, true
	}
	if !entryComma.MatchString(text) {
		return e, false
	}
	// Digits alone are as often a code, a year or a phone number.
	return Entry{"a number", entryNumber(text), strings.Contains(text, ",")}, true
}

// entryNumber writes a number the way a request takes it.
func entryNumber(text string) string {
	text = strings.TrimPrefix(strings.TrimRight(entrySpaces.Replace(text), "-"), "+")
	if entryUnclear.MatchString(text) {
		return ""
	}
	text = strings.TrimRight(text, ",")
	comma, point := strings.LastIndex(text, ","), strings.LastIndex(text, ".")
	switch {
	case comma > point && strings.Count(text, ",") == 1: // 1.234,5
		return strings.ReplaceAll(strings.ReplaceAll(text, ".", ""), ",", ".")
	case comma >= 0: // 1,234.5
		return strings.ReplaceAll(text, ",", "")
	case strings.Count(text, ".") > 1: // 1.234.567
		return strings.ReplaceAll(text, ".", "")
	}
	return text
}

var (
	entryQuoted  = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'!`)
	entryCounted = regexp.MustCompile(`(?i)[-+*/^<>]|\b(?:SUM|SUMPRODUCT|AVERAGE|MEDIAN|MIN|MAX|PRODUCT|SUBTOTAL|AGGREGATE|COUNT|STDEV|VAR|NPV|DAYS|DATEDIF|NETWORKDAYS|YEAR|MONTH|DAY)\s*\(`)
)

// counts: the formula calculates with what it reads. A formula that looks up a
// code or joins texts is right with a text.
func counts(formula string) bool {
	return entryCounted.MatchString(entryQuoted.ReplaceAllString(formula, ""))
}

// how says what to send instead of the text.
func (e Entry) how() string {
	switch {
	case e.Send == "":
		return "it can be read in two ways, so send the number that is meant, without quotes and with a decimal point"
	case e.Kind == "a number":
		return "send " + e.Send + " without quotes"
	case e.Kind == "a date":
		return "send " + e.Send + " and give it a date format"
	case e.Kind == "a percentage":
		return "send =" + e.Send + " and give it a percentage format"
	}
	return "send " + e.Send + " without quotes and put the currency into the number format"
}

// Text is a text written into a cell.
type Text struct {
	sheetproof.Place
	Text string
}

// TextInsteadOfValue finds texts among those written that were probably meant
// as values. refusal is the first that a formula of the file reads: it would
// be left out of a total, and nothing would show it. told are the others.
func TextInsteadOfValue(ctx context.Context, file []byte, written []Text) (refusal string, told []string, err error) {
	entries := map[sheetproof.Place]Entry{}
	texts := map[sheetproof.Place]string{}
	var cells []sheetproof.Place
	for _, t := range written {
		if e, ok := EntryOf(t.Text); ok {
			if _, twice := entries[t.Place]; !twice {
				cells = append(cells, t.Place)
			}
			entries[t.Place], texts[t.Place] = e, t.Text
		}
	}
	if len(cells) == 0 {
		return "", nil, nil
	}
	readers, err := sheetresults.Readers(ctx, file, at(cells), func(c sheetresults.Cell, formula string) bool {
		return entries[place(c)].Sure || counts(formula)
	})
	if err != nil {
		return "", nil, err
	}
	for _, p := range cells {
		e := entries[p]
		if r, read := readers[sheetresults.Cell{Sheet: p.Sheet, Column: p.Col, Row: p.Row}]; read {
			return fmt.Sprintf("%s would hold %q as text, and the formula =%s in %s reads it: a total leaves text out without a word; %s", p, texts[p], short(r.Formula), place(r.Cell), e.how()), nil, nil
		}
		if e.Sure || e.Kind == "a date" {
			told = append(told, fmt.Sprintf("%s %q; if it is %s, %s", p, texts[p], e.Kind, e.how()))
		}
	}
	return "", told, nil
}

func place(c sheetresults.Cell) sheetproof.Place {
	return sheetproof.Place{Sheet: c.Sheet, Col: c.Column, Row: c.Row}
}

func at(places []sheetproof.Place) []sheetresults.Cell {
	out := make([]sheetresults.Cell, len(places))
	for i, p := range places {
		out[i] = sheetresults.Cell{Sheet: p.Sheet, Column: p.Col, Row: p.Row}
	}
	return out
}

func written(change sheetproof.Change) []Text {
	var out []Text
	for _, s := range change.Sheets {
		for _, c := range s.Cells {
			if text, ok := c.Value.(string); ok {
				out = append(out, Text{sheetproof.Place{Sheet: s.Name, Col: c.Col, Row: c.Row}, text})
			}
		}
	}
	return out
}
