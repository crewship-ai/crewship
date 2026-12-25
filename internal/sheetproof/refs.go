package sheetproof

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	lastRow = 1048576
	lastCol = 16384
)

// span is one reference a formula writes: a cell, an area, whole rows or whole
// columns. fixed says which of its col, row, col, row have a $ before them.
type span struct {
	Area
	fixed      [4]bool
	two        bool // written with a colon
	rows, cols bool // whole rows, whole columns
}

func (s span) String() string {
	part := func(col, row int, fixed []bool) string {
		out := ""
		if !s.rows {
			if fixed[0] {
				out = "$"
			}
			out += ColumnName(col)
		}
		if !s.cols {
			if fixed[1] {
				out += "$"
			}
			out += strconv.Itoa(row)
		}
		return out
	}
	out := part(s.Col1, s.Row1, s.fixed[:2])
	if s.two {
		out += ":" + part(s.Col2, s.Row2, s.fixed[2:])
	}
	return out
}

var (
	cellText = regexp.MustCompile(`^(\$?)([A-Za-z]{1,3})(\$?)([1-9][0-9]{0,6})`)
	colsText = regexp.MustCompile(`^(\$?)([A-Za-z]{1,3}):(\$?)([A-Za-z]{1,3})`)
	rowsText = regexp.MustCompile(`^(\$?)([1-9][0-9]{0,6}):(\$?)([1-9][0-9]{0,6})`)
)

func columnNumber(s string) int {
	n := 0
	for _, r := range strings.ToUpper(s) {
		n = n*26 + int(r-'A') + 1
	}
	return n
}

// ends: a word may end here, and what follows makes it no function or sheet.
func ends(rest string) bool {
	return rest == "" || wordLen(rest) == 0 && !strings.ContainsRune("$(![", rune(rest[0]))
}

