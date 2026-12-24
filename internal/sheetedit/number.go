package sheetedit

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// What a cell can hold: 15 significant digits, in this range.
const (
	keptDigits = 15
	least      = 2.2250738585072014e-308
	most       = 9.99999999999999e307
)

const tooExact = "a workbook keeps 15 significant digits of a number; round it, or send a code as text"

// exactNumber reads a number as it is written. It is refused when the workbook
// would hold another one: once rounded, nothing later could tell.
func exactNumber(text string) (float64, string) {
	digits, _, _ := strings.Cut(strings.ToLower(strings.TrimPrefix(text, "-")), "e")
	whole, part, _ := strings.Cut(digits, ".")
	digits = strings.TrimLeft(whole+part, "0")
	n, err := strconv.ParseFloat(text, 64)
	if digits == "" {
		return 0, ""
	}
	if err != nil || math.Abs(n) < least || math.Abs(n) > most {
		return 0, "a workbook can't hold a number this large or small"
	}
	if len(strings.TrimRight(digits, "0")) > keptDigits {
		return 0, tooExact
	}
	return n, ""
}

var (
	quotedText    = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'`)
	formulaNumber = regexp.MustCompile(`(^|[^\pL\pN_.$\\])((?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)`)
)

// exactFormula is exactNumber for the numbers written in a formula.
func exactFormula(formula string) string {
	for _, m := range formulaNumber.FindAllStringSubmatch(quotedText.ReplaceAllString(formula, `""`), -1) {
		if _, why := exactNumber(m[2]); why != "" {
			return why + " (" + short(m[2]) + ")"
		}
	}
	return ""
}
