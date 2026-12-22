package contentpreview

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// builtinFormats are the formats a file names only by number. Dates that
// follow the reader's own settings are written year first, and money whose
// currency the file does not name is written without one.
var builtinFormats = map[int]string{
	1: "0", 2: "0.00", 3: "#,##0", 4: "#,##0.00",
	5: "#,##0_);(#,##0)", 6: "#,##0_);(#,##0)", 7: "#,##0.00_);(#,##0.00)", 8: "#,##0.00_);(#,##0.00)",
	9: "0%", 10: "0.00%",
	14: "yyyy-mm-dd", 15: "d-mmm-yy", 16: "d-mmm", 17: "mmm-yy",
	18: "h:mm AM/PM", 19: "h:mm:ss AM/PM", 20: "h:mm", 21: "h:mm:ss", 22: "yyyy-mm-dd h:mm",
	37: "#,##0_);(#,##0)", 38: "#,##0_);(#,##0)", 39: "#,##0.00_);(#,##0.00)", 40: "#,##0.00_);(#,##0.00)",
	41: `#,##0_);(#,##0);"-"`, 42: `#,##0_);(#,##0);"-"`, 43: `#,##0.00_);(#,##0.00);"-"`, 44: `#,##0.00_);(#,##0.00);"-"`,
	45: "mm:ss", 46: "[h]:mm:ss", 47: "mm:ss.0",
}

// formatToken is a piece of a number format. Its kind is 't' for text, 'n' for
// digit places with their separators, 'a' for AM/PM, 'f' for parts of a second,
// one of y m d h s, or H M S for time that does not wrap ([h]).
type formatToken struct {
	kind byte
	text string
}

type formatSection struct {
	tokens  []formatToken
	percent int
	date    bool
	unknown bool
}

func (s *formatSection) add(kind byte, text string) {
	if last := len(s.tokens) - 1; last >= 0 && s.tokens[last].kind == kind && (kind == 't' || kind == 'n') {
		s.tokens[last].text += text
		return
	}
	s.tokens = append(s.tokens, formatToken{kind, text})
}

// formatNumber writes v as the format says. It reports false for a format it
// does not know; the number is then shown as it is. The format comes from the
// file: whatever it does, it must not cost the preview.
func formatNumber(v float64, code string, date1904 bool) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	if code == "" || len(code) > formatLength {
		return "", false
	}
	sections := parseFormat(code)
	at, negative := 0, v < 0
	if len(sections) > 1 && negative {
		at, negative = 1, false // the section writes its own sign
	} else if len(sections) > 2 && v == 0 {
		at = 2
	}
	s := sections[at]
	switch {
	case s.unknown:
		return "", false
	case s.date:
		return s.formatDate(v, date1904)
	}
	out, ok := s.formatDigits(math.Abs(v))
	if negative && strings.ContainsAny(out, "123456789") { // no "-0.00"
		out = "-" + out
	}
	return out, ok
}

func parseFormat(code string) []formatSection {
	sections := []formatSection{{}}
	for i := 0; i < len(code); {
		s := &sections[len(sections)-1]
		rest := code[i:]
		_, size := utf8.DecodeRuneInString(rest)
		c := rest[0]
		lower := c | 0x20
		switch {
		case c == ';':
			sections = append(sections, formatSection{})
		case c == '"':
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				s.unknown = true
				return sections
			}
			s.add('t', rest[1:1+end])
			size = end + 2
		case c == '\\' || c == '_' || c == '*':
			_, next := utf8.DecodeRuneInString(rest[1:])
			if c == '\\' {
				s.add('t', rest[1:1+next])
			} else {
				s.add('t', " ") // a gap as wide as a character, or filled with one
			}
			size = 1 + next
		case c == '[':
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				s.unknown = true
				return sections
			}
			s.bracket(rest[1:end])
			size = end + 1
		case c == '%':
			s.percent++
			s.add('t', "%")
		case strings.IndexByte("0#?.,", c) >= 0:
			s.add('n', rest[:1])
		case len(rest) >= 5 && strings.EqualFold(rest[:5], "AM/PM"):
			s.add('a', "AM/PM")
			size = 5
		case len(rest) >= 3 && strings.EqualFold(rest[:3], "A/P"):
			s.add('a', "A/P")
			size = 3
		case strings.IndexByte("ymdhs", lower) >= 0:
			for size < len(rest) && rest[size]|0x20 == lower {
				size++
			}
			s.date = true
			s.add(lower, rest[:size])
		case c >= utf8.RuneSelf || strings.IndexByte(" $-+/():!^&'~{}<>=", c) >= 0:
			s.add('t', rest[:size])
		default: // General, fractions of ten (E+), text (@), other calendars
			s.unknown = true
		}
		i += size
	}
	return sections
}

