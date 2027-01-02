package sheetproof

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// sheetRefs rewrites every sheet a formula names with name, which gets the
// sheet as written and returns what to write; the result always quotes. It
// skips text and other workbooks. ok is false when the formula can't be read.
func sheetRefs(formula string, name func(string) string) (out string, ok bool) {
	var b strings.Builder
	emit := func(sheet string) {
		b.WriteString("'" + strings.ReplaceAll(name(sheet), "'", "''") + "'!")
	}
	for i := 0; i < len(formula); {
		c := formula[i]
		switch {
		case c == '"' || c == '\'':
			j := i + 1
			for {
				k := strings.IndexByte(formula[j:], c)
				if k < 0 {
					return "", false
				}
				if j += k + 1; j < len(formula) && formula[j] == c {
					j++
					continue
				}
				break
			}
			quoted := formula[i:j]
			i = j
			if c == '\'' && i < len(formula) && formula[i] == '!' {
				i++
				sheet := strings.ReplaceAll(quoted[1:len(quoted)-1], "''", "'")
				if strings.ContainsRune(sheet, '[') { // another workbook
					b.WriteString(quoted + "!")
					continue
				}
				for k, s := range strings.Split(sheet, ":") { // Jan:Mar
					if k > 0 {
						b.WriteByte(':')
					}
					emit(s)
				}
				continue
			}
			b.WriteString(quoted)
		case c == '[':
			// A table column or another workbook's index; an apostrophe inside
			// escapes the next character.
			depth, j := 0, i
			for ; j < len(formula); j++ {
				if formula[j] == '\'' {
					j++
				} else if formula[j] == '[' {
					depth++
				} else if formula[j] == ']' {
					if depth--; depth == 0 {
						break
					}
				}
			}
			if j >= len(formula) {
				return "", false
			}
			j++
			if k := j + wordLen(formula[j:]); k > j && k < len(formula) && formula[k] == '!' {
				j = k + 1
			}
			b.WriteString(formula[i:j])
			i = j
		default:
			n := wordLen(formula[i:])
			if n == 0 {
				b.WriteByte(c)
				i++
				continue
			}
			word := formula[i : i+n]
			i += n
			if i < len(formula) && formula[i] == '!' && word != "#REF" {
				i++
				emit(word)
				continue
			}
			if i < len(formula) && formula[i] == ':' { // Jan:Mar!A1
				if m := wordLen(formula[i+1:]); m > 0 && i+1+m < len(formula) && formula[i+1+m] == '!' {
					emit(word)
					b.WriteByte(':')
					emit(formula[i+1 : i+1+m])
					i += m + 2
					continue
				}
			}
			b.WriteString(word)
		}
	}
	return b.String(), true
}

// wordLen is how much of s one unquoted name takes.
func wordLen(s string) int {
	n := 0
	for n < len(s) {
		r, size := utf8.DecodeRuneInString(s[n:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_.\\#?", r) {
			break
		}
		n += size
	}
	return n
}
