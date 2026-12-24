package appkit

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// check looks at one value and reports what is wrong with it.
type check = func(at string, v any)

type field struct {
	name     string
	required bool
	check    check
}

func required(name string, f check) field { return field{name, true, f} }
func optional(name string, f check) field { return field{name, false, f} }

// object checks an object with exactly these fields, in their order, and
// returns it, or nil when v is something else.
func (c *checker) object(at string, v any, fields ...field) map[string]any {
	object, ok := v.(map[string]any)
	if !ok {
		c.fail(at, "must be an object")
		return nil
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if !slices.Contains(names, name) {
			hint := suggest(name, names)
			if hint == "" {
				hint = "; allowed here: " + strings.Join(names, ", ")
			}
			c.fail(at, "unknown property %s%s", quote(name), hint)
		}
	}
	for _, f := range fields {
		value, present := object[f.name]
		switch {
		case present:
			f.check(join(at, f.name), value)
		case f.required:
			c.fail(join(at, f.name), "is missing")
		}
	}
	return object
}

func (c *checker) list(low, high int, each check) check {
	return func(at string, v any) {
		items, ok := v.([]any)
		if !ok {
			c.fail(at, "must be a list")
			return
		}
		if len(items) < low || len(items) > high {
			c.fail(at, "has %d items; it needs %d to %d", len(items), low, high)
		}
		// The rest of an oversized list adds nothing the author can use.
		for i, item := range items[:min(len(items), high)] {
			each(at+"["+strconv.Itoa(i)+"]", item)
		}
	}
}

// text accepts words on one line. They are drawn as text wherever they appear.
func (c *checker) text(limit int) check {
	return func(at string, v any) {
		s, ok := v.(string)
		switch {
		case !ok:
			c.fail(at, "must be text")
		case strings.TrimFunc(s, invisible) == "":
			c.fail(at, "is empty; write something or leave it out")
		case utf8.RuneCountInString(s) > limit:
			c.fail(at, "has %d characters; the limit is %d", utf8.RuneCountInString(s), limit)
		case strings.ContainsFunc(s, unprintable):
			c.fail(at, "contains a line break, a control character or a character that changes the text direction")
		}
	}
}

// invisible reports white space and characters that show nothing. The browser
// has the same class in lib/pages/app-kit/check.ts.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Z, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// unprintable reports characters that can make text read differently from what
// it is. The marks right-to-left languages need are allowed.
func unprintable(r rune) bool {
	return unicode.IsControl(r) || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069 || r == 0x2028 || r == 0x2029
}

func (c *checker) oneOf(allowed ...string) check {
	return func(at string, v any) {
		s, ok := v.(string)
		switch {
		case !ok:
			c.fail(at, "must be %s", choices(allowed))
		case !slices.Contains(allowed, s):
			c.fail(at, "unknown value %s; use %s", quote(s), choices(allowed))
		}
	}
}

func choices(names []string) string {
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " or " + names[last]
}

func join(at, name string) string {
	if at == "" {
		return name
	}
	return at + "." + name
}

// quote repeats a value of the author's, short enough for a message.
func quote(s string) string {
	if runes := []rune(s); len(runes) > 60 {
		s = string(runes[:60]) + "…"
	}
	return strconv.Quote(s)
}

func suggest(name string, known []string) string {
	best, distance := "", 3
	for _, k := range known {
		if d := editDistance(strings.ToLower(name), strings.ToLower(k)); d < distance && d < len(k) {
			best, distance = k, d
		}
	}
	if best == "" {
		return ""
	}
	return fmt.Sprintf("; did you mean %s?", quote(best))
}

// editDistance is Levenshtein's; names that differ a lot in length are only
// told apart as far.
func editDistance(a, b string) int {
	if len(a) > len(b)+3 || len(b) > len(a)+3 {
		return 4
	}
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diagonal := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			diagonal, row[j] = row[j], min(row[j]+1, row[j-1]+1, diagonal+cost)
		}
	}
	return row[len(b)]
}

var (
	idPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	colorPattern = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
)

func validID(s string) bool    { return idPattern.MatchString(s) }
func validColor(s string) bool { return colorPattern.MatchString(s) }

// validField is the rule of data-field in HTML screens: a literal top-level
// name, never a path (lib/pages/artifact-dashboard.ts, dashboardField).
func validField(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsFunc(s, unicode.IsControl)
}

// contrast is the WCAG 2 ratio of two valid #rrggbb colours.
func contrast(a, b string) float64 {
	light, dark := luminance(a), luminance(b)
	if light < dark {
		light, dark = dark, light
	}
	return (light + 0.05) / (dark + 0.05)
}

func luminance(color string) float64 {
	channel := func(from int) float64 {
		n, _ := strconv.ParseUint(color[from:from+2], 16, 8)
		value := float64(n) / 255
		if value <= 0.04045 {
			return value / 12.92
		}
		return math.Pow((value+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(1) + 0.7152*channel(3) + 0.0722*channel(5)
}