func (s *formatSection) bracket(inner string) {
	lower := strings.ToLower(inner)
	switch {
	case strings.HasPrefix(inner, "$"): // [$€-407]: a currency and a language
		symbol, _, _ := strings.Cut(inner[1:], "-")
		s.add('t', symbol)
	case lower != "" && strings.Trim(lower, lower[:1]) == "" && strings.Contains("hms", lower[:1]):
		s.date = true
		s.add(lower[0]-0x20, lower)
	case strings.HasPrefix(lower, "color"):
	default:
		switch lower {
		case "black", "blue", "cyan", "green", "magenta", "red", "white", "yellow":
		default: // a condition such as [>100]
			s.unknown = true
		}
	}
}

// formatDigits writes a number that is not negative. It rounds the 15 digits a
// spreadsheet works with, half up: 12.5 is 13 and 1.005 is 1.01.
func (s *formatSection) formatDigits(v float64) (string, bool) {
	var out strings.Builder
	seen := false
	for _, token := range s.tokens {
		switch token.kind {
		case 't':
			// A slash beside digits is a fraction (# ?/?).
			if strings.Contains(token.text, "/") {
				return "", false
			}
			out.WriteString(token.text)
		case 'n':
			if seen { // text between digits, as in a phone number
				return "", false
			}
			seen = true
			out.WriteString(digits(v, token.text, s.percent))
		default:
			return "", false
		}
	}
	return strings.TrimSpace(out.String()), true
}

func digits(v float64, places string, percent int) string {
	whole, fraction, point := strings.Cut(places, ".")
	thousands := len(whole) - len(strings.TrimRight(whole, ",")) + strings.Count(fraction, ",")
	whole, fraction = strings.TrimRight(whole, ","), strings.ReplaceAll(fraction, ",", "")

	// v is 0.<number> times ten to the power of at.
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(v, 'e', 14, 64), "e")
	number := strings.Replace(mantissa, ".", "", 1)
	at, _ := strconv.Atoi(exponent)
	at += 1 + 2*percent - 3*thousands
	if v == 0 {
		at = 0
	}
	if at < 0 {
		number, at = strings.Repeat("0", -at)+number, 0
	}
	keep := at + len(fraction)
	if keep >= len(number) {
		number += strings.Repeat("0", keep-len(number))
	} else {
		up := number[keep] >= '5'
		kept := []byte(number[:keep])
		for i := keep - 1; up && i >= 0; i-- {
			if up = kept[i] == '9'; up {
				kept[i] = '0'
			} else {
				kept[i]++
			}
		}
		if number = string(kept); up {
			number, at = "1"+number, at+1
		}
	}
	left, right := strings.TrimLeft(number[:at], "0"), number[at:]
	if missing := strings.Count(whole, "0") - len(left); missing > 0 {
		left = strings.Repeat("0", missing) + left
	}
	if strings.Contains(whole, ",") {
		for i := len(left) - 3; i > 0; i -= 3 {
			left = left[:i] + "," + left[i:]
		}
	}
	for len(right) > strings.LastIndexByte(fraction, '0')+1 && right[len(right)-1] == '0' {
		right = right[:len(right)-1]
	}
	if point {
		return left + "." + right
	}
	return left
}