// readSpan reads the reference s begins with and how long it is, 0 for none.
func readSpan(s string) (span, int) {
	if m := cellText.FindStringSubmatch(s); m != nil {
		n := len(m[0])
		col, row := columnNumber(m[2]), atoi(m[4])
		if col > lastCol || row > lastRow {
			return span{}, 0
		}
		out := span{Area: Area{col, row, col, row}, fixed: [4]bool{m[1] != "", m[3] != ""}}
		if n < len(s) && s[n] == ':' {
			if to := cellText.FindStringSubmatch(s[n+1:]); to != nil && ends(s[n+1+len(to[0]):]) {
				if col, row = columnNumber(to[2]), atoi(to[4]); col <= lastCol && row <= lastRow {
					out.two, out.Col2, out.Row2, out.fixed[2], out.fixed[3] = true, col, row, to[1] != "", to[3] != ""
					return out, n + 1 + len(to[0])
				}
			}
		}
		if ends(s[n:]) {
			return out, n
		}
		return span{}, 0
	}
	if m := colsText.FindStringSubmatch(s); m != nil && ends(s[len(m[0]):]) {
		from, to := columnNumber(m[2]), columnNumber(m[4])
		if from <= lastCol && to <= lastCol {
			return span{Area: Area{from, 1, to, lastRow}, fixed: [4]bool{m[1] != "", false, m[3] != "", false}, two: true, cols: true}, len(m[0])
		}
	}
	if m := rowsText.FindStringSubmatch(s); m != nil && ends(s[len(m[0]):]) {
		from, to := atoi(m[2]), atoi(m[4])
		if from <= lastRow && to <= lastRow {
			return span{Area: Area{1, from, lastCol, to}, fixed: [4]bool{false, m[1] != "", false, m[3] != ""}, two: true, rows: true}, len(m[0])
		}
	}
	return span{}, 0
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

var errFormula = errors.New("a formula that can't be read")

// Reads says whether a formula on the sheet own names a cell of these lines of
// the sheet, by the names sheets have in it. ok is false when the formula does not
// say which cells it reads: with a name, a table or a function that finds them.
func Reads(formula, own, sheet string, l Lines) (reads, ok bool) {
	if strings.ContainsAny(formula, "[#") || movesAddresses(formula) {
		return false, false
	}
	out, err := eachRef(formula, own, func(on string, x *span) error {
		if from, to := l.axis(x.Area); strings.EqualFold(on, sheet) && (l.Columns && x.rows || !l.Columns && x.cols || from < l.At+l.Count && to >= l.At) {
			reads = true
		}
		return nil
	})
	if err != nil {
		return false, false
	}
	for _, word := range wordsLeft.FindAllStringSubmatch(quotedText.ReplaceAllString(out, " "), -1) {
		if up := strings.ToUpper(word[1]); up == "OFFSET" || up == "INDIRECT" || up == "INDEX" {
			return false, false
		}
		if word[2] == "" && !address.MatchString(word[1]) && !strings.EqualFold(word[1], "TRUE") && !strings.EqualFold(word[1], "FALSE") {
			return false, false // a name
		}
	}
	return reads, true
}

var (
	quotedText = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'!`)
	wordsLeft  = regexp.MustCompile(`([\pL_\\$][\pL\pN_.\\$]*)\s*([(!]?)`)
	address    = regexp.MustCompile(`^\$?[A-Za-z]{1,3}\$?[0-9]+$|^\$?[A-Za-z]{1,3}$|^\$?[0-9]+$`)
)

// eachRef gives each reference of a formula to change, with the sheet it names
// or own, and returns the formula with what change made of them. It leaves out
// text, names, table columns and other workbooks. It refuses a reference over
// several sheets, and whatever it could take apart in more than one way: a
// range written with blanks or from two references, a name that could be a
// function or a reference, the cells a formula spills into.
func eachRef(formula, own string, change func(sheet string, s *span) error) (string, error) {
	var b strings.Builder
	sheet, outside := own, false
	for i := 0; i < len(formula); {
		c := formula[i]
		rest := formula[i:]
		switch {
		case c == '"':
			n := quotedLen(rest)
			if n == 0 {
				return "", errFormula
			}
			b.WriteString(rest[:n])
			i += n
		case c == '\'':
			n := quotedLen(rest)
			if n == 0 || n >= len(rest) || rest[n] != '!' {
				return "", errFormula
			}
			sheet = strings.ReplaceAll(rest[1:n-1], "''", "'")
			if outside = strings.ContainsRune(sheet, '['); !outside && strings.ContainsRune(sheet, ':') {
				return "", errors.New("a formula over several sheets")
			}
			b.WriteString(rest[:n+1])
			i += n + 1
			if !named(formula[i:]) {
				return "", errFormula
			}
			continue // what follows is on that sheet
		case c == '[':
			n := bracketLen(rest)
			if n == 0 {
				return "", errFormula
			}
			if m := wordLen(rest[n:]); m > 0 && n+m < len(rest) && rest[n+m] == '!' {
				b.WriteString(rest[:n+m+1])
				i += n + m + 1
				if !named(formula[i:]) {
					return "", errFormula
				}
				outside = true
				continue
			}
			b.WriteString(rest[:n])
			i += n
		case c == '#':
			n := 1
			for n < len(rest) && (rest[n] >= 'A' && rest[n] <= 'Z' || n > 1 && strings.IndexByte("0123456789/!?_", rest[n]) >= 0) {
				n++
			}
			b.WriteString(rest[:n])
			i += n
		default:
			n := wordLen(rest)
			if n > 0 && n < len(rest) && rest[n] == '!' {
				sheet, outside = rest[:n], false
				b.WriteString(rest[:n+1])
				i += n + 1
				if !named(formula[i:]) {
					return "", errFormula
				}
				continue
			}
			if n > 0 && n < len(rest) && rest[n] == ':' {
				if m := wordLen(rest[n+1:]); m > 0 && n+1+m < len(rest) && rest[n+1+m] == '!' {
					if _, k := readSpan(rest[:n]); k != n { // B2:Sheet1!B4 is two references
						return "", errors.New("a formula over several sheets")
					}
				}
			}
			if s, k := readSpan(rest); k > 0 {
				text := rest[:k]
				if !outside {
					was := s
					if err := change(sheet, &s); err != nil {
						return "", err
					}
					if s != was {
						text = s.String()
					}
				}
				if after := strings.TrimLeft(formula[i+k:], blanks); strings.HasPrefix(after, "(") {
					return "", errFormula // LOG10 (2)
				}
				b.WriteString(text)
				i += k
				break
			}
			if c == '$' || c == '!' || n > 0 && (strings.ContainsRune(rest[:n], '#') || strings.Contains(rest[:n], "..") || zeroRow.MatchString(rest[:n])) {
				return "", errFormula
			}
			if c == ':' && !joins(formula[:i], rest[1:]) {
				return "", errors.New("a range that can be read in several ways")
			}
			if n == 0 {
				_, n = utf8.DecodeRuneInString(rest)
			}
			b.WriteString(rest[:n])
			i += n
		}
		sheet, outside = own, false
	}
	return b.String(), nil
}

const blanks = " \t\r\n\u00a0"

// zeroRow is a cell with zeros before its row, which some programs read.
var zeroRow = regexp.MustCompile(`^[A-Za-z]{1,3}0[0-9]*$`)

// named: what stands after "Sheet!" is written right behind it.
func named(rest string) bool {
	return rest != "" && (wordLen(rest) > 0 || rest[0] == '$')
}

// joins: a colon that readSpan did not take stands between two references that
// each say for themselves where they are. That is so only when a function or a
// table column follows it.
func joins(before, after string) bool {
	if before == "" || strings.ContainsAny(before[len(before)-1:], blanks) {
		return false
	}
	n := wordLen(after)
	return n > 0 && n < len(after) && (after[n] == '(' || after[n] == '[')
}

// quotedLen is the length of the quoted text s begins with, 0 when it doesn't end.
func quotedLen(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == s[0] {
			if i+1 < len(s) && s[i+1] == s[0] {
				i++
				continue
			}
			return i + 1
		}
	}
	return 0
}

func bracketLen(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			i++
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

// movesAddresses: the formula builds an address from text, which nothing moves.
func movesAddresses(formula string) bool {
	var name strings.Builder
	for i := 0; i < len(formula); {
		if formula[i] == '"' || formula[i] == '\'' {
			i += max(1, quotedLen(formula[i:]))
			name.Reset()
			continue
		}
		if formula[i] == '[' { // in a table column ' escapes a sign and opens no text
			i += max(1, bracketLen(formula[i:]))
			name.Reset()
			continue
		}
		r, n := utf8.DecodeRuneInString(formula[i:])
		i += n
		if r == '(' {
			switch strings.ToUpper(name.String()) {
			case "INDIRECT":
				return true
			case "HYPERLINK":
				if strings.Contains(formula, "#") {
					return true
				}
			}
		}
		if unicode.IsLetter(r) {
			name.WriteRune(r)
		} else if r != ' ' {
			name.Reset()
		}
	}
	return false
}