// formatDate writes v, a count of days, as a date, a time or both.
func (s *formatSection) formatDate(v float64, date1904 bool) (string, bool) {
	const lastDay = 2958465 // 9999-12-31
	if v < 0 || v > lastDay+1 {
		return "", false
	}
	tokens, scale, half := make([]formatToken, len(s.tokens)), 1, false
	copy(tokens, s.tokens)
	clock := byte(0) // the last part of a time or date before this one
	for i := range tokens {
		token := &tokens[i]
		switch token.kind {
		case 'n':
			if zeros := strings.TrimPrefix(token.text, "."); (clock == 's' || clock == 'S') && zeros != token.text && zeros != "" && len(zeros) <= 3 && strings.Trim(zeros, "0") == "" {
				token.kind = 'f'
				for scale = 1; len(zeros) > 0; zeros = zeros[1:] {
					scale *= 10
				}
			} else if strings.ContainsAny(token.text, "0#?") {
				return "", false
			} else {
				token.kind = 't'
			}
		case 'a':
			half = true
		case 'm': // minutes after hours or before seconds, otherwise a month
			minutes := clock == 'h' || clock == 'H'
			for _, next := range tokens[i+1:] {
				if strings.IndexByte("ymdhsHMS", next.kind) >= 0 {
					minutes = minutes || next.kind == 's' || next.kind == 'S'
					break
				}
			}
			if minutes && len(token.text) <= 2 {
				token.kind = 'i'
			}
			clock = token.kind
		case 't':
		default:
			clock = token.kind
		}
	}

	ticks := int(math.Round(v * 86400 * float64(scale)))
	seconds := ticks / scale
	day := seconds / 86400
	if date1904 {
		day += 1462
	}
	if day > lastDay {
		return "", false
	}
	date := time.Date(1899, 12, 30+day, 0, 0, 0, 0, time.UTC)
	year, month, dayOfMonth := date.Date()
	switch { // the calendar has a 29 February 1900, and a day 0 before it
	case day == 0:
		year, month, dayOfMonth = 1900, 1, 0
	case day < 60:
		year, month, dayOfMonth = date.AddDate(0, 0, 1).Date()
	case day == 60:
		year, month, dayOfMonth = 1900, 2, 29
	}
	weekday := time.Weekday((day + 6) % 7).String()
	hour := seconds / 3600 % 24

	var out strings.Builder
	padded := func(token formatToken, n int) {
		fmt.Fprintf(&out, "%0*d", len(token.text), n)
	}
	for _, token := range tokens {
		long := len(token.text)
		switch token.kind {
		case 't':
			out.WriteString(token.text)
		case 'y':
			if long <= 2 {
				fmt.Fprintf(&out, "%02d", year%100)
			} else {
				fmt.Fprintf(&out, "%04d", year)
			}
		case 'm':
			switch {
			case long <= 2:
				padded(token, int(month))
			case long == 3:
				out.WriteString(month.String()[:3])
			case long == 5:
				out.WriteString(month.String()[:1])
			default:
				out.WriteString(month.String())
			}
		case 'd':
			switch {
			case long <= 2:
				padded(token, dayOfMonth)
			case long == 3:
				out.WriteString(weekday[:3])
			default:
				out.WriteString(weekday)
			}
		case 'h':
			if half {
				padded(token, (hour+11)%12+1)
			} else {
				padded(token, hour)
			}
		case 'i':
			padded(token, seconds/60%60)
		case 's':
			padded(token, seconds%60)
		case 'f':
			fmt.Fprintf(&out, ".%0*d", long-1, ticks%scale)
		case 'H':
			padded(token, seconds/3600)
		case 'M':
			padded(token, seconds/60)
		case 'S':
			padded(token, seconds)
		case 'a':
			names := strings.Split(token.text, "/")
			out.WriteString(names[hour/12])
		}
	}
	return out.String(), true
}
